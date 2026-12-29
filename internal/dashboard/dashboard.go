// Package dashboard provides the web dashboard UI and JSON state endpoint.
package dashboard

import (
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/vector76/cc_usage_dashboard/internal/consumption"
	"github.com/vector76/cc_usage_dashboard/internal/icon"
	"github.com/vector76/cc_usage_dashboard/internal/respcache"
	"github.com/vector76/cc_usage_dashboard/internal/slack"
	"github.com/vector76/cc_usage_dashboard/internal/store"
)

//go:embed static
var staticFS embed.FS

// WindowState describes one active window in the dashboard state response.
type WindowState struct {
	ID                  int64             `json:"id"`
	Kind                string            `json:"kind"`
	StartedAt           time.Time         `json:"started_at"`
	EndsAt              time.Time         `json:"ends_at"`
	BaselinePercentUsed *float64          `json:"baseline_percent_used"`
	Series              []UsedSeriesPoint `json:"series"`
	// FableSeries is the "Fable" weekly sub-row's %used curve over the same
	// domain as Series. Populated on the weekly window only, and omitted
	// entirely when no snapshot in the domain reported the row — so the
	// client renders the second line only where real data backs it, and
	// history from before the column existed stays blank rather than
	// flat-lining at zero.
	FableSeries []UsedSeriesPoint `json:"fable_series,omitempty"`
	Volume      []SeriesBucket    `json:"volume"`
	// BucketSecs is the width of each Volume bucket in seconds. The
	// client uses this to size bars by their actual time span instead
	// of by the count of populated buckets, since GROUP BY only emits
	// rows for buckets that have data.
	BucketSecs int `json:"bucket_secs"`
	// Hypothetical is true when no real open window backs this state and
	// the handler synthesized a placeholder spanning [now, now+5h] (session)
	// or [now, now+7d] (weekly) so the UI has somewhere to project pace
	// against. ID is 0 in that case and in-window Series/Volume are empty.
	// The session view additionally loads the 10h pre-window snapshot
	// history into Series and the matching cost buckets into Volume so the
	// ghost lookback isn't blank; weekly has no analogous pre-window region.
	Hypothetical bool `json:"hypothetical,omitempty"`
	// Rolling is true in enterprise mode (see rolling.go): no quota window,
	// just a fixed-grid trailing span. Series is empty; only Volume has data.
	Rolling bool `json:"rolling,omitempty"`
}

// UsedSeriesPoint is one observation of % used at a point in time, sourced
// from quota_snapshots within (or for the session chart, near) the window.
// WindowEnds is the snapshot's reported reset time for this kind; the
// client still uses it for the pace diagonal, slack-zone polygon, and
// right-edge labelling. ContinuousWithPrev drives polyline grouping: a
// false value (including the NULL→false coercion) starts a new polyline,
// so resets show as a gap in the 15h session view.
type UsedSeriesPoint struct {
	ObservedAt         time.Time  `json:"observed_at"`
	PercentUsed        float64    `json:"percent_used"`
	WindowEnds         *time.Time `json:"window_ends,omitempty"`
	ContinuousWithPrev bool       `json:"continuous_with_prev"`
}

// SeriesBucket is one bucket of summed consumption. Width is set by the
// caller (see bucketSecsForKind) and reported to the client via
// WindowState.BucketSecs. BucketStart sits on a grid of bucket-width steps
// phased to the window boundary (see bucketPhaseSecs), so the first bucket
// begins at the window start and the last ends at the window end. The
// leftmost bucket can still start slightly before the chart's domain — the
// anchor is the boundary rounded to the nearest hour, and the session chart
// extends its domain 10h back from a boundary that need not be a multiple of
// the bucket width away.
//
// CostUSD is the bucket total. ByFamily breaks that total down by model
// family (see modelFamily): keys are opus/sonnet/fable/mythos/haiku/other and the
// values sum to CostUSD. Only families with a nonzero cost in the bucket
// are present, so the client can render each bar as stacked segments.
// OtherModels names the distinct models folded into the "other" family in
// this bucket, sorted, so the tooltip can say what the gray segment actually
// is. Most of "other" is ceiling-priced guesses at models we have no rates
// for, and a bare "other $12.34" gives the reader no way to act on it. Models
// with no name, or contributing $0, get no entry.
type SeriesBucket struct {
	BucketStart time.Time          `json:"bucket_start"`
	CostUSD     float64            `json:"cost_usd"`
	ByFamily    map[string]float64 `json:"by_family"`
	OtherModels []string           `json:"other_models,omitempty"`
}

// modelFamily classifies a usage_events.model value into a coarse family for
// the stacked volume bars. It delegates to consumption.ModelFamily, which is
// the single source of truth: the range report's per-model table classifies
// through the same function, so a model can never be coloured one way on the
// burn-down bars and another way in the report.
func modelFamily(model string) string {
	return consumption.ModelFamily(model)
}

// State is the JSON response for GET /api/dashboard/state.
type State struct {
	Now                    time.Time    `json:"now"`
	Session                *WindowState `json:"session"`
	Weekly                 *WindowState `json:"weekly"`
	LastSnapshotAgeSeconds *float64     `json:"last_snapshot_age_seconds"`
	// AllowanceStale is true when there is a last snapshot but it is too old
	// for the slack gate's baseline_freshness check. Session and Weekly still
	// carry the old readings as history; the page must not present them as
	// current.
	AllowanceStale bool `json:"allowance_stale"`
	// SignInRequired is true when the quota source is down until the user
	// signs in to Claude Code again.
	SignInRequired bool  `json:"sign_in_required"`
	ParseErrors24h int64 `json:"parse_errors_24h"`
	Paused                 bool         `json:"paused"`
	// SessionActive is true when the windows table has a real open
	// session row. The windows table is the single source of truth —
	// this field is NOT read from quota_snapshots.session_active.
	SessionActive bool `json:"session_active"`
	// Enterprise is true when the account's plan is "enterprise"; Session and
	// Weekly are then Rolling windows rather than quota windows.
	Enterprise bool `json:"enterprise,omitempty"`
	// SlackReleaseRecommended mirrors the /slack endpoint's
	// release_recommended bit so the dashboard status panel can show
	// "release: yes/no" without a separate HTTP poll. Null if the slack
	// calculator errors (rare; surfaced in logs).
	SlackReleaseRecommended *bool `json:"slack_release_recommended"`
	// SlackProfiles carries the slack-activation boundaries the calculator
	// is actually gating on, as [time_pct, remaining_pct] points, so the
	// green zone on the burn-down charts is drawn from the same numbers
	// that decide release_recommended and can never drift from them.
	SlackProfiles SlackProfiles `json:"slack_profiles"`
}

// SlackProfiles is the JSON shape of the active slack-activation profiles.
type SlackProfiles struct {
	Session [][]float64 `json:"session"`
	Weekly  [][]float64 `json:"weekly"`
}

// profilePairs flattens a slack.Profile into JSON-friendly pairs. Values are
// rounded to 1e-6 — synthesis arithmetic produces artifacts like
// 30.000000000000004, which would otherwise leak into the payload; the
// rounding is display-side only and far below any gate-relevant resolution.
func profilePairs(p slack.Profile) [][]float64 {
	round := func(v float64) float64 { return math.Round(v*1e6) / 1e6 }
	out := make([][]float64, 0, len(p))
	for _, pt := range p {
		out = append(out, []float64{round(pt.TimePct), round(pt.RemainingPct)})
	}
	return out
}

// Handler serves the dashboard UI and state endpoint.
type Handler struct {
	store      *store.Store
	slackCalc  *slack.Calculator
	now        func() time.Time
	// enterprise reports whether to show rolling windows; nil means no.
	enterprise func() bool
	// signInRequired reports State.SignInRequired; nil means no.
	signInRequired func() bool
	// cache, when set, serves /api/dashboard/state (see SetCache).
	cache *respcache.Cache
	// loc phases the rolling bar grid to the local clock; nil means time.Local.
	loc       *time.Location
	indexHTML []byte
	reportHTML []byte
	groupingJS []byte
	summaryJS []byte
	// The /projects page and the two scripts it shares with /report.
	projectsHTML  []byte
	calendarJS    []byte
	projectTreeJS []byte
}

func NewHandler(s *store.Store, sc *slack.Calculator) (*Handler, error) {
	html, err := fs.ReadFile(staticFS, "static/index.html")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load index.html: %w", err)
	}
	reportHTML, err := fs.ReadFile(staticFS, "static/report.html")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load report.html: %w", err)
	}
	groupingJS, err := fs.ReadFile(staticFS, "static/grouping.js")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load grouping.js: %w", err)
	}
	summaryJS, err := fs.ReadFile(staticFS, "static/summary.js")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load summary.js: %w", err)
	}
	projectsHTML, err := fs.ReadFile(staticFS, "static/projects.html")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load projects.html: %w", err)
	}
	calendarJS, err := fs.ReadFile(staticFS, "static/calendar.js")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load calendar.js: %w", err)
	}
	projectTreeJS, err := fs.ReadFile(staticFS, "static/projecttree.js")
	if err != nil {
		return nil, fmt.Errorf("dashboard: failed to load projecttree.js: %w", err)
	}
	return &Handler{
		projectsHTML:  projectsHTML,
		calendarJS:    calendarJS,
		projectTreeJS: projectTreeJS,
		store:      s,
		slackCalc:  sc,
		now:        func() time.Time { return time.Now().UTC() },
		indexHTML:  html,
		reportHTML: reportHTML,
		groupingJS: groupingJS,
		summaryJS: summaryJS,
	}, nil
}

// SetNow injects a clock for tests.
func (h *Handler) SetNow(fn func() time.Time) {
	h.now = fn
}

// SetEnterprise supplies the predicate that switches the dashboard into
// enterprise mode (see WindowState.Rolling).
func (h *Handler) SetEnterprise(fn func() bool) {
	h.enterprise = fn
}

// SetSignInRequired supplies the predicate behind State.SignInRequired.
func (h *Handler) SetSignInRequired(fn func() bool) {
	h.signInRequired = fn
}

// Register attaches dashboard routes to the given mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.handleIndex)
	mux.HandleFunc("GET /dashboard", h.handleIndex)
	// The range report is a separate page: it reads GET /api/usage/breakdown on
	// demand instead of joining the dashboard's 10-second poll, so an arbitrary
	// multi-week scan never runs on a timer.
	mux.HandleFunc("GET /report", h.handleReport)
	mux.HandleFunc("GET /api/dashboard/state", h.handleState)
	mux.HandleFunc("GET /grouping.js", h.handleGroupingJS)
	mux.HandleFunc("GET /summary.js", h.handleSummaryJS)
	// Per-project cost and folder assignment (docs/projects.md). Like /report
	// it fetches on demand and runs nothing on a timer.
	mux.HandleFunc("GET /projects", serveBytes("text/html; charset=utf-8", h.projectsHTML))
	mux.HandleFunc("GET /calendar.js", serveBytes("application/javascript; charset=utf-8", h.calendarJS))
	mux.HandleFunc("GET /projecttree.js", serveBytes("application/javascript; charset=utf-8", h.projectTreeJS))
	mux.HandleFunc("GET /favicon.png", h.handleFavicon)
	mux.HandleFunc("GET /favicon.ico", h.handleFavicon)
}

func serveBytes(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(http.StatusOK)
		w.Write(body)
	}
}

func (h *Handler) handleGroupingJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(h.groupingJS)
}

func (h *Handler) handleSummaryJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(h.summaryJS)
}

func (h *Handler) handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	w.Write(icon.PNG)
}

func (h *Handler) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(h.indexHTML)
}

func (h *Handler) handleReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(h.reportHTML)
}

// SetCache routes /api/dashboard/state through c (stale-while-revalidate, see
// internal/respcache), so a slow recompute under load answers with the last
// good state instead of outlasting the page's fetch timeout. nil, the default,
// computes on every request. Call before serving traffic.
func (h *Handler) SetCache(c *respcache.Cache) {
	h.cache = c
}

func (h *Handler) handleState(w http.ResponseWriter, r *http.Request) {
	encode := func() ([]byte, error) {
		state, err := h.computeState()
		if err != nil {
			return nil, err
		}
		return json.Marshal(state)
	}

	var body []byte
	var err error
	if h.cache != nil {
		body, err = h.cache.Get("state", encode)
	} else {
		body, err = encode()
	}
	if err != nil {
		slog.Error("dashboard state computation failed", "err", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "state computation failed"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (h *Handler) computeState() (*State, error) {
	now := h.now()
	db := h.store.DB()

	state := &State{Now: now}

	load := h.loadActiveWindow
	if h.enterprise != nil && h.enterprise() {
		state.Enterprise = true
		load = h.loadRollingWindow
	}

	session, err := load(db, "session")
	if err != nil {
		return nil, fmt.Errorf("session window: %w", err)
	}
	state.Session = session
	state.SessionActive = session != nil && !session.Hypothetical && !session.Rolling

	weekly, err := load(db, "weekly")
	if err != nil {
		return nil, fmt.Errorf("weekly window: %w", err)
	}
	state.Weekly = weekly

	if age, ok, err := h.lastSnapshotAge(db, now); err != nil {
		return nil, fmt.Errorf("snapshot age: %w", err)
	} else if ok {
		ageSec := age.Seconds()
		state.LastSnapshotAgeSeconds = &ageSec
	}

	count, err := h.parseErrors24h(db, now)
	if err != nil {
		return nil, fmt.Errorf("parse errors: %w", err)
	}
	state.ParseErrors24h = count

	state.Paused = h.slackCalc.IsPaused()
	state.SignInRequired = h.signInRequired != nil && h.signInRequired()

	sessionProfile, weeklyProfile := h.slackCalc.Profiles()
	state.SlackProfiles = SlackProfiles{
		Session: profilePairs(sessionProfile),
		Weekly:  profilePairs(weeklyProfile),
	}

	if slackResp, err := h.slackCalc.GetSlack(); err != nil {
		// Don't fail the entire state response over a slack-calc hiccup;
		// log and leave SlackReleaseRecommended nil so the UI shows "—".
		slog.Warn("slack signal unavailable for dashboard state", "err", err)
	} else {
		v := slackResp.ReleaseRecommended
		state.SlackReleaseRecommended = &v
		state.AllowanceStale = state.LastSnapshotAgeSeconds != nil && !slackResp.Gates["baseline_freshness"]
	}

	return state, nil
}

func (h *Handler) loadActiveWindow(db *sql.DB, kind string) (*WindowState, error) {
	var (
		id            int64
		startedAt     time.Time
		endsAt        time.Time
		baselineTotal sql.NullFloat64
	)
	err := db.QueryRow(`
		SELECT id, started_at, ends_at, baseline_percent_used
		FROM windows
		WHERE kind = ? AND closed = 0
		ORDER BY started_at DESC
		LIMIT 1
	`, kind).Scan(&id, &startedAt, &endsAt, &baselineTotal)
	if err == sql.ErrNoRows {
		if kind == "session" {
			return h.synthesizeHypotheticalSession(db)
		}
		if kind == "weekly" {
			return h.synthesizeHypotheticalWeekly(), nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	ws := &WindowState{
		ID:        id,
		Kind:      kind,
		StartedAt: startedAt,
		EndsAt:    endsAt,
	}
	if baselineTotal.Valid {
		v := baselineTotal.Float64
		ws.BaselinePercentUsed = &v
	}

	// The session chart shows 10h of pre-window history alongside the
	// current 5h window so the user can compare today's burn rate against
	// the prior two sessions. The wider domain is purely for the snapshot
	// curve and the volume bars; the pace line is current-window-only.
	seriesStart := startedAt
	if kind == "session" {
		seriesStart = startedAt.Add(-10 * time.Hour)
	}

	series, err := h.loadUsedSeries(db, kind, seriesStart, endsAt)
	if err != nil {
		return nil, err
	}
	ws.Series = series

	// Second curve on the weekly chart: the per-model "Fable" sub-row,
	// which shares this window's domain and reset boundary. Left nil (and
	// omitted from the JSON) when nothing reported it in range.
	if kind == "weekly" {
		fable, err := h.loadUsedSeries(db, "fable_weekly", seriesStart, endsAt)
		if err != nil {
			return nil, err
		}
		if len(fable) > 0 {
			ws.FableSeries = fable
		}
	}

	bucketSecs := bucketSecsForKind(kind)
	volume, err := h.loadVolumeSeries(db, seriesStart, endsAt, bucketSecs, startedAt)
	if err != nil {
		return nil, err
	}
	ws.Volume = volume
	ws.BucketSecs = bucketSecs

	return ws, nil
}

// synthesizeHypotheticalSession builds a placeholder WindowState for the
// session view when no real open session row exists in the windows table.
// The synthesized window spans [now, now+5h] so the UI has a stable domain
// to render; in-window observations are necessarily empty (no events can
// land inside a window that has not begun in real life), but the 10h
// pre-window snapshot history is loaded into Series and the matching
// pre-window cost buckets are loaded into Volume so the user sees the
// prior session(s) on both the % curve and the bar chart even without
// an active session.
func (h *Handler) synthesizeHypotheticalSession(db *sql.DB) (*WindowState, error) {
	now := h.now()
	startedAt := now
	endsAt := now.Add(5 * time.Hour)

	historyStart := startedAt.Add(-10 * time.Hour)
	series, err := h.loadUsedSeries(db, "session", historyStart, startedAt)
	if err != nil {
		return nil, err
	}
	bucketSecs := bucketSecsForKind("session")
	volume, err := h.loadVolumeSeries(db, historyStart, startedAt, bucketSecs, startedAt)
	if err != nil {
		return nil, err
	}

	zero := 0.0
	return &WindowState{
		Kind:                "session",
		StartedAt:           startedAt,
		EndsAt:              endsAt,
		BaselinePercentUsed: &zero,
		Series:              series,
		Volume:              volume,
		BucketSecs:          bucketSecs,
		Hypothetical:        true,
	}, nil
}

// synthesizeHypotheticalWeekly builds a placeholder WindowState for the
// weekly view when no real open weekly row exists in the windows table —
// either because the engine refused to mint a phantom under weekly limbo
// (see internal/windows/windows.go:ensureWeeklyWindow) or simply because no
// weekly data has been ingested yet. The synthesized window spans
// [now, now+7d] so the UI has a stable domain to render; Series/Volume are
// empty (no observations exist inside a window that has not begun in real
// life). See docs/no-active-session.md for the symmetric session treatment.
func (h *Handler) synthesizeHypotheticalWeekly() *WindowState {
	now := h.now()
	zero := 0.0
	return &WindowState{
		Kind:                "weekly",
		StartedAt:           now,
		EndsAt:              now.Add(7 * 24 * time.Hour),
		BaselinePercentUsed: &zero,
		Series:              []UsedSeriesPoint{},
		Volume:              []SeriesBucket{},
		BucketSecs:          bucketSecsForKind("weekly"),
		Hypothetical:        true,
	}
}

// bucketSecsForKind picks a bucket width that yields a readable number of
// bars across the chart's domain. Session view spans 15h (current 5h + 10h
// pre-window history) → 15-min buckets ≈ 60 bars; weekly = 7 days / 6h = 28
// bars. The grid's phase comes from the window boundary, not from UTC
// midnight — see bucketPhaseSecs.
func bucketSecsForKind(kind string) int {
	switch kind {
	case "weekly":
		return 6 * 3600
	default:
		return 15 * 60
	}
}

// bucketPhaseSecs returns the offset, in seconds past a bucket-width
// boundary, at which the bucket grid should start so that the grid lines up
// with anchor (the window's start, which is also its end modulo the window
// length). Without it the grid is phased to the Unix epoch: a weekly window
// resetting Wednesday 10:00 would get 6h bars at 00/06/12/18 UTC, so the
// first and last bar would straddle the reset instead of beginning and
// ending on it.
//
// The anchor is rounded to the nearest hour: window boundaries can carry odd
// minutes, and a grid phased by minutes reads as a bug even though the bars
// would technically bracket the window.
func bucketPhaseSecs(anchor time.Time, bucketSecs int) int64 {
	if bucketSecs <= 0 {
		return 0
	}
	w := int64(bucketSecs)
	p := anchor.Round(time.Hour).Unix() % w
	if p < 0 {
		p += w
	}
	return p
}

// loadVolumeSeries buckets dollar consumption inside a window for the
// volume bar chart that sits below the % remaining curve. Each bucket is
// the sum of cost_usd_equivalent for usage_events whose occurred_at falls
// in [bucket_start, bucket_start + bucketSecs), broken down by model family
// (see modelFamily) so the client can render stacked bars. The SQL groups
// by (bucket, raw model); Go folds each raw model into its family so the
// classification lives in exactly one place. Events with a NULL cost are
// excluded and contribute nothing, same as the total-only query it replaced.
//
// anchor phases the bucket grid so the bars align with the window boundary
// rather than with UTC midnight (see bucketPhaseSecs).
func (h *Handler) loadVolumeSeries(db *sql.DB, startedAt, endsAt time.Time, bucketSecs int, anchor time.Time) ([]SeriesBucket, error) {
	if bucketSecs <= 0 {
		return []SeriesBucket{}, nil
	}
	return h.loadVolumeSeriesPhased(db, startedAt, endsAt, bucketSecs, bucketPhaseSecs(anchor, bucketSecs))
}

// loadVolumeSeriesPhased is loadVolumeSeries with the grid phase given
// directly: bucket starts are the instants whose Unix time is congruent to
// phase modulo bucketSecs.
func (h *Handler) loadVolumeSeriesPhased(db *sql.DB, startedAt, endsAt time.Time, bucketSecs int, phase int64) ([]SeriesBucket, error) {
	if bucketSecs <= 0 {
		return []SeriesBucket{}, nil
	}
	query := fmt.Sprintf(`
		SELECT
			((CAST(strftime('%%s', occurred_at) AS INTEGER) - %d) / %d) * %d + %d AS bucket_unix,
			model,
			cost_source,
			COALESCE(SUM(cost_usd_equivalent), 0) AS total
		FROM usage_events
		WHERE occurred_at >= ? AND occurred_at < ? AND cost_usd_equivalent IS NOT NULL
		GROUP BY bucket_unix, model, cost_source
		ORDER BY bucket_unix
	`, phase, bucketSecs, bucketSecs, phase)
	rows, err := db.Query(query, store.FormatTime(startedAt), store.FormatTime(endsAt))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// GROUP BY bucket_unix, model interleaves multiple models within a
	// bucket but keeps buckets in ascending order. Accumulate per-family
	// sums keyed by bucket, tracking first-seen order for a stable result.
	order := []int64{}
	byUnix := map[int64]*SeriesBucket{}
	otherModels := map[int64]map[string]bool{}
	for rows.Next() {
		var bucketUnix int64
		var model, costSource sql.NullString
		var total float64
		if err := rows.Scan(&bucketUnix, &model, &costSource, &total); err != nil {
			return nil, err
		}
		b := byUnix[bucketUnix]
		if b == nil {
			b = &SeriesBucket{
				BucketStart: time.Unix(bucketUnix, 0).UTC(),
				ByFamily:    map[string]float64{},
			}
			byUnix[bucketUnix] = b
			order = append(order, bucketUnix)
			otherModels[bucketUnix] = map[string]bool{}
		}
		// A ceiling-priced event is an estimate at rates we invented for a
		// model the price table has never heard of, so it goes to "other"
		// whatever its name suggests. Letting claude-opus-5 stack into "opus"
		// on the strength of its name would present a guess in the same color
		// as measured Opus dollars.
		//
		// NullString.String is "" when the model column is NULL, which
		// modelFamily also maps to "other".
		fam := modelFamily(model.String)
		if costSource.String == "ceiling" {
			fam = "other"
		}
		// Only name models that actually contribute dollars. Zero-token rows
		// ("<synthetic>") cost $0 at any rate, and listing them would imply
		// they are part of the segment the reader is hovering.
		if fam == "other" && model.String != "" && total > 0 {
			otherModels[bucketUnix][model.String] = true
		}
		b.ByFamily[fam] += total
		b.CostUSD += total
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]SeriesBucket, 0, len(order))
	for _, u := range order {
		b := *byUnix[u]
		if names := otherModels[u]; len(names) > 0 {
			b.OtherModels = make([]string, 0, len(names))
			for n := range names {
				b.OtherModels = append(b.OtherModels, n)
			}
			sort.Strings(b.OtherModels)
		}
		out = append(out, b)
	}
	return out, nil
}

// loadUsedSeries returns the per-snapshot %used time series for a window.
// Reads session_used+session_window_ends or weekly_used+weekly_window_ends
// depending on kind. Empty slice when no matching snapshots exist; never
// returns nil. ContinuousWithPrev is the snapshot's continuity flag (NULL
// coerces to false), which the client uses to split the polyline at
// session resets when rendering the 15h session view.
//
// "fable_weekly" is not a window kind — no windows row ever carries it. It
// selects the fable_weekly_used column against the weekly window's own
// boundary column, because the usage page reports one reset time for both
// weekly rows. Rows predating the column (or from a source that doesn't
// report it) are NULL and filtered out by the IS NOT NULL clause, so the
// series simply begins where the observations do.
func (h *Handler) loadUsedSeries(db *sql.DB, kind string, startedAt, endsAt time.Time) ([]UsedSeriesPoint, error) {
	var usedCol, endsCol string
	switch kind {
	case "session":
		usedCol, endsCol = "session_used", "session_window_ends"
	case "weekly":
		usedCol, endsCol = "weekly_used", "weekly_window_ends"
	case "fable_weekly":
		usedCol, endsCol = "fable_weekly_used", "weekly_window_ends"
	default:
		return []UsedSeriesPoint{}, nil
	}

	query := fmt.Sprintf(`
		SELECT observed_at, %s, %s, continuous_with_prev
		FROM quota_snapshots
		WHERE observed_at >= ? AND observed_at < ? AND %s IS NOT NULL
		ORDER BY observed_at
	`, usedCol, endsCol, usedCol)
	rows, err := db.Query(query, store.FormatTime(startedAt), store.FormatTime(endsAt))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []UsedSeriesPoint{}
	for rows.Next() {
		var p UsedSeriesPoint
		var ends sql.NullTime
		var cwp sql.NullBool
		if err := rows.Scan(&p.ObservedAt, &p.PercentUsed, &ends, &cwp); err != nil {
			return nil, err
		}
		if ends.Valid {
			t := ends.Time
			p.WindowEnds = &t
		}
		if cwp.Valid {
			p.ContinuousWithPrev = cwp.Bool
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// lastSnapshotAge reads the same row as the slack gate's baseline_freshness
// check: the newest one carrying a reading. Future jitter within
// slack.MaxFutureSkew reads as zero; anything further ahead stays negative
// so the page can flag it, since the gate treats it as stale.
func (h *Handler) lastSnapshotAge(db *sql.DB, now time.Time) (time.Duration, bool, error) {
	var receivedAt time.Time
	err := db.QueryRow(`
		SELECT received_at FROM quota_snapshots
		WHERE session_used IS NOT NULL OR weekly_used IS NOT NULL
		ORDER BY received_at DESC LIMIT 1
	`).Scan(&receivedAt)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	age := now.Sub(receivedAt)
	if age < 0 && age >= -slack.MaxFutureSkew {
		age = 0
	}
	return age, true, nil
}

func (h *Handler) parseErrors24h(db *sql.DB, now time.Time) (int64, error) {
	cutoff := now.Add(-24 * time.Hour)
	var count int64
	err := db.QueryRow(`
		SELECT COUNT(*) FROM parse_errors WHERE occurred_at >= ?
	`, store.FormatTime(cutoff)).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}
