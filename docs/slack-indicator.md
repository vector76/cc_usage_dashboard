# Slack indicator

The slack indicator answers: "Are we underconsuming the quota relative to a steady
burn-down? If so, by how much?" An external job queue uses this signal to decide whether
to release low-priority work that is only worth running for free.

## Definition

The signal is computed entirely in percent-of-quota units. Both inputs come
from quota snapshots — usage_events / cost_usd_equivalent does not enter
the slack signal at all (the consumption report owns dollars).

Let:

- `t0` = current window start, `t1` = window end, `t` = now.
- `percent_used(t)` = the latest in-window snapshot's `session_used` (or
  `weekly_used`) value, kept current on `windows.baseline_percent_used` by
  the windows engine.

```
progress(t)        = clamp((t - t0) / (t1 - t0), 0, 1)
percent_expected   = 100 * progress(t)              # uniform pace to 100% by t1
slack_fraction     = (percent_expected - percent_used) / 100   # in [-1, +1]
```

Positive `slack_fraction` ⇒ user is below pace and has free capacity that
will expire at `t1`. Negative ⇒ user is ahead of pace; releasing
low-priority work would risk exhausting the quota before the user's real
work completes.

Boundaries:

- **Before window starts** (`t < t0`): session windows only begin on first
  use; weekly is anchored from snapshots. A new window's `percent_used` is
  seeded from the latest snapshot at or before its start (the windows
  engine's `findBaseline`) and refined by in-window snapshots. When no
  snapshot exists, or the newest is older than `baseline_max_age`,
  `percent_used` and `slack_fraction` are null and
  the headroom gate fails (no measurement = don't release). A
  `percent_used` outside [0, 100] fails the headroom gate the same way.
- **After window ends** (`t > t1`) but before the windows engine rolls the
  row over (its 30 s tick): `progress=1`, `percent_expected=100`, and the
  gate keeps comparing against the profile's *end* value, so it can still
  pass or fail on the last reading for that brief interval.

Threshold meaning: `slack_fraction ≥ T` means "the unused fraction of the
full quota currently held in surplus relative to uniform pace is at least
T." A `0.50` session surplus only becomes achievable past 50% elapsed.

## Two windows, one signal

There are two simultaneously active windows: session (5-hour) and weekly. The slack
indicator must not release work that fits the session pace but blows the weekly
budget, or vice versa.

The combined signal is:

```
slack_combined = min(slack_fraction_session, slack_fraction_weekly)
```

A job is releasable only when both windows show slack. The `min` is conservative on
purpose: any window that is ahead of pace blocks the queue.

## Don't fight the user

The signal is not enough on its own. The slack endpoint applies three server-side gates;
the queue is expected to apply one client-side gate of its own.

### Server-side gates (set `release_recommended`)

The two headroom gates are driven by **slack-activation profiles**:
piecewise-linear boundaries in burn-down-chart coordinates, configured as
`[time_pct, remaining_pct]` point lists (`slack.session_profile` /
`slack.weekly_profile` in `config.yaml` — see `docs/configuration.md`). A
gate passes when the window's percent-remaining is at or above the
boundary's linearly-interpolated value at the window's elapsed fraction;
beyond the first/last points the boundary extends flat. When a profile is
not configured it is synthesized from the legacy scalar thresholds, which
reproduces the original two-leg (pace-surplus OR absolute-floor) rule
exactly. The dashboard's green zone renders the same points, so the chart
always shows the boundary the gate is enforcing.

1. **Session headroom gate.** Release work if EITHER:
   - `100 - session.percent_used >= session_profile(elapsed_pct)` — with
     the default profile `[0, 98], [52, 98], [100, 50]`, equivalent to the
     legacy rule `slack_fraction >= 0.50 OR percent_used <= 2`, or
   - the session window is absent entirely (no active 5-hour session row, i.e.
     the user is between sessions). This deadlock-breaker disjunct lets slack
     fire during inactive limbo when `session_active=false` has closed the
     window early — without it the gate would stay closed forever in limbo,
     since pace and percent_used are undefined when there's no window to
     measure against.
2. **Weekly headroom gate.** Release work if EITHER:
   - `100 - weekly.percent_used >= weekly_profile(elapsed_pct)` — with the
     default profile `[0, 80], [30, 80], [100, 10]`, equivalent to the
     legacy rule `slack_fraction >= 0.10 OR percent_used <= 20`, or
   - the weekly window is absent entirely (no active 7-day weekly row).
     Symmetric to the session deadlock-breaker: the windows engine refuses
     to mint a phantom weekly under limbo (see `docs/no-active-session.md`),
     so without this branch the gate would deadlock at "no weekly window to
     gate against" — exactly when the user has the most quota free.

   Two independent boundaries (instead of a `min(session, weekly)` combined
   fraction) because the two windows have very different time horizons: a
   5-hour session can recover from over-burn within hours, while a weekly
   over-burn lingers for days. A high bar on the session and a low bar on
   the weekly captures "leave the user enough short-term headroom to do
   real work, but don't sit on excess long-term capacity."

   The default weekly boundary's early flat segment (80% remaining) lets
   weekly slack activate early in the week before pace-relative surplus
   has accrued. Without it the gate would stay closed for the first day or
   two of every week even with no usage, defeating the purpose of
   harvesting unused capacity.

3. **Fable headroom gate.** The same rule as the weekly gate, applied to
   the "Fable" weekly sub-row and reusing the *same* profile — the two
   rows share a window, so a separate pace horizon would be meaningless.
   Release work if EITHER:
   - `100 - fable_weekly.percent_used >= weekly_profile(elapsed_pct)`, or
   - **the sub-row is not currently being reported.**

   The gate exists because "All models" is an aggregate: it can sit deep in
   the green while the Fable sub-quota is nearly exhausted, and releasing
   free work then spends exactly the capacity the user is about to need. When
   both rows are reported, both must clear the same percentage limit and
   either one over it withdraws slack; when only the aggregate is reported,
   only the aggregate has to clear it.

   The third disjunct **fails open**, unlike the session/weekly deadlock-
   breakers which fail open for a different reason. Here it is a
   compatibility stance: `fable_weekly_used` has no backfill (see
   `docs/data-model.md`), so "absent" means "not observed" — pre-July-2026
   history, rows from clients that never reported the sub-row, accounts
   that do not have it, and the day Anthropic stops reporting it altogether
   must all behave exactly as they did before this gate existed,
   rather than deadlocking the queue on data that will not arrive.

   Which reading counts as "currently reported" is the subtle part — see
   dedicated section below.

4. **Baseline freshness gate.** See dedicated section below.

5. **Not-paused gate.** The user can pause the slack signal from the tray menu (see
   `docs/tray-app.md`). When paused, the endpoint still computes and returns the
   numeric fields so dashboards keep working, but `paused: true` and the gate fails.
   A queue distinguishing "paused" from "below threshold" can read `paused` directly.

### Client-side gate (queue's responsibility)

6. **Per-job budget cap.** Each pending job has an estimated cost in dollars or
   percent-of-quota — that's the queue's choice. The slack endpoint exposes only
   the unitless `slack_fraction`, so the queue must convert its job estimate into
   the same percent-of-quota units before applying any "fits in slack" check.
   Prevents one big job from eating all available headroom.

## Which Fable reading the gate uses

There is no `windows` column to read — the sub-row is deliberately not its own
window kind — so the reading comes from `quota_snapshots` directly, under two
filters.

**The newest row that parsed the weekly section wins, and its fable column is
taken at face value.** A snapshot reports every row from a single read of
the quota and omits what it did not find (the OAuth poller takes all rows
from one API response; see `docs/data-sources.md`), so a row carrying
`weekly_used` but no `fable_weekly_used` is a positive statement that the
sub-row was absent at that instant — and it supersedes every earlier reading.
Selecting the newest *non-null* fable value instead would let the last real
reading gate for the remainder of the week after the row disappeared, which is
exactly the case the fail-open stance exists to cover.

Rows with no weekly reading (`weekly_used` null — session figure only) are
skipped: they say nothing either way about the sub-row, so letting one
answer the question would open the gate on no evidence.

**The window bounds are the second filter.** The sub-row resets with the weekly
window, so a pre-window reading describes last week's quota and would otherwise
pin the gate shut for the whole of the new week.

A sub-row that exists but is missing from one reading therefore reads as
absent for one observation. That fails open, the intended direction, and self-corrects on the
next post rather than persisting.

## API

```
GET /slack
```

Response:

```json
{
  "now": "2026-04-25T17:32:14Z",
  "session": {
    "window_start":     "2026-04-25T14:02:11Z",
    "window_end":       "2026-04-25T19:02:11Z",
    "percent_used":     1.5,
    "percent_expected": 45.7,
    "allowed_pace":     2.0,
    "slack_fraction":   0.442
  },
  "weekly": {
    "window_start":     "2026-04-21T00:00:00Z",
    "window_end":       "2026-04-28T00:00:00Z",
    "percent_used":     30.6,
    "percent_expected": 57.1,
    "allowed_pace":     47.1,
    "slack_fraction":   0.266
  },
  "fable_weekly": {
    "window_start":     "2026-04-21T00:00:00Z",
    "window_end":       "2026-04-28T00:00:00Z",
    "percent_used":     41.0,
    "percent_expected": 57.1,
    "allowed_pace":     47.1,
    "slack_fraction":   0.161
  },
  "slack_combined_fraction": 0.266,
  "time_to_slack_release":         "00:00:00",
  "time_to_slack_release_seconds": 0,
  "paused": false,
  "release_recommended": true,
  "gates": {
    "session_headroom":   true,
    "weekly_headroom":    true,
    "fable_headroom":     true,
    "baseline_freshness": true,
    "not_paused":         true
  }
}
```

`release_recommended` is true iff every gate passes. The queue can also read
the raw fractions and apply its own logic. `percent_used` and `slack_fraction`
are null when there is no current reading: no snapshot has been recorded, or
the `baseline_freshness` gate is failing. In that state the headroom gates of
the windows that are present fail too, and `slack_combined_fraction` and
`time_to_slack_release` are null.

`allowed_pace` is the dashboard's green curve at the current instant,
converted to the same percent-used units as `percent_used` and
`percent_expected`: `100 − profile(elapsed_pct)`, where `elapsed_pct` is
`percent_expected`. It is the most quota that may be used right now for the
window's headroom gate to pass — for a reading in [0, 100], the gate is
exactly `percent_used <= allowed_pace` — so `allowed_pace − percent_used` is
how much can still be spent before slack is withdrawn (negative: already
over). Where
`percent_expected` is the uniform pace line, `allowed_pace` is the profile
that actually decides release. It depends only on time and the profile, so it
is reported even when `percent_used` is null; `fable_weekly` uses the weekly
profile and therefore reports the same value as `weekly`. (Example values
above use the default profiles.)

`fable_weekly` borrows the weekly window's bounds and pace, differing only in
`percent_used`; it is `null` whenever the sub-row is not currently being
reported (see "Which Fable reading the gate uses"), and unlike the other two
blocks a `null` there passes its gate rather than failing it.
`slack_combined_fraction` stays
`min(session, weekly)` and deliberately excludes fable — existing consumers
read it as the two-window pace signal, and the fable constraint is expressed
through the `fable_headroom` gate instead.

## Time to slack release

`time_to_slack_release` (`HH:MM:SS`) and `time_to_slack_release_seconds`
(whole seconds) answer "if nothing more is used, how long until the headroom
gates open?" They are reported once, at the top level, not per window.

Per window, picture the burn-down chart: from the current point, trace
horizontally (remaining quota stays where it is) until the line meets the
green curve. The wait is the time from now to that crossing. If the curve
never gets that low before the window ends (a profile can end above zero),
the wait runs to `window_end`, when the quota resets. The profile is scanned
segment by segment for the earliest crossing, so a configured profile that
rises as well as falls still gets the first one.

The reported value is the longest wait across the three headroom gates
(session, weekly, Fable). With no further usage, a gate on a falling curve
stays open once it opens, so the longest wait is when all three are open
together.

- **`00:00:00` / `0`** when every headroom gate already passes, never null for
  that case. An absent window (session or weekly deadlock-breaker, or an
  unreported Fable row) passes its gate, so it adds zero.
- **Past `window_end`** while the window has not yet rolled over: the wait
  clamps to zero instead of going negative. The gate itself then compares
  against the profile's end value, so if usage is above that it stays closed
  until the windows engine rolls the window over (within its 30 s tick).
- **Null** when a present window has no usable reading (`percent_used` null
  or outside [0, 100]). That gate is closed because there's no measurement,
  not because of pace, so there's no crossing to compute.

Caveats for queue consumers:

- It is a **lower bound**. Any usage in the meantime lowers the remaining
  quota and pushes the crossing later.
- It covers the **headroom gates only**. The freshness and pause gates have no
  predictable time, so `release_recommended` can stay false after the wait
  has elapsed.
- Seconds are **rounded up**, so the value never reaches zero before the
  gates actually open.
- Hours **do not wrap** at 24: a weekly wait can read `137:04:12`.

## Baseline freshness gate

The gate passes iff a snapshot exists and is no older than `baseline_max_age`
(default 8 minutes). Missing snapshot fails the gate.

The freshness clock reads the most-recent `quota_snapshots.received_at`
among rows that carry a reading (`session_used` or `weekly_used` non-null;
a content-free row is no evidence that `percent_used` is current). A
`received_at` more than a minute ahead of the server's clock (the wall
clock stepped backward) also fails the gate. The server's write-time
slide (see `docs/data-model.md`) refreshes `received_at`
on every identical continuation as well as on net-new rows. Combined with
the OAuth poller's 3-minute default interval, a healthy source keeps
`received_at` well within the 8-minute window even while the figures sit
still. A source that posts nothing for longer than `baseline_max_age` is
indistinguishable from a stopped one by this gate alone, which is the
conservative behaviour: the gate fails and `release_recommended` goes
false.

This is the only thing keeping `release_recommended` honest when the quota
source stops posting (token stale with no Claude Code session to refresh
it, network down, `oauth_usage` turned off).
Without it, queued work would keep draining quota against a frozen
`percent_used` snapshot. The threshold is deliberately tight because
"believe the snapshot" is the entire premise of the slack signal.

A failing freshness gate also nulls `percent_used` and `slack_fraction`. The
windows engine seeds each new window from the last snapshot however old it is,
so a source that stopped days ago would otherwise leave `/slack` quoting its
final reading as current usage, and a large `slack_fraction` with it, to any
consumer that reads the numbers without checking the gate. The old values remain
in `quota_snapshots`.

## Why uniform burn for `E(t)`

Uniform is simple and roughly matches how a user spreads work across a day. Sophisticated
alternatives (forecast based on trailing N windows; learn the user's diurnal pattern) are
deferred. They don't change the architecture — only the body of `E(t)`.

## Slack consumption logging

When a queue caller releases a job, it should `POST /slack/release` to record the
decision. The trayapp writes a row to `slack_releases` so the dashboard can show
"free work done this week" and so we can tune thresholds against actuals.

Request body:

```json
{
  "released_at": "2026-04-26T12:34:56Z",
  "job_tag":          "nightly-lint",
  "estimated_cost":   1.20,
  "slack_at_release": 8.40,
  "window_kind":      "session"
}
```

- `released_at`: when the queue made the decision (the trayapp also records its own
  `received_at`, so clock skew is observable).
- `job_tag`: free-form identifier for the job; goes to `slack_releases.job_tag`.
- `estimated_cost`: the queue's estimate in dollar-equivalent units. Lets us audit
  the per-job budget cap retrospectively.
- `slack_at_release`: the absolute slack value the queue saw on the preceding `GET
  /slack`. Detects races where slack changed between the query and the release.
- `window_kind`: which window the queue was sizing against (`session` | `weekly`).
  Optional; defaults to `session` since that's the binding window most of the time.
  The trayapp resolves this to a `windows` row at insert time, picking the window of
  the requested `kind` that contains `released_at`. If the window rolled over between
  `GET /slack` and `POST /slack/release` (rare but possible), the FK will point at
  the *new* window, while `slack_at_release` still reflects the *old* window's slack;
  this is an audit signal, not a bug — the row will show an unusually high
  `slack_at_release` relative to the new window's quota and is easy to filter.

A follow-up `POST /slack/release/<id>/complete` with `actual_cost` is deferred to v2;
v1 just records the release decision.

## Failure modes

| Condition                                          | Behavior                                |
|----------------------------------------------------|-----------------------------------------|
| `GET /slack`: no baseline snapshot ever recorded   | `release_recommended=false`. Show alert.|
| `GET /slack`: window has not started (no events)   | `slack_fraction = null`, `release_recommended=false`. |
| `GET /slack`: negative slack on either window      | `release_recommended=false`.            |
| `GET /slack`: Fable sub-row's remaining below the weekly profile boundary | `fable_headroom` fails; `release_recommended=false` even if the aggregate weekly row is green. |
| `GET /slack`: account never reports the Fable sub-row | `fable_weekly = null`, `fable_headroom` passes (fails open). |
| `GET /slack`: Fable sub-row stops being reported mid-week | The first weekly-bearing snapshot without it supersedes the last reading: `fable_weekly = null`, gate opens and stays open. |
| `GET /slack`: newest snapshots parsed only the session row | Fable reading from the last weekly-bearing snapshot still stands; a session-only row cannot open the gate. |
| `GET /slack`: snapshot older than `baseline_max_age` | Freshness gate fails.                 |
| Either endpoint: trayapp restart mid-window        | Recovers from `windows` table state.    |
| `POST /slack/release`: no window of requested kind | HTTP 409. Usually misuse (the queue released although `GET /slack` said `release_recommended=false`), but also returned during limbo: the deadlock-breakers pass the headroom gates precisely when no window row exists, so a release `GET /slack` recommended there is still refused, and not recorded. |
| `POST /slack/release`: required field missing      | HTTP 400.                               |
