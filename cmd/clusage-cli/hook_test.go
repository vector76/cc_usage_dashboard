package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestInferProjectPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{
			name: "typical claude code transcript path",
			path: "/home/user/.claude/projects/-home-user-myproj/abc.jsonl",
			want: "-home-user-myproj",
		},
		{
			name: "tilde-style path",
			path: filepath.Join("~", ".claude", "projects", "-home-alice-work", "session-1.jsonl"),
			want: "-home-alice-work",
		},
		{
			name: "path without projects segment",
			path: "/tmp/random/file.jsonl",
			want: "",
		},
		{
			name: "empty path",
			path: "",
			want: "",
		},
		{
			name: "just a filename",
			path: "session.jsonl",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := inferProjectPath(tc.path)
			if got != tc.want {
				t.Errorf("inferProjectPath(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestValidateTranscriptPath(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"typical transcript", "/home/user/.claude/projects/-home-user-x/abc.jsonl", false},
		{"relative transcript", "projects/-home-user-x/abc.jsonl", false},
		{"empty path", "", true},
		{"non jsonl extension", "/home/user/.claude/projects/-home-user-x/abc.txt", true},
		{"no projects parent", "/etc/passwd", true},
		{"jsonl outside projects layout", "/tmp/random/abc.jsonl", true},
		{"path traversal collapses to outside projects", "/home/user/.claude/projects/../../etc/abc.jsonl", true},
		{"projects-named dir but wrong depth", "/home/user/projects/abc.jsonl", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTranscriptPath(tc.path)
			if tc.wantErr && err == nil {
				t.Errorf("validateTranscriptPath(%q) = nil, want error", tc.path)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("validateTranscriptPath(%q) = %v, want nil", tc.path, err)
			}
		})
	}
}

func TestProcessHookInputFlow(t *testing.T) {
	// Capture POSTs hitting the stub trayapp.
	type capturedEvent struct {
		SessionID  string `json:"session_id"`
		MessageID  string `json:"message_id"`
		Source     string `json:"source"`
		OccurredAt string `json:"occurred_at"`
	}

	var (
		mu       sync.Mutex
		captured []capturedEvent
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/log" || r.Method != http.MethodPost {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusInternalServerError)
			return
		}
		var ev capturedEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = append(captured, ev)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	// Real Claude Code transcripts have sessionId (camelCase) at the top
	// level and nest model/id/usage under a "message" object. The earlier
	// fixture used a flat snake_case schema that never existed in practice;
	// keeping the test honest is what catches regressions like the one
	// where every line was silently skipped because msgMap["usage"] was nil.
	transcript := `{"type":"assistant","sessionId":"sess-1","timestamp":"2026-04-26T17:04:22.527Z","message":{"id":"msg-1","model":"claude-sonnet-4-6","usage":{"input_tokens":100,"output_tokens":50}}}
{"type":"user","sessionId":"sess-1","message":{"content":"hi"}}
{"type":"assistant","sessionId":"sess-1","timestamp":"2026-04-26T17:09:11.012Z","message":{"id":"msg-2","model":"claude-sonnet-4-6","usage":{"input_tokens":200,"output_tokens":120,"cache_creation_input_tokens":10,"cache_read_input_tokens":5}}}
`

	// Write the transcript under a projects/<encoded>/<file>.jsonl layout
	// so inferProjectPath produces a non-empty value.
	root := t.TempDir()
	projectDir := filepath.Join(root, "projects", "-home-user-myproj")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	transcriptPath := filepath.Join(projectDir, "session-1.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	// Build the hook payload pointing at the temp transcript.
	payload, err := json.Marshal(map[string]string{
		"transcript_path": transcriptPath,
		"session_id":      "sess-1",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	// Pipe through processHookInput against the stub server.
	processHookInput(bytes.NewReader(payload), srv.URL)

	mu.Lock()
	defer mu.Unlock()

	if len(captured) != 2 {
		t.Fatalf("expected 2 POSTs, got %d (events: %+v)", len(captured), captured)
	}

	// All events should have source=hook.
	for i, ev := range captured {
		if ev.Source != "hook" {
			t.Errorf("event %d: source = %q, want %q", i, ev.Source, "hook")
		}
	}

	// Expected (session_id, message_id, occurred_at) tuples — occurred_at
	// must round-trip from the transcript line's "timestamp" field, not
	// default to the server's wall clock.
	want := map[[2]string]string{
		{"sess-1", "msg-1"}: "2026-04-26T17:04:22.527Z",
		{"sess-1", "msg-2"}: "2026-04-26T17:09:11.012Z",
	}
	seen := map[[2]string]bool{}
	for _, ev := range captured {
		key := [2]string{ev.SessionID, ev.MessageID}
		wantTS, ok := want[key]
		if !ok {
			t.Errorf("unexpected event pair: %v", key)
			continue
		}
		if ev.OccurredAt != wantTS {
			t.Errorf("event %v: occurred_at = %q, want %q", key, ev.OccurredAt, wantTS)
		}
		seen[key] = true
	}
	for pair := range want {
		if !seen[pair] {
			t.Errorf("expected pair %v not seen", pair)
		}
	}
}

// Containers reach the host over a non-loopback adapter, so the trayapp
// demands its access token. CLUSAGE_TOKEN feeds the token variable; every
// hook POST must carry it.
func TestHookPostSendsBearerToken(t *testing.T) {
	old := token
	t.Cleanup(func() { token = old })
	token = "s3cret"

	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := postEventPayloadTo(&http.Client{}, srv.URL, map[string]interface{}{"input_tokens": 1, "output_tokens": 1}); err != nil {
		t.Fatalf("post failed: %v", err)
	}
	if got != "Bearer s3cret" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer s3cret")
	}
}

// writeHookTranscript writes a transcript of n assistant lines under a
// projects/<encoded>/ layout and returns the hook payload naming it.
func writeHookTranscript(t *testing.T, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&buf, `{"type":"assistant","sessionId":"s","timestamp":"2026-09-22T10:00:00Z","message":{"id":"m%d","model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n", i)
	}
	dir := filepath.Join(t.TempDir(), "projects", "-p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "s.jsonl")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	payload, _ := json.Marshal(map[string]string{"transcript_path": path})
	return payload
}

// captureStderr runs fn with os.Stderr redirected and returns what it wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	old := os.Stderr
	os.Stderr = f
	fn()
	os.Stderr = old
	f.Close()
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatalf("read stderr: %v", err)
	}
	return string(out)
}

// A host that drops packets costs a full timeout per request, so walking
// on after the first transport failure multiplies it by every line in the
// transcript. Later lines would fail the same way; the next Stop re-walks
// the whole transcript anyway.
func TestHookStopsAfterFirstTransportFailure(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts++
		mu.Unlock()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		conn.Close()
	}))
	defer srv.Close()

	captureStderr(t, func() {
		processHookInput(bytes.NewReader(writeHookTranscript(t, 3)), srv.URL)
	})

	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Errorf("expected the walk to stop after the first transport failure, host saw %d attempts", attempts)
	}
}

// A rotated token makes every hook POST fail with 401. The hook still exits
// 0, so stderr is the only place the failure can show.
func TestHookReportsFailedPostsOnStderr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	got := captureStderr(t, func() {
		processHookInput(bytes.NewReader(writeHookTranscript(t, 2)), srv.URL)
	})
	if !strings.Contains(got, "401") || !strings.Contains(got, "CLUSAGE_TOKEN") {
		t.Errorf("expected stderr to report the 401 and name CLUSAGE_TOKEN, got %q", got)
	}
}

func TestHookSuccessWritesNothingToStderr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	got := captureStderr(t, func() {
		processHookInput(bytes.NewReader(writeHookTranscript(t, 2)), srv.URL)
	})
	if got != "" {
		t.Errorf("expected no stderr output on success, got %q", got)
	}
}

func TestHookPostOmitsAuthorizationWithoutToken(t *testing.T) {
	old := token
	t.Cleanup(func() { token = old })
	token = ""

	sent := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, sent = r.Header["Authorization"]
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	postEventPayloadTo(&http.Client{}, srv.URL, map[string]interface{}{"input_tokens": 1, "output_tokens": 1})
	if sent {
		t.Error("no token configured, so no Authorization header should be sent")
	}
}

// The hook re-posts the whole transcript on every Stop, so each response body
// must be drained for the transport to reuse one connection rather than
// opening one per line.
func TestHookPostsReuseOneConnection(t *testing.T) {
	var (
		mu       sync.Mutex
		newConns int
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"id":1,"duplicate":false}`)
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			mu.Lock()
			newConns++
			mu.Unlock()
		}
	}
	srv.Start()
	defer srv.Close()

	client := &http.Client{}
	for i := 0; i < 5; i++ {
		if err := postEventPayloadTo(client, srv.URL, map[string]interface{}{"input_tokens": 1, "output_tokens": 1}); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if newConns != 1 {
		t.Errorf("5 sequential posts opened %d connections, want 1", newConns)
	}
}

// Claude Code writes "<synthetic>" turns with zero input and output tokens.
// /log rejects those with 400, so posting them only produces a spurious
// "not every event reached the host" on every Stop.
func TestHookSkipsZeroTokenTurns(t *testing.T) {
	var (
		mu    sync.Mutex
		posts int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		posts++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "projects", "-p")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "s.jsonl")
	lines := `{"type":"assistant","sessionId":"s","timestamp":"2026-09-22T10:00:00Z","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":3,"output_tokens":1}}}
{"type":"assistant","sessionId":"s","timestamp":"2026-09-22T10:00:01Z","message":{"id":"m2","model":"<synthetic>","usage":{"input_tokens":0,"output_tokens":0}}}
`
	if err := os.WriteFile(path, []byte(lines), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	payload, _ := json.Marshal(map[string]string{"transcript_path": path})

	got := captureStderr(t, func() {
		processHookInput(bytes.NewReader(payload), srv.URL)
	})
	mu.Lock()
	defer mu.Unlock()
	if posts != 1 {
		t.Errorf("expected only the non-zero turn to be posted, host saw %d posts", posts)
	}
	if got != "" {
		t.Errorf("expected no stderr output, got %q", got)
	}
}
