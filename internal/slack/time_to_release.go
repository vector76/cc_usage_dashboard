package slack

import (
	"fmt"
	"time"
)

// timeToRelease returns how long until the window's headroom gate opens,
// assuming no further usage: the horizontal trace from the current point on
// the burn-down chart to the first time the profile (the green curve) is at
// or below the current percent-remaining. If the curve never gets that low
// before the window ends, the answer is the window end, when the quota
// resets.
//
// Returns 0 when the gate already passes, and also when the window is past
// its end but not yet rolled over (nothing left to wait for; clamped rather
// than negative). Returns nil when the gate is closed for lack of a usable
// reading (PercentUsed nil or outside [0, 100]) rather than because of pace.
//
// The profile is scanned segment by segment for the earliest crossing, so
// configured profiles that rise as well as fall are handled.
func timeToRelease(p Profile, m *WindowMetrics, now time.Time) *time.Duration {
	if m.PercentUsed == nil || *m.PercentUsed < 0 || *m.PercentUsed > 100 {
		return nil
	}
	if profilePasses(p, m) {
		zero := time.Duration(0)
		return &zero
	}
	remaining := 100 - *m.PercentUsed
	from := m.PercentExpected

	// Between consecutive breakpoints (the current elapsed point, the
	// profile's vertices after it, and the window end) the threshold is
	// linear, so a crossing inside an interval is found by interpolation.
	breaks := []float64{from}
	for _, pt := range p {
		if pt.TimePct > from && pt.TimePct < 100 {
			breaks = append(breaks, pt.TimePct)
		}
	}
	breaks = append(breaks, 100)

	crossing := 100.0 // no crossing: slack returns when the window resets
	for i := 1; i < len(breaks); i++ {
		a, b := breaks[i-1], breaks[i]
		if b <= a {
			continue
		}
		fa, fb := p.ThresholdAt(a), p.ThresholdAt(b)
		if fb <= remaining {
			// fa > remaining here: otherwise an earlier interval would
			// have ended at or below remaining and returned already.
			crossing = a + (fa-remaining)/(fa-fb)*(b-a)
			break
		}
	}

	windowDur := m.WindowEnd.Sub(m.WindowStart)
	target := m.WindowStart.Add(time.Duration(crossing / 100 * float64(windowDur)))
	if crossing >= 100 {
		target = m.WindowEnd
	}
	d := target.Sub(now)
	if d < 0 {
		d = 0
	}
	return &d
}

// ceilSeconds rounds a duration up to whole seconds, so a reported zero is
// never a moment early.
func ceilSeconds(d time.Duration) int64 {
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	return secs
}

// formatHMS renders whole seconds as HH:MM:SS. Hours do not wrap at 24: a
// weekly window can be well over a day away.
func formatHMS(secs int64) string {
	return fmt.Sprintf("%02d:%02d:%02d", secs/3600, (secs%3600)/60, secs%60)
}

// combinedTimeToRelease is the longest wait over the headroom gates — under
// the no-further-usage assumption, the earliest moment every one of them is
// open. An absent window passes its gate (the deadlock-breakers), so it
// contributes zero; a present window with no usable reading makes the whole
// answer unknowable (nil).
func (c *Calculator) combinedTimeToRelease(resp *SlackResponse, now time.Time) *time.Duration {
	var longest time.Duration
	for _, g := range []struct {
		m *WindowMetrics
		p Profile
	}{
		{resp.Session, c.config.SessionProfile},
		{resp.Weekly, c.config.WeeklyProfile},
		{resp.FableWeekly, c.config.WeeklyProfile},
	} {
		if g.m == nil {
			continue
		}
		d := timeToRelease(g.p, g.m, now)
		if d == nil {
			return nil
		}
		longest = max(longest, *d)
	}
	return &longest
}
