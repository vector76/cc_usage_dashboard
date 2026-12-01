package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	ccusage "github.com/vector76/cc_usage_dashboard"
	"github.com/vector76/cc_usage_dashboard/internal/authtoken"
	"github.com/vector76/cc_usage_dashboard/internal/config"
	"github.com/vector76/cc_usage_dashboard/internal/feedback"
	"github.com/vector76/cc_usage_dashboard/internal/ingest"
	"github.com/vector76/cc_usage_dashboard/internal/netbind"
	"github.com/vector76/cc_usage_dashboard/internal/oauthusage"
	"github.com/vector76/cc_usage_dashboard/internal/remoteprices"
	"github.com/vector76/cc_usage_dashboard/internal/server"
	"github.com/vector76/cc_usage_dashboard/internal/slack"
	"github.com/vector76/cc_usage_dashboard/internal/store"
	"github.com/vector76/cc_usage_dashboard/internal/uplink"
)

// pauseToggle adapts a *slack.Calculator into the tiny `interface{ Toggle() }`
// the tray UI consumes, so the Pause menu item flips the same in-memory
// pause flag the HTTP handlers read.
type pauseToggle struct{ c *slack.Calculator }

func (p pauseToggle) Toggle() { p.c.SetPaused(!p.c.IsPaused()) }

// tailerGroup collects every running Tailer (the primary ~/.claude/projects
// root plus, when resolved, the Cowork sessions root) so both /healthz
// reporting and shutdown treat them uniformly instead of the shutdown path
// only knowing about the first one.
type tailerGroup []*ingest.Tailer

// CaughtUp reports /healthz status: caught up only when every tailer is.
func (g tailerGroup) CaughtUp() bool {
	for _, t := range g {
		if !t.CaughtUp() {
			return false
		}
	}
	return true
}

// Stop stops every tailer in the group, waiting for each in turn.
func (g tailerGroup) Stop() {
	for _, t := range g {
		t.Stop()
	}
}

// SetPriceTable hands every tailer in the group the same new price table.
func (g tailerGroup) SetPriceTable(pt ingest.PriceTable) {
	for _, t := range g {
		t.SetPriceTable(pt)
	}
}

// Reimport triggers a full recovery re-walk on every tailer in the group.
// Runs synchronously (each Tailer.Reimport call blocks until its own
// re-walk finishes) — the HTTP handler wrapping this is expected to call
// it in its own goroutine so a slow, deliberately-inefficient recovery
// pass doesn't block the request.
func (g tailerGroup) Reimport() {
	for _, t := range g {
		t.Reimport()
	}
}

const Version = "0.0.1"

const (
	logRotateMaxSize    int64 = 10 * 1024 * 1024
	logRotateMaxBackups       = 5
	retentionInterval         = 5 * time.Minute
	windowsTickInterval       = 30 * time.Second
)

// parseFlags registers trayapp's flags on fs and parses args. main passes
// flag.CommandLine, which exits on a bad flag exactly as flag.Parse does.
func parseFlags(fs *flag.FlagSet, args []string) (configPath string, showVersion bool, err error) {
	fs.StringVar(&configPath, "config", "", "path to config file")
	fs.BoolVar(&showVersion, "version", false, "print the version and exit")
	err = fs.Parse(args)
	return configPath, showVersion, err
}

func main() {
	configPath, showVersion, _ := parseFlags(flag.CommandLine, os.Args[1:])
	if showVersion {
		fmt.Println(Version)
		return
	}

	if configPath == "" {
		configPath = config.ResolveConfigPath()
	}
	if configPath == "" {
		// First run: no config anywhere in the search chain. Materialize
		// the embedded sample in the per-user config dir so the user has a
		// real file to edit (its active values match the built-in defaults,
		// so this never changes behavior). Not next to the exe: for a
		// `go install`ed binary that is GOBIN, a tool directory that may not
		// even be writable. The exe dir is still probed first, so a
		// config.yaml sitting in a checkout continues to win. Failure is
		// non-fatal — fall back to the built-in defaults, exactly as before
		// the file existed.
		dir := config.UserConfigDir()
		if path, err := config.EnsureDefaultConfig(dir, ccusage.DefaultConfigYAML); err != nil {
			slog.Warn("failed to create default config.yaml; using built-in defaults", "dir", dir, "err", err)
		} else {
			slog.Info("created default config.yaml", "path", path)
			configPath = path
		}
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fatalStartup(false, "failed to load config: %v", err)
	}

	if cfg.Database.Path == "" {
		cfg.Database.Path = config.ResolveDBPath()
	}
	if cfg.Claude.ProjectsDir == "" {
		cfg.Claude.ProjectsDir = config.ResolveProjectsDir()
	}

	dbDir := filepath.Dir(cfg.Database.Path)
	if err := os.MkdirAll(dbDir, 0755); err != nil {
		fatalStartup(false, "failed to create database directory %s: %v", dbDir, err)
	}

	// Configure logging destination before opening the DB so startup errors
	// land in the rotated log when one is configured. With no console to
	// write to, an unconfigured log goes to a file rather than a discarded
	// stderr — see resolveLogFile.
	cfg.Logging.File = resolveLogFile(cfg.Logging.File, consoleAttached())
	logCloser := setupLogging(cfg.Logging.File, cfg.Logging.Level)
	if logCloser != nil {
		defer logCloser.Close()
	}

	db, err := store.Open(cfg.Database.Path)
	if err != nil {
		// Name the path: the previous relative default made this error
		// ("unable to open database file (14)") impossible to act on,
		// because it never said which file had been tried.
		fatalStartup(logCloser != nil, "failed to open database %s: %v", cfg.Database.Path, err)
	}
	// db.Close is invoked explicitly during graceful shutdown after the
	// WAL checkpoint, so we don't defer it here.

	slog.Info("Claude Usage Dashboard starting", "version", Version, "db", cfg.Database.Path)

	srv := server.New(db, cfg)

	// Every caller not on loopback must present this token. It is kept in
	// the per-user data dir, never in config.yaml (which may sit in a
	// checkout), and the tray menu copies or rotates it. A load failure fails closed:
	// the empty store rejects every token, so loopback keeps working and
	// nothing else gets in.
	tokens, err := authtoken.Load(filepath.Join(config.UserDataDir(), authtoken.FileName))
	if err != nil {
		slog.Error("failed to load access token; non-loopback callers will be refused", "err", err)
		tokens = &authtoken.Store{}
	}
	srv.SetAuth(tokens)

	// Resolve the price table (a custom prices.yaml layered over the embedded
	// default), then layer the last price list fetched from GitHub under it,
	// and share the result between the server's cost handlers and the
	// tailers, so a single table drives all cost computation. A broken custom
	// file disables cost computation and the GitHub layer with it, so the
	// error is not masked.
	basePrices, priceSource, priceErr := ingest.ResolvePriceTable(
		cfg.Pricing.TablePath, config.PriceTableSearchDirs(), ccusage.DefaultPriceTableYAML)
	remotePrices := remoteprices.New(config.UserDataDir(), nil)
	priceTable := basePrices
	if priceErr != nil {
		slog.Warn("price table load failed; cost computation disabled", "err", priceErr, "source", priceSource)
	} else {
		priceTable = ingest.MergePriceTables(basePrices, remotePrices.Cached())
		slog.Info("price table resolved", "source", priceSource, "models", len(priceTable),
			"added_from_github", len(priceTable)-len(basePrices))
	}
	srv.SetPriceTable(priceTable)

	// Repair rows the then-loaded price table could not price properly now that
	// the current table may know them: costs left NULL, and ceiling estimates
	// that real rates should supersede. Measured costs are untouched; a failure
	// is diagnostic, not fatal. The models still unpriced afterwards are a
	// reason to ask GitHub for a newer price list, once the tailers exist.
	_, unpriced, err := ingest.BackfillCostsUnpriced(db, priceTable)
	if err != nil {
		slog.Warn("cost backfill failed", "err", err)
	}

	// Map encoded project directory names (older hooks) back to real paths
	// so project accounting can attribute them; see docs/projects.md.
	if n, err := db.ResolveEncodedProjectPaths(); err != nil {
		slog.Warn("project path repair failed", "err", err)
	} else if n > 0 {
		slog.Info("mapped encoded project directory names to folders", "events", n)
	}

	tailer := ingest.NewTailer(cfg.Claude.ProjectsDir, db, priceTable)
	tailer.Start()
	tailers := tailerGroup{tailer}

	// Cowork ("local agent mode") sessions each get their own private
	// .claude home nested under CoworkSessionsDir rather than the user's
	// real ~/.claude, so the primary tailer above never sees them. A second
	// tailer rooted one level up recursively finds every session's nested
	// projects/ dir as it's created — same JSONL schema, no hook needed.
	if cfg.Claude.CoworkSessionsDir != "" {
		coworkTailer := ingest.NewTailer(cfg.Claude.CoworkSessionsDir, db, priceTable)
		coworkTailer.Start()
		tailers = append(tailers, coworkTailer)
	}
	srv.SetTailer(tailers)
	srv.SetReimporter(tailers)

	// Fetch the price list from GitHub when a model turns up that no table
	// prices, at most once a day (remoteprices.DefaultInterval). A fetched
	// list takes effect without a restart and re-prices the ceiling
	// estimates of the models it adds.
	if priceErr == nil {
		unknownModels := feedback.DefaultUnknownModels()
		remotePrices.OnUpdate = func(fetched ingest.PriceTable) {
			applyFetchedPrices(basePrices, fetched, db, unknownModels, srv.SetPriceTable, tailers.SetPriceTable)
		}
		unknownModels.OnRecord(func(model string) { remotePrices.NoteUnknownModel(model) })
		if len(unpriced) > 0 {
			remotePrices.NoteUnknownModel(unpriced[0])
		}
	}

	// Optional uplink: forward this machine's events to a peer trayapp so a
	// VM's spend lands in the primary host's database. Empty (the default)
	// means this is a standalone or receiving instance and nothing starts.
	// config.Load has already validated the URL, so a bad value never
	// reaches here — it fails the process at startup instead.
	var forwarder *uplink.Forwarder
	if cfg.Uplink.URL != "" {
		forwarder = uplink.New(cfg.Uplink.URL, db)
		forwarder.SetToken(cfg.Uplink.Token)
		if cfg.Uplink.Token == "" {
			slog.Warn("uplink.token is empty; a receiver that is not on this machine's loopback will refuse every event",
				"peer", cfg.Uplink.URL)
		}
		forwarder.Start()
	}

	// Optional OAuth usage polling: read the account's quota percentages
	// straight from Anthropic's API using the token Claude Code already
	// stores, instead of waiting for the userscript to see the claude.ai
	// page. Off by default. Enabling it does not disable the userscript —
	// both may run, and their rows carry different sources so the two can
	// be compared rather than merged.
	//
	// Reading usage does not consume it, so unlike invoking Claude Code to
	// fetch the same numbers this never opens a 5-hour window.
	// config.Load has already rejected an out-of-range interval.
	var usagePoller *oauthusage.Poller
	if cfg.OAuthUsage.Enabled {
		// Optional stale-token refresh by running Claude Code, which
		// refreshes the token on launch. The poller allows one attempt per
		// stale episode, so a missing or logged-out claude is tried once
		// and then left alone until the token recovers some other way.
		// It runs from the app's own data dir so its transcripts land in a
		// project of their own rather than in one of the user's.
		var refresh oauthusage.RefreshFunc
		if claudePath := cfg.OAuthRefreshCommand(); claudePath != "" {
			if _, err := exec.LookPath(claudePath); err != nil {
				slog.Warn("oauth refresh_with_claude: claude executable not found; refresh will fail",
					"claude_path", claudePath, "err", err)
			}
			refreshDir := config.UserDataDir()
			if err := os.MkdirAll(refreshDir, 0755); err != nil {
				slog.Warn("oauth refresh_with_claude: cannot create working dir", "dir", refreshDir, "err", err)
			}
			refresh = oauthusage.NewClaudeRefresher(claudePath, refreshDir)
			slog.Info("oauth stale-token refresh enabled", "claude_path", claudePath, "dir", refreshDir)
		}
		usagePoller = oauthusage.NewPoller(oauthusage.PollerConfig{
			Interval:        time.Duration(cfg.OAuthUsage.PollIntervalSeconds) * time.Second,
			CredentialsPath: cfg.OAuthUsage.CredentialsPath,
			Sink:            srv.OAuthSink(),
			Refresh:         refresh,
		})
		srv.SetOAuthStatus(usagePoller)
		usagePoller.Start()
		slog.Info("oauth usage polling enabled",
			"interval_seconds", cfg.OAuthUsage.PollIntervalSeconds)
	}

	// Enterprise mode (rolling cost charts instead of quota windows) follows
	// the plan in Claude Code's credentials file, or config `plan` when it
	// forces a mode. Read directly from the file, with no token and no network,
	// so it works whether or not oauth_usage is enabled.
	planDetector := oauthusage.NewPlanDetector(oauthusage.ResolveCredentialsPath(cfg.OAuthUsage.CredentialsPath))
	srv.SetEnterprise(enterpriseDetector(cfg.Plan, planDetector.Enterprise))
	slog.Info("dashboard plan mode", "plan", cfg.Plan)

	// The dashboard polls /api/dashboard/state and /consumption every 10s and
	// gives up after 30s. Under memory/CPU pressure the underlying queries can
	// run longer than that, so serve the last good answer rather than hang.
	srv.EnableResponseCache()

	// stop signals every background loop (retention pruner, windows ticker)
	// to exit; wg lets shutdown wait for them. Each tailer has its own
	// stopChan + doneChan and is stopped via tailers.Stop() so we don't
	// double-track them on the WaitGroup.
	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go runRetentionLoop(&wg, stop, db, cfg)

	wg.Add(1)
	go runWindowsLoop(&wg, stop, srv)

	// Tray UI: blocks on Windows until Quit is chosen, no-op stub elsewhere.
	// Cancelling trayCtx during shutdown unblocks the stub and asks the
	// systray runtime to tear down on Windows. trayDone closes when
	// StartTray returns so the main loop can shut down the rest of the
	// process if the user quits via the tray menu.
	trayCtx, cancelTray := context.WithCancel(context.Background())
	defer cancelTray()
	dashboardURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.HTTP.Port)
	trayDone := make(chan struct{})
	go func() {
		StartTray(trayCtx, srv, pauseToggle{c: srv.SlackCalculator()}, tokens, dashboardURL)
		close(trayDone)
	}()

	// Resolve bind addresses: 0.0.0.0 by default, or loopback + detected
	// Docker/WSL adapters + overrides when http.bind lists specific ones.
	ifaces, err := net.Interfaces()
	if err != nil {
		slog.Warn("failed to enumerate network interfaces", "err", err)
		ifaces = nil
	}
	bindAddrs, err := netbind.SelectBindAddrs(ifaces, netbind.BindConfig{
		UserOverrides: cfg.HTTP.Bind,
	})
	if err != nil {
		fatalStartup(logCloser != nil, "failed to select bind addresses: %v", err)
	}

	if netbind.IsWildcard(bindAddrs) {
		slog.Info("listening on every interface; callers not on loopback must present the access token",
			"bind", bindAddrs[0])
	}

	// Configure the Host header allow-list before any goroutine starts
	// accepting traffic, so DNS-rebinding requests cannot slip in during
	// startup. The list combines every address a client could have dialed
	// (the bound interfaces, or under a wildcard bind every interface's
	// address) with the well-known names (localhost, 127.0.0.1,
	// host.docker.internal) that the userscript and containers actually use.
	srv.SetAllowedHosts(netbind.HostAddrs(ifaces, bindAddrs), cfg.HTTP.Port)

	serverErr := make(chan error, len(bindAddrs))

	for _, host := range bindAddrs {
		// JoinHostPort brackets IPv6 addresses ("[::]:27812"); Sprintf
		// would produce an unparseable ":::27812".
		addr := net.JoinHostPort(host, fmt.Sprint(cfg.HTTP.Port))
		// srv.ListenAndServe logs "starting HTTP server" itself; don't log
		// again here or every address shows up twice in the log.
		go func(a string) {
			serverErr <- srv.ListenAndServe(a)
		}(addr)
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	remaining := len(bindAddrs)
waitLoop:
	for {
		select {
		case <-sigChan:
			slog.Info("received shutdown signal")
			break waitLoop
		case <-trayDone:
			slog.Info("tray exited; shutting down")
			break waitLoop
		case err := <-serverErr:
			remaining--
			if err != nil {
				slog.Error("HTTP listener exited", "err", err, "remaining", remaining)
			}
			if remaining == 0 {
				slog.Error("all HTTP listeners exited")
				break waitLoop
			}
		}
	}

	slog.Info("shutting down gracefully")

	// Phase 1: drain in-flight HTTP requests with a 10s deadline so
	// long-running handlers (e.g. dashboard fetches) can complete.
	httpCtx, cancelHTTP := context.WithTimeout(context.Background(), 10*time.Second)
	if err := srv.Shutdown(httpCtx); err != nil {
		slog.Error("HTTP shutdown error", "err", err)
	}
	cancelHTTP()

	// Phase 2: stop background goroutines (retention pruner, windows
	// ticker, tailer, tray UI). tailers.Stop is invoked inside the
	// goroutine so a stuck tailer is also bounded by the 10s timeout
	// — otherwise a hung tailer blocks process exit indefinitely.
	close(stop)
	cancelTray()

	bgDone := make(chan struct{})
	go func() {
		tailers.Stop()
		// Before the database closes: a fetch that completes re-prices rows.
		remotePrices.Close()
		// Inside the same bounded goroutine as the tailers: an uplink tick
		// blocked on an unreachable peer would otherwise hold up exit for
		// the client timeout on top of everything else.
		if forwarder != nil {
			forwarder.Stop()
		}
		// Same reasoning as the uplink: a poll blocked on an unreachable
		// api.anthropic.com would otherwise hold up exit for the client
		// timeout on top of everything else.
		if usagePoller != nil {
			usagePoller.Stop()
		}
		wg.Wait()
		close(bgDone)
	}()
	select {
	case <-bgDone:
	case <-time.After(10 * time.Second):
		slog.Warn("background goroutines did not exit within 10s, continuing shutdown")
	}

	// Phase 3: consolidate the WAL into the main DB file so the on-disk
	// state is fully durable and the -wal sidecar is shrunk before we
	// close the connection.
	if err := db.Checkpoint(); err != nil {
		slog.Error("wal checkpoint failed", "err", err)
	}

	if err := db.Close(); err != nil {
		slog.Error("db close failed", "err", err)
	}

	slog.Info("shutdown complete")
}

// runRetentionLoop prunes parse_errors and slack_samples on a 5-minute cadence
// using the configured retention windows. Exits when stop is closed.
func runRetentionLoop(wg *sync.WaitGroup, stop <-chan struct{}, db *store.Store, cfg *config.Config) {
	defer wg.Done()
	ticker := time.NewTicker(retentionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			parseErrAge := time.Duration(cfg.Retention.ParseErrorsDays) * 24 * time.Hour
			if err := db.PruneParseErrors(parseErrAge); err != nil {
				slog.Error("prune parse errors", "err", err)
			}
			slackAge := time.Duration(cfg.Retention.SlackSamplesDays) * 24 * time.Hour
			if err := db.PruneSlackSamples(slackAge); err != nil {
				slog.Error("prune slack samples", "err", err)
			}
		}
	}
}

// runWindowsLoop calls UpdateWindows on a 30-second cadence so windows
// progress (open the next 5h/weekly window, correct baselines from
// snapshots) even when no HTTP traffic is arriving.
func runWindowsLoop(wg *sync.WaitGroup, stop <-chan struct{}, srv *server.Server) {
	defer wg.Done()
	we := srv.WindowsEngine()
	ticker := time.NewTicker(windowsTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if err := we.UpdateWindows(); err != nil {
				slog.Error("update windows", "err", err)
			}
		}
	}
}

// setupLogging installs slog's default handler. The base destination is a
// rotating JSON file when cfg.Logging.File is non-empty, otherwise a text
// handler on stderr. In both cases the base handler is wrapped by
// feedback.Handler so warn-and-above records are teed into the in-memory
// feedback buffer that GET /api/feedback surfaces on the dashboard — the tray
// app runs with no console, so this is the only way a user sees warnings like
// "price table file not found". Returns the rotating file's Close function
// (nil when stderr is the destination).
func setupLogging(file, level string) *rotatingWriter {
	lvl := parseLogLevel(level)
	var w *rotatingWriter
	var base slog.Handler
	if file != "" {
		rw, err := newRotatingWriter(file, logRotateMaxSize, logRotateMaxBackups)
		if err != nil {
			// The default handler is still active here, so this warning is
			// visible on stderr but predates the tee — acceptable for a
			// one-off startup failure.
			slog.Warn("failed to set up rotating log file, falling back to stderr", "path", file, "err", err)
		} else {
			w = rw
			base = slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl})
		}
	}
	if base == nil {
		base = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})
	}
	tee := feedback.NewHandler(base, feedback.DefaultBuffer())
	slog.SetDefault(slog.New(tee))
	return w
}

func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
