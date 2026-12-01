package respcache

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestCache(clk *fakeClock) *Cache {
	return New(Options{
		Fresh:    5 * time.Second,
		Wait:     50 * time.Millisecond,
		MaxStale: 10 * time.Minute,
		Now:      clk.Now,
	})
}

func counting(body string, calls *atomic.Int32) func() ([]byte, error) {
	return func() ([]byte, error) {
		calls.Add(1)
		return []byte(body), nil
	}
}

func TestFreshEntryIsServedWithoutRecomputing(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)
	var calls atomic.Int32

	for i := 0; i < 3; i++ {
		body, err := c.Get("k", counting("v1", &calls))
		if err != nil || string(body) != "v1" {
			t.Fatalf("Get #%d = %q, %v", i, body, err)
		}
		clk.Advance(time.Second)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("compute ran %d times within the fresh window, want 1", got)
	}
}

func TestStaleEntryIsRecomputedWhenComputeIsFast(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)

	c.Get("k", func() ([]byte, error) { return []byte("old"), nil })
	clk.Advance(6 * time.Second)

	body, err := c.Get("k", func() ([]byte, error) { return []byte("new"), nil })
	if err != nil || string(body) != "new" {
		t.Errorf("Get after the fresh window = %q, %v; want the recomputed value", body, err)
	}
}

// The point of the cache: when the recompute is slow (cold page cache, a busy
// machine) the caller gets the last good answer within Wait instead of hanging
// until the browser gives up.
func TestSlowRefreshServesStaleThenCatchesUp(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)
	c.Get("k", func() ([]byte, error) { return []byte("old"), nil })
	clk.Advance(6 * time.Second)

	release := make(chan struct{})
	finished := make(chan struct{})
	slow := func() ([]byte, error) {
		<-release
		defer close(finished)
		return []byte("new"), nil
	}

	start := time.Now()
	body, err := c.Get("k", slow)
	if err != nil || string(body) != "old" {
		t.Fatalf("Get during a slow refresh = %q, %v; want the stale value", body, err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("Get blocked %v on a slow refresh; it should return stale after Wait", took)
	}

	close(release)
	<-finished
	// The flight stores its result after compute returns; poll for it.
	deadline := time.Now().Add(2 * time.Second)
	for {
		body, _ = c.Get("k", func() ([]byte, error) { t.Fatal("recomputed a fresh entry"); return nil, nil })
		if string(body) == "new" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background refresh never landed; still serving %q", body)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestFirstRequestWaitsForCompute(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)

	body, err := c.Get("k", func() ([]byte, error) {
		time.Sleep(150 * time.Millisecond) // longer than Wait: nothing stale to fall back on
		return []byte("first"), nil
	})
	if err != nil || string(body) != "first" {
		t.Errorf("first Get = %q, %v; want it to wait for the computed value", body, err)
	}
}

func TestConcurrentCallersShareOneCompute(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)
	var calls atomic.Int32
	gate := make(chan struct{})

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Get("k", func() ([]byte, error) {
				calls.Add(1)
				<-gate
				return []byte("v"), nil
			})
		}()
	}
	time.Sleep(50 * time.Millisecond) // let every caller join the flight
	close(gate)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Errorf("compute ran %d times for 10 concurrent callers, want 1", got)
	}
}

func TestErrorWithoutCachedValueIsReturnedAndNotCached(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)
	boom := errors.New("boom")

	if _, err := c.Get("k", func() ([]byte, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	body, err := c.Get("k", func() ([]byte, error) { return []byte("ok"), nil })
	if err != nil || string(body) != "ok" {
		t.Errorf("Get after a failure = %q, %v; the failure must not stick", body, err)
	}
}

func TestFailedRefreshKeepsServingStaleValue(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)
	c.Get("k", func() ([]byte, error) { return []byte("good"), nil })
	clk.Advance(6 * time.Second)

	body, err := c.Get("k", func() ([]byte, error) { return nil, errors.New("db busy") })
	if err != nil || string(body) != "good" {
		t.Errorf("Get with a failing refresh = %q, %v; want the last good value", body, err)
	}
}

// An entry older than MaxStale is too old to pass off as current, so the
// caller waits for a real answer.
func TestEntryPastMaxStaleBlocksForFreshValue(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)
	c.Get("k", func() ([]byte, error) { return []byte("ancient"), nil })
	clk.Advance(11 * time.Minute)

	body, err := c.Get("k", func() ([]byte, error) {
		time.Sleep(150 * time.Millisecond)
		return []byte("current"), nil
	})
	if err != nil || string(body) != "current" {
		t.Errorf("Get past MaxStale = %q, %v; want the freshly computed value", body, err)
	}
}

func TestEntryCountIsBounded(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := New(Options{Fresh: time.Minute, Wait: 10 * time.Millisecond, MaxStale: time.Hour, MaxEntries: 3, Now: clk.Now})
	var calls atomic.Int32

	for _, k := range []string{"a", "b", "c", "d", "e"} {
		c.Get(k, counting(k, &calls))
		clk.Advance(time.Second)
	}
	if n := c.Len(); n > 3 {
		t.Errorf("cache holds %d entries, want at most 3", n)
	}
	// The newest key survives eviction.
	before := calls.Load()
	c.Get("e", counting("e", &calls))
	if calls.Load() != before {
		t.Errorf("newest entry was evicted")
	}
}

func TestPanickingComputeDoesNotWedgeTheKey(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	c := newTestCache(clk)

	if _, err := c.Get("k", func() ([]byte, error) { panic("kaboom") }); err == nil {
		t.Fatal("expected an error from a panicking compute")
	}
	body, err := c.Get("k", func() ([]byte, error) { return []byte("ok"), nil })
	if err != nil || string(body) != "ok" {
		t.Errorf("Get after a panic = %q, %v; the key must be usable again", body, err)
	}
}
