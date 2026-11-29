package windows

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/vector76/cc_usage_dashboard/internal/store"
)

// UpdateWindows is called concurrently by the /snapshot and /log handlers,
// the OAuth poller and the 30s ticker, all on the server's one Engine. Its
// check-then-insert must not race: two calls that both see "no open window"
// would each mint one, leaving duplicate open rows.
//
// A file DB with a warmed pool is needed to expose the race: :memory: is
// pinned to one connection, and opening fresh connections takes long enough
// to serialise the callers by accident.
func TestUpdateWindows_ConcurrentCallsMintOneWindowPerKind(t *testing.T) {
	for iter := 0; iter < 20; iter++ {
		s, err := store.Open(filepath.Join(t.TempDir(), "u.db"))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		used, weekly := 10.0, 20.0
		sessionEnds := now.Add(3 * time.Hour)
		weeklyEnds := now.Add(3 * 24 * time.Hour)
		if _, err := s.InsertQuotaSnapshot(now, now, "userscript", &used, &sessionEnds, &weekly, &weeklyEnds, nil, nil, nil, "{}"); err != nil {
			t.Fatal(err)
		}

		// Warm the pool so both callers get a ready connection at once.
		var warm sync.WaitGroup
		for k := 0; k < 4; k++ {
			warm.Add(1)
			go func() {
				defer warm.Done()
				tx, err := s.DB().Begin()
				if err != nil {
					return
				}
				var x int
				_ = tx.QueryRow("SELECT 1").Scan(&x)
				time.Sleep(20 * time.Millisecond)
				_ = tx.Rollback()
			}()
		}
		warm.Wait()

		e := NewEngine(s.DB())
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := e.UpdateWindows(); err != nil {
					t.Errorf("UpdateWindows: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()

		rows, err := s.DB().Query(`SELECT kind, COUNT(*) FROM windows WHERE closed = 0 GROUP BY kind`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var kind string
			var n int
			if err := rows.Scan(&kind, &n); err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Errorf("iteration %d: %d open %s windows, want 1", iter, n, kind)
			}
		}
		rows.Close()
		s.Close()
		if t.Failed() {
			return
		}
	}
}
