// Package respcache keeps the last good response of an expensive read-only
// endpoint so a slow recompute never leaves the caller hanging.
//
// The dashboard polls /api/dashboard/state and /consumption every ten seconds
// and abandons a request after thirty. The queries behind them are
// millisecond-cheap on a warm page cache but can take tens of seconds when the
// machine is under memory or CPU pressure and SQLite has to re-read pages from
// disk. Get therefore behaves as stale-while-revalidate:
//
//   - an entry younger than Fresh is returned as is;
//   - an older one triggers a recompute (shared by all concurrent callers) and
//     the caller waits up to Wait for it — normally it finishes in
//     milliseconds and the caller gets current data — after which the caller
//     gets the previous value while the recompute finishes in the background;
//   - with nothing cached (first request, or an entry older than MaxStale) the
//     caller waits for the computation, as it would without a cache.
//
// A failed computation is never cached; if a previous value exists it keeps
// being served.
package respcache

import (
	"fmt"
	"sync"
	"time"
)

// Options configure a Cache. Zero values take the defaults noted.
type Options struct {
	// Fresh is how long an entry is served without recomputing. Default 3s.
	Fresh time.Duration
	// Wait is how long a caller holding a stale entry waits for the recompute
	// before settling for the stale value. Default 1s.
	Wait time.Duration
	// MaxStale is the age past which an entry is no longer served in place of
	// a computation. Default 5m.
	MaxStale time.Duration
	// MaxEntries bounds the number of keys (keys can come from request
	// parameters); the oldest entry is evicted first. Default 32.
	MaxEntries int
	// Now is the clock; defaults to time.Now. Tests inject one.
	Now func() time.Time
}

type entry struct {
	body []byte
	at   time.Time
}

type flight struct {
	done chan struct{}
	body []byte
	err  error
}

// Cache is safe for concurrent use.
type Cache struct {
	opt Options

	mu      sync.Mutex
	entries map[string]*entry
	flights map[string]*flight
}

// New returns an empty Cache.
func New(opt Options) *Cache {
	if opt.Fresh <= 0 {
		opt.Fresh = 3 * time.Second
	}
	if opt.Wait <= 0 {
		opt.Wait = time.Second
	}
	if opt.MaxStale <= 0 {
		opt.MaxStale = 5 * time.Minute
	}
	if opt.MaxEntries <= 0 {
		opt.MaxEntries = 32
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	return &Cache{
		opt:     opt,
		entries: map[string]*entry{},
		flights: map[string]*flight{},
	}
}

// Len reports how many entries are cached.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Get returns the response for key, computing it with compute when it is
// missing or stale (see the package comment). The returned slice is shared:
// callers must not modify it.
func (c *Cache) Get(key string, compute func() ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	now := c.opt.Now()
	e := c.entries[key]
	if e != nil && now.Sub(e.at) < c.opt.Fresh {
		body := e.body
		c.mu.Unlock()
		return body, nil
	}
	f := c.flights[key]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		c.flights[key] = f
		go c.run(key, f, compute)
	}
	servable := e != nil && now.Sub(e.at) < c.opt.MaxStale
	var stale []byte
	if servable {
		stale = e.body
	}
	c.mu.Unlock()

	if !servable {
		<-f.done
		return f.body, f.err
	}

	timer := time.NewTimer(c.opt.Wait)
	defer timer.Stop()
	select {
	case <-f.done:
		if f.err != nil {
			return stale, nil
		}
		return f.body, nil
	case <-timer.C:
		return stale, nil
	}
}

// run executes one computation and publishes its outcome. It runs on its own
// goroutine so an abandoned request does not cancel work that later requests
// will want, and it always completes the flight, even when compute panics, so
// the key can never wedge.
func (c *Cache) run(key string, f *flight, compute func() ([]byte, error)) {
	defer func() {
		if r := recover(); r != nil {
			f.body, f.err = nil, fmt.Errorf("respcache: compute panicked: %v", r)
		}
		c.mu.Lock()
		delete(c.flights, key)
		if f.err == nil {
			c.store(key, f.body)
		}
		c.mu.Unlock()
		close(f.done)
	}()
	f.body, f.err = compute()
}

// store records body under key, evicting the oldest entry when over the
// bound. The caller holds c.mu.
func (c *Cache) store(key string, body []byte) {
	c.entries[key] = &entry{body: body, at: c.opt.Now()}
	for len(c.entries) > c.opt.MaxEntries {
		var oldestKey string
		var oldest time.Time
		first := true
		for k, e := range c.entries {
			if first || e.at.Before(oldest) {
				oldestKey, oldest, first = k, e.at, false
			}
		}
		delete(c.entries, oldestKey)
	}
}
