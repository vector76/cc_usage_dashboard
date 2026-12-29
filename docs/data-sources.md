# Data sources

There are three tiers of Claude usage data. The grouping is by **whether they perturb
the quota**, not by mechanism: any source that piggybacks on the user's normal activity
is "passive" and shares Tier 1, regardless of whether it reaches the trayapp via file
tailing or via a Stop-hook POST. Tier 2 actively reads Anthropic's quota percentages,
but through an endpoint that reports usage without consuming it. Tier 3 actively
scrapes the usage page on a schedule and is reserved for cases where the cheaper tiers
fall short.

## Tier 1 — Passive observation

**Status: primary.** Two paths, same tier. Both ride on activity the user is already
performing, so neither perturbs the session (5-hour) window or the weekly quota.

### 1a. Session JSONL tailing (host)

Claude Code writes per-session JSONL files to `~/.claude/projects/<encoded-project-path>/`.
Each line is a JSON object representing one event in the conversation. Assistant messages
include a `usage` block with token counts (input, output, cache creation, cache read),
and Claude Code records dollar-equivalent cost when available.

The tailer:

- Uses `fsnotify`, with a watch on every directory under the root (watches are not
  recursive), or polling fallback on filesystems where fsnotify is flaky, to detect
  appends.
- Reads new bytes from the last persisted offset for each file. The backup poll walks
  every transcript under the projects directory, so it compares each file's size with
  its offset first and opens only the ones that grew.
- Parses each line; ignores lines without a `usage` block.
- Inserts a row into `usage_events` keyed by `(session_id, message_id)` so replays are
  idempotent. The line is stored in `raw_json` without its conversation text (see
  "raw_json trimming" in `docs/data-model.md`).
- Persists offsets so a trayapp restart resumes from the right place without rereading
  history.

### 1b. Stop hook + transcript POST (containers without shared `~/.claude`)

When a container does not bind-mount `~/.claude` from the host, the host tailer cannot
see its activity. Instead, a Stop hook installed in the container runs `clusage-cli log
--from-hook` after each turn, reading Claude Code's hook payload from stdin, opening
the transcript file referenced therein, and POSTing each new assistant message's usage
block to the host server. See `docs/container-cli.md` for the wiring.

This path is **also passive in the sense that matters**: it observes work the user
chose to do, never makes a request to provoke a measurement, and never starts a new
5-hour window. It just delivers the same data over a different transport.

The host-side tailer (1a) and the container-side Stop hook (1b) deduplicate against
the same `(session_id, message_id)` key, so both can coexist on a host that runs
some sessions natively and some in unshared containers.

### Pros

- **Zero perturbation.** No requests issued, no wakeups triggered.
- **Authoritative per-message.** The same numbers Claude Code itself reports.

### Container coverage — pick one path per container

For each container, decide between two equally valid options:

- **Bind-mount `~/.claude` from the host** (e.g. `-v ~/.claude:/root/.claude`). The
  host tailer (1a) sees the container's sessions for free. Zero in-container setup.
- **Install the CLI and Stop hook** in the container image. The container reports its
  own usage via 1b. No mount needed.

Both paths land in the same DB and dedup against the same key. A user can use one for
some containers and the other for others. The recommended choice for a container-heavy
workflow is whichever requires less change to existing images.

### Cons / caveats

- **Assumes file format stability.** The JSONL schema is not a public contract. The
  tailer must be defensive and log parse failures loudly.
- **Quota baseline is not in the JSONL.** The files give us *dollar consumption per
  message*, not the *plan-limit % used* number Anthropic shows in the UI. We need a
  snapshot from somewhere else to anchor the baseline.
- **Container path coverage.** See above; the unshared-container case is common enough
  that it shapes the install flow, not just an edge case.

### Second root: Cowork ("local agent mode") sessions

The desktop app's Cowork feature runs Claude Code sessions in a sandboxed
VM/background mode. Each Cowork session gets its own **private, nested
`.claude` home** several directories under
`%APPDATA%\Claude\local-agent-mode-sessions\<workspace>\<id>\local_<uuid>\`
— its own `.claude/projects/<encoded-cwd>/<session>.jsonl`, distinct from
the user's real `~/.claude/projects`. The schema is identical (same
`usage` block), but the primary tailer above never reaches these files
because they aren't under its root at all.

A second `ingest.Tailer` instance is started against
`claude.cowork_sessions_dir` (default
`%APPDATA%\Claude\local-agent-mode-sessions`) alongside the primary one.
Because the tailer's poll pass does a full recursive `filepath.Walk`, this
second root picks up newly-created Cowork sessions automatically — no
per-session registration needed. Both tailers share the same DB and
dedup key, so there's no risk of double-counting. This is still Tier 1a:
no hook, no perturbation, just a second recursion root.

Regular desktop-app Claude Code (the embedded pane, as opposed to Cowork)
writes straight into the normal `~/.claude/projects`, indistinguishable
from a terminal session — it needs no special handling.

### Recovering from a silent extraction failure

The tailer's per-file byte offset only records how far a file was *read*,
not whether the lines in that range actually produced a `usage_event`. A
parser bug — silently returning "no usage block" for a schema it
misreads — can leave an offset sitting at EOF for content that was never
successfully recorded, and a normal poll has nothing new to read past that
offset, so it can't self-heal. There's also no per-line "was this
ingested" marker, so a *selective* repair isn't possible without already
knowing which files/sessions are affected.

`clusage-cli reimport` (see `docs/container-cli.md`) is the recovery tool
for this: it wipes every persisted tailer offset and re-walks every root
from byte 0, leaning entirely on the `UNIQUE(session_id, message_id)`
dedup to discard whatever's already correctly recorded. Slow and wasteful
by design — it re-reads everything — but that's the acceptable cost of
guaranteed recovery without naming files in advance. Not routine
maintenance; use it once after fixing a bug like this, not on a schedule.

### Schema fragility mitigation

The parser should:

- Treat unknown fields as opaque.
- Require only `usage.input_tokens` and `usage.output_tokens`. Everything else is bonus.
- Surface parse-error rate in the dashboard as a health metric.

## Tier 2 — OAuth usage endpoint (quota snapshots)

**Status: implemented, opt-in (`oauth_usage.enabled`, default false). The
preferred source of quota snapshots, used for baseline anchoring.**

`GET https://api.anthropic.com/api/oauth/usage`, authenticated with the access
token Claude Code already stores in `~/.claude/.credentials.json`. Returns the
same account-scoped quota Anthropic renders on the usage page, as structured
JSON. See `internal/oauthusage`.

Tier 1 gives dollars per message but not the plan-limit percentage Anthropic
displays; this tier supplies that percentage. The poller reads it on a fixed
cadence (3 minutes by default) with no browser involved, and writes each
reading as a `quota_snapshots` row tagged `source = "oauth"`.

### Why this is not Tier 0

The rejection of `clusage` polling turns on perturbation: invoking Claude Code
to read the figures **starts a 5-hour window** if none is active. This endpoint
*reports* usage rather than consuming it. Six consecutive reads left session
utilization unchanged at 3% with no window opened. Nothing is inferred, no
tokens are spent, and no window is created — so unlike Tier 0 it is admissible
on a schedule.

### What it gives that scraping the usage page cannot

- **`limits[]` is self-describing.** Each entry carries its own `kind`
  (`session`, `weekly_all`, `weekly_scoped`) and, for scoped rows,
  `scope.model.display_name`. Nothing has to be attributed by heading text,
  row label or position, as a reader of the rendered page must. A
  newly-scoped model arrives as another `weekly_scoped` entry instead of
  breaking the parse.
- **Exact reset boundaries.** `resets_at` is RFC3339, so there is no
  "Resets …" hint to interpret — no weekday-name parsing, no
  nearest-occurrence heuristic, no relative-form arithmetic.
- **No staleness.** Figures are current at request time, so there is no
  "Last updated: N minutes ago" delta to back-date by.
- **Usage credits in dollars.** `extra_usage` / `spend` report real spend. The
  per-window `limit_dollars` / `used_dollars` are null on the observed plan, so
  the dollar-per-percent exchange rate remains unpublished and the
  reconciliation problem below is unchanged.

### Caveats

- **The token expires in about 8 hours** and is refreshed only when Claude Code
  itself runs. A host idle overnight holds an expired one, and this source goes
  quiet until the next session. The poller detects that locally from `expiresAt`
  and skips the request rather than sending one that will 401.

  It deliberately does **not** refresh the token itself. If refresh tokens
  rotate single-use, losing a race against Claude Code's own refresh would log
  the user out of their primary tool — a poor trade for filling a mostly-idle
  gap. `claude auth status` does not help either, as it reads local state and
  never refreshes.

  What it can do, opt-in (`oauth_usage.refresh_with_claude`), is have Claude
  Code do the refresh: running `claude -p /usage` refreshes the token as a side
  effect, so Claude Code's own refresh logic stays the only writer. It is
  attempted once per stale episode and re-armed only by a successful poll, so
  a run that does not help is never repeated in a loop (see
  docs/configuration.md). Early observation was that this run opened a 5-hour
  window when none was active; later observation suggests it no longer does.
  That is Claude Code's behavior, not this app's, so it may change again.
  `claude setup-token` remains the escalation if uninterrupted coverage is
  ever needed.

- **The sign-in itself also ends.** When it reaches its time limit Claude Code
  keeps the credentials file but blanks the tokens (and records
  `loginEnded: "time_limit"`). Unlike an expired token this does not self-heal:
  there is nothing left to refresh, so `refresh_with_claude` cannot help, and
  the user has to run `claude auth login`. The desktop app can go on working
  meanwhile, since it does not depend on this file. The poller treats an empty
  token or a missing file as this case (`ErrSignedOut`), logs its own warning
  even if the expired token was already reported, and sets `sign_in_required`.
  Polling continues, so readings resume at the next interval after signing in.

- **A 401 is not a broken source.** Both observed conditions ("token has
  expired", "token is invalid") return 401 with
  `error.type == "authentication_error"`. The poller reports these as
  *temporarily unavailable* and never routes them to the parse-error health
  signal, which must keep meaning "the scraper broke, go fix it". Classification
  keys off status and `error.type`, never the prose message.

- **`resets_at` carries jittery sub-second precision.** The server recomputes it
  per request: across two reads of the same window the whole seconds are stable
  but the microseconds differ, and they differ between entries within a single
  response. Values are truncated to the second on ingest; comparing raw values
  would report a changed window on every poll.

- **`is_active` does not mean "this window is open."** It read `false` on the
  session row while session utilization climbed 3% → 7%, and only the
  highest-utilization row was `true`. Its meaning is unconfirmed, so it is **not**
  mapped to `session_active` / `weekly_active`. Those stay absent — "unknown"
  under the tri-state convention (see "Limbo signal" below). Settling what the
  field means needs a source that does report limbo to compare against.

- **Undocumented endpoint.** The top-level response carries a couple of dozen
  keys under internal codenames (`tangelo`, `iguana_necktie`, `nimbus_quill`, …)
  that churn as features ship. Only `limits[]` is decoded; unknown kinds are
  skipped rather than guessed at. Rate limits are unpublished, hence the
  deliberately unhurried 3-minute default and the 30-second floor.

- **Only `Authorization` is required.** A User-Agent and `anthropic-beta` were
  both verified unnecessary — five header variants sent back to back with the
  same token, including one with no User-Agent at all, returned identical
  payloads. The client sends its own honest User-Agent and does not impersonate
  Claude Code.

### Checking it works

`GET /api/oauth/status` reports the poller's own health, separately from the
shared snapshot counters, which cannot tell the sources apart:

```json
{"enabled": true, "available": true, "credential_stale": false,
 "sign_in_required": false,
 "last_attempt": "2026-09-24T14:00:00Z", "last_success": "2026-09-24T14:00:00Z",
 "last_error": "",
 "refresh_enabled": true, "refresh_armed": true,
 "last_refresh_attempt": null, "last_refresh_error": ""}
```

- `enabled: false` means `oauth_usage.enabled` is off. That is a normal
  configuration, so the endpoint still answers 200.
- `available` reflects the most recent attempt only.
- `credential_stale: true` is the routine, self-healing case above: the token
  is waiting for Claude Code to refresh it. `available: false` without it is
  the case that needs attention, and `last_error` says why.
- `sign_in_required: true` narrows that to the case that does not self-heal:
  no token is left, and someone has to run `claude auth login`.
- `last_attempt` and `last_success` are `null` until first set. `last_success`
  is kept through later failures, so the gap between the two is how long the
  source has been down.
- `refresh_*` describe `oauth_usage.refresh_with_claude`. `refresh_armed:
  false` while `refresh_enabled` is true means an attempt did not help and no
  other will be made until a poll succeeds; `last_refresh_error` says why.

The poller polls once at startup, so a restart reports a result within
seconds.

`TestLiveEndpoint` in `internal/oauthusage` is the schema-drift canary; it is
skipped unless `OAUTH_USAGE_LIVE=1`.

### The snapshot payload: `POST /snapshot`

The poller hands each reading to `Server.RecordSnapshot` in-process. Any other
client can deliver the same kind of reading over HTTP — a manual `curl`, a
scraper, or a future Tier 3 — and it takes the same path from there, so
validation, raw-JSON retention, metrics and window derivation cannot drift
between sources. The usual POST rules apply (`Content-Type: application/json`,
a capped body, the access token from a non-loopback peer; see
`docs/architecture.md`).

```
POST http://localhost:27812/snapshot
Content-Type: application/json

{
  "observed_at": "2026-04-25T17:32:14Z",
  "source": "manual",
  "session_used": 6.0,
  "session_window_ends": "2026-04-25T19:02:11Z",
  "weekly_used": 23.0,
  "weekly_window_ends": "2026-04-30T06:00:00Z",
  "fable_weekly_used": 77.0,
  "continuous_with_prev": true
}
```

A stored snapshot is answered `200` with `{"id": <row id>}`.

- **`observed_at`** (required, RFC3339) — when the client read the figures,
  which may be earlier than when it posts them: a client that knows its
  reading is already some minutes old should backdate it. A body without it
  is rejected with `400` rather than stored as year 1, which would drop the
  row out of every "latest" query and let a plateau slide rewrite the
  previous row's timestamp to it. Values more than 24 hours old or more than
  an hour ahead are also refused.
- **`source`** — a free-form label stored as given. Write-time plateau
  compaction is scoped per source (see `docs/data-model.md`), so distinct
  clients should use distinct labels. The poller uses `oauth`.
- **`session_used`, `weekly_used`** — the "Current session" and "All models"
  weekly percentages, 0–100. Each is nullable: a client that read only one
  sends only that one, and the server records what it was given.
- **`session_window_ends`, `weekly_window_ends`** (optional, RFC3339) — when
  each window resets. Omit a boundary the client does not know rather than
  guess it. Values more than an hour in the past, or further ahead than the
  window could last (6 hours for the session, 8 days for the week), are
  refused with `400`, since the window engine treats these as the canonical
  reset boundary. The engine mints a weekly window only from a
  `weekly_window_ends` that is in the future; without one it declines to mint
  and the dashboard renders a `[now, now+7d]` projection until a usable
  boundary arrives.
- **`fable_weekly_used`** (optional, 0–100) — the "Fable" weekly sub-row.
  It has no `*_window_ends` companion: Anthropic reports the same reset for
  it as for the weekly aggregate, so it borrows `weekly_window_ends`.
- **`continuous_with_prev`** (optional boolean) — whether this reading
  chains off the client's previous one. Only the client knows that, so it
  decides; absent is stored as `NULL` and treated as a start. The poller's
  rule (`internal/oauthusage/continuity.go`) breaks on more than 15 minutes of
  silence, a falling session percent, or a session reset boundary moving by
  more than an hour, and so speaks only to session continuity. See
  `docs/data-model.md` for how the server uses the flag.
- **`session_active`, `weekly_active`** (optional) — the limbo signal below.

A client may suppress identical re-observations or post every reading; the
server slides an identical continuation forward instead of inserting a
duplicate, so either produces the same history.

### Limbo signal: `session_active` / `weekly_active`

When Anthropic's UI shows "Starts when a message is sent" instead of a
"Resets …" hint on the Current session row, no 5-hour window is
currently open. The same UI treatment applies independently to the
weekly "All models" row. A client that detects either cue reports it as
`session_active: false` and/or `weekly_active: false`. For each field:

- **Field absent** ⇒ unknown. The client could not positively decide,
  so it leaves the key out. The server records `NULL`.
- **`<field>: false`** ⇒ positively-detected limbo on that row.
- **`<field>: true`** is not sent. Absence already covers "a normal
  reset hint was seen"; the server must not infer truth from omission.

This three-valued convention lets downstream consumers distinguish "we
have no information" from "we know there is no active window." Both
fields are independent. The OAuth poller sends neither (see the
`is_active` caveat above), so limbo rows in a database come from the former
browser userscript. See `docs/no-active-session.md` for what the trayapp
does with each signal.

### Other snapshot sources

Rows from different sources carry different `source` values and are never
averaged — see "Cross-source reconciliation" below. Older databases also hold
rows tagged `userscript`, written by a browser userscript that scraped the
usage page until the OAuth poller replaced it; they remain valid history and are
read like any other snapshot.

## Tier 3 — Headless browser scrape (deferred)

**Status: not built. Escalation only.**

Use Playwright (or similar) from the trayapp to drive a headless Chrome against
`claude.ai`, log in via a stored profile, and read the quota figures off the
rendered usage page.

### Why deferred

- **Profile locking.** Chrome holds an exclusive lock on the profile directory while it's
  running, so the user cannot have their normal browser open at the same time. Workaround
  is a *copy* of the profile, which then needs periodic refresh as cookies rotate.
- **Login fragility.** Sessions expire. Re-authenticating headlessly is hard if MFA is on.
- **Anti-bot risk.** Anthropic could plausibly fingerprint headless traffic.
- **Maintenance cost.** Selectors break.

### When to escalate to Tier 3

Only if Tier 1 + Tier 2 in practice produce baselines stale enough that the slack
indicator becomes untrustworthy. Tier 2 runs on a schedule, so its gaps are the
stretches when Claude Code's token has expired on an idle host — when there is little
new usage for a baseline to miss.

## Tier 0 (rejected) — `clusage` polling

`clusage` works by invoking Claude Code itself to read the current usage figures. This
**starts a 5-hour window** if one is not already active, perturbing the very quantity
being measured. It is therefore unsuitable as an automated data source.

`clusage` remains useful for ad-hoc manual reads where the user wants a definitive number
right now and is willing to start a window to get it.

## Cross-source reconciliation

Tier 1 measures dollar consumption per message; Tier 2 measures the plan-limit
percentage Anthropic chose to display. They are in different units (dollars vs.
percent) and Anthropic does not publish the exchange rate (the per-window dollar
quota that backs the % bar). Reconciling the two is therefore an open problem:
we can detect *direction* (more dollars in Tier 1 → expect higher % in Tier 2)
but not absolute magnitude.

For now the system stores both and surfaces them side-by-side. Closing the loop —
inferring the dollar-per-percent rate from observed pairs over time, then alerting
on divergence — is follow-up work.

The system never silently averages or "splits the difference." Disagreement is data.
