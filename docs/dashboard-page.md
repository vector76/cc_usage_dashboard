# Dashboard page

The page at `/` (and `/dashboard`). It polls `/api/dashboard/state` and
`/consumption` every 10 seconds and is the surface a user leaves open on a
second monitor, so its layout is ordered by how often a glance needs each
thing rather than by how the data is produced.

Top to bottom:

1. **Title.**
2. **Burn-down** — the session and weekly charts and the model-family
   legend, with the slack-release flag on the heading line.
3. **Consumption** — a period picker and the link to `/report` on the
   heading line, then the measured spend for that period, the allowance
   estimates derived from it, and the snapshot freshness line.
4. **Feedback** — collapsed, badge-only until expanded.

## Why the charts come first

They are the thing being watched. Everything else on the page is either a
single word (the slack flag), a number that changes slowly (consumption
over 24h or more), or a panel that is collapsed by default. Putting a
status table above the charts cost the charts a screenful of scroll to
report values that mostly never change — "Paused: no", "Parse errors: 0" —
and the one field in it worth watching, the slack flag, is now a word on
the Burn-down heading line at no vertical cost at all.

## The slack-release flag

`slackReleaseState` (`static/summary.js`) reduces the state payload to
`yes` / `no` / `paused` / `unknown`, and the page maps that to a label and
colour. Only `yes` and `paused` are styled loudly.

`paused` outranks the gate verdict in both directions. Pausing stops the
observations the headroom gates evaluate, so whatever they last concluded
describes a stale world — including a stale `yes`. Showing `no` while
paused would read as a decision that slack is unavailable, when the truth
is that the question cannot be answered until collection resumes. The
information really is lost while paused; saying so is better than guessing.

## The period picker

Offers 24h / 7d / 30d, defaults to 24h, and remembers the choice in
`localStorage` under `cc-dashboard-consumption-period`. Changing it
re-fetches immediately rather than waiting out the remaining poll interval.

Only the three offered values are ever accepted back out of storage. The
value is interpolated into a URL query, so a stale or tampered storage
entry must not be able to steer the request; the server also refuses to
echo a rejected period back into the response body (see
`server.handleConsumption`).

The longer periods are not just a bigger sample — they are the ones that
make the allowance estimate below useful, because a 24h period frequently
leaves the weekly percentage under the estimate's floor.

## The link to `/report`

It sits at the far end of the Consumption heading row, opposite the period
picker. The range report is a per-model drill-down on exactly these
numbers, so it belongs beside them rather than above the charts, where it
was reserving a line of its own to advertise a page nobody visits on a
glance. The two controls are deliberately at opposite ends of the row: the
picker changes what is on this page, the link leaves it.

The dashboard is the only thing that links to `/report` — the report links
back, but nothing else advertises it — so `TestDashboardIndexHTML` asserts
the link is still there. The same row links to `/projects` (cost by project,
`docs/projects.md`), which `TestPagesLinkToProjects` guards.

## Snapshot freshness

`Last allowance snapshot` is the only survivor of the old status table: an
absolute stamp plus an age, e.g. `Sep 18 10:45 AM (2 m 29 s ago)`. The
stamp says what you are looking at; the age says whether to trust it.

Both halves derive from the server's clock — the age is
`last_snapshot_age_seconds` and the stamp is the server's `now` minus that
age — so a skewed client clock shifts neither. `fmtAge` clamps a negative
age to zero, since a disagreement between those two server-supplied fields
is skew, not time travel.

The age describes the same snapshot the slack gate's `baseline_freshness`
check reads: the newest row carrying a session or weekly reading, so a
content-free row never makes the line look fresh. A `received_at` ahead of
the server clock by up to `slack.MaxFutureSkew` (one minute) reads as zero.
Anything further ahead is sent as a negative age, which the gate treats as
stale, and the line says the snapshot is in the future and that the PC
clock may have changed, rather than showing it as "just now".

When that gate fails the state carries `allowance_stale: true`, and the page
stops presenting the last percentages as current:

- a note on the Burn-down heading says readings have stopped. With
  `sign_in_required: true` it says to run `claude auth login` instead, and
  appears at once rather than after the last reading has aged out
  (`allowanceNote` in `static/summary.js`);
- the slack flag drops to `—`, since the gates' "no" only means nobody knows;
- the charts keep the old curve as history, with the last point greyed and no
  pace delta. A window with no readings of its own says "No current reading"
  rather than drawing the carried-forward baseline as a flat line up to now;
- the Consumption percentages show `—` and the allowance estimates
  "insufficient data": dollars keep accumulating while the gauges do not, so
  percentages would be too low and estimates too high.

Because the age is server-supplied, it freezes when the server stops
answering. So a failed state poll — no response, a timeout
(`FETCH_TIMEOUT_MS`), a non-2xx status, or an `{"error": ...}` body — is
never rendered as data: the slack flag drops to `—`, the charts and this
line are dimmed, and a note on the Burn-down heading says why and since
when, until a poll succeeds again. A failed `/consumption` or
`/api/feedback` fetch likewise shows "unavailable" rather than zeros or
`(none)`. The poll runs one cycle at a time (a tick is skipped while the
previous one is in flight), and the period picker and feedback panel drop
any response that a newer request has superseded.

The other former status fields were dropped rather than relocated:
`parse_errors_24h` is already counted in the feedback badge, `now` is the
clock in the corner of the screen, and the session countdown is the
rightmost third of the session chart.

## No `innerHTML`

Every server-supplied value on this page reaches the DOM through
`textContent`, via the `span` / `metric` / `clear` helpers. The page
renders model names, warning messages, parse reasons and an echoed period
string, none of which it controls; string-concatenated markup would make
any of them a reflected-XSS sink. See `docs/design-decisions.md`.

## What is testable, and where

The charts are drawn inline in `index.html` — they are SVG-building code
with no interesting arithmetic to pin. The rules that *are* worth pinning
live in two require-able modules that the page loads as plain scripts and
`internal/dashboard/jstest/` exercises directly (`make test-js`):

- `static/grouping.js` — polyline splitting, family order and colours.
- `static/summary.js` — allowance extrapolation, the slack-release state
  machine, the stale-allowance note, age formatting.

The inline fetch and poll logic of this page and `/report` — failure
handling, superseded responses, the in-flight guard — is exercised by
`internal/dashboard/jstest/dashboard-pages.test.js`, which runs each page's inline
`<script>` in a Node `vm` context against a minimal fake DOM and fetch.

`internal/server/dashboard_test.go` asserts both are reachable as
standalone routes, so a module that the tests cover can't quietly stop
being the module the page runs.

## Slow-request resilience

The page polls every 10 s and aborts a fetch after 30 s (`FETCH_TIMEOUT_MS`), then shows
"Not updating: request timed out". The server's slow-request log (`trayapp.log`, `slow request`
lines) showed why that fired: `gate_ms` was 0 and `handler_ms` equalled the total, so the time
was spent inside the queries, not queued behind auth. On a warm page cache they take
milliseconds, but under memory pressure the OS evicts SQLite's pages from the 270+ MB database
and each query re-reads them from disk. Light on CPU, heavy on I/O, so a loaded machine made
them 10-60x slower than usual. Two changes address it; the browser timeout was deliberately
left alone.

- **Covering index** (see docs/data-model.md): the hot queries read a few MB of index pages
  instead of scattered table pages, shrinking the working set that has to stay cached.
- **Stale-while-revalidate response cache** (`internal/respcache`) on `/api/dashboard/state` and
  `/consumption`, enabled by `cmd/trayapp` through `Server.EnableResponseCache`. A result younger
  than 3 s is reused. Past that, one shared recompute starts and the caller waits up to 1 s for
  it, which is normally ample, so the page still gets current data. If the recompute is slower
  the caller gets the previous result at once and the recompute finishes in the background for
  the next poll. Concurrent callers never stack duplicate queries behind a slow one, a failed
  recompute is never cached (the last good value keeps being served), and a result older than
  5 min is not served in place of computing. `/consumption` keys on the `period` parameter, so
  the cache holds at most 32 entries.

The cache is off by default (`New` leaves it unset) so tests that write and then query see live
data; `internal/server/respcache_test.go` covers the enabled behaviour.

## Enterprise mode (rolling windows)

Enterprise accounts report no session or weekly rows: `GET /api/oauth/usage`
answers 200 with `limits: []` and null `five_hour`/`seven_day`. Enterprise mode
is triggered **only** by `subscriptionType == "enterprise"` in Claude Code's
credentials file (never by `spend`/`extra_usage` being present), or by config
`plan: enterprise` (see docs/configuration.md, "Plan mode"). The dashboard reads
the plan straight from the file (`oauthusage.PlanDetector`), with no token and no
network call, so it works with `oauth_usage` off. When the poller is on it also
reads the plan, before the token-expiry check, and skips the usage request
entirely, so nothing is logged as a failed poll.

In this mode `/api/dashboard/state` sets `enterprise: true` and returns
`session` and `weekly` as `rolling` windows (`internal/dashboard/rolling.go`):

- Session view: trailing 15 h of 15-minute bars. Weekly view: trailing 7 d of
  6-hour bars.
- The bar grid is fixed and phased to the **local** wall clock (UTC offset mod
  bucket width). `ends_at` is the first boundary after now, so the filling bar
  is the rightmost one; the window only advances in whole buckets, so bars that
  have scrolled into the past never change width or contents. The exception is
  a DST change: the whole grid is phased to the offset in effect *now*, so on
  the weekly chart every older 6-hour bar shifts by an hour at the change, and
  for the following week bars from before it sit an hour off the local
  00/06/12/18 marks (the 15-minute session grid is unaffected).
- Only cost bars are drawn (the whole chart height goes to them): no %-used
  curve, pace line or slack zone. The slack-release flag, allowance snapshot
  line, session/weekly percentages and full-allowance estimates are hidden;
  "Consumed $" remains. Cost by project is unchanged.
