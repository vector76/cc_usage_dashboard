package slack

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/vector76/cc_usage_dashboard/internal/store"
)

// hundredHourWindow builds metrics for a 100-hour window that is
// elapsedPct percent over, so one time_pct is exactly one hour. PercentUsed
// is nil when used is nil.
func hundredHourWindow(now time.Time, elapsedPct float64, used *float64) *WindowMetrics {
	start := now.Add(-time.Duration(elapsedPct * float64(time.Hour)))
	return &WindowMetrics{
		WindowStart:     start,
		WindowEnd:       start.Add(100 * time.Hour),
		PercentUsed:     used,
		PercentExpected: elapsedPct,
	}
}

func hours(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

func assertDuration(t *testing.T, label string, got *time.Duration, want time.Duration) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s: got nil, want %v", label, want)
	}
	if diff := *got - want; diff > time.Millisecond || diff < -time.Millisecond {
		t.Errorf("%s: got %v, want %v", label, *got, want)
	}
}

// The trace is horizontal (no further usage) from the current point to the
// first time the green curve is at or below the current remaining quota.
func TestTimeToRelease(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	defaultSession := Profile{{0, 98}, {52, 98}, {100, 50}}

	tests := []struct {
		name    string
		profile Profile
		m       *WindowMetrics
		want    time.Duration
	}{
		{
			// 1% used → 99 remaining ≥ 98: gate already passes.
			name:    "already passing",
			profile: defaultSession,
			m:       hundredHourWindow(now, 20, fptr(1)),
			want:    0,
		},
		{
			// Exactly on the curve counts as passing (the gate is ≥).
			name:    "on the curve",
			profile: defaultSession,
			m:       hundredHourWindow(now, 20, fptr(2)),
			want:    0,
		},
		{
			// 90 remaining; the 52→100 leg is 98 − (x − 52), = 90 at x = 60.
			name:    "crosses on a descending segment",
			profile: defaultSession,
			m:       hundredHourWindow(now, 20, fptr(10)),
			want:    hours(40),
		},
		{
			// Curve ends at 50 > 40 remaining: never crosses, so slack
			// comes back when the quota resets at window end.
			name:    "never crosses: window end",
			profile: defaultSession,
			m:       hundredHourWindow(now, 20, fptr(60)),
			want:    hours(80),
		},
		{
			// Rises to 90 at 40 then falls to 20 at 60: the threshold at
			// x on the falling leg is 90 − 3.5(x − 40), = 50 at x ≈ 51.43.
			name:    "rising then falling profile",
			profile: Profile{{0, 50}, {40, 90}, {60, 20}, {100, 20}},
			m:       hundredHourWindow(now, 10, fptr(50)),
			want:    hours(40 + 40.0/3.5 - 10),
		},
		{
			// Dips below 60 remaining at x = 12 and rises again later; the
			// earliest crossing wins.
			name:    "earliest of several crossings",
			profile: Profile{{0, 90}, {20, 40}, {40, 90}, {100, 90}},
			m:       hundredHourWindow(now, 0, fptr(40)),
			want:    hours(12),
		},
		{
			// Crossing lands beyond the last point's time: flat extension
			// at 30 from x = 80, so remaining 30 crosses exactly at 80.
			name:    "crossing at the last point",
			profile: Profile{{0, 70}, {80, 30}},
			m:       hundredHourWindow(now, 0, fptr(70)),
			want:    hours(80),
		},
		{
			// Window past its end but not yet rolled over by the windows
			// engine; the gate still fails, but there is nothing left to
			// wait for, so clamp to zero rather than go negative.
			name:    "after window end clamps to zero",
			profile: defaultSession,
			m: &WindowMetrics{
				WindowStart:     now.Add(-6 * time.Hour),
				WindowEnd:       now.Add(-1 * time.Hour),
				PercentUsed:     fptr(70),
				PercentExpected: 100,
			},
			want: 0,
		},
		{
			// Window starts in 2h (elapsed 0). Curve 80 − 0.8x = 70 at
			// x = 12.5 → 12.5h after start, 14.5h from now.
			name:    "before window start",
			profile: Profile{{0, 80}, {100, 0}},
			m: &WindowMetrics{
				WindowStart:     now.Add(2 * time.Hour),
				WindowEnd:       now.Add(102 * time.Hour),
				PercentUsed:     fptr(30),
				PercentExpected: 0,
			},
			want: hours(14.5),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertDuration(t, "timeToRelease", timeToRelease(tt.profile, tt.m, now), tt.want)
		})
	}
}

// With no measurement the gate is closed for lack of a reading, not because
// of pace, so there is no time to report.
func TestTimeToRelease_UnmeasurableIsNil(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	p := Profile{{0, 80}, {100, 10}}
	for _, used := range []*float64{nil, fptr(-1), fptr(100.5)} {
		if got := timeToRelease(p, hundredHourWindow(now, 50, used), now); got != nil {
			t.Errorf("percent_used %v: got %v, want nil", used, *got)
		}
	}
}

func TestFormatHMS(t *testing.T) {
	tests := []struct {
		secs int64
		want string
	}{
		{0, "00:00:00"},
		{59, "00:00:59"},
		{3661, "01:01:01"},
		{36000, "10:00:00"},
		{167*3600 + 59*60 + 59, "167:59:59"},
	}
	for _, tt := range tests {
		if got := formatHMS(tt.secs); got != tt.want {
			t.Errorf("formatHMS(%d) = %q, want %q", tt.secs, got, tt.want)
		}
	}
}

// Seconds round up, so 00:00:00 is never reported a moment early.
func TestCeilSeconds(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want int64
	}{
		{0, 0},
		{time.Nanosecond, 1},
		{time.Second, 1},
		{1200 * time.Millisecond, 2},
	}
	for _, tt := range tests {
		if got := ceilSeconds(tt.d); got != tt.want {
			t.Errorf("ceilSeconds(%v) = %d, want %d", tt.d, got, tt.want)
		}
	}
}

func assertRelease(t *testing.T, resp *SlackResponse, wantSecs float64) {
	t.Helper()
	if resp.TimeToSlackReleaseSeconds == nil || resp.TimeToSlackRelease == nil {
		t.Fatalf("time_to_slack_release: got seconds=%v hms=%v, want ~%v s",
			resp.TimeToSlackReleaseSeconds, resp.TimeToSlackRelease, wantSecs)
	}
	got := *resp.TimeToSlackReleaseSeconds
	// GetSlack reads its own clock a few ms after the test's; allow slack.
	if math.Abs(float64(got)-wantSecs) > 2 {
		t.Errorf("time_to_slack_release_seconds: got %d, want ~%v", got, wantSecs)
	}
	if want := formatHMS(got); *resp.TimeToSlackRelease != want {
		t.Errorf("time_to_slack_release: got %q, want %q (from seconds)", *resp.TimeToSlackRelease, want)
	}
}

// The combined time is the longest over the three headroom gates: under the
// no-further-usage assumption the queue can release once every gate is open.
//
// Setup (session 5h window, 1h elapsed = 20%; weekly 100h window at 20%):
//
//	session: profile [0,100] [100,0], 30% used → 70 remaining;
//	         crosses at x = 30 → 10% of 5h = 30 min.
//	weekly:  profile [0,80] [100,0], 30% used → 70 remaining;
//	         80 − 0.8x = 70 at x = 12.5 < 20 → already passing (0).
//	fable:   same weekly profile, 50% used → 50 remaining;
//	         80 − 0.8x = 50 at x = 37.5 → 17.5h.
func TestGetSlack_TimeToSlackReleaseIsMaxOverGates(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 100}, {100, 0}}, Profile{{0, 80}, {100, 0}})
	defer s.Close()

	now := time.Now().UTC()
	insertWindow(t, s.DB(), "session", now.Add(-1*time.Hour), now.Add(4*time.Hour), 30.0, "snapshot:1")
	insertWindow(t, s.DB(), "weekly", now.Add(-20*time.Hour), now.Add(80*time.Hour), 30.0, "snapshot:1")
	insertSnapshot(t, s, now.Add(-time.Minute), fptr(30), fptr(30), fptr(50))

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	assertRelease(t, resp, 17.5*3600)

	// Without the fable row binding, session's 30 min is the longest.
	c2, s2 := profileCalc(t, Profile{{0, 100}, {100, 0}}, Profile{{0, 80}, {100, 0}})
	defer s2.Close()
	insertWindow(t, s2.DB(), "session", now.Add(-1*time.Hour), now.Add(4*time.Hour), 30.0, "snapshot:1")
	insertWindow(t, s2.DB(), "weekly", now.Add(-20*time.Hour), now.Add(80*time.Hour), 30.0, "snapshot:1")
	insertSnapshot(t, s2, now.Add(-time.Minute), fptr(30), fptr(30), nil)
	resp2, err := c2.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	assertRelease(t, resp2, 30*60)
}

// Every headroom gate already passing reports zero, not null.
func TestGetSlack_TimeToSlackReleaseZeroWhenAvailable(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 90}, {100, 0}}, Profile{{0, 80}, {100, 0}})
	defer s.Close()

	now := time.Now().UTC()
	insertWindow(t, s.DB(), "session", now.Add(-1*time.Hour), now.Add(4*time.Hour), 5.0, "snapshot:1")
	insertWindow(t, s.DB(), "weekly", now.Add(-20*time.Hour), now.Add(80*time.Hour), 5.0, "snapshot:1")
	insertSnapshot(t, s, now.Add(-time.Minute), fptr(5), nil, nil)

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	assertRelease(t, resp, 0)
	if *resp.TimeToSlackRelease != "00:00:00" {
		t.Errorf("got %q, want 00:00:00", *resp.TimeToSlackRelease)
	}
}

// Absent windows pass their gates (the deadlock-breakers), so they
// contribute zero rather than nulling the combined value.
func TestGetSlack_TimeToSlackReleaseZeroWithNoWindows(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 90}, {100, 0}}, Profile{{0, 80}, {100, 0}})
	defer s.Close()

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	assertRelease(t, resp, 0)
}

// A present window with no reading makes the combined value unknowable.
func TestGetSlack_TimeToSlackReleaseNullWhenUnmeasured(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 90}, {100, 0}}, Profile{{0, 80}, {100, 0}})
	defer s.Close()

	now := time.Now().UTC()
	if _, err := s.DB().Exec(
		`INSERT INTO windows (kind, started_at, ends_at, baseline_percent_used, baseline_source, closed)
		 VALUES ('session', ?, ?, NULL, 'default', 0)`,
		store.FormatTime(now.Add(-1*time.Hour)),
		store.FormatTime(now.Add(4*time.Hour)),
	); err != nil {
		t.Fatalf("insert window: %v", err)
	}
	insertWindow(t, s.DB(), "weekly", now.Add(-20*time.Hour), now.Add(80*time.Hour), 5.0, "snapshot:1")
	insertSnapshot(t, s, now.Add(-time.Minute), fptr(5), nil, nil)

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	if resp.TimeToSlackRelease != nil || resp.TimeToSlackReleaseSeconds != nil {
		t.Errorf("got %v / %v, want both nil", resp.TimeToSlackRelease, resp.TimeToSlackReleaseSeconds)
	}

	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"time_to_slack_release", "time_to_slack_release_seconds"} {
		v, present := decoded[key]
		if !present || v != nil {
			t.Errorf("%s: want present and null, got %v (present=%v)", key, v, present)
		}
	}
}

// The JSON keys sit at the top level: a string and a number.
func TestGetSlack_TimeToSlackReleaseJSON(t *testing.T) {
	c, s := profileCalc(t, Profile{{0, 100}, {100, 0}}, Profile{{0, 80}, {100, 0}})
	defer s.Close()

	now := time.Now().UTC()
	insertWindow(t, s.DB(), "session", now.Add(-1*time.Hour), now.Add(4*time.Hour), 30.0, "snapshot:1")
	insertSnapshot(t, s, now.Add(-time.Minute), fptr(30), nil, nil)

	resp, err := c.GetSlack()
	if err != nil {
		t.Fatalf("GetSlack: %v", err)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, ok := decoded["time_to_slack_release"].(string); !ok {
		t.Errorf("time_to_slack_release not a string in %s", raw)
	}
	if secs, ok := decoded["time_to_slack_release_seconds"].(float64); !ok || math.Abs(secs-1800) > 2 {
		t.Errorf("time_to_slack_release_seconds: got %v in %s", decoded["time_to_slack_release_seconds"], raw)
	}
	// Not reported per window.
	session := decoded["session"].(map[string]any)
	if _, present := session["time_to_slack_release"]; present {
		t.Error("time_to_slack_release must not appear in the session block")
	}
}
