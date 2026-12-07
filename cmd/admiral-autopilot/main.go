// admiral-autopilot is the v0.3 Linear-driven autopilot daemon. It runs an
// HTTP webhook receiver, picks up Linear issue assignments, and drives a
// `claude -p` run inside a per-issue worktree to completion.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/georgehuang/admiral/internal/autopilot"
	"github.com/georgehuang/admiral/internal/config"
	"github.com/georgehuang/admiral/internal/discoverer"
	ghpkg "github.com/georgehuang/admiral/internal/github"
	"github.com/georgehuang/admiral/internal/linear"
	"github.com/georgehuang/admiral/internal/store"
	"github.com/georgehuang/admiral/internal/tg"
)

func main() {
	var cfgPath string
	flag.StringVar(&cfgPath, "config", config.DefaultConfigPath(), "path to config.yaml")
	flag.Parse()

	cfg, err := config.LoadAutopilot(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}
	logger := newLogger(cfg.Logging)

	// One daemon per database. Run ownership lives in this process's memory
	// (the reconciler treats "no live run here" as orphaned), so a second
	// instance started by mistake would adopt the first one's in-flight rows
	// and resume them — two claude runs on one worktree.
	lockPath := cfg.Storage.SQLitePath + ".lock"
	// The lock lives beside the database, which store.Open would create —
	// but Open runs after this, so on a fresh install the directory does not
	// exist yet.
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		logger.Error("cannot create the admiral data directory",
			"path", filepath.Dir(lockPath), "err", err)
		os.Exit(1)
	}
	releaseLock, err := lockInstance(lockPath)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			logger.Error("another admiral-autopilot is running; refusing to start",
				"lock", lockPath)
		} else {
			logger.Error("cannot take the instance lock", "lock", lockPath, "err", err)
		}
		os.Exit(1)
	}
	defer releaseLock()

	db, err := store.Open(cfg.Storage.SQLitePath)
	if err != nil {
		logger.Error("sqlite open failed", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	// Seed token store from config if empty (DB takes priority over config
	// once a token has been stored, so we only seed on first run).
	if err := seedTokenStore(db, &cfg.Linear, logger); err != nil {
		logger.Warn("token_store_seed_failed", "err", err)
	}

	// Seed repos from config if DB is empty (DB takes priority over config
	// once repos have been stored, so we only seed on first run).
	if err := seedRepos(db, &cfg.Autopilot, ghpkg.NewRepoGhUserValidator(cfg.Autopilot.GhBin), logger); err != nil {
		logger.Error("repos_seed_failed", "err", err)
		os.Exit(1)
	}
	// One-shot soft nudge: any repo without verify_cmd silently falls back to
	// diff-only L2 verify, which cannot catch build/compile errors. Operators
	// often miss this in config until something breaks.
	warnReposMissingVerifyCmd(db, logger)
	warnReposMissingGhUser(db, logger)
	warnBotIdentityUnset(&cfg.Autopilot, logger)

	// Build Linear client and optionally wire token refresh.
	lc := linear.NewClient(cfg.Linear.APIBase, cfg.Linear.APIToken)
	tr, refreshAvailable := linear.NewTokenRefresher(
		cfg.Linear.ClientID, cfg.Linear.ClientSecret, db, logger, "")
	if refreshAvailable {
		lc.SetTokenRefresher(tr)
		logger.Info("linear_token_refresh_enabled")
	}
	orch := autopilot.New(&cfg.Autopilot, lc, db, logger)
	// Resolve admiral's own Linear user uuid for the stale-session delegate
	// check: a mention/prompted event on an issue delegated to admiral itself
	// is treated as the fresh assign Linear never delivered (errored sessions
	// never re-delegate). Same precedence as the discoverer: config override
	// → KV cache → viewer { id } with retry. Note the KV cache key is shared
	// with the discoverer (discoverer.admiral_user_id) — this assumes both
	// binaries use the same Linear API token, as in the standard co-deployed
	// setup; a split-token deployment must set discoverer.admiral_user_id
	// explicitly instead of relying on the cache. Fatal on failure — every
	// webhook path needs Linear anyway, and silently running with the check
	// disabled re-arms the deadlock this exists to fix.
	botUserID, err := discoverer.ResolveAdmiralUserID(
		context.Background(), cfg.Discoverer.AdmiralUserID, lc, db, logger)
	if err != nil {
		logger.Error("bot_user_id_resolve_failed", "err", err)
		os.Exit(1)
	}
	orch.SetBotUserID(botUserID)
	// Plumb the discoverer's pickup gates into the verify loop so the
	// follow-up sub-issues it files are auto-picked and re-shipped — single
	// source of truth with the discoverer, no drift. LoadPickupRules applies
	// the same defaults the discoverer uses (the autopilot config load path
	// does not validate/default the discoverer block).
	if pickup, err := config.LoadPickupRules(cfgPath); err != nil {
		logger.Warn("verify_pickup_rules_load_failed", "err", err)
	} else {
		orch.SetVerifyPickupRules(pickup.RequireLabel, pickup.StateTypes)
	}

	// signal channel for the webhook to notify worker of new events
	sig := make(chan struct{}, 1)

	// webhook uses the enqueue path (store + signal); onAgent is nil
	wh := linear.NewWebhook(cfg.Linear.WebhookSecret, db, sig, logger, nil)

	ghwh := ghpkg.NewWebhook(cfg.Autopilot.GhWebhookSecret, cfg.Autopilot.GhBotLogin, db, logger)

	mux := http.NewServeMux()
	// /webhook matches Linear's typical agent webhook URL convention
	// (the path used in the existing oauth-callback.ts demo). /linear/webhook
	// is kept as an alias.
	mux.Handle("/webhook", wh.Handler())
	mux.Handle("/linear/webhook", wh.Handler())
	mux.Handle("/github/webhook", ghwh.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})

	srv := &http.Server{
		Addr:              cfg.Autopilot.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Every long-running run roots its context here, so a SIGTERM cancels
	// the runs (and the claude children they spawned) instead of letting
	// process exit orphan them mid-work.
	orch.SetRootContext(ctx)

	n := cfg.Autopilot.WorkerCount
	logger.Info("admiral-autopilot starting",
		"listen", cfg.Autopilot.ListenAddr,
		"repos", len(cfg.Autopilot.Repos),
		"claude_bin", cfg.Autopilot.ClaudeBin,
		"sqlite", cfg.Storage.SQLitePath,
		"worker_count", n,
	)

	// Optional Telegram alerter: surfaces a permanent-OAuth-failure to the
	// user once per outage so the daemon doesn't silently drift while
	// Linear-side state updates fail. Returns nil when not configured —
	// the worker logs but doesn't send.
	alerter := newAuthAlerter(cfg, db, logger)

	go orch.StartBlockerWatcher(ctx)

	// The internal wakeup: recovers rows no live run owns (a crash or SIGKILL
	// leaves them EXECUTING and every later /rerun is rejected as "currently
	// processing"), and keeps sweeping so a stuck row self-heals.
	go orch.StartReconciler(ctx)
	go orch.StartCIWatchReconciler(ctx)
	go orch.StartReviewCompensation(ctx)
	go orch.StartDailyReport(ctx, newDailyReportSender(cfg, logger))

	// worker pool: N workers consume from events_inbox and dispatch to orchestrator
	for i := 0; i < n; i++ {
		w := autopilot.NewWorker(db, orch, logger.With("worker", i), sig)
		w.AuthAlerter = alerter
		go w.Run(ctx)
	}

	// Build admin token: use config/env, or generate a transient token.
	adminToken := cfg.Autopilot.AdminToken
	if adminToken == "" {
		// Generate a random hex token for this run.
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			logger.Error("admin token generation failed", "err", err)
			os.Exit(1)
		}
		adminToken = fmt.Sprintf("%x", b)
		logger.Info("admin_token_not_set_generated_transient",
			"token", adminToken,
			"hint", "set autopilot.admin_token in config or ADMIRAL_ADMIN_TOKEN env to persist")
	}
	// Admin API server — token auth (M5); bound to localhost by default.
	adminAddr := cfg.Autopilot.AdminListenAddr
	logger.Info("admin server starting",
		"listen", adminAddr,
	)
	go func() {
		if err := autopilot.ServeAdminHTTP(adminAddr, db, lc, cfg.Autopilot.GhBin, logger, n, adminToken, cfg.Discoverer.RequireLabel); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin server failed", "err", err)
			cancel()
		}
	}()

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server failed", "err", err)
			cancel()
		}
	}()

	<-ctx.Done()
	// Stop accepting new work, then let the cancelled runs unwind. Anything
	// still in flight after the grace period is stamped interrupted so the
	// next boot resumes it rather than leaving a row stuck in EXECUTING.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown error", "err", err)
	}
	shutdownCancel()

	orch.Shutdown(shutdownRunGrace)
	logger.Info("admiral-autopilot stopped")
}

// lockInstance takes an exclusive advisory lock so two daemons cannot share
// one database. The lock lives on a file next to the sqlite database and is
// released by the OS when the process exits (including on a crash), so it
// never needs stale-lock cleanup.
func lockInstance(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("flock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

// shutdownRunGrace bounds how long shutdown waits for cancelled runs to
// record their own terminal state. A cancelled run normally unwinds in
// seconds (the claude child is killed, the error path writes the row); the
// bound only exists so a wedged run cannot hold the process open.
const shutdownRunGrace = 60 * time.Second

func parseLevel(lvl string) slog.Level {
	switch lvl {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func newLogger(c config.Logging) *slog.Logger {
	opts := &slog.HandlerOptions{Level: parseLevel(c.Level)}
	var w io.Writer = os.Stderr
	if c.File != "" {
		if err := os.MkdirAll(filepath.Dir(c.File), 0o755); err == nil {
			if f, err := os.OpenFile(c.File, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				w = io.MultiWriter(os.Stderr, f)
			} else {
				fmt.Fprintf(os.Stderr, "log file open failed (stderr-only): %v\n", err)
			}
		}
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// seedTokenStore writes access_token + refresh_token from config into the
// SQLite store only when the DB is empty (DB takes priority over config once
// a token has been stored, to avoid overwriting a refreshed token with an
// older config value).
func seedTokenStore(db *store.Store, linCfg *config.Linear, logger *slog.Logger) error {
	tok, err := db.GetLinearOAuthToken()
	if err != nil {
		return fmt.Errorf("get token: %w", err)
	}
	// DB already has a token — don't overwrite.
	if tok != nil && tok.AccessToken != "" {
		return nil
	}
	// DB is empty — seed from config.
	if linCfg.APIToken == "" {
		return nil // nothing to seed
	}
	logger.Info("linear_token_store_seeding_from_config")
	return db.SaveLinearOAuthToken(linCfg.APIToken, linCfg.RefreshToken, "")
}

// newAuthAlerter returns the function the worker calls when the Linear
// OAuth circuit breaker trips. The alert goes to the first user in
// allowed_tg_user_ids; if BotToken or AllowedTGUserIDs is missing we log
// once at startup and return nil — the worker still short-circuits its
// drain loop, the user just won't get a Telegram nudge.
func newAuthAlerter(cfg *config.Config, db *store.Store, logger *slog.Logger) func(reason string) error {
	if strings.TrimSpace(cfg.BotToken) == "" || len(cfg.AllowedTGUserIDs) == 0 {
		logger.Warn("auth_alert_disabled",
			"reason", "bot_token or allowed_tg_user_ids not set in config; user will not be notified on OAuth failure")
		return nil
	}
	chatID := cfg.AllowedTGUserIDs[0]
	bot, err := tg.New(cfg.BotToken, chatID, 0)
	if err != nil {
		logger.Warn("auth_alert_disabled", "reason", "tg bot init failed", "err", err)
		return nil
	}
	logger.Info("auth_alert_enabled", "chat_id", chatID)
	return func(reason string) error {
		queued, _ := db.CountPendingEvents()
		text := fmt.Sprintf(
			"⚠️ admiral OAuth has stopped working: %s\n\nRun `admiral-oauth` to re-authorize. %d webhook event(s) queued waiting.",
			reason, queued)
		_, sendErr := bot.Send(chatID, text)
		return sendErr
	}
}

// seedRepos writes repos from config into the SQLite store only when the DB
// repos table is empty (DB takes priority over config once repos have been
// stored, to avoid overwriting user changes made via future admin APIs).
// Every seeded repo must pass validateGhUser (its gh_user is logged in and
// can push to origin); any failure aborts the seed before a row is written.
func seedRepos(db *store.Store, apCfg *config.Autopilot, validateGhUser func(ctx context.Context, ghUser, repoDir string) error, logger *slog.Logger) error {
	existing, err := db.ListRepos()
	if err != nil {
		return fmt.Errorf("list repos: %w", err)
	}
	if len(existing) > 0 {
		return nil // DB already has repos — don't overwrite
	}
	if len(apCfg.Repos) == 0 {
		return nil // nothing to seed (validation already enforces non-empty)
	}

	for _, r := range apCfg.Repos {
		if err := validateGhUser(context.Background(), r.GhUser, r.RepoDir); err != nil {
			return fmt.Errorf("repo %s (%s): gh_user %q: %w", r.ProjectName, r.ProjectID, r.GhUser, err)
		}
	}

	logger.Info("repos_seeding_from_config", "count", len(apCfg.Repos))
	for _, r := range apCfg.Repos {
		repo := store.Repo{
			ProjectID:   r.ProjectID,
			ProjectName: r.ProjectName,
			RepoDir:     r.RepoDir,
			BaseBranch:  r.BaseBranch,
			Enabled:     true,
			VerifyCmd:   r.VerifyCmd,
			GhUser:      r.GhUser,
		}
		if err := db.UpsertRepo(repo); err != nil {
			return fmt.Errorf("upsert repo %s: %w", r.ProjectID, err)
		}
	}
	return nil
}

// warnReposMissingVerifyCmd emits a one-shot WARN per repo whose verify_cmd
// is empty. L2 verify falls back to diff-only LLM judgment for these repos —
// build / compile errors will not be caught by admiral's autonomous loop on
// them until the operator configures a verify command (e.g. "swift build",
// "go test ./..."). Called once at boot after repos are loaded.
func warnReposMissingVerifyCmd(db *store.Store, logger *slog.Logger) {
	repos, err := db.ListRepos()
	if err != nil {
		logger.Warn("verify_cmd_boot_check_list_failed", "err", err)
		return
	}
	for _, r := range repos {
		if strings.TrimSpace(r.VerifyCmd) == "" {
			logger.Warn("verify_cmd_unconfigured",
				"project_id", r.ProjectID,
				"project_name", r.ProjectName,
				"hint", "L2 verify will judge from diff text only; build/compile errors will not be detected for this repo. Set autopilot.repos[].verify_cmd to enable the hard gate.")
		}
	}
}

// warnReposMissingGhUser emits a boot-time WARN per repo with no gh_user —
// typically rows that predate migration0024. autopilot.repos[].gh_user in
// config only seeds an empty repos table, so these rows must be updated via
// the admin API.
func warnReposMissingGhUser(db *store.Store, logger *slog.Logger) {
	repos, err := db.ListRepos()
	if err != nil {
		logger.Warn("gh_user_boot_check_list_failed", "err", err)
		return
	}
	for _, r := range repos {
		if strings.TrimSpace(r.GhUser) == "" {
			logger.Warn("gh_user_unconfigured",
				"project_id", r.ProjectID,
				"project_name", r.ProjectName,
				"hint", `no gh account configured for this repo. Set it with PATCH /admin/repos/<project_id> {"gh_user":"<account from gh auth status>"}; config gh_user only applies when the repos table is empty.`)
		}
	}
}

// warnBotIdentityUnset emits a single boot-time WARN when autopilot.bot_identity
// is not configured. Without it, every commit admiral pushes inherits whatever
// `user.name` / `user.email` the runtime user's git config carries — typically
// the operator's own identity, making admiral-authored commits indistinguishable
// from human ones (#162). Admiral still functions; this is purely an attribution
// nudge.
func warnBotIdentityUnset(cfg *config.Autopilot, logger *slog.Logger) {
	if cfg.BotIdentity.IsSet() {
		return
	}
	logger.Warn("bot_identity_unconfigured",
		"hint", "admiral commits will inherit the runtime user's git config (likely the operator's identity). Set autopilot.bot_identity.{name,email} to attribute commits to a dedicated bot.")
}

// newDailyReportSender returns the function the daily report component
// calls with its Telegram summary. The config gate is here (not in the
// component): report_daily_enabled off, or no Telegram credentials, means
// a nil sender and the component stays dormant.
func newDailyReportSender(cfg *config.Config, logger *slog.Logger) func(string) error {
	if !cfg.Autopilot.DailyReportEnabled || strings.TrimSpace(cfg.BotToken) == "" || len(cfg.AllowedTGUserIDs) == 0 {
		logger.Info("daily_report_disabled",
			"reason", "report_daily_enabled off, or telegram bot_token / allowed_tg_user_ids unset")
		return nil
	}
	chatID := cfg.AllowedTGUserIDs[0]
	bot, err := tg.New(cfg.BotToken, chatID, 0)
	if err != nil {
		logger.Warn("daily_report_tg_init_failed", "err", err)
		return nil
	}
	return func(text string) error {
		return bot.SendWithRetry(context.Background(), chatID, text)
	}
}
