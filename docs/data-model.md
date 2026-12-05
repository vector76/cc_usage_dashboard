# Data model

A single SQLite database file owned by the trayapp. WAL mode for crash-safety. Single
writer (the trayapp); the dashboard, CLI, and any snapshot client all reach the DB only
through the HTTP API.

## Tables

### `usage_events`

One row per recorded Claude Code invocation (or per assistant message, depending on
source granularity).

| Column                | Type         | Notes                                          |
|-----------------------|--------------|------------------------------------------------|
| id                    | INTEGER PK   | Autoincrement.                                 |
| occurred_at           | TIMESTAMP    | Wall-clock time of the event.                  |
| source                | TEXT         | `tailer` \| `cli` \| `hook`. Provenance.       |
| session_id            | TEXT         | Claude Code session, if known.                 |
| message_id            | TEXT         | Assistant message ID, if known. Used for dedup.|
| project_path          | TEXT         | The turn's working directory (transcript `cwd`)|
|                       |              | as a full path, if known. Older hook rows may  |
|                       |              | hold Claude Code's encoded directory name; see |
|                       |              | `docs/projects.md`. Backfilled by v11.         |
| input_tokens          | INTEGER      | Required.                                      |
| output_tokens         | INTEGER      | Required.                                      |
| cache_creation_tokens | INTEGER      | Nullable. All cache writes, both TTLs.         |
| cache_creation_1h_tokens | INTEGER   | Nullable. The 1-hour-TTL subset of             |
|                       |              | `cache_creation_tokens`; the rest are 5-minute |
|                       |              | writes. NULL means the split is unknown and    |
|                       |              | the row is priced as all 5-minute. Added in v9.|
| cache_read_tokens     | INTEGER      | Nullable.                                      |
| cost_usd_equivalent   | REAL         | Dollar-equivalent quota cost. Nullable if      |
|                       |              | neither the source nor the price-table         |
|                       |              | computation produced a value.                  |
| cost_source           | TEXT         | `reported` (came from JSONL/POST) \|           |
|                       |              | `computed` (tokens × the model's own rates) \| |
|                       |              | `ceiling` (tokens × the price table's         |
|                       |              | per-rate maximum, for a model the table does  |
|                       |              | not list — a deliberate overestimate).        |
| model                 | TEXT         | Model name when known. Needed for cost compute.|
| raw_json              | TEXT         | Original event payload for forensic replay,    |
|                       |              | minus the conversation text (see "raw_json     |
|                       |              | trimming" below).                              |

Constraints:

- Unique `(session_id, message_id)` where both non-null. Lets the tailer and a hook-driven
  POST coexist without double-counting.
- Covering index `idx_usage_events_cost_cover` on
  `(occurred_at, cost_usd_equivalent, cost_source, model)` (migration 13). Rows are wide
  (`raw_json`), so the polled cost queries (the dashboard's bucketed cost series and the
  `/consumption` counts) must be answered from the index alone; with a plain `occurred_at`
  index every matching row was a random read into the table, which took seconds on a cold page
  cache. The leading `occurred_at` column keeps it usable for any plain time-range scan, so it
  replaced the old `occurred_at`-only index. `TestHotCostQueriesUseCoveringIndex` pins the plan:
  a query edited to read another column falls off the index.

### `projects` and `project_folders`

User-defined projects and the folders assigned to them, for per-project cost
accounting (`docs/projects.md`). Added by migration v12 (`create_projects`).

| `projects` column | Type      | Notes                                       |
|-------------------|-----------|---------------------------------------------|
| id                | INTEGER PK| Autoincrement.                              |
| name              | TEXT      | Unique, case-insensitive (`COLLATE NOCASE`).|
| created_at        | TIMESTAMP |                                             |

| `project_folders` column | Type      | Notes                                       |
|--------------------------|-----------|---------------------------------------------|
| folder                   | TEXT PK   | As the user picked it. The store keeps one row per `folder.Key`, so a folder belongs to at most one project. |
| project_id               | INTEGER   | → `projects.id`, `ON DELETE CASCADE`.       |
| created_at               | TIMESTAMP |                                             |

An event's project is the one whose assigned folder is the longest
path-prefix of its `project_path`; nothing is stored per event, so an
assignment applies to all history.

### `uplink_cursor`

How far a *sending* trayapp has forwarded its `usage_events` to a peer's
`POST /log`. Empty on a host-role trayapp, which never forwards. Added by
migration v8 (`create_uplink_cursor`).

| Column        | Type       | Notes                                        |
|---------------|------------|----------------------------------------------|
| url           | TEXT PK    | The peer's base URL, as configured.          |
| last_event_id | INTEGER    | Highest `usage_events.id` already settled.   |
| updated_at    | TIMESTAMP  | When the cursor last advanced.               |

Keyed by peer rather than being a singleton row: retargeting the uplink
re-sends the backlog to the new receiver, which is correct — the new
receiver holds none of it, and any re-delivery to the old one collapses
against `UNIQUE(session_id, message_id)`.

"Settled" is deliberately broader than "delivered". The cursor advances
over an event the peer *permanently rejected* (a 400, e.g. the
`occurred_at` filter for a skewed clock, or a 413 for an oversized body)
as well as over one it accepted, because a rejection that retrying cannot
fix would otherwise wedge every later event behind it forever. Every other
answer holds the cursor: transient failures (5xx, 429, connection refused,
and a 3xx, since the forwarder does not follow redirects), and any other
4xx (401/403, a 404 from the wrong service on the URL, a 415), which are
about the sender or the URL rather than the event and would recur for every
one.

The cursor is an optimisation, not a correctness mechanism. Losing it
re-sends history; the receiver's uniqueness constraint absorbs the
duplicates, so the cost is bandwidth.

### `quota_snapshots`

One row per authoritative read of the quota state, from the OAuth usage poller or any
client posting to `POST /snapshot` (payload in `docs/data-sources.md`).

| Column                | Type         | Notes                                          |
|-----------------------|--------------|------------------------------------------------|
| id                    | INTEGER PK   |                                                |
| observed_at           | TIMESTAMP    | When the snapshot was read by the source.      |
| received_at           | TIMESTAMP    | When the trayapp received the POST.            |
| source                | TEXT         | Free-form label, e.g. `oauth` (the poller) or  |
|                       |              | `userscript` (older rows; see below).          |
| session_used          | REAL         | "Current session" % used (0–100). Nullable.    |
| session_window_ends   | TIMESTAMP    | When the current 5-hour session resets.        |
| weekly_used           | REAL         | "All models" weekly % used (0–100). Nullable.  |
| weekly_window_ends    | TIMESTAMP    | When the weekly window resets.                 |
| fable_weekly_used     | REAL         | "Fable" weekly sub-row % used (0–100). Nullable.|
| session_active        | INTEGER      | Tri-state limbo signal. Nullable. See below.   |
| weekly_active         | INTEGER      | Tri-state limbo signal. Nullable. See below.   |
| continuous_with_prev  | INTEGER      | Tri-state continuity flag. Nullable. See below.|
| raw_json              | TEXT         | Full payload for replay.                       |

`session_active` is a tri-state column added by migration v4
(`add_quota_snapshots_session_active`) as a nullable `INTEGER`.
`weekly_active` is the same shape, added by migration v6
(`add_quota_snapshots_weekly_active`):

- `NULL` — the source did not report the field. Treat as "unknown"; do
  not infer presence or absence of an active window from this.
- `0` (false) — the source positively detected "no active window"
  limbo (Anthropic's UI shows "Starts when a message is sent" instead
  of a "Resets in …" hint on the corresponding row).
- `1` (true) — reserved. Clients do not assert true; absence encodes
  "unknown" instead. A source with a genuine positive signal could set
  1 explicitly.

The window engine consumes these columns to refuse minting phantom
windows. For `session_active` it also early-closes an active window
when limbo is confirmed and gates event-anchored re-opening; for
`weekly_active` only the refuse-to-mint behaviour applies, and only
when no snapshot supplies a `weekly_window_ends` that is strictly in
the future (a stale past boundary counts as "no usable boundary" —
otherwise the engine would loop on close-and-mint of born-expired
weekly windows at every weekly reset). See `docs/no-active-session.md`
for the end-to-end flow.

`fable_weekly_used` was added by migration v7
(`add_quota_snapshots_fable_weekly_used`) as a nullable `REAL`. The
claude.ai usage page renders the "Weekly limits" section as an aggregate
row ("All models") plus per-model sub-rows; this column holds the "Fable"
sub-row's percentage.

- `NULL` — the source did not report the row. This covers every row
  written before July 2026, any row from a client that never sent the
  field, and any account that has no such sub-row. There is **no
  backfill**: the value was never observed, so the dashboard simply
  draws no fable curve over that history rather than a false flat line
  at 0.

Deliberately **not** a separate window kind, and deliberately without a
`fable_window_ends` companion. The page reports the same reset hint on
both weekly rows ("Resets Thu 10:59 PM"), so the series rides the
existing weekly window and borrows `weekly_window_ends` as its boundary.
Modelling it as its own kind would drag in minting, reset detection,
baselines, and the consumption walker for a line that is purely
informational.

`continuous_with_prev` is a tri-state column added by migration v5
(`add_quota_snapshots_continuous_with_prev`) as a nullable `INTEGER`,
mirroring the `session_active` shape. It records whether the client
observed this snapshot to be continuous with the previous one the same
source had in hand (e.g. same active session window, no gap that
suggests a restart or a fresh page load).

- `NULL` — the source did not report the field. Treated as
  "start"/"unknown" by downstream consumers; do not infer continuity.
- `0` (false) — the source positively detected a discontinuity from
  its prior snapshot.
- `1` (true) — the source observed continuity with its prior snapshot.

Storing NULL on absence and treating NULL as "start"/"unknown" keeps
older clients (which never set this field) safe by default — the
engine will not assume continuity it cannot prove.

**Write-time plateau compaction.** When a snapshot arrives with
`continuous_with_prev = 1` and every "match" field
(`session_used`, `weekly_used`, `fable_weekly_used`,
`session_window_ends`, `weekly_window_ends`, `session_active`,
`weekly_active`) is identical
to the most recent row from the same `source`, the existing row's
`observed_at` and `received_at` are slid forward in place instead of
inserting a duplicate. The slide is suppressed when the prior row is itself an
explicit start (`continuous_with_prev = 0`), so a client's fresh start
always anchors a new row. The slide only moves forward: an arrival whose
`observed_at` is older than the latest row's (a second instance of the
same client posting a back-dated observation) is inserted as its own row rather than dragging
the latest row back in time.

The audit-trail rules:

- `observed_at` is refreshed so the chart sees the latest sighting —
  otherwise plateaus would visually end at the first observation.
- `received_at` is refreshed so freshness queries
  (`last_snapshot_age_seconds`, slack-gate freshness) stay honest on
  a stable plateau.

  Note the resulting **shift in semantics** for
  `last_snapshot_age_seconds` on `GET /api/dashboard/state`: it is now
  computed off the latest `received_at`, which is refreshed by either
  a brand-new row OR an in-place slide of an identical continuation.
  What it measures therefore depends on the client. For a source that
  posts every reading, as the OAuth poller does, it is time since the
  last reading. For a client that suppresses identical observations
  before posting — as the former browser userscript did — it is **time
  since the last meaningful-change observation**, and a long value
  cannot distinguish "nothing changed" from "the client stopped". UIs
  that need a pure liveness signal for the poller should use
  `GET /api/oauth/status`.
- `raw_json` is preserved as the original payload's audit artifact;
  it is not overwritten across slides.

The slide is scoped to a single `source` so unrelated ingestion
paths (e.g. the poller and a manual client) cannot collapse onto each
other.

Rows tagged `source = "userscript"` were written by a browser userscript
that scraped the claude.ai usage page until the OAuth poller replaced it.
They are kept and read like any other snapshot; in practice they are the
only rows that carry `session_active` / `weekly_active` limbo values.

### `windows`

Derived/cached state for the current and recent session and weekly windows. Maintained by
the trayapp from `usage_events` + `quota_snapshots`.

| Column               | Type      | Notes                                            |
|----------------------|-----------|--------------------------------------------------|
| id                   | INTEGER PK|                                                  |
| kind                 | TEXT      | `session` \| `weekly`. (`session` = the rolling  |
|                      |           | 5-hour "Current session" window in the Claude UI.) |
| started_at           | TIMESTAMP | First-use timestamp (session) or week boundary.  |
| ends_at              | TIMESTAMP | Computed.                                        |
| baseline_percent_used| REAL      | "% used" anchor (0–100) at the most-recent in-window snapshot. |
| baseline_source      | TEXT      | Snapshot ID or `default` if assumed.             |
| closed               | INTEGER   | 0 while active, 1 once expired.                  |

This table exists so historical windows can be queried efficiently for charts without
recomputing from raw events every time.

### `slack_samples`

Optional: time-series of slack signal values, sampled when the slack endpoint is queried.
Useful for tuning the queue heuristics later. Can be turned off.

| Column         | Type       | Notes                                |
|----------------|------------|--------------------------------------|
| id             | INTEGER PK |                                      |
| sampled_at     | TIMESTAMP  |                                      |
| slack_fraction | REAL       | (percent_expected − percent_used)/100. |
| window_id      | INTEGER    | FK into `windows`.                   |

### `slack_releases`

One row per `POST /slack/release`. Lets us audit the queue's decisions against the
slack values we exposed at the time. Distinct from `slack_samples`: this is a discrete
event log, not a time-series.

| Column            | Type       | Notes                                            |
|-------------------|------------|--------------------------------------------------|
| id                | INTEGER PK |                                                  |
| released_at       | TIMESTAMP  | Reported by the queue (its clock).               |
| received_at       | TIMESTAMP  | When the trayapp received the POST. Skew check.  |
| job_tag           | TEXT       | Free-form identifier the queue chose.            |
| estimated_cost    | REAL       | Dollar-equivalent the queue expected the job to cost. |
| slack_at_release  | REAL       | The slack value the queue saw on its prior `/slack`. |
| window_id         | INTEGER    | FK into `windows`. Which window the queue sized against. |

### `tailer_offsets`

Per-file resume state for the host JSONL tailer. Lets the trayapp pick up
where it left off after a restart instead of re-parsing every transcript
from byte zero.

| Column      | Type         | Notes                                          |
|-------------|--------------|------------------------------------------------|
| file_path   | TEXT PK      | Absolute path of the JSONL file being tailed.  |
| byte_offset | INTEGER      | Number of bytes consumed so far. Persisted on each batch insert. |
| updated_at  | TIMESTAMP    | When the offset was last advanced.             |

This table is purely operational state — it carries no usage data of its
own. Wiping it forces a full re-tail (which is harmless because event
inserts dedupe on `(session_id, message_id)`).

### `parse_errors`

Anything the tailer or HTTP handlers couldn't make sense of. Helps detect schema drift
without losing data.

| Column     | Type      | Notes                       |
|------------|-----------|-----------------------------|
| id         | INTEGER PK|                             |
| occurred_at| TIMESTAMP |                             |
| source     | TEXT      |                             |
| reason     | TEXT      |                             |
| payload    | TEXT      | Raw input that failed.      |

## Units note

`usage_events.cost_usd_equivalent` is in dollars (raw or computed from token × price
table) — it's the per-event dollar input the consumption report sums.

`quota_snapshots.session_used` and `quota_snapshots.weekly_used` are **percentages**
(0–100) scraped from the `claude.ai/settings/usage` page, since that's the only
quota figure Anthropic actually exposes there ("6% used", "23% used"). The dashboard
no longer carries dollar-denominated quota totals, because there is no such number
in the source UI to anchor against.

## Cost source

`cost_usd_equivalent` is not always present in the JSONL — Claude Code computes it from
the model + token counts, and depending on version may or may not serialize it. The
trayapp therefore needs a small **price table** keyed by model name (input / output /
cache-read / 5-minute and 1-hour cache-creation per million tokens), and computes cost on ingest if the raw
field is absent. Both the raw and computed values are stored; the dashboard prefers the
raw value when present and labels computed values explicitly so the user knows when
they're seeing our estimate vs. Anthropic's.

The canonical price table is the repo-root `prices.yaml`, **embedded into the binary**
at build time (via `prices_embed.go`) so cost computation works with zero configuration.
It is refreshed by hand when Anthropic updates rates: edit `prices.yaml` and rebuild. At
runtime the table is built per model from layers (explicit `pricing.table_path` or a
local `prices.yaml` override → embedded default → the copy fetched from GitHub when a
model is unknown); see `docs/configuration.md` "Price table resolution" for the full
order and the rationale.

### Unrecognized models: the ceiling estimate

A model the table does not list is priced at the table's **ceiling** — the
maximum of each rate across every entry (`ingest.CeilingPrices`) — and marked
`cost_source = 'ceiling'`. "Does not list" means after `ingest.ResolveCost` has
tried the exact id, the id without its `-YYYYMMDD` date, that family's `-0`
alias (`claude-sonnet-4-20250514` → `claude-sonnet-4-0`), and, for a Bedrock
or Vertex id, the same steps on its native form
(`us.anthropic.claude-sonnet-4-5-20250929-v1:0`, `claude-opus-4-5@20251101`).

The alternative, leaving such events NULL, hid them twice over: they were
excluded from every dollar total, *and* the dashboard's stacked bars skip NULL
costs, so an unrecognized model rendered as a zero-height segment. It was
invisible rather than conspicuous. That is how `claude-opus-5` went unnoticed
for four days after release, during which 3062 events carrying 1.9M output and
394M cache-read tokens contributed nothing at all — leaving the Fable sub-row
looking like 93% of all spend when its real share was closer to 9%.

Overstating is the safe direction for a signal whose job is to say how much
quota is left: the pessimistic number withholds slack rather than releasing work
against capacity that has already been spent. The estimate is also *visibly* an
estimate — the dashboard renders ceiling-priced events in the gray "other"
family whatever their name suggests, names them in the bar's hover text, and
counts them in their own `events_with_ceiling_cost` bucket. The unknown-model
aggregate (see `docs/feedback.md`) still fires, so the fix is still prompted.

The ceiling is a per-rate maximum rather than the priciest single model's row.
The two coincide in the shipped table (`claude-opus-4-1` / `4-0` hold every
maximum at 15/75/18.75/1.50), but cache reads outnumber output tokens by two
orders of magnitude in real usage, so that rate must not be sampled from
whichever model happened to win on output.

The estimate is provisional. Adding the model to `prices.yaml` and restarting, or
the tray app fetching a price list from GitHub that lists it (see
`docs/configuration.md` "Fetching new models from GitHub"), makes
`ingest.BackfillCosts` replace every `ceiling` row with a `computed` one
at the real rates, so historical dollars come back down rather than staying
inflated forever. The guards on that update are narrow: `reported` and
`computed` costs are immovable, and one ceiling estimate never replaces another
(otherwise the same rows would be rewritten on every startup for as long as the
model stays unlisted).

### Cache writes: 5-minute vs 1-hour TTL

Anthropic bills a cache write by its TTL: 1.25x base input for the 5-minute
TTL, 2x for the 1-hour TTL. Claude Code writes almost entirely with the
1-hour TTL (in one sample of recent transcripts, 10.4M tokens against 2.9K
at 5 minutes), so pricing every write at the 5-minute rate understated cache
writes by 37.5%.

The transcript's `usage.cache_creation_input_tokens` is the total, and
`usage.cache_creation.ephemeral_1h_input_tokens` gives the 1-hour share. The
schema mirrors that: `cache_creation_tokens` stays the total, so every existing
sum of it is still right, and `cache_creation_1h_tokens` holds the subset. Cost
is `(total − 1h) × cache_creation_rate + 1h × cache_creation_1h_rate`, the 5m
remainder clamped at zero. `prices.yaml` lists the 1-hour rate per model as
`cache_creation_1h_rate_usd_per_m`; an entry without it defaults to 2x its
input rate, so an older override file doesn't price 1-hour writes at $0.

Migration v9 recovers the split for existing rows from `raw_json`, which only
the tailer populates with the transcript line. Rows that gain a split and
carry a `computed` or `ceiling` cost have that cost cleared, and
`ingest.BackfillCosts` re-prices them at startup, the same path that makes a
newly added model retroactive. `reported` costs are left alone. Hook- and
uplink-delivered rows from before v9 carry no `raw_json`, so they stay NULL and
keep their all-5-minute pricing. From v9 on, both paths send
`cache_creation_1h_tokens` on `POST /log`.

The range report (`GET /api/usage/breakdown`) returns
`cache_creation_5m_tokens` and `cache_creation_1h_tokens` alongside the total,
and the report page shows them as separate columns.

## raw_json trimming

A usage event's `raw_json` keeps the transcript line minus the conversation:
`message.content` (the reply text and tool calls) and `wireToolInputs` (the tool
inputs Claude Code repeats at the top level) are dropped, and everything else —
the `usage` block, ids, model, timestamps, `cwd` — is kept. That remainder is
what a replay needs; migration v9's recovery of the 1-hour cache split read only
`message.usage`.

Stored whole, the lines averaged about 3.5 KB and grew the database by
120–150 MB a month, three quarters of it conversation text nothing reads.
Trimmed, they average about 1.2 KB.

`store.TrimUsageRawJSON` applies the rule on every insert, from the tailer and
from `POST /log` alike. A payload that is empty, not JSON or not an object is
stored unchanged. Migration v10 applies the same rule to rows stored before it,
with SQLite's `json_remove`; a test checks the two agree. Because deleting data
only moves pages to SQLite's free list, v10 sets the migration's `Vacuum` flag:
once the pending migrations commit, `ApplyMigrations` runs `VACUUM` and then a
`wal_checkpoint(TRUNCATE)`, since in WAL mode the rebuilt database passes through
the WAL. On a 400 MB database the first start after upgrading takes some seconds
longer and needs free disk space about the size of the database. A failed
`VACUUM` is logged and startup continues: the data is correct, only larger.

`quota_snapshots.raw_json` is a snapshot client's or the OAuth poller's small payload,
not a transcript line, and is not trimmed.

## Retention

- `usage_events`: keep forever. Each row is about 1–2 KB with its trimmed
  `raw_json`; at heavy use that is tens of MB a month.
- `quota_snapshots`: keep forever.
- `windows`: keep forever.
- `slack_samples`: optional, default off. If on, retain 90 days.
- `slack_releases`: keep forever. Volume is tiny (one row per released job).
- `tailer_offsets`: keep forever; one row per transcript file ever tailed.
  Volume scales with distinct transcript files (small).
- `parse_errors`: retain 30 days, with a count-only summary kept indefinitely.

## Migrations

Use a simple `schema_version` table and apply numbered migration files at startup. No
ORM. Plain SQL is fine at this scale.
