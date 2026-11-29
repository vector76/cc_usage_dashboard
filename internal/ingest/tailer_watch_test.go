package ingest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vector76/cc_usage_dashboard/internal/store"
)

func watchLine(session, msg string) string {
	return fmt.Sprintf(`{"type":"assistant","sessionId":%q,"timestamp":"2026-04-26T10:00:00Z","message":{"id":%q,"usage":{"input_tokens":100,"output_tokens":50}}}`+"\n", session, msg)
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString(line); err != nil {
		t.Fatalf("append: %v", err)
	}
}

func countEvents(t *testing.T, s *store.Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM usage_events`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// waitForEvents polls until the table holds want rows. The deadline is far
// below the tailer's 30s backup poll, so only a filesystem event can meet it.
func waitForEvents(t *testing.T, s *store.Store, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countEvents(t, s) >= want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected %d events within 5s (before the 30s backup poll), got %d", want, countEvents(t, s))
}

// Transcripts live one level down (<root>/<encoded-project>/<session>.jsonl),
// so the watch has to cover subdirectories, not just the root.
func TestTailerWatchesNestedTranscriptAppends(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	root := t.TempDir()
	proj := filepath.Join(root, "-home-user-proj")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(proj, "s1.jsonl")
	appendLine(t, path, watchLine("s1", "m1"))

	tl := NewTailer(root, s, make(PriceTable))
	tl.Start()
	defer tl.Stop()
	waitForEvents(t, s, 1) // initial catch-up poll

	appendLine(t, path, watchLine("s1", "m2"))
	waitForEvents(t, s, 2)
}

// A project directory created after startup is watched as soon as it
// appears, so its first transcript is picked up without waiting for a poll.
func TestTailerWatchesDirectoriesCreatedLater(t *testing.T) {
	s, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	root := t.TempDir()
	tl := NewTailer(root, s, make(PriceTable))
	tl.Start()
	defer tl.Stop()
	time.Sleep(200 * time.Millisecond) // let the watch and catch-up poll settle

	proj := filepath.Join(root, "-home-user-new")
	if err := os.MkdirAll(proj, 0755); err != nil {
		t.Fatal(err)
	}
	// Give the Create event time to register the new directory's watch
	// before the transcript is written into it.
	time.Sleep(200 * time.Millisecond)
	path := filepath.Join(proj, "s2.jsonl")
	appendLine(t, path, watchLine("s2", "m1"))
	waitForEvents(t, s, 1)
	appendLine(t, path, watchLine("s2", "m2"))
	waitForEvents(t, s, 2)
}
