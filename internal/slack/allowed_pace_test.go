package slack

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/vector76/cc_usage_dashboard/internal/store"
)

// profileCalc builds a calculator with explicit session/weekly profiles, so
// the expected allowed_pace values can be read straight off the points.
func profileCalc(t *testing.T, session, weekly Profile) (*Calculator, *store.Store) {
	t.Helper()
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg := Config{
		BaselineMaxAgeSeconds: 480,
		SessionProfile:        session,
		WeeklyProfile:         weekly,
	}
	return NewCalculator(s.DB(), cfg), s
}

func assertNear(t *testing.T, label string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s: got %v, want ~%v (tol %v)", label, got, want, tol)
	}
}

// allowed_pace is the green curve expressed in percent_used units: the most
// quota that may be used at this elapsed fraction for the headroom gate to
// pass, i.e. 100 − profile.ThresholdAt(elapsed). Every window block carries
// it, Fable included (which reuses the weekly profile).
//
// Setup:
//
//	session: elapsed 1h of 5h = 20%. Profile [0,80] [50,80] [100,30] → 80
//	         remaining at 20% → allowed_pace 20.
//	weekly:  elapsed 24h of 168h ≈ 14.29%. Profile [0,90] [100,10] →
//	         90 − 0.8·14.29 ≈ 78.57 remaining → allowed_pace ≈ 21.43.
func TestAllowedPace_ReportedPerWindow(t *testing.T) {
	sessionProfile := Profile{{0, 80}, {50, 80}, {100, 30}}
	weeklyProfile := Profile{{0, 90}, {100, 10}}
	c, s := profileCalc(t, sessionProfile, weeklyProfile)
	defer s.Close()

	now := time.Now().UTC()
	insertWindow(t, s.DB(), "session", now.Add(-1*time.Hour), now.Add(4*time.Hour), 5.0, "snapshot:1")
	insertWindow(t, s.DB(), "weekly", now.Add(-24*time.Hour), now.Add(6*24*time.Hour), 10.0, "snapshot:1")
	insertSnapshot(t, s, now.Add(-time.Minute), fptr(5.0), fptr(10.0), fptr(30.0))

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	if resp.Session == nil || resp.Weekly == nil || resp.FableWeekly == nil {
		t.Fatalf("expected all three window blocks, got session=%v weekly=%v fable=%v",
			resp.Session, resp.Weekly, resp.FableWeekly)
	}

	const tol = 0.05
	assertNear(t, "session allowed_pace", resp.Session.AllowedPace, 20.0, tol)
	wantWeekly := 100 - (90 - 0.8*(100*24.0/168.0))
	assertNear(t, "weekly allowed_pace", resp.Weekly.AllowedPace, wantWeekly, tol)
	// Fable shares the weekly window and profile, so its curve is identical.
	assertNear(t, "fable allowed_pace", resp.FableWeekly.AllowedPace, resp.Weekly.AllowedPace, 1e-9)

	// The field is defined from the same numbers the gate uses: each gate's
	// verdict equals percent_used <= allowed_pace.
	for _, tc := range []struct {
		gate string
		m    *WindowMetrics
	}{
		{"session_headroom", resp.Session},
		{"weekly_headroom", resp.Weekly},
		{"fable_headroom", resp.FableWeekly},
	} {
		want := *tc.m.PercentUsed <= tc.m.AllowedPace
		if got := resp.Gates[tc.gate]; got != want {
			t.Errorf("%s: gate %v but percent_used %v vs allowed_pace %v implies %v",
				tc.gate, got, *tc.m.PercentUsed, tc.m.AllowedPace, want)
		}
	}
	// With these inputs: session 5 ≤ 20 passes; weekly 10 ≤ 21.43 passes;
	// fable 30 > 21.43 fails.
	if !resp.Gates["session_headroom"] || !resp.Gates["weekly_headroom"] || resp.Gates["fable_headroom"] {
		t.Errorf("unexpected gates: %v", resp.Gates)
	}
}

// allowed_pace depends only on elapsed time and the profile, so it is still
// reported when percent_used is unknown (no in-window snapshot yet).
func TestAllowedPace_ReportedWithoutPercentUsed(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 100}, {100, 0}}, Profile{{0, 80}, {100, 80}})
	defer s.Close()

	now := time.Now().UTC()
	if _, err := s.DB().Exec(
		`INSERT INTO windows (kind, started_at, ends_at, baseline_percent_used, baseline_source, closed)
		 VALUES ('session', ?, ?, NULL, 'default', 0)`,
		store.FormatTime(now.Add(-150*time.Minute)),
		store.FormatTime(now.Add(150*time.Minute)),
	); err != nil {
		t.Fatalf("insert window: %v", err)
	}

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	if resp.Session == nil {
		t.Fatal("expected Session metrics")
	}
	if resp.Session.PercentUsed != nil {
		t.Fatalf("PercentUsed: got %v, want nil", *resp.Session.PercentUsed)
	}
	// Diagonal profile at 50% elapsed → 50 remaining → allowed_pace 50.
	assertNear(t, "session allowed_pace", resp.Session.AllowedPace, 50.0, 0.05)
}

// Before the window starts (elapsed 0) and after it ends (elapsed 100) the
// profile extends flat from its endpoints, and so does allowed_pace.
func TestAllowedPace_ClampsOutsideWindow(t *testing.T) {
	c, s := profileCalc(t, Profile{{10, 95}, {90, 40}}, Profile{{0, 80}, {100, 80}})
	defer s.Close()

	now := time.Now().UTC()
	// Session window that ended an hour ago, still open (not yet closed by
	// the windows engine): progress clamps to 1.
	insertWindow(t, s.DB(), "session", now.Add(-6*time.Hour), now.Add(-1*time.Hour), 5.0, "snapshot:1")
	// Weekly window that has not started yet: progress 0.
	insertWindow(t, s.DB(), "weekly", now.Add(time.Hour), now.Add(169*time.Hour), 5.0, "snapshot:1")

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	if resp.Session == nil || resp.Weekly == nil {
		t.Fatal("expected session and weekly metrics")
	}
	// Past the last point (90 → 40 remaining) → allowed_pace 60.
	assertNear(t, "session allowed_pace after end", resp.Session.AllowedPace, 60.0, 1e-9)
	// Weekly flat profile at 80 remaining → allowed_pace 20 even before start.
	assertNear(t, "weekly allowed_pace before start", resp.Weekly.AllowedPace, 20.0, 1e-9)
}

// The JSON key is allowed_pace, alongside percent_expected.
func TestAllowedPace_JSONKey(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 100}, {100, 0}}, Profile{{0, 80}, {100, 80}})
	defer s.Close()

	now := time.Now().UTC()
	insertWindow(t, s.DB(), "session", now.Add(-1*time.Hour), now.Add(4*time.Hour), 5.0, "snapshot:1")

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	raw, err := json.Marshal(resp.Session)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	v, ok := decoded["allowed_pace"].(float64)
	if !ok {
		t.Fatalf("allowed_pace missing or not a number in %s", raw)
	}
	assertNear(t, "json allowed_pace", v, 20.0, 0.05)
}
