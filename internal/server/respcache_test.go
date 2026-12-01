package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func getCachedJSON(t *testing.T, srv *Server, path string) (int, []byte) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w.Code, w.Body.Bytes()
}

func insertCostedEvent(t *testing.T, srv *Server, msg string) {
	t.Helper()
	_, err := srv.store.DB().Exec(`
		INSERT INTO usage_events (occurred_at, source, session_id, message_id,
			input_tokens, output_tokens, cost_usd_equivalent, cost_source, model)
		VALUES (?, 'test', 's', ?, 1, 1, 0.5, 'computed', 'claude-opus-4-1')`,
		time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00"), msg)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

func eventsTotal(t *testing.T, body []byte) float64 {
	t.Helper()
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return got["events_total"].(float64)
}

// Without the cache every request reads the database. This is the premise the
// cached tests below contrast against, and what unit tests that insert then
// query depend on.
func TestConsumptionIsLiveByDefault(t *testing.T) {
	srv, testStore := createTestServer(t)
	defer testStore.Close()

	_, body := getCachedJSON(t, srv, "/consumption?period=24h")
	if n := eventsTotal(t, body); n != 0 {
		t.Fatalf("events_total = %v, want 0", n)
	}
	insertCostedEvent(t, srv, "m1")
	_, body = getCachedJSON(t, srv, "/consumption?period=24h")
	if n := eventsTotal(t, body); n != 1 {
		t.Errorf("events_total = %v after an insert, want 1", n)
	}
}

func TestConsumptionServedFromCacheWhenEnabled(t *testing.T) {
	srv, testStore := createTestServer(t)
	defer testStore.Close()
	srv.EnableResponseCache()

	code, body := getCachedJSON(t, srv, "/consumption?period=24h")
	if code != http.StatusOK || eventsTotal(t, body) != 0 {
		t.Fatalf("first response = %d %s", code, body)
	}
	insertCostedEvent(t, srv, "m1")

	// Within the fresh window the stored answer is reused.
	_, body = getCachedJSON(t, srv, "/consumption?period=24h")
	if n := eventsTotal(t, body); n != 0 {
		t.Errorf("events_total = %v, want the cached 0 inside the fresh window", n)
	}
	// A different period is a different cache entry and is computed on demand.
	_, body = getCachedJSON(t, srv, "/consumption?period=7d")
	if n := eventsTotal(t, body); n != 1 {
		t.Errorf("7d events_total = %v, want 1 (separate cache key)", n)
	}
}

func TestConsumptionCacheKeepsContentTypeAndBadPeriodErrors(t *testing.T) {
	srv, testStore := createTestServer(t)
	defer testStore.Close()
	srv.EnableResponseCache()

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/consumption?period=7d", nil))
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}

	for _, p := range []string{"abc", "-5h", "213504d"} {
		code, _ := getCachedJSON(t, srv, "/consumption?period="+p)
		if code != http.StatusBadRequest {
			t.Errorf("period %q: status %d, want 400 with the cache enabled", p, code)
		}
	}
}

func TestDashboardStateServedFromCacheWhenEnabled(t *testing.T) {
	srv, testStore := createTestServer(t)
	defer testStore.Close()

	// State carries the clock reading it was computed at; identical bodies
	// across two requests therefore show the second was not recomputed.
	srv.EnableResponseCache()
	code, first := getCachedJSON(t, srv, "/api/dashboard/state")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, first)
	}
	time.Sleep(20 * time.Millisecond)
	_, second := getCachedJSON(t, srv, "/api/dashboard/state")
	if string(first) != string(second) {
		t.Errorf("state was recomputed inside the fresh window:\n first: %s\nsecond: %s", first, second)
	}

	// Sanity for the premise: without the cache the clock reading moves.
	live, liveStore := createTestServer(t)
	defer liveStore.Close()
	_, a := getCachedJSON(t, live, "/api/dashboard/state")
	time.Sleep(20 * time.Millisecond)
	_, b := getCachedJSON(t, live, "/api/dashboard/state")
	if string(a) == string(b) {
		t.Errorf("uncached state bodies are identical; the test cannot tell cached from live")
	}
}
