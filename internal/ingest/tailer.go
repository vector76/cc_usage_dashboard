package ingest

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/vector76/cc_usage_dashboard/internal/feedback"
	"github.com/vector76/cc_usage_dashboard/internal/store"
)

// syntheticModel is the model name Claude Code writes on zero-usage assistant
// entries it generates itself rather than receiving from the API.
const syntheticModel = "<synthetic>"

// Tailer watches the Claude projects directory for transcript changes.
type Tailer struct {
	projectsDir string
	store       *store.Store
	// priceTable is swapped whole by SetPriceTable while the tailer runs;
	// each table it holds is never modified.
	priceTable atomic.Pointer[PriceTable]
	// unknown aggregates usage events whose model is missing from the price
	// table. Aggregated (not per-event logged) because one usage event per
	// message would otherwise flood the feedback buffer with the exact model
	// that's missing. Defaults to the process-wide aggregate so it lines up
	// with what GET /api/feedback reads.
	unknown  *feedback.UnknownModels
	offsets  map[string]int64 // filepath -> byte offset
	offsetMu sync.Mutex
	stopChan chan struct{}
	doneChan chan struct{}
	caughtUp atomic.Bool
	// openFile opens a transcript for reading; tests replace it to count
	// which files a poll opens.
	openFile func(name string) (*os.File, error)

	// procMu serialises file processing. The run loop and Reimport (called
	// from an HTTP handler) both walk the root; unserialised, one could
	// write back an offset the other had just cleared, or both could parse
	// the same file from 0 and record its parse errors twice.
	procMu sync.Mutex
	// watcher and watched are owned by the run loop and pollOnceLocked
	// (both under procMu). fsnotify watches are not recursive, so every
	// directory under the root gets its own watch; watched remembers which.
	watcher *fsnotify.Watcher
	watched map[string]bool
}

// NewTailer creates a new tailer for the given projects directory.
func NewTailer(projectsDir string, s *store.Store, pt PriceTable) *Tailer {
	t := &Tailer{
		projectsDir: projectsDir,
		store:       s,
		unknown:     feedback.DefaultUnknownModels(),
		offsets:     make(map[string]int64),
		stopChan:    make(chan struct{}),
		doneChan:    make(chan struct{}),
		openFile:    os.Open,
	}
	t.SetPriceTable(pt)
	return t
}

// SetPriceTable replaces the table that prices events ingested from now on.
// Safe to call while the tailer runs; the caller must not modify pt after.
func (t *Tailer) SetPriceTable(pt PriceTable) {
	t.priceTable.Store(&pt)
}

// Start begins watching for transcript changes (runs in a goroutine).
func (t *Tailer) Start() {
	t.loadPersistedOffsets()
	go t.run()
}

// loadPersistedOffsets pre-populates the in-memory offset map from the
// database so previously-tracked files resume at their last persisted
// position rather than being re-read from the beginning.
//
// Only offsets under this tailer's root are loaded. The table is shared with
// the other tailer root, whose files this tailer never processes, so their
// entries would sit stale in the map and pin CaughtUp false. A path skipped
// here by mistake is harmless: processFile falls back to the database.
func (t *Tailer) loadPersistedOffsets() {
	persisted, err := t.store.LoadAllTailerOffsets()
	if err != nil {
		slog.Warn("failed to load persisted tailer offsets", "err", err)
		return
	}
	t.offsetMu.Lock()
	for path, offset := range persisted {
		if t.underRoot(path) {
			t.offsets[path] = offset
		}
	}
	t.offsetMu.Unlock()
}

// underRoot reports whether path lies inside this tailer's projects dir.
func (t *Tailer) underRoot(path string) bool {
	rel, err := filepath.Rel(t.projectsDir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Stop stops the tailer.
func (t *Tailer) Stop() {
	close(t.stopChan)
	<-t.doneChan
}

// run is the main tailer loop.
func (t *Tailer) run() {
	defer close(t.doneChan)

	// Try to set up fsnotify watcher
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Warn("failed to create fsnotify watcher, falling back to polling", "err", err)
		t.pollLoop()
		return
	}
	defer watcher.Close()

	// Add the projects directory
	if err := watcher.Add(t.projectsDir); err != nil {
		slog.Warn("failed to watch projects directory, falling back to polling", "path", t.projectsDir, "err", err)
		t.pollLoop()
		return
	}

	slog.Info("tailer started", "path", t.projectsDir)

	// The initial poll also adds a watch for every subdirectory: transcripts
	// sit at <root>/<encoded-project>/<session>.jsonl (deeper for Cowork),
	// and a watch on the root alone never sees writes to them.
	t.procMu.Lock()
	t.watcher = watcher
	t.watched = map[string]bool{t.projectsDir: true}
	t.pollOnceLocked()
	t.procMu.Unlock()

	// Watch loop
	ticker := time.NewTicker(30 * time.Second) // Periodic poll as backup
	defer ticker.Stop()

	for {
		select {
		case <-t.stopChan:
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			t.procMu.Lock()
			switch {
			case event.Op&fsnotify.Create != 0:
				// A new project directory: watch it (and anything already
				// inside it) now rather than at the next backup poll.
				if info, err := os.Lstat(event.Name); err == nil && info.IsDir() {
					t.watchTreeLocked(event.Name)
				}
			case event.Op&(fsnotify.Remove|fsnotify.Rename) != 0:
				// The OS drops the watch with the directory; forget it so a
				// directory recreated under the same name is watched again.
				delete(t.watched, event.Name)
			}
			if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
				t.handleFileChange(event.Name)
				t.refreshCaughtUp()
			}
			t.procMu.Unlock()
		case err, ok := <-watcher.Errors:
			// fsnotify blocks its reader on an unread error, which would
			// silently stop all later events; drain and carry on. An
			// overflow (too many changes at once) is covered by the next
			// backup poll.
			if !ok {
				return
			}
			slog.Debug("tailer: watcher error; the backup poll covers any missed change", "err", err)
		case <-ticker.C:
			t.pollOnce()
		}
	}
}

// pollLoop is the fallback polling implementation.
func (t *Tailer) pollLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-t.stopChan:
			return
		case <-ticker.C:
			t.pollOnce()
		}
	}
}

// pollOnce scans the projects directory for transcript files and processes them.
func (t *Tailer) pollOnce() {
	t.procMu.Lock()
	defer t.procMu.Unlock()
	t.pollOnceLocked()
}

// pollOnceLocked is pollOnce for callers already holding procMu. When the
// run loop has a watcher, the walk also adds a watch for any directory not
// yet watched (one missed by a Create event, or the whole tree at startup).
func (t *Tailer) pollOnceLocked() {
	filepath.Walk(t.projectsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Continue walking
		}

		if info.IsDir() {
			t.addWatchLocked(path)
			return nil
		}

		// Only look for transcript JSONL files
		if !isTranscriptFile(path) {
			return nil
		}

		// filepath.Walk uses Lstat, so info reflects the symlink itself
		// rather than its target. Skip symlinks: an attacker (or buggy
		// MCP server) that drops a "*.jsonl" symlink under the projects
		// dir pointing at /etc/passwd would otherwise have its bytes
		// read, parsed, and on parse failure stored verbatim in
		// parse_errors.payload. The trust boundary doesn't extend to
		// "anything anyone can put under ~/.claude/projects".
		if info.Mode()&os.ModeSymlink != 0 {
			slog.Debug("tailer: skipping symlink under projects dir", "path", path)
			return nil
		}

		t.handleFileChange(path)
		return nil
	})
	t.refreshCaughtUp()
}

// watchTreeLocked watches dir and every directory below it, then processes
// any transcripts already inside: files written before the watch existed
// produce no event of their own. Caller holds procMu.
func (t *Tailer) watchTreeLocked(dir string) {
	filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			t.addWatchLocked(path)
		} else if info.Mode()&os.ModeSymlink == 0 && isTranscriptFile(path) {
			t.handleFileChange(path)
		}
		return nil
	})
}

// addWatchLocked adds a watch for dir unless it already has one. A no-op
// without a watcher (the polling fallback). Caller holds procMu.
func (t *Tailer) addWatchLocked(dir string) {
	if t.watcher == nil || t.watched[dir] {
		return
	}
	if err := t.watcher.Add(dir); err != nil {
		slog.Debug("tailer: failed to watch directory; the backup poll still covers it", "path", dir, "err", err)
		return
	}
	t.watched[dir] = true
}

// CaughtUp reports whether the most recent poll cycle finished with no
// pending bytes for any tracked file. Returns true before any tracked files
// exist (no work pending implies caught up).
func (t *Tailer) CaughtUp() bool {
	return t.caughtUp.Load()
}

// Reimport wipes every persisted tailer offset and re-walks this tailer's
// root from byte 0 for every file found. Recovery-only, for suspected data
// loss or corruption — not routine use.
//
// A byte offset records how far a file was *read*, not whether the lines
// in that range actually produced a usage_event. A parser bug (or any
// other silent extraction failure) can leave an offset sitting at EOF for
// content that was never successfully recorded, with no per-line marker
// to say which lines those were — so there's no way to selectively repair
// "just the missing ones" without knowing in advance which files/sessions
// are affected. Reimport instead re-reads everything from scratch and
// leans entirely on the UNIQUE(session_id, message_id) constraint (see the
// idempotent-skip branch in processFile) to discard whatever was already
// correctly recorded. Slow and wasteful by design — that redundant work is
// the acceptable cost of guaranteeing recovery without per-file guesswork.
//
// Wipes ALL persisted offsets globally (not just paths this tailer already
// knows about in memory), so calling Reimport on any one tailer in a
// multi-tailer setup clears the shared table; every tailer's next poll
// still only re-walks its own root.
func (t *Tailer) Reimport() {
	// Held across the wipe and the re-walk so the run loop cannot commit an
	// offset read before the wipe, which would make the re-walk skip that
	// file's already-read prefix.
	t.procMu.Lock()
	defer t.procMu.Unlock()
	if _, err := t.store.DeleteAllTailerOffsets(); err != nil {
		slog.Error("reimport: failed to clear persisted offsets", "err", err)
		return
	}
	t.offsetMu.Lock()
	t.offsets = make(map[string]int64)
	t.offsetMu.Unlock()
	slog.Info("reimport: offsets cleared, re-walking from scratch", "path", t.projectsDir)
	t.pollOnceLocked()
	slog.Info("reimport: initial re-walk complete", "path", t.projectsDir)
}

// refreshCaughtUp recomputes the caught-up flag by comparing each tracked
// file's persisted offset against its current size.
func (t *Tailer) refreshCaughtUp() {
	t.offsetMu.Lock()
	snapshot := make(map[string]int64, len(t.offsets))
	for f, o := range t.offsets {
		snapshot[f] = o
	}
	t.offsetMu.Unlock()

	for f, off := range snapshot {
		info, err := os.Stat(f)
		if err != nil {
			// Treat unreadable tracked files as caught-up (we can't make
			// progress) so a single missing file doesn't pin the flag false.
			continue
		}
		if info.Size() > off {
			t.caughtUp.Store(false)
			return
		}
	}
	t.caughtUp.Store(true)
}

// handleFileChange processes a changed transcript file. Symlinks are
// rejected here as well as in pollOnce so the fsnotify event branch
// (which receives raw paths from the watcher and skips Walk's Lstat)
// can't be tricked into following a symlink either.
func (t *Tailer) handleFileChange(filePath string) {
	if !isTranscriptFile(filePath) {
		return
	}
	info, err := os.Lstat(filePath)
	if err != nil {
		// Stat failures are normal (file removed between event and
		// handler); silently ignore.
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		slog.Debug("tailer: skipping symlink under projects dir", "path", filePath)
		return
	}
	// A file read up to its end has nothing new. Every poll walks every
	// transcript ever written, so skipping the open here keeps a poll's
	// cost tied to the files that changed rather than to all of history.
	t.offsetMu.Lock()
	offset, cached := t.offsets[filePath]
	t.offsetMu.Unlock()
	if cached && info.Size() == offset {
		return
	}
	t.processFile(filePath)
}

// processFile reads new content from a transcript file starting at the saved
// offset, ingests any usage events, and advances the offset by the number of
// bytes the parser fully consumed (complete, newline-terminated lines —
// including malformed lines whose errors were recorded). Event inserts and
// the offset advance are committed in a single SQL transaction so a crash
// mid-batch cannot leave the file half-ingested with the offset already
// moved past the un-inserted events.
func (t *Tailer) processFile(filePath string) {
	t.offsetMu.Lock()
	offset, cached := t.offsets[filePath]
	t.offsetMu.Unlock()

	if !cached {
		dbOffset, err := t.store.GetTailerOffset(filePath)
		if err != nil {
			// Retry on the next poll: reading from 0 would re-insert every
			// parse error already recorded for this file.
			slog.Warn("failed to load tailer offset from database", "path", filePath, "err", err)
			return
		}
		offset = dbOffset
	}

	file, err := t.openFile(filePath)
	if err != nil {
		// Logged only: every poll retries this file, so a parse_errors row
		// here would add one per poll for as long as it stays unopenable.
		slog.Error("failed to open transcript file", "path", filePath, "err", err)
		return
	}
	defer file.Close()

	if offset > 0 {
		if _, err := file.Seek(offset, 0); err != nil {
			slog.Error("failed to seek in transcript file", "path", filePath, "offset", offset, "err", err)
			return
		}
	}

	parser := NewParser(file)
	var events []*ParsedEvent
	for {
		event, err := parser.ParseNext()
		if err != nil {
			slog.Error("parser error", "path", filePath, "err", err)
			break
		}
		if event == nil {
			break
		}
		events = append(events, event)
	}

	parseErrors := parser.Errors()
	newOffset := offset + parser.BytesConsumed()

	if newOffset == offset && len(events) == 0 && len(parseErrors) == 0 {
		// Cache the offset even though it didn't move, so handleFileChange
		// can skip this file until it grows. Without this a file first seen
		// empty, or one whose offset was loaded from the database here, is
		// opened again on every poll.
		t.offsetMu.Lock()
		t.offsets[filePath] = offset
		t.offsetMu.Unlock()
		return
	}

	tx, err := t.store.DB().Begin()
	if err != nil {
		slog.Error("failed to begin tailer transaction", "path", filePath, "err", err)
		return
	}

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	for _, event := range events {
		cost, costSource := ResolveCost(
			event.ReportedCost,
			event.Model,
			event.InputTokens,
			event.OutputTokens,
			event.CacheCreationTokens,
			event.CacheCreation1hTokens,
			event.CacheReadTokens,
			*t.priceTable.Load(),
		)
		// A non-empty model that is missing from the price table — whether it
		// got a ceiling estimate or no cost at all — is aggregated so the
		// dashboard can prompt the user to add it to prices.yaml. Keying this
		// on cost == nil alone would have gone quiet the moment ceiling
		// pricing landed, since a ceiling estimate is never nil. (An empty
		// model is a different, already-handled case and is ignored by
		// UnknownModels.Record.) Claude Code's zero-usage "<synthetic>"
		// entries are not a model anyone could add to prices.yaml, so they
		// are not aggregated either.
		if event.Model != "" && event.Model != syntheticModel && (cost == nil || costSource == "ceiling") {
			t.unknown.Record(event.Model, time.Now())
		}
		if _, err := tx.Exec(`
			INSERT INTO usage_events (
				occurred_at, source, session_id, message_id, project_path,
				input_tokens, output_tokens, cache_creation_tokens, cache_creation_1h_tokens,
				cache_read_tokens, cost_usd_equivalent, cost_source, model, raw_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, store.FormatTime(event.OccurredAt), "tailer", event.SessionID, event.MessageID, event.ProjectPath,
			event.InputTokens, event.OutputTokens, event.CacheCreationTokens, event.CacheCreation1hTokens,
			event.CacheReadTokens, cost, costSource, event.Model, store.TrimUsageRawJSON(event.RawJSON)); err != nil {
			// A UNIQUE-constraint violation on (session_id, message_id) is
			// the expected steady state, not a failure: the hook (or the
			// other tailer root) already recorded this exact message. See
			// the matching branch in server.go's handleLog — same
			// idempotency contract, same reason not to log at error level
			// or leave a permanent parse_errors row behind.
			if store.IsUniqueConstraintViolation(err) {
				slog.Debug("usage event already present (idempotent re-read)", "path", filePath, "session_id", event.SessionID, "message_id", event.MessageID)
				continue
			}
			slog.Error("failed to insert event", "path", filePath, "err", err)
			if _, perr := tx.Exec(
				`INSERT INTO parse_errors (occurred_at, source, reason, payload) VALUES (?, ?, ?, ?)`,
				store.FormatTime(time.Now()), "tailer", fmt.Sprintf("database insert failed: %v", err), event.RawJSON,
			); perr != nil {
				slog.Error("failed to record insert-error", "path", filePath, "err", perr)
			}
		}
	}

	for _, parseErr := range parseErrors {
		if _, err := tx.Exec(
			`INSERT INTO parse_errors (occurred_at, source, reason, payload) VALUES (?, ?, ?, ?)`,
			store.FormatTime(time.Now()), "tailer", parseErr.Reason, parseErr.Line,
		); err != nil {
			slog.Error("failed to record parse error", "path", filePath, "err", err)
		}
	}

	if _, err := tx.Exec(`
		INSERT INTO tailer_offsets (file_path, byte_offset, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(file_path) DO UPDATE SET
			byte_offset = excluded.byte_offset,
			updated_at = excluded.updated_at
	`, filePath, newOffset, time.Now()); err != nil {
		slog.Error("failed to persist tailer offset", "path", filePath, "offset", newOffset, "err", err)
		return
	}

	if err := tx.Commit(); err != nil {
		slog.Error("failed to commit tailer transaction", "path", filePath, "err", err)
		return
	}
	committed = true

	t.offsetMu.Lock()
	t.offsets[filePath] = newOffset
	t.offsetMu.Unlock()
}

// isTranscriptFile checks if a file is a transcript JSONL.
func isTranscriptFile(path string) bool {
	// Claude Code stores transcripts as JSONL files with the session ID as the filename
	// Layout: ~/.claude/projects/<encoded-project-path>/<session-id>.jsonl
	// We accept any .jsonl file since the tailer only watches the configured
	// roots — except Cowork's per-session audit.jsonl (beside the session's
	// nested .claude home). It repeats every assistant turn in SDK stream
	// form, with no sessionId or timestamp, so it would be stored a second
	// time under an empty session id and dated at ingest.
	if filepath.Base(path) == "audit.jsonl" {
		return false
	}
	return filepath.Ext(path) == ".jsonl"
}
