// Package autopilot is the orchestrator: pick up a Linear
// AgentSessionEvent, create a worktree, run `claude -p`, ensure a PR was
// opened, post agent activities back into the Linear agent thread.
//
// Concurrency model (post-GEO-50 + GEO-51):
//
//   - Per-issue: strictly serial. The dispatch state machine on the live
//     admiral_tasks row rejects /rerun and /fix when a prior run is still
//     in flight (RECEIVED / EXECUTING).
//   - Cross-issue: bounded parallelism via the runSlots semaphore. The
//     ceiling is autopilot.max_concurrent_runs (default 3, override via
//     ADMIRAL_MAX_CONCURRENT_RUNS env). When the ceiling is full the
//     spawn goroutine blocks on acquire — events are not rejected; they
//     wait in a goroutine each.
//   - Webhook → run handoff: worker.drain claims one events_inbox row at
//     a time, calls HandleAgentEvent (which spawns and returns), then
//     claims the next. The semaphore inside the run goroutines does the
//     real backpressure.
package autopilot

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/georgehuang/admiral/internal/claudeclient"
	"github.com/georgehuang/admiral/internal/config"
	ghpkg "github.com/georgehuang/admiral/internal/github"
	"github.com/georgehuang/admiral/internal/linear"
	"github.com/georgehuang/admiral/internal/store"
	"github.com/google/uuid"
)

// storeInterface abstracts the store methods used by the orchestrator.
//
// admiral_tasks methods (PR-B-v2 source of truth for issue-level state):
//
//	GetAdmiralTaskByIssue, ClaimAdmiralTask, UpdateAdmiralTask,
//	MoveAdmiralTaskToHistoryAndClaimNew
//
// autopilot_jobs methods are kept for the audit-log dual-write in
// flow.execute and for legacy queries; PR-C will drop the unused ones.
type storeInterface interface {
	AnyAutopilotJobActive() (bool, string, error)
	GetLastAutopilotJob() (*store.AutopilotJob, error)
	GetAutopilotJob(sessionID string) (*store.AutopilotJob, error)
	UpdateAutopilotJob(sessionID string, fn func(*store.AutopilotJob)) error
	ClaimAutopilotJob(sessionID, issueID, identifier string) (bool, error)
	GetLatestDoneJobByIssue(issueID string) (*store.AutopilotJob, error)
	GetLatestTimedOutJobByIssue(issueID string) (*store.AutopilotJob, error)
	FindActiveJobByIssue(issueID, excludeSessionID string) (*store.AutopilotJob, error)
	GetRepoByProjectID(projectID string) (*store.Repo, error)
	ListJobsByIssueAndStates(issueID string, states []string) ([]store.AutopilotJob, error)
	HasAnyAutopilotJobForIssue(issueID string) (bool, error)

	GetAdmiralTaskByIssue(issueID string) (*store.AdmiralTask, error)
	// KVGet / KVSet back the CI-watch stop markers (ci_watch_stop:<pr_url>)
	// and per-PR report dedup (ci_watch_report:<pr_url>) — sqlite-backed,
	// so both survive daemon restarts.
	KVGet(key string) (string, error)
	KVSet(key, value string) error
	// Shutdown/reconcile: mark rows interrupted and enumerate in-flight rows
	// so the reconciler can spot ones no live run owns.
	MarkInterruptedTasks(reason string) (int, error)
	MarkTaskInterrupted(issueID string, attemptN int, reason string) (bool, error)
	ListRecoverableTasks() ([]store.AdmiralTask, error)
	ListWatchableCITasks() ([]store.AdmiralTask, error)
	DailyReportStats(since time.Time) (*store.DailyReportStats, error)
	IncrementAutoResumeCount(issueID string, attemptN int) (int, error)
	ResetAutoResumeCount(issueID string)
	ClearPendingQuestion(issueID string)
	RefundAutoResumeCount(issueID string)
	ResetTaskVerificationRound(parentIssueID string) error
	ResetProductVerificationRound(projectID string) error
	MarkTaskUnrecoverable(issueID, reason string) error
	GetAdmiralTaskByPRURL(prURL string) (*store.AdmiralTask, error)
	ClaimAdmiralTask(issueID, identifier, lastEventSessionID string) (bool, error)
	UpdateAdmiralTask(issueID string, fn func(*store.AdmiralTask)) error
	MoveAdmiralTaskToHistoryAndClaimNew(issueID, reason, identifier, lastEventSessionID string) (int, error)
	SetAdmiralTaskBlocked(issueID, blockerIDs string) error
	GetBlockedAdmiralTasks() ([]store.BlockedTask, error)
	TransitionBlockedToReceived(issueID string) (bool, error)

	InsertPendingQuestion(q store.PendingQuestion) error
	GetOpenPendingQuestionByIssue(issueID string) (*store.PendingQuestion, error)
	GetPendingQuestionByID(id string) (*store.PendingQuestion, error)
	AnswerPendingQuestion(id, answer string) error
	CancelOpenPendingQuestionsForIssue(issueID string) error
	SetAdmiralTaskAwaitingInput(issueID, pendingQuestionID string) error
	TransitionAwaitingInputToExecuting(issueID string) (bool, error)

	// task_verifications: the autonomous L2 verification loop (C4).
	GetTaskVerification(parentIssueID string) (*store.TaskVerification, error)
	BumpTaskVerificationRound(parentIssueID string) (*store.TaskVerification, error)
	SetTaskVerificationStatus(parentIssueID, status string) error
	SetTaskVerificationSummary(parentIssueID, summary string) error

	// EnqueueEventWithSource is the queue write the verify-cascade hop
	// uses: when applyVerifyVerdict closes a parent, the same helper the
	// discoverer uses for leaf merges fires a verify event for the next
	// level up (when one exists and its siblings are all completed). See
	// internal/cascade.
	EnqueueEventWithSource(source, webhookID, action, sessionID, issueID, payloadJSON, commentID string) (bool, error)

	// product_verifications: the autonomous product-level verification loop.
	GetProductVerification(projectID string) (*store.ProductVerification, error)
	BumpProductVerificationRound(projectID string) (*store.ProductVerification, error)
	SetProductVerificationStatus(projectID, status string) error

	// /reset command (PR-B): cascade-delete a task's per-issue + verify rows.
	ResetIssueRows(issueID string) error
	DeleteTaskVerification(parentIssueID string) error
}

// linearClientInterface abstracts the linear client methods used by the orchestrator.
type linearClientInterface interface {
	PostAgentActivity(ctx context.Context, sessionID string, a linear.AgentActivity) error
	GetIssue(ctx context.Context, id string) (*linear.Issue, error)
	GetWorkflowStates(ctx context.Context, teamID string) ([]linear.WorkflowState, error)
	IssueUpdate(ctx context.Context, issueID, stateID string) error
	GetIssueBlockers(ctx context.Context, issueID string) ([]linear.IssueBlocker, error)
	// GetIssueDelegate backs the stale-session recovery path: when a
	// mention/prompted arrives for an issue with no live task, the delegate
	// check decides whether the delegation stands (delegate == bot) or the
	// "assign first" rejection applies.
	GetIssueDelegate(ctx context.Context, issueID string) (string, error)

	// Verify loop (C4): enumerate a task's sub-issues, file follow-up gaps
	// as sub-issues, and escalate to a human via a parent-issue comment.
	// GetParentID is the cascade walk hop: when a parent's own verify
	// passes, we check whether ITS parent's siblings are all completed.
	GetParentID(ctx context.Context, childID string) (string, error)
	GetSubIssues(ctx context.Context, parentID string) ([]linear.SubIssue, error)
	IssueCreate(ctx context.Context, in linear.IssueCreateInput) (*linear.Issue, error)
	GetTeamLabelID(ctx context.Context, teamID, name string) (string, error)
	CreateComment(ctx context.Context, issueID, body string) error

	// /reset command (PR-B): drop the require_label from a sub-issue and
	// clear its assignee so the discoverer can re-pick it after re-activation.
	RemoveIssueLabel(ctx context.Context, issueID, labelID string) error
	UnassignIssue(ctx context.Context, issueID string) error

	// Product-level verify: enumerate a project's top-level "feature" issues
	// and resolve its team for filing gap features.
	ListProjectTopLevelIssues(ctx context.Context, projectID string) ([]linear.Issue, error)
	GetProjectTeamID(ctx context.Context, projectID string) (string, error)
}

type Orchestrator struct {
	cfg    *config.Autopilot
	lc     linearClientInterface
	db     storeInterface
	gh     ghProbe
	logger *slog.Logger

	// botUserID is admiral's own Linear user uuid, resolved at boot via
	// discoverer.ResolveAdmiralUserID (config override → KV cache → viewer).
	// Empty disables the stale-session delegate check (fail-closed: the
	// "assign first" rejection applies everywhere).
	botUserID string

	// accounts resolves a repo's registered gh account (repos.gh_user) to a
	// token. Tokens are read from the gh keyring on every call and never
	// cached, so admiral always acts as the account the repo registered —
	// never as whichever account happens to be active on the host.
	accounts *ghpkg.Accounts

	// rootCtx is the parent of every long-running run's context. main sets
	// it to the signal context, so SIGTERM cancels in-flight runs (and the
	// claude children they spawned) instead of letting process exit orphan
	// them. Defaults to Background for tests and direct construction.
	rootCtx context.Context

	// resumeOrphanRun hands an orphaned row to the resume flow. Defaults to
	// runResume; tests inject a stub so a sweep does not spawn claude.
	resumeOrphanRun func(ev linear.AgentEvent, task *store.AdmiralTask)

	// runsActive counts in-flight run goroutines so Shutdown can wait for
	// them. A counter + cond instead of sync.WaitGroup: a worker can still
	// dispatch a run while Shutdown waits, and Add racing Wait is undefined
	// behaviour (it panics). The counter tolerates a late arrival — the
	// wait re-checks until it reaches zero or the deadline passes.
	runsMu     sync.Mutex
	runsActive int
	runsCond   *sync.Cond

	// inFlight records the ids of runs executing in THIS process, so the
	// reconciler can tell a live run from a row orphaned by a crash.
	inFlightMu sync.Mutex
	inFlight   map[string]int

	// runSlots gates how many `claude -p` runs can be live concurrently
	// across all issues (GEO-51). Acquired in runWithAttempt and runFix,
	// released on return. Capacity = cfg.MaxConcurrentRuns (default 3).
	// A buffered chan struct{} is the idiomatic Go counted-semaphore.
	runSlots chan struct{}

	// prFixLocks serializes the runPRFix callers (review feedback, CI fix
	// rounds) per branch: two fix rounds in one task worktree concurrently
	// would interleave `git reset --hard` / `git clean -fd` with the other
	// round's in-flight claude edits, or trip git's index.lock. Keyed by
	// branch (one branch = one worktree = one PR).
	//
	// Entries are never deleted — the map grows by one small mutex per
	// branch ever fix-rounded, i.e. per issue per rerun attempt. That is
	// bounded by the issue tracker's lifetime output (~thousands of tiny
	// entries over months), not by traffic; revisit only if that ever
	// stops holding.
	prFixLocksMu sync.Mutex
	prFixLocks   map[string]*sync.Mutex

	// workflowStatesByTeam caches workflow states per team, keyed by teamID.
	workflowStatesByTeam map[string][]linear.WorkflowState
	workflowStatesMu     sync.Mutex

	// ciWatcher polls GitHub check runs after a PR is opened and reports
	// results back into the Linear thread (GEO-54). Interface so the watch
	// reconciler's tests can fake watch state.
	ciWatcher ciWatcherInterface

	// blockerWatcher polls BLOCKED tasks and re-queues them once all their
	// Linear blocked_by relations are resolved.
	blockerWatcher *BlockerWatcher

	// replier is the semantic reply layer for Linear AgentSession threads.
	replier *agentSessionReplier

	// prClientFor builds the outbound GitHub PR client for a repo. The
	// default authenticates as the repo's registered gh account; tests
	// inject a fake.
	prClientFor func(ctx context.Context, repo *store.Repo) (ghpkg.PRClient, error)

	// dbPath is the absolute path to the SQLite file. Passed as
	// ADMIRAL_DB_PATH to the admiral-mcp-ask subprocess.
	dbPath string

	// verifyLabel / verifyStateTypes are the discoverer's pickup gates,
	// plumbed in via SetVerifyPickupRules so follow-up sub-issues the verify
	// loop files are auto-picked and re-shipped (single source of truth with
	// the discoverer — no drift). Empty verifyLabel means no label is set.
	verifyLabel      string
	verifyStateTypes []string

	// verifyRunner runs the headless verify judge. Defaults to
	// runClaudeForVerify; tests inject a stub so the guard/apply logic is
	// exercised without spawning a real claude process. env is the child
	// environment the judge runs under — it carries the repo's gh account.
	verifyRunner func(ctx context.Context, repoDir, prompt string, env []string) (string, error)

	// productVerifyRunner runs the headless product-level verify judge. Same
	// read-only signature as verifyRunner (defaults to runClaudeForVerify); a
	// separate field lets tests stub product verify independently of L2.
	productVerifyRunner func(ctx context.Context, repoDir, prompt string, env []string) (string, error)
}

// SetVerifyPickupRules wires the discoverer's pickup gates (require_label +
// state_types) into the orchestrator so the verify loop's follow-up
// sub-issues are created in a pickable state with the right label. Called
// once from main after New. The orchestrator only holds *config.Autopilot,
// so these cross-component values are injected rather than read from cfg.
func (o *Orchestrator) SetVerifyPickupRules(label string, stateTypes []string) {
	o.verifyLabel = label
	o.verifyStateTypes = stateTypes
}

// SetBotUserID wires the boot-resolved admiral Linear user uuid used by the
// stale-session delegate check in dispatch. Empty (unresolved) keeps the
// check disabled — fail-closed.
func (o *Orchestrator) SetBotUserID(id string) {
	o.botUserID = id
}

// staleSessionTrigger folds a prompted event's UserMessage into
// PromptContext: buildPrompt reads only PromptContext, so without the fold
// the user's thread reply never reaches the run prompt and the fresh run
// starts "(assigned, no explicit prompt)" — silently ignoring exactly the
// instruction the user retried with. Everything else passes through.
func staleSessionTrigger(ev linear.AgentEvent) linear.AgentEvent {
	if ev.PromptContext == "" && ev.UserMessage != "" {
		ev.PromptContext = ev.UserMessage
	}
	return ev
}

func New(cfg *config.Autopilot, lc *linear.Client, db *store.Store, logger *slog.Logger) *Orchestrator {
	slots := cfg.MaxConcurrentRuns
	if slots <= 0 {
		// Defensive: config defaulting normally pins this to 3, but if a
		// caller constructs Autopilot{} directly we still want a sane cap.
		slots = 3
	}
	// Callers built from a config load always have CIFixMaxRounds non-nil
	// (defaults applied); a directly-constructed Autopilot{} falls back to
	// the same default here.
	ciFixMaxRounds := config.DefaultCIFixMaxRounds
	if cfg.CIFixMaxRounds != nil {
		ciFixMaxRounds = *cfg.CIFixMaxRounds
	}
	o := &Orchestrator{
		cfg:      cfg,
		lc:       lc,
		db:       db,
		dbPath:   db.Path,
		gh:       newGhCLIProbe(cfg.GhBin),
		logger:   logger,
		accounts: ghpkg.NewAccounts(cfg.GhBin),
		runSlots: make(chan struct{}, slots),
		ciWatcher: newCIWatcher(lc, db, logger, cfg.GhBin,
			cfg.CIWatchPollInterval, cfg.CIWatchTimeout, ciFixMaxRounds),
		replier:  NewAgentSessionReplier(lc),
		rootCtx:  context.Background(),
		inFlight: make(map[string]int),
	}
	o.prFixLocks = make(map[string]*sync.Mutex)
	o.resumeOrphanRun = o.runResume
	o.prClientFor = o.githubClientFor
	// The CI watcher's automatic fix rounds reuse the review path's fix
	// machinery (claude + build gate + push on the PR's branch).
	o.ciWatcher.SetFixRound(o.runCIFixRound)
	o.verifyRunner = func(ctx context.Context, repoDir, prompt string, env []string) (string, error) {
		return runClaudeForVerify(ctx, o.cfg.ClaudeBin, o.cfg.MaxRunSeconds, repoDir, prompt, env, o.logger)
	}
	o.productVerifyRunner = func(ctx context.Context, repoDir, prompt string, env []string) (string, error) {
		return runClaudeForVerify(ctx, o.cfg.ClaudeBin, o.cfg.MaxRunSeconds, repoDir, prompt, env, o.logger)
	}
	o.blockerWatcher = newBlockerWatcher(o, cfg.BlockerPollInterval)
	// Ensure job_streams_dir exists on startup.
	if err := os.MkdirAll(cfg.JobStreamsDir, 0o755); err != nil {
		logger.Warn("job_streams_dir_mkdir", "dir", cfg.JobStreamsDir, "err", err)
	}
	return o
}

// githubClientFor builds a GitHub client that authenticates as the repo's
// registered gh account (repos.gh_user). The token is read from the gh
// keyring on every call and never cached, so a re-login takes effect without
// restarting admiral. A repo with no registered account is refused rather
// than falling back to the host's active gh identity.
func (o *Orchestrator) githubClientFor(ctx context.Context, repo *store.Repo) (ghpkg.PRClient, error) {
	if repo == nil {
		return nil, fmt.Errorf("no repo configured")
	}
	ghUser := strings.TrimSpace(repo.GhUser)
	if ghUser == "" {
		return nil, errGhUserUnset(repo.ProjectID)
	}
	tok, err := o.accounts.Token(ctx, ghUser)
	if err != nil {
		return nil, fmt.Errorf("resolve gh account %q for project %s: %w", ghUser, repo.ProjectID, err)
	}
	// Same binary the token was resolved with: gh_bin may point off PATH.
	return ghpkg.NewClientWithBin(o.cfg.GhBin, tok), nil
}

// ghEnvForIssue resolves the gh account registered for the repo of the
// issue's Linear project and returns the environment gh commands must run
// under. Used by the flows that shell out to gh without a PR (the reset
// flow). Fails when the repo has no account registered.
func (o *Orchestrator) ghEnvForIssue(ctx context.Context, issueID string) ([]string, error) {
	issue, err := o.lc.GetIssue(ctx, issueID)
	if err != nil {
		return nil, fmt.Errorf("get issue: %w", err)
	}
	return o.ghEnvForProject(ctx, issue.ProjectID)
}

// ghEnvForProject is ghEnvForIssue keyed by Linear project id.
func (o *Orchestrator) ghEnvForProject(ctx context.Context, projectID string) ([]string, error) {
	repo, err := o.db.GetRepoByProjectID(projectID)
	if err != nil {
		return nil, fmt.Errorf("get repo for project %s: %w", projectID, err)
	}
	if repo == nil {
		return nil, fmt.Errorf("no repo configured for project %s", projectID)
	}
	ghUser := strings.TrimSpace(repo.GhUser)
	if ghUser == "" {
		return nil, errGhUserUnset(projectID)
	}
	return o.accounts.EnvFor(ctx, ghUser)
}

// SetRootContext makes ctx the parent of every run this orchestrator
// starts. main passes its signal context, so a SIGTERM cancels in-flight
// runs — killing their claude children via exec.CommandContext — instead of
// leaving orphans behind when the process exits.
func (o *Orchestrator) SetRootContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	o.rootCtx = ctx
}

// baseCtx is rootCtx with a nil-safe fallback: tests and directly
// constructed orchestrators have no root context, and a nil parent panics
// inside context.WithTimeout.
func (o *Orchestrator) baseCtx() context.Context {
	if o.rootCtx == nil {
		return context.Background()
	}
	return o.rootCtx
}

// beginRun marks a run as in flight for this process and returns the
// matching end func. Every long-running goroutine starts with
//
//	defer o.beginRun(issueID)()
//
// so Shutdown can wait for it and the reconciler can distinguish a live run
// from an orphaned row. An empty issueID tracks the goroutine only (verify /
// product-verify runs have no admiral_tasks row).
func (o *Orchestrator) beginRun(issueID string) func() {
	o.runsMu.Lock()
	cond := o.runCond() // built under runsMu; see its doc
	o.runsActive++
	o.runsMu.Unlock()

	if issueID != "" {
		o.inFlightMu.Lock()
		if o.inFlight == nil {
			o.inFlight = make(map[string]int)
		}
		// Refcount, not a set: a DONE task can have a review/CI fix round
		// running while a /rerun starts a second run for the same issue, and
		// the first one finishing must not make the second look orphaned.
		o.inFlight[issueID]++
		o.inFlightMu.Unlock()
	}
	return func() {
		if issueID != "" {
			o.inFlightMu.Lock()
			if n := o.inFlight[issueID]; n <= 1 {
				delete(o.inFlight, issueID)
			} else {
				o.inFlight[issueID] = n - 1
			}
			o.inFlightMu.Unlock()
		}
		o.runsMu.Lock()
		o.runsActive--
		cond.Broadcast()
		o.runsMu.Unlock()
	}
}

// RunInFlight reports whether this process currently has a run for issueID.
func (o *Orchestrator) RunInFlight(issueID string) bool {
	o.inFlightMu.Lock()
	defer o.inFlightMu.Unlock()
	return o.inFlight[issueID] > 0
}

// runCond lazily builds the shutdown condition variable, so orchestrators
// built as struct literals (tests) need no extra setup. Callers hold runsMu.
func (o *Orchestrator) runCond() *sync.Cond {
	if o.runsCond == nil {
		o.runsCond = sync.NewCond(&o.runsMu)
	}
	return o.runsCond
}

// Shutdown waits up to timeout for in-flight runs to unwind, then marks every
// admiral_tasks row still in RECEIVED/EXECUTING as interrupted so the next
// boot can resume it.
//
// The caller must have cancelled the root context first — main passes its
// signal context to SetRootContext, so SIGTERM already cancelled the runs;
// this only waits for them and records what did not finish. Waiting matters
// because a run's own terminal write (FAILED / TIMED_OUT / DONE) is more
// accurate than the blanket "interrupted" stamp, and a run that is still
// holding a worktree would otherwise be racing the next process.
func (o *Orchestrator) Shutdown(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		o.runsMu.Lock()
		cond := o.runCond()
		for o.runsActive > 0 {
			cond.Wait()
		}
		o.runsMu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		o.logger.Info("shutdown_runs_drained")
	case <-time.After(timeout):
		o.logger.Warn("shutdown_runs_still_running", "timeout", timeout)
	}

	n, err := o.db.MarkInterruptedTasks(store.InterruptedByShutdown)
	if err != nil {
		o.logger.Error("shutdown_mark_interrupted_failed", "err", err)
		return
	}
	if n > 0 {
		o.logger.Info("shutdown_marked_interrupted", "rows", n)
	}
}

// acquireRunSlot blocks until a slot is available in the runSlots
// semaphore. Returns a release func the caller must invoke (typically
// via defer) when the run finishes — even on error or panic.
//
// A nil runSlots (e.g. tests that construct Orchestrator directly
// instead of via New) skips the bound and returns a no-op release.
// Production always has a bounded chan.
func (o *Orchestrator) acquireRunSlot() func() {
	if o.runSlots == nil {
		return func() {}
	}
	o.runSlots <- struct{}{}
	return func() { <-o.runSlots }
}

// stateIDByType returns the workflow state ID for the given type in the given
// team. It uses an in-memory cache;首次调用会从Linear拉取.
func (o *Orchestrator) stateIDByType(ctx context.Context, teamID, stateType string) (string, error) {
	o.workflowStatesMu.Lock()
	states, ok := o.workflowStatesByTeam[teamID]
	if !ok {
		var err error
		states, err = o.lc.GetWorkflowStates(ctx, teamID)
		if err != nil {
			o.workflowStatesMu.Unlock()
			return "", fmt.Errorf("get_workflow_states: %w", err)
		}
		if o.workflowStatesByTeam == nil {
			o.workflowStatesByTeam = make(map[string][]linear.WorkflowState)
		}
		o.workflowStatesByTeam[teamID] = states
	}
	o.workflowStatesMu.Unlock()

	var bestID string
	var bestPos float64 = -1
	for _, s := range states {
		if s.Type == stateType {
			if bestPos < 0 || s.Position < bestPos {
				bestPos = s.Position
				bestID = s.ID
			}
		}
	}
	return bestID, nil
}

// HandleAgentEvent is wired up as the linear.AgentHandler. Returns quickly:
// the actual run happens on a background goroutine.
func (o *Orchestrator) HandleAgentEvent(ev linear.AgentEvent) {
	if ev.Action != linear.ActionCreated && ev.Action != linear.ActionPrompted {
		o.logger.Warn("autopilot_unknown_action", "action", ev.Action)
		return
	}
	o.dispatch(ev)
}

// dispatch is the unified entry point per the GEO-50 model. admiral
// treats each Linear issue as a single task: at most one live row per
// issue. Events on the issue either initiate the task (first-time
// assign) or send a /command to it; everything else is rejected without
// modifying state. The two-path handleCreated/handlePrompted split is
// gone — same rules apply to both.
//
// PR-B-v2: admiral_tasks is now the source of truth. The live task row
// for an issue (if any) drives all dispatch decisions including
// state-aware /rerun. autopilot_jobs is still written by flow.execute
// as audit log; PR-C drops that write.
//
// Also gone: GEO-38's auto-resume on follow-up @mention, GEO-37's
// timed-out auto-resume. Both behaviors are subsumed by explicit
// /rerun (start fresh) or /fix (resume current PR; coming in GEO-49).
// admiral no longer guesses what the user meant — they say it.
func (o *Orchestrator) dispatch(ev linear.AgentEvent) {
	text := ev.PromptContext
	// A created event is an @mention when Linear set sourceCommentId, or when
	// the bundle's <user-request> starts with an @handle: Linear omits
	// sourceCommentId on some mention-created sessions.
	isMention, unparsed := false, false
	if ev.Action == linear.ActionCreated {
		req, mentioned, err := parseUserRequest(text)
		switch {
		case err == nil:
			text, isMention = req, mentioned
		case errors.Is(err, errUserRequestUnparsed):
			o.logger.Warn("user_request_unparsed",
				"session", ev.SessionID, "issue", ev.IssueIdentifier,
				"hint", "PromptContext has a <user-request> envelope admiral could not locate; Linear's format may have changed")
			// Fail closed: treated as a delegate this would start a run.
			text, isMention, unparsed = "", true, true
		}
		isMention = isMention || ev.SourceCommentID != ""
	}
	if text == "" && ev.Action == linear.ActionPrompted {
		// Strip a leading @handle only in front of a /command (or when nothing
		// follows it): a thread reply like "@alice owns it" is an answer and
		// must stay whole.
		text = ev.UserMessage
		if stripped := stripLeadingHandle(text); stripped == "" || strings.HasPrefix(stripped, "/") {
			text = stripped
		}
	}

	o.logger.Info("dispatch",
		"session", ev.SessionID,
		"issue", ev.IssueIdentifier,
		"action", ev.Action,
		"text_preview", truncate(text, 100),
	)

	if ev.IssueID == "" {
		o.logger.Warn("dispatch_skip_no_issue_id", "session", ev.SessionID)
		return
	}

	// Delegate vs @mention: a created event that is not a mention (see
	// isMention above) is a delegate (assign-to-agent). A mention is parsed
	// as a command on a live task, or rejected as "assign first" if there's
	// no live task yet.
	isDelegate := ev.Action == linear.ActionCreated && !isMention

	// /reset is a parent-level command: it resets a whole task (parent + all
	// sub-issues), and the parent issue usually has no admiral_tasks row of its
	// own. Intercept it here, before the task==nil gate below would reject a
	// command on a row-less parent. A genuine delegate/assign is never /reset.
	//
	// This fires for any @mention whose first token is /reset, including on a
	// sub-issue (where it'll report "no sub-issues") or an AWAITING_INPUT task
	// (where a reply literally starting with /reset is treated as the command,
	// not the answer). Both are acceptable: /reset is always a command, and
	// mentioning it anywhere but the parent task is a no-op-with-explanation.
	if !isDelegate {
		if name, remainder, ok := parseMentionCommand(text); ok && name == "reset" {
			o.dispatchReset(ev, remainder)
			return
		}
	}

	task, err := o.db.GetAdmiralTaskByIssue(ev.IssueID)
	if err != nil {
		o.logger.Error("dispatch_lookup_failed", "err", err, "issue", ev.IssueID)
		return
	}

	if task == nil {
		// First-time event for this issue.
		if isDelegate {
			o.dispatchFreshAssign(ev)
			return
		}
		// Stale-session recovery: Linear does not open a new AgentSession
		// when an issue with an existing (errored) session is re-delegated,
		// and errored sessions have no UI close — so the only events that
		// ever arrive are mentions/prompted retries, which the delegate-only
		// rule above would reject forever. If the issue is delegated to
		// admiral itself, the delegation stands; treat the event as the
		// missing fresh assign. Everything else (lookup error, empty or
		// foreign delegate, unresolved bot id) fails closed to the
		// rejection below.
		// Explicit /commands are not deadlock escape hatches: /status or
		// /help on a task-less issue must not spin up a full claude run.
		// /reset was already intercepted above; any other command keeps the
		// pre-existing rejection behavior. stripLeadingHandle covers raw
		// (pre-envelope) payloads where "@admiral /status" still carries the
		// handle; envelope-extracted text has none.
		_, _, isCommand := parseMentionCommand(stripLeadingHandle(text))
		if o.botUserID != "" && !isCommand {
			// 15s covers the client's transient retry budget (sleeps of
			// 1+2+4s) with headroom; the round-trip sits on the synchronous
			// rejection path of every stray task-less mention, so the 30s
			// sibling budgets (parkIfBlocked) are more than it needs.
			dctx, dcancel := context.WithTimeout(o.baseCtx(), 15*time.Second)
			delegateID, derr := o.lc.GetIssueDelegate(dctx, ev.IssueID)
			dcancel()
			switch {
			case derr != nil:
				o.logger.Warn("dispatch_delegate_lookup_failed",
					"session", ev.SessionID, "issue", ev.IssueIdentifier, "err", derr)
			case delegateID == o.botUserID:
				if unparsed {
					o.logger.Warn("dispatch_stale_session_unparsed_envelope",
						"session", ev.SessionID, "issue", ev.IssueIdentifier,
						"hint", "PromptContext envelope failed to parse; starting the delegated task with the raw bundle — check for Linear format drift")
				}
				o.logger.Info("dispatch_stale_session_fresh_assign",
					"session", ev.SessionID, "issue", ev.IssueIdentifier,
					"action", ev.Action)
				o.dispatchFreshAssign(staleSessionTrigger(ev))
				return
			default:
				// Distinguish a config-typo / stale-cache bot id from a
				// genuinely foreign delegate — both reject, but only one
				// is an operator problem.
				o.logger.Info("dispatch_stale_session_delegate_mismatch",
					"session", ev.SessionID, "issue", ev.IssueIdentifier,
					"delegate", delegateID, "bot", o.botUserID)
			}
		}
		o.logger.Info("dispatch_reject_no_task",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		if unparsed {
			o.postRejection(ev.SessionID, userRequestUnparsedHelp)
			return
		}
		o.postRejection(ev.SessionID, assignFirstHelp)
		return
	}

	// Live task exists. Update last_event_session_id so future replies
	// land on the current Linear session even if the user opened a new
	// AgentSession for this comment.
	if task.LastEventSessionID != ev.SessionID {
		_ = o.db.UpdateAdmiralTask(ev.IssueID, func(t *store.AdmiralTask) {
			t.LastEventSessionID = ev.SessionID
		})
	}

	if isDelegate {
		o.logger.Info("dispatch_reject_repeat_assign",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.replyRejection(ev.SessionID, task.State, repeatAssignHelp)
		return
	}

	if unparsed {
		o.replyRejection(ev.SessionID, task.State, userRequestUnparsedHelp)
		return
	}

	cmdName, remainder, ok := parseMentionCommand(text)
	if !ok {
		// A bare message (no /command) on an AWAITING_INPUT task is the
		// user's reply to the pending ask_user question. An empty one (e.g.
		// a lone @handle) is not an answer.
		if task.State == store.JobStateAwaitingInput {
			if strings.TrimSpace(text) == "" {
				o.logger.Info("dispatch_awaiting_reply_empty",
					"session", ev.SessionID, "issue", ev.IssueIdentifier)
				o.postBusyAck(ev.SessionID, awaitingReplyEmptyHelp)
				return
			}
			o.dispatchAwaitingReply(ev, task, text)
			return
		}
		o.logger.Info("dispatch_reject_bare",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.replyRejection(ev.SessionID, task.State, mentionCommandHelp)
		return
	}

	switch cmdName {
	case "rerun":
		o.dispatchRerun(ev, task, remainder)
	case "fix":
		o.dispatchFix(ev, task, remainder)
	case "resume":
		o.dispatchResume(ev, task)
	case "status", "help":
		o.handleCommand(ev, cmdName)
	default:
		o.logger.Info("autopilot_reject_unknown_command",
			"session", ev.SessionID, "issue", ev.IssueIdentifier, "command", "/"+cmdName)
		o.replyRejection(ev.SessionID, task.State, unknownCommandHelp("/"+cmdName))
	}
}

// replyRejection chooses between postRejection (ErrorActivity, terminal) and
// postBusyAck (Thought, non-terminal) based on whether the task is still in
// flight. Used by dispatch sites that may fire on either a live or terminal
// task (bare @mention, unknown /command, re-toggled delegate).
func (o *Orchestrator) replyRejection(sessionID, taskState, body string) {
	if taskInFlight(taskState) {
		o.postBusyAck(sessionID, body)
		return
	}
	o.postRejection(sessionID, body)
}

// StartBlockerWatcher starts the background loop that re-queues BLOCKED tasks
// once their Linear blocked_by relations are resolved. Call once from main.
func (o *Orchestrator) StartBlockerWatcher(ctx context.Context) {
	o.blockerWatcher.Run(ctx)
}

// ciWatcherInterface is the slice of CIWatcher the orchestrator drives. An
// interface so the watch reconciler's tests can fake watch state without
// GitHub or claude.
type ciWatcherInterface interface {
	WatchPR(ctx context.Context, prURL, repoDir, sessionID, issueID, ghUser string)
	Watching(prURL string) bool
	SetFixRound(fn func(ctx context.Context, task *store.AdmiralTask, failure string) error)
	// FetchPRState backs the reconciler's terminal-PR gate (merged → stop
	// marker without mounting; closed → skip, reopenable).
	FetchPRState(ctx context.Context, repoDir string, prNumber int, ghUser string) string
}

// ciWatchReconcileInterval bounds how long an unwatched PR can sit without
// a watcher after a daemon restart or a missed mount.
var ciWatchReconcileInterval = 5 * time.Minute

// StartCIWatchReconciler re-mounts CI watchers for admiral-owned,
// unmerged PRs that have no live watcher. Watchers mount when a PR opens;
// daemon restarts and crash windows leave their rows unwatched, and CI
// failures during those gaps were silently lost.
func (o *Orchestrator) StartCIWatchReconciler(ctx context.Context) {
	t := time.NewTicker(ciWatchReconcileInterval)
	defer t.Stop()
	o.reconcileCIWatchers() // boot: rows whose watcher died with the old process
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			o.reconcileCIWatchers()
		}
	}
}

// reconcileCIWatchers mounts watchers for tasks with an open PR and no live
// watcher. WatchPR's per-PR slot dedupes against any watcher that started
// meanwhile; rows whose issue or repo can no longer be resolved are skipped
// with a warning (stale rows from decommissioned projects). Skipped here —
// NOT left to WatchPR's duplicate handling — because a duplicate call posts
// an "already being watched" note on the caller's session thread, which for
// a stale row is the wrong thread.
func (o *Orchestrator) reconcileCIWatchers() {
	rows, err := o.db.ListWatchableCITasks()
	if err != nil {
		o.logger.Error("ci_watch_reconcile_list_failed", "err", err)
		return
	}
	for _, row := range rows {
		if o.ciWatcher == nil || o.ciWatcher.Watching(row.PRURL) {
			continue
		}
		repo, issue, ok := o.resolveRepoForRow(row)
		if !ok {
			continue
		}
		// An issue that is completed or canceled will normally never come
		// back: watching its PR (and commenting on its thread) is the
		// duplicate report loop this exists to prevent. EXCEPT for explicit
		// revivals — /rerun accepts DONE rows (attempt 2+), and the issue's
		// own state move is config-gated (update_issue_status) and
		// fire-and-forget, so a rerun of a still-Done issue must keep CI
		// reporting. Only first attempts get marked.
		if row.AttemptN <= 1 && linear.IsTerminalStateType(issue.StateType) {
			o.logger.Info("ci_watch_stop_linear_done",
				"issue", row.IssueIdentifier, "pr", row.PRURL,
				"linear_state", issue.StateName, "state_type", issue.StateType)
			if err := o.db.KVSet(ciWatchStopKey(row.PRURL), "linear_done"); err != nil {
				o.logger.Warn("ci_watch_stop_marker_failed", "pr", row.PRURL, "err", err)
			}
			continue
		}
		// The issue is live again after having been terminal — clear the
		// stale linear_done marker, or the row stays excluded forever even
		// though a /fix on the same PR would need CI watching back.
		if v, _ := o.db.KVGet(ciWatchStopKey(row.PRURL)); v == "linear_done" {
			_ = o.db.KVSet(ciWatchStopKey(row.PRURL), "")
			o.logger.Info("ci_watch_stop_cleared",
				"issue", row.IssueIdentifier, "pr", row.PRURL)
		}
		// Terminal-PR gate, same semantics as the watcher's per-iteration
		// check: a merged PR gets its stop marker right here without ever
		// mounting (this is also what marks non-auto_pick projects whose
		// DONE_MERGED is never written); a closed PR is reopenable, so it
		// skips this tick without a marker instead of mounting a watch that
		// would only log and exit.
		switch prNumber, err := extractPRNumberFromURL(row.PRURL); {
		case err != nil:
			// Unparseable URL: fall through to the mount, which fails the
			// same way and logs it.
		default:
			switch o.ciWatcher.FetchPRState(o.baseCtx(), repo.RepoDir, prNumber, strings.TrimSpace(repo.GhUser)) {
			case "MERGED":
				o.logger.Info("ci_watch_stop_pr_merged", "issue", row.IssueIdentifier, "pr", row.PRURL)
				_ = o.db.KVSet(ciWatchStopKey(row.PRURL), "merged")
				continue
			case "CLOSED":
				o.logger.Info("ci_watch_skip_pr_closed", "issue", row.IssueIdentifier, "pr", row.PRURL)
				continue
			}
		}
		o.logger.Info("ci_watch_remount",
			"issue", row.IssueIdentifier, "pr", row.PRURL, "state", row.State)
		o.ciWatcher.WatchPR(o.baseCtx(), row.PRURL, repo.RepoDir,
			row.LastEventSessionID, row.IssueID, strings.TrimSpace(repo.GhUser))
	}
}

// resolveRepoForRow resolves a watchable row's repo through its Linear
// issue's project, returning the issue alongside (callers need its workflow
// state to detect terminal issues). Shared by the CI-watch reconciler and
// the review compensator. ok=false skips the row (the warning is already
// logged).
func (o *Orchestrator) resolveRepoForRow(row store.AdmiralTask) (*store.Repo, *linear.Issue, bool) {
	issue, err := o.lc.GetIssue(o.baseCtx(), row.IssueID)
	if err != nil {
		o.logger.Warn("watch_reconcile_issue_lookup_failed",
			"issue", row.IssueIdentifier, "err", err)
		return nil, nil, false
	}
	repo, err := o.db.GetRepoByProjectID(issue.ProjectID)
	if err != nil || repo == nil || !repo.Enabled {
		o.logger.Warn("watch_reconcile_repo_unresolved",
			"issue", row.IssueIdentifier, "err", err)
		return nil, nil, false
	}
	return repo, issue, true
}

// dispatchFreshAssign claims a fresh admiral_tasks row for the issue,
// checks for unresolved Linear blocked_by relations, and either parks the
// task as BLOCKED (with an automatic re-queue via BlockerWatcher) or spawns
// the run goroutine immediately.
func (o *Orchestrator) dispatchFreshAssign(ev linear.AgentEvent) {
	fresh, err := o.db.ClaimAdmiralTask(ev.IssueID, ev.IssueIdentifier, ev.SessionID)
	if err != nil {
		o.logger.Error("claim_admiral_task_failed",
			"err", err, "issue", ev.IssueID)
		return
	}
	if !fresh {
		o.logger.Info("dispatch_race_claim_lost",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		return
	}

	if o.parkIfBlocked(ev) {
		return
	}

	go o.run(ev)
}

// parkIfBlocked checks for unresolved Linear blocked_by relations on ev's
// issue. If any exist it parks the live admiral_tasks row as BLOCKED (the
// BlockerWatcher resumes it once the blockers clear) and returns true — the
// caller must NOT spawn a run. On a Linear API error it logs and returns false
// (fail-open) so a transient hiccup does not permanently stall the task.
//
// Shared by the fresh-assign and /rerun paths so re-running an issue respects
// the same dependency gate as first dispatch. Relies on the live row already
// being claimed (fresh assign) or freshly superseded (/rerun) so
// SetAdmiralTaskBlocked targets the right attempt; the BlockerWatcher resumes
// with that row's attempt_n, preserving the rerun branch naming.
func (o *Orchestrator) parkIfBlocked(ev linear.AgentEvent) bool {
	bctx, bcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer bcancel()
	blockers, err := o.lc.GetIssueBlockers(bctx, ev.IssueID)
	if err != nil {
		o.logger.Warn("blocker_check_failed_proceeding",
			"issue", ev.IssueIdentifier, "err", err)
		return false
	}
	if len(blockers) == 0 {
		return false
	}
	o.logger.Info("dispatch_blocked",
		"issue", ev.IssueIdentifier, "blockers", blockerIdentifiers(blockers))
	if setErr := o.db.SetAdmiralTaskBlocked(ev.IssueID, blockerIDsJSON(blockers)); setErr != nil {
		o.logger.Error("set_blocked_failed", "issue", ev.IssueIdentifier, "err", setErr)
	}
	// Use Thought (non-terminal) so the AgentSession stays alive for the
	// watcher's follow-up "resuming now" post when blockers are resolved.
	o.postBlockedNotice(ev.SessionID, blockedMessage(blockers))
	return true
}

// dispatchRerun handles /rerun on an existing admiral_tasks row.
// State machine:
//
//	RECEIVED / EXECUTING (in-flight) → reject "currently processing"
//	DONE / FAILED / TIMED_OUT / CANCELLED → supersede the live row
//	  (atomic move to history + claim a fresh attempt_n+1 row), spawn
//	  a fresh run on a new branch named linear/<id>-rerun-<N>.
//
// Works for both @mention (created) and thread (prompted) triggers
// because admiral_tasks is keyed by issue_id, not by Linear's reused
// AgentSession.id. The new run gets a synthesised audit row id for
// autopilot_jobs (still SessionID-keyed for now); thread replies use
// ev.SessionID via PostAgentActivity as before.
func (o *Orchestrator) dispatchRerun(ev linear.AgentEvent, task *store.AdmiralTask, notes string) {
	switch task.State {
	case store.JobStateReceived, store.JobStateExecuting:
		o.logger.Info("dispatch_reject_rerun_currently_processing",
			"session", ev.SessionID,
			"issue", ev.IssueIdentifier,
			"prior_state", task.State,
			"attempt_n", task.AttemptN)
		// Task is in flight by definition of this case branch — Thought
		// keeps the live AgentSession alive for the running flow.
		o.postBusyAck(ev.SessionID, rerunCurrentlyProcessingHelp(ev.IssueIdentifier))
		return
	case store.JobStateBlocked:
		o.logger.Info("dispatch_reject_rerun_blocked",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		// Thought keeps the session alive; watcher will auto-resume when blockers clear.
		o.postBusyAck(ev.SessionID, "admiral is waiting for blockers to resolve. Use /status to check; will resume automatically.")
		return
	case store.JobStateAwaitingInput:
		// Cancel the open pending question so the superseded row doesn't match
		// a future reply to the new attempt.
		if err := o.db.CancelOpenPendingQuestionsForIssue(ev.IssueID); err != nil {
			o.logger.Warn("dispatch_rerun_cancel_pending_q_failed",
				"err", err, "issue", ev.IssueID)
		}
		// Fall through to the normal supersession path below.
	}

	newAttempt, err := o.db.MoveAdmiralTaskToHistoryAndClaimNew(
		ev.IssueID, "superseded_by_rerun", ev.IssueIdentifier, ev.SessionID,
	)
	if err != nil {
		o.logger.Error("rerun_supersede_failed",
			"err", err, "issue", ev.IssueID)
		o.postRejection(ev.SessionID, "Internal error processing /rerun. Try again or assign the issue manually.")
		return
	}
	o.logger.Info("dispatch_rerun_superseded",
		"session", ev.SessionID,
		"issue", ev.IssueIdentifier,
		"new_attempt_n", newAttempt,
		"prior_pr", task.PRURL)

	// A /rerun is a new attempt on the same issue: a prior CI verdict's
	// dedup marker for the old PR must not silence the new attempt's
	// report (report-only deployments especially, where the CI watcher
	// would dedup-skip a same-head red re-run). The stop marker is kept —
	// merged stays merged regardless of attempts.
	if task.PRURL != "" {
		_ = o.db.KVSet(ciWatchReportKey(task.PRURL), "")
	}

	// Fold rerun notes into PromptContext so the fresh claude run sees
	// what the user actually wants this time.
	rerunEv := ev
	if notes != "" {
		rerunEv.PromptContext = notes
	} else {
		rerunEv.PromptContext = ""
	}

	// Re-running must respect blockers just like a fresh assign: a task whose
	// dependencies aren't done yet should park BLOCKED, not ship out of order.
	// The just-claimed attempt-n+1 row is parked; the BlockerWatcher resumes it
	// (with this attempt_n) once the blockers clear.
	if o.parkIfBlocked(rerunEv) {
		o.logger.Info("dispatch_rerun_parked_blocked",
			"issue", ev.IssueIdentifier, "new_attempt_n", newAttempt)
		return
	}

	go o.runWithAttempt(rerunEv, newAttempt)
}

// dispatchFix handles /fix on an existing admiral_tasks row. State machine:
//
//	RECEIVED / EXECUTING (in-flight) → reject "currently processing"
//	FAILED / TIMED_OUT / CANCELLED   → reject + suggest /rerun
//	DONE                             → resume the prior claude session,
//	  push fix commits onto the same branch, no new PR. Same admiral_tasks
//	  row stays — its state cycles DONE → EXECUTING → DONE on success.
//
// Requires task.PRURL and task.ClaudeSessionID populated. If either is
// missing (legacy row pre-claude-session-tracking), reject with help.
func (o *Orchestrator) dispatchFix(ev linear.AgentEvent, task *store.AdmiralTask, description string) {
	switch task.State {
	case store.JobStateReceived, store.JobStateExecuting:
		o.logger.Info("dispatch_reject_fix_currently_processing",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"prior_state", task.State)
		// Task is in flight by definition of this case branch — Thought
		// keeps the live AgentSession alive for the running flow.
		o.postBusyAck(ev.SessionID, rerunCurrentlyProcessingHelp(ev.IssueIdentifier))
		return
	case store.JobStateBlocked:
		o.logger.Info("dispatch_reject_fix_blocked",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.postBusyAck(ev.SessionID, "admiral is waiting for blockers to resolve. Will resume automatically.")
		return
	case store.JobStateAwaitingInput:
		o.logger.Info("dispatch_reject_fix_awaiting_input",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.postBusyAck(ev.SessionID, "admiral is waiting for your reply to a question. Reply to the question or use /rerun to start fresh.")
		return
	case store.JobStateFailed, store.JobStateTimedOut, store.JobStateCancelled:
		o.logger.Info("dispatch_reject_fix_terminal_non_done",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"prior_state", task.State)
		o.postRejection(ev.SessionID, fmt.Sprintf(
			"/fix only works on a previous DONE run. The current attempt is %s. Use /rerun to start over.",
			task.State,
		))
		return
	case store.JobStateDoneMerged:
		// PR was merged → branch may already be deleted on origin and the
		// worktree cleaned up. /fix would either fail at worktree
		// recreation or push to a dead branch. Tell the user to /rerun.
		o.logger.Info("dispatch_reject_fix_done_merged",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.postRejection(ev.SessionID,
			"PR was already merged — /fix can't reopen merged work. Use /rerun to start fresh on a new branch.")
		return
	case store.JobStateDone:
		// proceed
	default:
		o.logger.Warn("dispatch_fix_unhandled_state",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"state", task.State)
		o.postRejection(ev.SessionID, fmt.Sprintf("/fix not supported in state %q.", task.State))
		return
	}

	if task.PRURL == "" || task.ClaudeSessionID == "" {
		o.logger.Info("dispatch_reject_fix_legacy_row",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"has_pr", task.PRURL != "", "has_claude", task.ClaudeSessionID != "")
		o.postRejection(ev.SessionID,
			"/fix needs a prior run with both an open PR and a recoverable claude session, but this task is missing one of those. Use /rerun to start over.")
		return
	}

	if description == "" {
		o.postRejection(ev.SessionID,
			"/fix needs a description of what to change, e.g. `/fix the typo in line 12`.")
		return
	}

	o.logger.Info("dispatch_fix_starting",
		"session", ev.SessionID, "issue", ev.IssueIdentifier,
		"prior_pr", task.PRURL, "attempt_n", task.AttemptN)

	// Reframe the user's text as a correction prompt before the resume
	// claude run sees it. The original PR url and branch context anchor
	// claude to the right work product.
	framed := fmt.Sprintf(
		"Previous attempt opened %s on branch %s. The user reports the following issue with the previous output:\n\n%s\n\nPlease patch the prior work to address this. Push commits onto the existing branch — do NOT open a new PR.",
		task.PRURL, task.Branch, description,
	)
	fixEv := ev
	fixEv.UserMessage = framed

	go o.runFix(fixEv, task)
}

// runFix executes a /fix run: claude --resume on the prior session id,
// commits pushed to the existing branch, no new PR opened. Mirrors
// runWithAttempt's lifecycle but reuses the existing admiral_tasks row
// rather than claiming a new one (attempt_n unchanged).
func (o *Orchestrator) runFix(ev linear.AgentEvent, task *store.AdmiralTask) {
	defer o.beginRun(ev.IssueID)()
	// /fix works the same task worktree the CI watcher's automatic fix
	// rounds (and review rounds) use — serialize on the branch so a manual
	// fix cannot interleave with an in-flight automatic round. Branch lock
	// BEFORE the run slot (see runReview for the ordering note).
	unlockPRFix := o.lockPRFix(task.Branch)
	defer unlockPRFix()
	release := o.acquireRunSlot()
	defer release()

	// The branch lock and the run slot can both wait for a long time. A
	// /rerun drained meanwhile supersedes the row, and this /fix would then
	// drive the OLD branch while writing onto the NEW attempt — same guard
	// runResume already carries.
	if cur, err := o.db.GetAdmiralTaskByIssue(ev.IssueID); err != nil || cur == nil ||
		cur.AttemptN != task.AttemptN {
		o.logger.Info("fix_superseded",
			"issue", ev.IssueIdentifier, "attempt_n", task.AttemptN, "err", err)
		return
	}

	ctx, cancel := context.WithTimeout(o.baseCtx(),
		time.Duration(o.cfg.MaxRunSeconds+120)*time.Second)
	defer cancel()

	// autopilot_jobs claim is best-effort under the new model. ev.SessionID
	// is fresh (mention path) or reused (prompted path); either way
	// admiral_tasks is the truth.
	if _, err := o.db.ClaimAutopilotJob(ev.SessionID, ev.IssueID, ev.IssueIdentifier); err != nil {
		o.logger.Warn("claim_fix_audit_log_failed",
			"err", err, "session", ev.SessionID)
	}

	// Transition admiral_tasks: DONE → EXECUTING. Guarded inside the write:
	// the attempt check above is still TOCTOU, because a /rerun can move the
	// row to history and insert a new attempt in between.
	superseded := false
	if err := o.db.UpdateAdmiralTask(ev.IssueID, func(t *store.AdmiralTask) {
		if t.AttemptN != task.AttemptN {
			superseded = true
			return
		}
		t.State = store.JobStateExecuting
		t.LastEventSessionID = ev.SessionID
	}); err != nil {
		o.logger.Warn("fix_admiral_task_to_executing_failed",
			"err", err, "issue", ev.IssueID)
	}
	if superseded {
		o.logger.Info("fix_superseded",
			"issue", ev.IssueIdentifier, "attempt_n", task.AttemptN)
		return
	}

	// executeResume operates on a flow.job (*store.AutopilotJob); synthesize
	// one from the live admiral_tasks row so the resume helpers see the
	// branch / worktree / claude_session_id they expect. PR-C will fold
	// admiral_tasks awareness into executeResume directly; for now this
	// adapter keeps the diff small.
	syntheticPrior := &store.AutopilotJob{
		AgentSessionID:  task.LastEventSessionID,
		IssueID:         task.IssueID,
		IssueIdentifier: task.IssueIdentifier,
		State:           store.JobStateDone,
		WorktreePath:    task.WorktreePath,
		Branch:          task.Branch,
		PRURL:           task.PRURL,
		ClaudeSessionID: task.ClaudeSessionID,
	}
	resumeFlow := newResumeFlow(o, ctx, ev, syntheticPrior)
	resumeFlow.expectAttemptN = task.AttemptN
	// Identity gate: the run's gh calls (PR lookups, PR comments, CI checks,
	// the claude subprocess) authenticate as the repo's registered account.
	// (The branch push itself goes over the remote's SSH identity, which is
	// configured per repo.) Resolve it before any work happens; a repo
	// without an account is refused, never run as whichever account happens
	// to be active on the host.
	if err := o.prepareResume(resumeFlow, ev); err != nil {
		o.logger.Error("fix_resolve_identity_failed",
			"issue", ev.IssueIdentifier, "session", ev.SessionID, "err", err)
		resumeFlow.abortFixBeforeStart(err)
		return
	}

	if err := resumeFlow.executeResume(); err != nil {
		o.logger.Error("autopilot_fix_failed",
			"issue", ev.IssueIdentifier, "session", ev.SessionID, "err", err)
		// A prepare-phase failure (ensureWorktree / openStreamFile / MCP
		// config write) means claude never launched: the prior run and its
		// session are intact, and FAILED would close off /fix (it only
		// dispatches from DONE), forcing a /rerun with a new branch.
		if isPreparePhaseError(err) {
			resumeFlow.abortFixBeforeStart(err)
			return
		}
		// markFailed updates admiral_tasks → FAILED (PR-B-v2 dual-write).
		resumeFlow.markFailed(err)
		return
	}

	// /fix succeeded: admiral_tasks back to DONE. PRURL / claude_session_id
	// are unchanged because we reused the prior task.
	now := time.Now().UTC().Format(time.RFC3339)
	if err := o.db.UpdateAdmiralTask(ev.IssueID, func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.FinishedAt = now
	}); err != nil {
		o.logger.Warn("fix_admiral_task_to_done_failed",
			"err", err, "issue", ev.IssueID)
	} else {
		// DONE proves the task healthy: refresh the automatic-resume budget
		// exactly as persistAdmiralTask does on the other completion paths.
		o.db.ResetAutoResumeCount(ev.IssueID)
	}

	o.logger.Info("autopilot_fix_done",
		"issue", ev.IssueIdentifier, "session", ev.SessionID,
		"pr", task.PRURL, "attempt_n", task.AttemptN)
}

// dispatchResume handles /resume on an existing admiral_tasks row. Only
// TIMED_OUT is supported — the command exists to continue a run that was
// killed by the per-task timeout, not to retry FAILED or rerun DONE.
//
// Requires task.ClaudeSessionID populated (admiral writes it before launching
// claude, so any timed-out task will have it) and the prior worktree still on
// disk. The branch may or may not have an associated PR — /resume creates one
// after claude finishes if the timed-out run died before it could.
func (o *Orchestrator) dispatchResume(ev linear.AgentEvent, task *store.AdmiralTask) {
	switch task.State {
	case store.JobStateReceived, store.JobStateExecuting:
		o.logger.Info("dispatch_reject_resume_currently_processing",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"prior_state", task.State, "attempt_n", task.AttemptN)
		o.postBusyAck(ev.SessionID, fmt.Sprintf(
			"admiral is currently running on this issue (attempt %d). Wait for it to finish before /resume.",
			task.AttemptN))
		return
	case store.JobStateTimedOut:
		if isGateExpiryTimeout(task.Error) {
			// The gate never finished on this run — resuming pushes and PRs
			// without re-running the verify gate, exactly what the timeout
			// message on the thread steers away from.
			o.logger.Info("dispatch_reject_resume_gate_expired",
				"session", ev.SessionID, "issue", ev.IssueIdentifier)
			o.postRejection(ev.SessionID,
				"This run ended because the build gate did not finish within the run budget — "+rerunSteerNote()+
					", so /resume would ship code the gate never saw. Use /rerun to start over with a fresh gate.")
			return
		}
		// proceed
	default:
		o.replyRejection(ev.SessionID, task.State, fmt.Sprintf(
			"/resume only works on a TIMED_OUT task. Current state is %q. Use /rerun to start over or /fix <description> to patch the current PR.",
			task.State))
		return
	}

	if task.ClaudeSessionID == "" {
		o.logger.Info("dispatch_reject_resume_no_session",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.postRejection(ev.SessionID,
			"/resume needs a recoverable claude session id, but this task has none. Use /rerun to start over.")
		return
	}
	if task.WorktreePath == "" {
		o.logger.Info("dispatch_reject_resume_no_worktree_path",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.postRejection(ev.SessionID,
			"/resume needs the worktree from the prior run, but this task has none. Use /rerun to start over.")
		return
	}
	if _, err := os.Stat(task.WorktreePath); err != nil {
		o.logger.Info("dispatch_reject_resume_worktree_missing",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"worktree", task.WorktreePath, "err", err)
		o.postRejection(ev.SessionID,
			"/resume needs the prior worktree on disk, but it was cleaned up. Use /rerun to start over.")
		return
	}

	o.logger.Info("dispatch_resume_starting",
		"session", ev.SessionID, "issue", ev.IssueIdentifier,
		"prior_pr", task.PRURL, "attempt_n", task.AttemptN)

	go o.runResume(ev, task)
}

// isPreparePhaseError reports whether err originated in a /resume setup step
// (ensureWorktree, openStreamFile, MCP config write) rather than from claude
// itself or post-claude work like pushBranch. Prepare-phase failures are
// recoverable by retrying /resume once the underlying blocker is resolved;
// the caller preserves TIMED_OUT for them so the /resume gate keeps
// accepting the task.
//
// Matched by error string rather than sentinel: the helpers wrap with
// fmt.Errorf("ensure worktree: %w", ...), so the wrapped verbs are stable
// even though the underlying errors vary (fetch failure, worktree-add
// failure, MCP write failure). New prepare-phase helpers that should also
// route to TIMED_OUT should follow the same "<verb>: ..." prefix pattern.
func isPreparePhaseError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ensure worktree") ||
		strings.Contains(msg, "open stream file") ||
		strings.Contains(msg, "mcp config")
}

// runResume executes a /resume run: claude --resume on the prior session id
// inside the existing worktree, then opens (or reuses) a PR. Reuses the
// existing admiral_tasks row — attempt_n is unchanged because /resume is
// a continuation of the same attempt, not a new one.
func (o *Orchestrator) runResume(ev linear.AgentEvent, task *store.AdmiralTask) {
	defer o.beginRun(ev.IssueID)()
	// Same branch lock as every other PR-fix path, taken before the slot: two
	// resumes of one attempt (a reconciler auto-resume and a manual /resume)
	// would otherwise run claude concurrently in one worktree.
	unlockPRFix := o.lockPRFix(task.Branch)
	defer unlockPRFix()
	release := o.acquireRunSlot()
	defer release()

	// The slot wait can last minutes, and a /rerun drained during it
	// supersedes the row. Re-verify before touching it: the resume drives the
	// OLD branch and session, so writing onto the new attempt's row would run
	// two claude processes against one issue and leave the row describing
	// neither.
	// Same predicate the reconciler uses: an attempt_n match alone lets a
	// second resume of the same attempt through once the first one finished
	// (the row is DONE by then), running claude twice on one session.
	if cur, err := o.db.GetAdmiralTaskByIssue(ev.IssueID); err != nil || cur == nil ||
		cur.AttemptN != task.AttemptN || cur.State != store.JobStateTimedOut {
		o.logger.Info("resume_superseded",
			"issue", ev.IssueIdentifier, "attempt_n", task.AttemptN, "err", err)
		return
	}

	ctx, cancel := context.WithTimeout(o.baseCtx(),
		time.Duration(o.cfg.MaxRunSeconds+120)*time.Second)
	defer cancel()

	if _, err := o.db.ClaimAutopilotJob(ev.SessionID, ev.IssueID, ev.IssueIdentifier); err != nil {
		o.logger.Warn("claim_resume_audit_log_failed",
			"err", err, "session", ev.SessionID)
	}

	superseded := false
	if err := o.db.UpdateAdmiralTask(ev.IssueID, func(t *store.AdmiralTask) {
		if t.AttemptN != task.AttemptN {
			superseded = true
			return
		}
		t.State = store.JobStateExecuting
		t.LastEventSessionID = ev.SessionID
	}); err != nil {
		o.logger.Warn("resume_admiral_task_to_executing_failed",
			"err", err, "issue", ev.IssueID)
	}
	if superseded {
		o.logger.Info("resume_superseded",
			"issue", ev.IssueIdentifier, "attempt_n", task.AttemptN)
		return
	}

	syntheticPrior := &store.AutopilotJob{
		AgentSessionID:  task.LastEventSessionID,
		IssueID:         task.IssueID,
		IssueIdentifier: task.IssueIdentifier,
		State:           store.JobStateTimedOut,
		WorktreePath:    task.WorktreePath,
		Branch:          task.Branch,
		PRURL:           task.PRURL,
		ClaudeSessionID: task.ClaudeSessionID,
	}
	resumeFlow := newResumeFlow(o, ctx, ev, syntheticPrior)
	resumeFlow.expectAttemptN = task.AttemptN
	if err := o.prepareResume(resumeFlow, ev); err != nil {
		o.logger.Error("resume_resolve_identity_failed",
			"issue", ev.IssueIdentifier, "session", ev.SessionID, "err", err)
		// Nothing ran: the prior claude session is still recoverable, so keep
		// TIMED_OUT and let the user retry /resume once the blocker is gone
		// (a transient Linear failure, or a repo with no gh account). The
		// message is this failure's, not the run-length timeout's — claude
		// never started.
		resumeFlow.markTimedOutBeforeStart(err)
		return
	}

	if err := resumeFlow.executeResumeFromTimeout(); err != nil {
		o.logger.Error("autopilot_resume_failed",
			"issue", ev.IssueIdentifier, "session", ev.SessionID, "err", err)
		// Prepare-phase failures (ensureWorktree, openStreamFile, MCP config
		// write) leave the run effectively unchanged: claude never launched,
		// no work was done, the prior session id is still recoverable.
		// Marking the task FAILED would close off /resume for good (the
		// /resume gate requires TIMED_OUT), forcing a /rerun that drops the
		// prior session id and creates a new branch. Preserve TIMED_OUT so
		// the user can retry /resume once the underlying blocker (e.g. a
		// freshly-orphaned origin ref, a stuck worktree) is resolved.
		if isPreparePhaseError(err) {
			o.logger.Warn("autopilot_resume_failed_in_prepare_phase_keeping_timed_out",
				"issue", ev.IssueIdentifier, "session", ev.SessionID)
			// markTimedOut would tell the user "timed out after MaxRunSeconds"
			// when claude never started; the pre-flight variant keeps
			// TIMED_OUT (so /resume still works) with the real cause.
			resumeFlow.markTimedOutBeforeStart(err)
		} else {
			resumeFlow.markFailed(err)
		}
		return
	}

	o.logger.Info("autopilot_resume_done",
		"issue", ev.IssueIdentifier, "session", ev.SessionID,
		"pr", resumeFlow.prURL, "attempt_n", task.AttemptN)
}

func followupSuffix(sessionID string) string {
	clean := sanitizeForPath(sessionID)
	if len(clean) == 0 {
		return "followup"
	}
	if len(clean) > 8 {
		clean = clean[:8]
	}
	return "followup-" + clean
}

// dispatchAwaitingReply handles a bare-text reply from the user when the
// task is in AWAITING_INPUT state. It matches the reply to the open pending
// question and re-spawns the claude session with the answer.
func (o *Orchestrator) dispatchAwaitingReply(ev linear.AgentEvent, task *store.AdmiralTask, reply string) {
	// Look up the exact question correlated to this task by ID (not just by
	// issue) so stale orphaned rows from a prior rerun don't get matched.
	if task.PendingQuestionID == "" {
		o.logger.Warn("dispatch_awaiting_reply_no_question_id",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		o.postBusyAck(ev.SessionID, "admiral: no pending question found. Use /rerun to start a new run.")
		return
	}
	pq, err := o.db.GetPendingQuestionByID(task.PendingQuestionID)
	if err != nil {
		o.logger.Error("dispatch_awaiting_reply_lookup_failed",
			"err", err, "question_id", task.PendingQuestionID)
		o.postBusyAck(ev.SessionID, "admiral: internal error looking up the pending question. Try /rerun.")
		return
	}
	if pq == nil || pq.AnsweredAt != "" {
		o.logger.Warn("dispatch_awaiting_reply_question_gone",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"question_id", task.PendingQuestionID)
		o.postBusyAck(ev.SessionID, "admiral: pending question not found or already answered. Use /rerun to start a new run.")
		return
	}

	if err := o.db.AnswerPendingQuestion(pq.ID, reply); err != nil {
		o.logger.Error("dispatch_awaiting_reply_answer_failed",
			"err", err, "question_id", pq.ID)
		o.postBusyAck(ev.SessionID, "admiral: internal error recording your answer. Try again.")
		return
	}

	ok, err := o.db.TransitionAwaitingInputToExecuting(ev.IssueID)
	if err != nil {
		o.logger.Error("dispatch_awaiting_reply_transition_failed",
			"err", err, "issue", ev.IssueID)
		return
	}
	if !ok {
		o.logger.Warn("dispatch_awaiting_reply_transition_lost",
			"session", ev.SessionID, "issue", ev.IssueIdentifier)
		return
	}

	o.logger.Info("dispatch_awaiting_resume",
		"session", ev.SessionID,
		"issue", ev.IssueIdentifier,
		"question_id", pq.ID,
		"reply_preview", truncate(reply, 80))

	go o.runAwaitingResume(ev, task, pq, reply)
}

// runAwaitingResume resumes a claude session after the user replied to an
// ask_user question. It acquires a run slot, calls claude --resume with the
// answer injected, then opens a PR as usual.
func (o *Orchestrator) runAwaitingResume(ev linear.AgentEvent, task *store.AdmiralTask, pq *store.PendingQuestion, reply string) {
	defer o.beginRun(ev.IssueID)()
	// Same branch as every other worktree-using path: a review or CI round
	// running ensureReviewWorktree (git reset --hard + clean) against this
	// worktree while claude is mid-edit would wipe the run's work.
	unlockPRFix := o.lockPRFix(task.Branch)
	defer unlockPRFix()
	release := o.acquireRunSlot()
	defer release()

	ctx, cancel := context.WithTimeout(o.baseCtx(),
		time.Duration(o.cfg.MaxRunSeconds+120)*time.Second)
	defer cancel()

	if pq.WorktreePath == "" || pq.ClaudeSessionID == "" {
		o.logger.Error("awaiting_resume_missing_fields",
			"issue", ev.IssueIdentifier,
			"worktree", pq.WorktreePath,
			"claude_session", pq.ClaudeSessionID)
		o.postBusyAck(ev.SessionID, "admiral: resume failed — missing worktree or claude session. Use /rerun.")
		o.failTaskUnlessShuttingDown(ev.IssueID,
			errors.New("awaiting_resume: missing worktree or claude_session_id"))
		return
	}

	// Synthetic autopilot_jobs row so runClaudeResume can access session ID.
	job := &store.AutopilotJob{
		AgentSessionID:  ev.SessionID,
		ClaudeSessionID: pq.ClaudeSessionID,
		WorktreePath:    pq.WorktreePath,
		Branch:          task.Branch,
	}
	f := newResumeFlow(o, ctx, ev, job)
	f.worktreePath = pq.WorktreePath
	f.branch = task.Branch
	f.claudeSessionID = pq.ClaudeSessionID

	issue, err := o.lc.GetIssue(ctx, ev.IssueID)
	if err != nil {
		o.logger.Error("awaiting_resume_fetch_issue_failed",
			"err", err, "issue", ev.IssueID)
		o.failTaskUnlessShuttingDown(ev.IssueID, fmt.Errorf("fetch issue: %w", err))
		return
	}
	// Identity for this repo: every gh call below (PR lookup, push, CI) runs
	// as the account the repo registered. bindIdentity also distinguishes a
	// project with no repo from a repo with no account, so the thread message
	// names the right fix.
	if err := f.bindIdentity(issue.ProjectID); err != nil {
		o.logger.Error("awaiting_resume_resolve_identity_failed",
			"issue", ev.IssueIdentifier, "err", err)
		// Nothing ran and the answered question is already consumed, so
		// FAILED would be terminal for work that never started. TIMED_OUT
		// keeps /resume available — the same recovery /resume itself offers
		// for its own pre-flight failures.
		f.markTimedOutBeforeStart(err)
		return
	}

	if err := f.openStreamFile(); err != nil {
		o.logger.Warn("awaiting_resume_stream_open_failed", "err", err)
	}
	defer f.closeStreamFile()

	userMsg := fmt.Sprintf(
		"The user has answered the pending question.\n\nQuestion: %s\nAnswer: %s\n\nContinue from where you left off.",
		pq.Question, reply)
	f.postActivity(linear.Action("claude_resume",
		fmt.Sprintf("claude -p --resume (awaiting-input reply) in %s", f.worktreePath), ""))
	if err := f.runClaudeResume(userMsg); err != nil {
		o.logger.Error("awaiting_resume_claude_failed",
			"issue", ev.IssueIdentifier, "err", err)
		o.failTaskUnlessShuttingDown(ev.IssueID, err)
		f.postActivity(linear.ErrorActivity(fmt.Sprintf("claude resume failed: %v", err)))
		return
	}

	// claude called ask_user again — park and wait for the next reply.
	if f.awaitPendingID != "" {
		_ = f.parkAwaitingInput()
		return
	}

	f.postActivity(linear.Action("ensure_pr",
		fmt.Sprintf("gh pr (%s -> %s)", f.branch, f.baseBranch), ""))
	prURL, err := f.ensurePR(issue)
	isNoop := errors.Is(err, errPRNoCommits)
	if err != nil && !isNoop {
		o.logger.Error("awaiting_resume_pr_failed",
			"issue", ev.IssueIdentifier, "err", err)
		o.failTaskUnlessShuttingDown(ev.IssueID, err)
		return
	}
	f.prURL = prURL

	now := time.Now().UTC().Format(time.RFC3339)
	_ = o.db.UpdateAdmiralTask(ev.IssueID, func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.PRURL = prURL
		t.ClaudeSessionID = pq.ClaudeSessionID
		t.FinishedAt = now
	})
	// The answer has been acted on; keeping the pointer would let a much
	// later resume replay an instruction claude already followed.
	o.db.ClearPendingQuestion(ev.IssueID)
	// DONE proves the task healthy — refresh the automatic-resume budget the
	// same way persistAdmiralTask does for the other completion paths.
	o.db.ResetAutoResumeCount(ev.IssueID)
	if !isNoop && prURL != "" && o.ciWatcher != nil {
		o.ciWatcher.WatchPR(ctx, prURL, f.repoDir, ev.SessionID, ev.IssueID, f.ghUser)
	}
	o.logger.Info("awaiting_resume_done",
		"issue", ev.IssueIdentifier, "pr", prURL)
}

func (o *Orchestrator) run(ev linear.AgentEvent) {
	o.runWithAttempt(ev, 1)
}

// runWithAttempt is the rerun-aware variant of run. attemptN > 1 names
// the branch as linear/<id>-rerun-<N> so the new run does not collide
// with prior PRs. attemptN == 1 is the original first-time path.
//
// The autopilot_jobs row is keyed by ev.SessionID; for /rerun via @mention
// Linear gives a fresh SessionID and Claim succeeds. For /rerun via thread
// (prompted), ev.SessionID is reused — the existing autopilot_jobs row
// stays in its old state but admiral_tasks is the source of truth, so
// the run still proceeds correctly. PR-C will drop the autopilot_jobs
// dual-write entirely.
func (o *Orchestrator) runWithAttempt(ev linear.AgentEvent, attemptN int) {
	defer o.beginRun(ev.IssueID)()
	release := o.acquireRunSlot()
	defer release()

	// No deadline here: the run budget is applied by flow.bindRepo once the
	// repo is resolved and verifyCmd is known — a gated repo needs the build
	// gate's fix-forward retries inside the budget (see runBudget). Shutdown
	// still propagates through baseCtx. The pre-bindRepo window (initial
	// activity, issue fetch) is bounded by execute()'s preBindWindow, not by
	// this ctx — keep any future blocking call before bindRepo inside that
	// window.
	ctx, cancel := context.WithCancel(o.baseCtx())
	defer cancel()

	// autopilot_jobs claim is best-effort under the new model — admiral_tasks
	// is the truth. A duplicate ev.SessionID (prompted /rerun) means
	// ClaimAutopilotJob returns false; we keep going regardless.
	claimed, err := o.db.ClaimAutopilotJob(ev.SessionID, ev.IssueID, ev.IssueIdentifier)
	if err != nil {
		o.logger.Error("claim_job_failed", "err", err, "session", ev.SessionID)
		return
	}
	if !claimed {
		o.logger.Info("autopilot_jobs_claim_skipped_duplicate_session",
			"session", ev.SessionID, "issue", ev.IssueIdentifier,
			"reason", "audit-log-only-under-admiral_tasks-truth")
	}

	flow := newFlow(o, ctx, ev)
	flow.attemptN = attemptN
	flow.expectAttemptN = attemptN
	// cancelBudget is owned HERE, not by execute's defer, for one consumer
	// that needs the budget ctx alive after execute returns:
	// timedOutMessage's clock detection — f.ctx.Err() tells which clock
	// fired, and a canceled-at-return ctx would report Canceled, silently
	// falling back to the per-phase wording. (markFailed's final post runs
	// on a fresh context.Background ctx and does not need this.) These
	// defers run after classification.
	defer func() {
		if flow.cancelBudget != nil {
			flow.cancelBudget()
		}
	}()
	if err := flow.execute(); err != nil {
		// Check shutdown before the timeout heuristics: a cancelled run is
		// also killed (claude exits with "signal: killed"), and reporting it
		// as a timeout would be both wrong and noisy.
		if o.shuttingDown() {
			flow.markInterrupted(err) // no-ops when the flow already persisted a terminal state
			return
		}
		if errors.Is(err, context.DeadlineExceeded) ||
			strings.Contains(err.Error(), "signal: killed") ||
			strings.Contains(err.Error(), "signal: terminated") {
			flow.markTimedOut(err)
		} else {
			flow.markFailed(err)
		}
		return
	}
	o.logger.Info("autopilot_done",
		"issue", ev.IssueIdentifier, "session", ev.SessionID,
		"pr", flow.prURL, "attempt_n", attemptN)
}

// flow carries the per-job state across the run() steps.
type flow struct {
	o   *Orchestrator
	ctx context.Context
	ev  linear.AgentEvent
	job *store.AutopilotJob // populated for resume flows

	branch          string
	worktreePath    string
	prURL           string
	streamFile      *os.File
	claudeSessionID string
	teamID          string
	repoDir         string
	baseBranch      string
	verifyCmd       string // configured `verify_cmd` for this run's repo; empty = build hard gate disabled

	// ghUser is the gh account registered for this run's repo
	// (repos.gh_user). Every gh call of this run authenticates as that
	// account — never as whichever account is active on the host.
	ghUser string

	// projectID is the Linear project whose repo this run acts on. It
	// identifies the repo row the gh account was taken from.
	projectID string

	// attemptN is the admiral_tasks attempt counter for this run.
	// attemptN == 1 → first run on linear/<id>.
	// attemptN  > 1 → /rerun, branch becomes linear/<id>-rerun-<N>.
	// Set by Orchestrator.runWithAttempt before flow.execute.
	attemptN int
	// expectAttemptN guards every row write this flow performs: when set, a
	// row whose attempt_n moved on (a /rerun superseded it) is left alone.
	expectAttemptN int

	// followupSuffix, when non-empty, is appended to the deterministic
	// branch name and worktree path so a follow-up after a merged PR
	// doesn't collide with the (possibly still-cached) original branch.
	// Set by handleCreated for the GEO-38 fresh-follow-up path; empty for
	// the normal first run.
	followupSuffix string

	// awaitPendingID is set by drainStreamJSON when it detects the
	// ADMIRAL_AWAIT:<id> marker in claude's output. A non-empty value
	// means the run called ask_user and parked itself; execute() will
	// transition the task to AWAITING_INPUT instead of opening a PR.
	awaitPendingID string

	// cancelBudget cancels the run deadline bindRepo applied to ctx (nil
	// until bindRepo succeeds; owned by runWithAttempt, fired after
	// classification so final thread posts keep a live ctx).
	cancelBudget context.CancelFunc

	// gateFailed is set unconditionally at handleGateFailure entry: the
	// build gate did not pass for this run. markInterrupted consults it —
	// a shutdown landing anywhere between the gate's failure and the
	// classification must land the run FAILED, never interrupt-resumable
	// (resuming skips the verify gate, so the reconciler would auto-resume
	// gate-killed code past the gate).
	gateFailed bool

	// remoteBranchCleaned dedupes the best-effort origin-branch cleanup:
	// the expiry path and the shutdown settle can both reach it.
	remoteBranchCleaned bool

	// gateSettled dedupes the shutdown landing: a /rerun-superseded row
	// suppresses the FAILED write, so alreadyTerminal stays false and
	// classification would otherwise settle — and post — a second time.
	gateSettled bool

	// gateExpired records that the run budget expired while the build gate
	// was mid-verification (set by handleGateFailure, which leaves the
	// TIMED_OUT classification to runWithAttempt). timedOutMessage uses it
	// to steer the user to /rerun: the resume path does not re-run the
	// verify gate, so advertising /resume here would funnel gate-killed
	// code past the gate that was mid-verification.
	gateExpired bool

	// gateExpiredBuildTail carries the gate's last build output for the
	// gateExpired thread message (the budget that died mid-gate never
	// reaches the genuine-failure report path).
	gateExpiredBuildTail string

	// outerBudget is the run budget bindRepo applied to ctx (0 on
	// resume-shaped flows). timedOutMessage names it when the outer
	// deadline is the one that fired; the claude phase's own MaxRunSeconds
	// cap is reported as MaxRunSeconds.
	outerBudget time.Duration
}

func newFlow(o *Orchestrator, ctx context.Context, ev linear.AgentEvent) *flow {
	return &flow{o: o, ctx: ctx, ev: ev}
}

// newResumeFlow creates a flow for resuming an existing session.
func newResumeFlow(o *Orchestrator, ctx context.Context, ev linear.AgentEvent, job *store.AutopilotJob) *flow {
	return &flow{o: o, ctx: ctx, ev: ev, job: job}
}

// persistAdmiralTask updates the live admiral_tasks row for the issue.
// Failures are logged but do not abort the flow — admiral_tasks is the
// source of truth for dispatch but flow.execute can still complete its
// autopilot_jobs path even if the admiral_tasks write transiently
// fails (next event will reconcile by reading whatever sticks).
func (f *flow) persistAdmiralTask(fn func(*store.AdmiralTask)) {
	if f.ev.IssueID == "" {
		return
	}
	// Never call the store from inside the update callback: it runs inside
	// the row's transaction (and under the mock's lock), so a nested write
	// either deadlocks or lands outside the transaction. The attempt guard
	// keeps a superseded flow from writing onto the new attempt's row.
	reachedDone := false
	settled := false
	err := f.o.db.UpdateAdmiralTask(f.ev.IssueID, func(t *store.AdmiralTask) {
		if f.expectAttemptN > 0 && t.AttemptN != f.expectAttemptN {
			return
		}
		fn(t)
		reachedDone = t.State == store.JobStateDone
		settled = taskSettled(t.State)
	})
	if err == nil && reachedDone {
		f.o.db.ResetAutoResumeCount(f.ev.IssueID)
	}
	if err == nil && settled {
		f.o.db.ClearPendingQuestion(f.ev.IssueID)
	}
	if err != nil {
		f.o.logger.Warn("update_admiral_task_failed",
			"err", err, "issue", f.ev.IssueID)
	}
}

// resumeUserMessage is what a resumed run continues with. Normally the
// generic "continue" instruction is enough — claude resumes its own session.
// But when the interruption hit while the run was waiting on an ask_user
// answer, THAT ANSWER is the instruction that must reach claude: the generic
// prompt would silently drop what the user asked for, and the question is
// already marked answered so nothing else would ever deliver it.
func (f *flow) resumeUserMessage() string {
	const generic = "Continue from where the previous run was interrupted by timeout."
	if f.ev.IssueID == "" {
		return generic
	}
	task, err := f.o.db.GetAdmiralTaskByIssue(f.ev.IssueID)
	if err != nil || task == nil || task.PendingQuestionID == "" {
		return generic
	}
	pq, err := f.o.db.GetPendingQuestionByID(task.PendingQuestionID)
	if err != nil || pq == nil || pq.AnsweredAt == "" {
		return generic
	}
	return fmt.Sprintf(
		"The user has answered the pending question.\n\nQuestion: %s\nAnswer: %s\n\nContinue from where you left off.",
		pq.Question, pq.Answer)
}

// resumableAfterRestart reports whether the reconciler will be able to
// resume this task, using the same criteria it applies to the stored row.
func (f *flow) resumableAfterRestart() bool {
	if f.ev.IssueID == "" {
		return false
	}
	t, err := f.o.db.GetAdmiralTaskByIssue(f.ev.IssueID)
	if err != nil || t == nil {
		return false
	}
	if t.ClaudeSessionID == "" || t.LastEventSessionID == "" || t.WorktreePath == "" {
		return false
	}
	_, statErr := os.Stat(t.WorktreePath)
	return statErr == nil
}

// taskSettled reports whether a state consumed any pending answer. TIMED_OUT
// with the interrupted marker does NOT count: that run never consumed the
// answer, and the reconciler needs to find it.
func taskSettled(state string) bool {
	switch state {
	case store.JobStateDone, store.JobStateDoneThreadInconsistent,
		store.JobStateDoneMerged, store.JobStateFailed, store.JobStateCancelled:
		return true
	case store.JobStateTimedOut:
		// Never: a pre-flight timeout means claude never ran, so the answer is
		// unconsumed, and a post-run timeout leaving the pointer in place only
		// risks re-sending an answer claude already saw. Losing it is far
		// worse than repeating it.
		return false
	}
	return false
}

func (f *flow) postActivity(a linear.AgentActivity) {
	f.postActivityCtx(f.ctx, a)
}

func (f *flow) postActivityCtx(ctx context.Context, a linear.AgentActivity) {
	if err := f.o.lc.PostAgentActivity(ctx, f.ev.SessionID, a); err != nil {
		f.o.logger.Warn("post_activity_failed",
			"session", f.ev.SessionID, "type", a.Type, "err", err)
	}
}

// postActivityWithRetry posts the activity with up to 3 retries using exponential
// backoff. If all attempts fail, it returns the last error.
func (f *flow) postActivityWithRetry(a linear.AgentActivity) error {
	return f.postActivityWithRetryCtx(f.ctx, a)
}

func (f *flow) postActivityWithRetryCtx(ctx context.Context, a linear.AgentActivity) error {
	delays := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(delays); attempt++ {
		err := f.o.lc.PostAgentActivity(ctx, f.ev.SessionID, a)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt < len(delays) {
			// Respect the caller's ctx: a dead ctx must not burn the full
			// backoff sleeping toward attempts that can only fail.
			select {
			case <-time.After(delays[attempt]):
			case <-ctx.Done():
				return lastErr
			}
		}
	}
	return lastErr
}

// ghEnv returns the environment every gh call of this run must run under:
// the repo's registered gh account, with any ambient GH_TOKEN / GITHUB_TOKEN
// stripped so the host's active account can never take over.
//
// Resolved per call — the keyring token is never cached — so a re-login
// takes effect on the next gh call without restarting admiral.
func (f *flow) ghEnv(ctx context.Context) ([]string, error) {
	return f.o.accounts.EnvFor(ctx, f.ghUser)
}

// errGhUserUnset is the identity gate's failure. admiral acts on GitHub as
// the account a repo registered; with no account registered it has no
// identity at all, and falling back to whichever account is active on the
// host is exactly the mis-identification this gate exists to prevent. The
// message names the exact API call that fixes it.
func errGhUserUnset(projectID string) error {
	return &ghUserUnsetError{projectID: strings.TrimSpace(projectID)}
}

// ghUserUnsetError / isGhUserUnset let callers tell "this repo has no gh
// account" (deterministic — nothing retries it into working) apart from a
// transient lookup failure, which must stay retryable.
type ghUserUnsetError struct{ projectID string }

func (e *ghUserUnsetError) Error() string {
	if e.projectID == "" {
		return "admiral could not resolve which GitHub account to act as for this issue, so it will not start. The issue's Linear project must have a repo registered with an account (PATCH /admin/repos/<project_id> {\"gh_user\":\"<github-login>\"}; the account must be signed in via `gh auth login` and have push access to the repo's origin)"
	}
	return fmt.Sprintf("no GitHub account is configured for project %s, so admiral has no identity to act as and will not start. Set one with `PATCH /admin/repos/%s {\"gh_user\":\"<github-login>\"}` (the account must be signed in via `gh auth login` and have push access to the repo's origin), then re-run this issue",
		e.projectID, e.projectID)
}

func isGhUserUnset(err error) bool {
	var e *ghUserUnsetError
	return errors.As(err, &e)
}

// bindIdentity loads the repo registered for a Linear project and records the
// gh account admiral must act as on it (repos.gh_user). It also refreshes the
// repo-scoped fields of the flow.
//
// Fails when the project has no repo registered, or when that repo has no gh
// account — every gh call of the run (PR creation, lookups, CI checks, the
// claude subprocess) authenticates as that account, so there is no meaningful
// run without it.
func (f *flow) bindIdentity(projectID string) error {
	repo, err := f.o.db.GetRepoByProjectID(projectID)
	if err != nil {
		return fmt.Errorf("get repo for project %s: %w", projectID, err)
	}
	if repo == nil {
		return fmt.Errorf("no repo configured for project %s", projectID)
	}
	if !repo.Enabled {
		// The operator halted this repo. /fix and /resume push and comment on
		// GitHub, so they must respect the switch that stops first runs.
		return fmt.Errorf("the repo for project %s is disabled — re-enable it with `PATCH /admin/repos/%s {\"enabled\":true}` before retrying", projectID, projectID)
	}
	return f.bindRepoFields(repo, projectID)
}

// bindRepoFields records the repo-scoped fields of a flow and enforces the
// gh identity gate. admiral acts on GitHub as the account the repo
// registered; without one it would fall back to whatever account happens to
// be active on the host, which is how a run ends up pushing a branch it
// cannot open a PR for. Refuse before any work happens, and say in the
// Linear thread exactly how to fix it. Shared by bindRepo (first-run path)
// and bindIdentity (/fix and /resume).
func (f *flow) bindRepoFields(repo *store.Repo, projectID string) error {
	f.repoDir = repo.RepoDir
	f.baseBranch = repo.BaseBranch
	// Trim once, here: the gate (runVerifyWithRetry) trims before running,
	// so gating decisions (runBudget) and the gate itself must agree on
	// what counts as configured — a whitespace-only verify_cmd is ungated.
	f.verifyCmd = strings.TrimSpace(repo.VerifyCmd)
	f.projectID = projectID
	f.ghUser = strings.TrimSpace(repo.GhUser)
	if f.ghUser == "" {
		return errGhUserUnset(projectID)
	}
	return nil
}

// bindRepo records the repo-scoped fields of the first-run flow (execute)
// and applies the run budget. Only here is verifyCmd known — i.e. whether
// the build gate will run and the budget must cover its fix-forward retries
// (see runBudget).
//
// The /fix and /resume paths use bindIdentity instead, keep their plain
// runFix/runResume budgets, and run no gate: a resume-shaped run (runResume,
// runAwaitingResume, runFix) can push and open the PR with code verify_cmd
// never passed. That bypass is a known accepted gap — closing it means
// gating the push/PR boundary of those paths, a follow-up of GEO-428, not a
// property of this budget.
func (f *flow) bindRepo(repo *store.Repo, projectID string) error {
	if err := f.bindRepoFields(repo, projectID); err != nil {
		return err
	}
	budget := runBudget(f.o.cfg.MaxRunSeconds, f.o.cfg.VerifyMaxRetries, f.verifyCmd)
	f.outerBudget = budget
	f.ctx, f.cancelBudget = context.WithTimeout(f.ctx, budget)
	return nil
}

// preBindWindow bounds execute's pre-bindRepo section (initial activity,
// issue fetch): those run before any run budget exists, so without this
// ceiling a hang would hold the run slot forever. Generous versus the
// Linear client's per-request 30s timeout and postActivityWithRetry's
// backoff, tight enough to free the slot.
const preBindWindow = 10 * time.Minute

// runBudget returns the wall-clock budget for one attempt run (first run or
// /rerun). With a configured verify_cmd the run is claude plus the build
// hard gate — one verify pass plus, per retry, a claude fix-forward pass and
// a verify pass, each individually budgeted maxRunSeconds — so the budget
// must scale with the retries (prFixBudget; same arithmetic the PR-fix paths
// use). A single MaxRunSeconds+120 budget is consumed by the initial claude
// run and kills the gate mid-build, leaving verify_max_retries unreachable.
// Gate-less repos keep the plain budget: claude plus the PR-overhead slack.
// verifyCmd is taken raw and trimmed here so the budget decision cannot
// drift from the gate decision it exists to match.
func runBudget(maxRunSeconds, verifyMaxRetries int, verifyCmd string) time.Duration {
	if strings.TrimSpace(verifyCmd) != "" {
		return prFixBudget(maxRunSeconds, verifyMaxRetries)
	}
	return time.Duration(maxRunSeconds+120) * time.Second
}

func (f *flow) execute() error {
	// The run budget does not exist until bindRepo applies it, so the
	// pre-bind Linear calls get their own ceiling: a hang here would
	// otherwise hold the run slot indefinitely (each Linear request is
	// 30s-capped by the client, but retries multiply).
	preCtx, preCancel := context.WithTimeout(f.ctx, preBindWindow)
	f.postActivityCtx(preCtx, linear.Thought("Reading issue context...", true))
	issue, err := f.o.lc.GetIssue(preCtx, f.ev.IssueID)
	if err != nil {
		preCancel()
		return fmt.Errorf("fetch issue: %w", err)
	}
	// preCancel waits until bindRepo has applied the run budget: everything
	// between here and bindRepo (the repo lookup is ctx-less by API, but any
	// future ctx-taking blocking call added to this segment) stays inside
	// the preBindWindow instead of outliving every bound.
	defer preCancel()

	f.teamID = issue.TeamID

	// Route to repo by Linear project ID. The team is intentionally not used
	// for routing — a Linear team can own multiple repos, and project↔repo
	// is the cleaner 1:1 mapping. Issues without a project are rejected;
	// the user must assign a Linear project that's configured in
	// autopilot.repos.
	if strings.TrimSpace(issue.ProjectID) == "" {
		return fmt.Errorf("issue %s has no Linear project; admiral routes by project_id, please assign a project that is configured in autopilot.repos", issue.Identifier)
	}
	repo, err := f.o.db.GetRepoByProjectID(issue.ProjectID)
	if err != nil {
		return fmt.Errorf("get repo for project %s: %w", issue.ProjectID, err)
	}
	if repo == nil || !repo.Enabled {
		return fmt.Errorf("no enabled repo configured for project %s", issue.ProjectID)
	}
	if err := f.bindRepo(repo, issue.ProjectID); err != nil {
		return err
	}
	// The budget ctx's cancel is owned by runWithAttempt (fired after
	// classification, so final thread posts still have a live ctx).
	worktreeName := "linear-" + sanitizeForPath(issue.Identifier)
	f.branch = branchName(issue)
	// /rerun: append `-rerun-<N>` to both branch and worktree so a new
	// attempt does not collide with the prior PR's branch on the remote.
	// attemptN is set by Orchestrator.runWithAttempt; default 1 means
	// no suffix.
	if f.attemptN > 1 {
		suf := fmt.Sprintf("rerun-%d", f.attemptN)
		f.branch = f.branch + "-" + suf
		worktreeName = worktreeName + "-" + suf
	}
	if f.followupSuffix != "" {
		// Append a unique suffix so a fresh-follow-up flow (after a merged
		// or closed prior PR) doesn't collide with the still-tracked
		// original branch / worktree dir.
		suf := sanitizeForPath(f.followupSuffix)
		f.branch = f.branch + "-" + suf
		worktreeName = worktreeName + "-" + suf
	}

	// Already-merged short-circuit. The deterministic branch name for this
	// issue may already point to a merged PR — most commonly because a
	// human authored and merged the PR directly via the GitHub UI while
	// admiral was offline / queued. We don't want to spawn a worktree and
	// run claude only to discover there's nothing to change. The check is
	// best-effort: gh failures fall through to the normal flow. Skipped on
	// follow-up flows since the suffixed branch is intentionally fresh.
	if f.followupSuffix == "" {
		// Best-effort like the probe itself: an identity failure only skips
		// the check. The run still needs the account, and the first gh call
		// that cannot do without it fails with a message naming the cause.
		if env, envErr := f.ghEnv(f.ctx); envErr != nil {
			f.o.logger.Warn("merged_pr_check_identity_failed",
				"err", envErr, "branch", f.branch)
		} else if url, sha, found, err := f.o.gh.FindMergedPRForBranch(f.ctx, f.repoDir, f.branch, env); err != nil {
			f.o.logger.Warn("merged_pr_check_failed",
				"err", err, "branch", f.branch)
		} else if found {
			return f.markAlreadyMerged(url, sha)
		}
	}

	// Active-session short-circuit. A prior autopilot session for this
	// issue may still be in flight (RECEIVED/EXECUTING/etc.) when a fresh
	// AgentSessionEvent.created arrives — typically because admiral
	// dispatched in parallel with a human edit, or because Linear delivered
	// a duplicate event. Spawning a second worker would race the same
	// branch. Skipped on follow-up flows (suffixed branch is unique).
	if f.followupSuffix == "" {
		if prior, err := f.o.db.FindActiveJobByIssue(f.ev.IssueID, f.ev.SessionID); err != nil {
			f.o.logger.Warn("active_job_check_failed",
				"err", err, "issue", f.ev.IssueID)
		} else if prior != nil {
			return f.markActiveSessionDuplicate(prior.AgentSessionID)
		}
	}

	// Open-PR-by-human short-circuit. A human may have opened a PR for the
	// same deterministic branch while admiral was queued or offline. We
	// detect this by checking for an open PR on the branch authored by
	// someone other than admiral. If found, short-circuit so we don't
	// create a duplicate PR. Skipped on follow-up flows (suffixed branch
	// is intentionally unique).
	if f.followupSuffix == "" {
		if env, envErr := f.ghEnv(f.ctx); envErr != nil {
			f.o.logger.Warn("open_pr_check_identity_failed",
				"err", envErr, "branch", f.branch)
		} else if url, author, found, err := f.o.gh.FindOpenPRForBranch(f.ctx, f.repoDir, f.branch, env); err != nil {
			f.o.logger.Warn("open_pr_check_failed",
				"err", err, "branch", f.branch)
		} else if found && author != f.ghUser {
			return f.markOpenPRByOther(url, author)
		}
	}

	f.worktreePath = filepath.Join(
		absWorktreeRootWithRepo(f.o.cfg, f.repoDir),
		worktreeName,
	)
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateExecuting
		j.WorktreePath = f.worktreePath
		j.Branch = f.branch
	}); err != nil {
		return fmt.Errorf("update job to EXECUTING: %w", err)
	}
	// Mirror to admiral_tasks — source of truth for dispatch (GEO-50).
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateExecuting
		t.WorktreePath = f.worktreePath
		t.Branch = f.branch
	})

	// Update Linear issue status to "started" asynchronously (non-blocking).
	if f.o.cfg.UpdateIssueStatus != nil && *f.o.cfg.UpdateIssueStatus && f.teamID != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if id, err := f.o.stateIDByType(ctx, f.teamID, "started"); err == nil && id != "" {
				if err := f.o.lc.IssueUpdate(ctx, f.ev.IssueID, id); err != nil {
					f.o.logger.Warn("issue_update_started_failed", "err", err)
				}
			}
		}()
	}

	f.postActivity(linear.Action("worktree_create",
		fmt.Sprintf("%s @ %s", f.branch, f.baseBranch),
		""))
	if err := f.createWorktree(); err != nil {
		return fmt.Errorf("create worktree: %w", err)
	}
	if err := f.configureWorktreeIgnores(); err != nil {
		return fmt.Errorf("configure worktree ignores: %w", err)
	}

	f.postActivity(linear.Action("claude_run",
		fmt.Sprintf("claude -p in %s", f.worktreePath),
		""))
	if err := f.openStreamFile(); err != nil {
		return fmt.Errorf("open stream file: %w", err)
	}
	defer f.closeStreamFile()
	if err := f.runClaude(issue); err != nil {
		return fmt.Errorf("claude run: %w", err)
	}
	// ask_user was called: park task as AWAITING_INPUT and return without
	// opening a PR. The worktree stays on disk for the resume run.
	if f.awaitPendingID != "" {
		return f.parkAwaitingInput()
	}

	// Build hard gate (closes the first-run slice of #161 / 漏洞 1). When the
	// repo has verify_cmd configured, admiral runs it in the worktree AFTER
	// claude's commit and retries fix-forward up to VerifyMaxRetries times.
	// Only a clean exit 0 advances to ensurePR. On failure admiral does NOT
	// open a PR — failure is surfaced on the Linear thread for a human pickup,
	// and any branch claude may have pushed against the prompt is cleaned up.
	// Repos without verify_cmd skip the gate entirely (preserves pre-PR
	// behavior; prompt-level layers via autopilot_skill remain).
	gateAttempts := 0
	if f.verifyCmd != "" {
		f.postActivity(linear.Action("build_gate",
			fmt.Sprintf("verify_cmd=%s, max_retries=%d", f.verifyCmd, f.o.cfg.VerifyMaxRetries),
			""))
		// One identity for the whole gate: the build and every fix-up claude
		// run that follows it must act as the same account.
		gateEnv, err := f.ghEnv(f.ctx)
		if err != nil {
			return fmt.Errorf("resolve gh account %q: %w", f.ghUser, err)
		}
		claudeRunner := func(ctx context.Context, wt, retryPrompt string) (string, error) {
			fullPrompt := retryPrompt
			if f.o.cfg.AutopilotSkill != "" {
				fullPrompt = "/" + f.o.cfg.AutopilotSkill + "\n\n" + retryPrompt
			}
			return runClaudeForReview(ctx, f.o.cfg.ClaudeBin, f.o.cfg.MaxRunSeconds, wt, fullPrompt, f.o.cfg.BotIdentity, gateEnv, f.o.logger)
		}
		gate := runVerifyWithRetry(f.ctx, f.worktreePath, f.verifyCmd, f.o.cfg.MaxRunSeconds, f.o.cfg.VerifyMaxRetries, gateEnv, claudeRunner)
		gateAttempts = gate.Attempts
		if !gate.Passed {
			return f.handleGateFailure(issue.Identifier, gate)
		}
		f.o.logger.Info("first_run_build_gate_passed",
			"issue", issue.Identifier, "branch", f.branch, "attempts", gate.Attempts)
	}

	f.postActivity(linear.Action("ensure_pr",
		fmt.Sprintf("gh pr (%s -> %s)", f.branch, f.baseBranch),
		""))
	prURL, err := f.ensurePR(issue)
	isNoop := errors.Is(err, errPRNoCommits)
	if err != nil && !isNoop {
		return fmt.Errorf("ensure PR: %w", err)
	}
	f.prURL = prURL

	now := time.Now().UTC().Format(time.RFC3339)
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateDone
		j.PRURL = prURL
		j.FinishedAt = now
	}); err != nil {
		return fmt.Errorf("update job to DONE: %w", err)
	}
	// Mirror to admiral_tasks — source of truth for dispatch (GEO-50).
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.PRURL = prURL
		t.ClaudeSessionID = f.claudeSessionID
		t.FinishedAt = now
	})

	// Spawn CI watcher (non-blocking). Watches GitHub check runs and posts
	// results to Linear thread. On failure, transitions admiral_tasks to
	// FAILED with reason "ci_failed" (GEO-54).
	if !isNoop && prURL != "" && f.o.ciWatcher != nil {
		f.o.ciWatcher.WatchPR(f.ctx, prURL, f.repoDir, f.ev.SessionID, f.ev.IssueID, f.ghUser)
	}

	mention := f.creatorMention()
	var doneBody string
	if isNoop {
		doneBody = fmt.Sprintf(
			"%sNo diff produced — task understood as noop, no PR opened.\n\nWorktree: `%s`\nBranch: `%s`",
			mention, f.worktreePath, f.branch)
	} else {
		doneBody = fmt.Sprintf(
			"%sDone. PR opened: %s\n\nWorktree: `%s`\nBranch: `%s`",
			mention, prURL, f.worktreePath, f.branch)
	}
	if gateAttempts > 0 {
		// Tell reviewers whether the change landed cleanly (1 attempt) or
		// needed retry rounds (2+).
		doneBody += fmt.Sprintf("\n\n_(admiral build gate: passed after %d attempt(s))_", gateAttempts)
	}
	if err := f.postActivityWithRetry(linear.Response(doneBody)); err != nil {
		f.o.logger.Error("final_activity_push_failed",
			"session", f.ev.SessionID, "err", err)
		_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
			j.State = store.JobStateDoneThreadInconsistent
		})
		f.persistAdmiralTask(func(t *store.AdmiralTask) {
			t.State = store.JobStateDoneThreadInconsistent
		})
		// Add PR body footer as fallback signal.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = f.addInconsistencyFooter(ctx)
		cancel()
	}

	// Linear post-PR state transitions (in_review / reviewed / completed /
	// canceled) are now driven by admiral-discoverer based on the live
	// GitHub PR state — autopilot only owns the "started" transition above
	// since it needs the in-process knowledge of "claude run is starting
	// now". The completed transition used to live here; removed in the
	// task-lifecycle refactor.

	f.cleanupWorktree(cleanupDelete)
	return nil
}

// prepareResume resolves the issue, its repo and the gh account the resumed
// run must act as. It runs before any work, so a resume never starts without
// an identity — every gh call of the resume (branch push, PR comment, CI
// checks) would otherwise authenticate as whichever account happens to be
// active on the host.
func (o *Orchestrator) prepareResume(f *flow, ev linear.AgentEvent) error {
	issue, err := o.lc.GetIssue(f.ctx, ev.IssueID)
	if err != nil {
		return fmt.Errorf("fetch issue: %w", err)
	}
	f.teamID = issue.TeamID
	return f.bindIdentity(issue.ProjectID)
}

// executeResume resumes a claude session on the original branch/PR.
// For TIMED_OUT jobs, updates the original job row to DONE.
// For prompted events, creates a new DONE row for the new session.
func (f *flow) executeResume() error {
	f.postActivity(linear.Thought("Resuming previous session...", true))

	// The caller (runFix) resolves the repo and the gh account before the
	// run starts. The resumed run comments on the PR and reads its state, so
	// without an identity every gh call of it would fall back to the host's
	// active account — refuse to start instead.
	if f.ghUser == "" {
		return errGhUserUnset(f.projectID)
	}

	if err := f.ensureWorktree(); err != nil {
		return fmt.Errorf("ensure worktree: %w", err)
	}

	f.postActivity(linear.Action("claude_resume",
		fmt.Sprintf("claude -p --resume in %s", f.worktreePath),
		""))
	if err := f.openStreamFile(); err != nil {
		return fmt.Errorf("open stream file: %w", err)
	}
	defer f.closeStreamFile()
	if err := f.runClaudeResume(f.ev.UserMessage); err != nil {
		return fmt.Errorf("claude resume: %w", err)
	}

	if err := f.pushBranch(); err != nil {
		return fmt.Errorf("push: %w", err)
	}

	f.prURL = f.job.PRURL
	f.postActivity(linear.Response("Updated PR with follow-up: " + f.prURL))

	// Use the original job's session ID so TIMED_OUT resumes update the
	// original row (not a new one) and prompted resumes create a new row.
	sessionID := f.job.AgentSessionID
	if err := f.o.db.UpdateAutopilotJob(sessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateDone
		j.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	}); err != nil {
		return fmt.Errorf("update job to DONE: %w", err)
	}

	f.cleanupWorktree(cleanupDelete)
	return nil
}

// executeResumeFromTimeout continues a timed-out claude session in its
// original worktree, then opens (or reuses) a PR. Mirrors execute()'s
// post-claude path but skips fresh-worktree setup — the timed-out attempt
// already created one, and dispatchResume guarantees it's still on disk.
func (f *flow) executeResumeFromTimeout() error {
	f.postActivity(linear.Thought("Resuming previous timed-out session...", true))

	issue, err := f.o.lc.GetIssue(f.ctx, f.ev.IssueID)
	if err != nil {
		return fmt.Errorf("fetch issue: %w", err)
	}
	f.teamID = issue.TeamID
	// runResume resolved the repo and the gh account this run must act as
	// before the flow started; re-resolving would only repeat the same store
	// lookup. Only a flow that arrives here unbound resolves it itself.
	if f.ghUser == "" {
		if err := f.bindIdentity(issue.ProjectID); err != nil {
			return err
		}
	}

	if err := f.ensureWorktree(); err != nil {
		return fmt.Errorf("ensure worktree: %w", err)
	}

	f.postActivity(linear.Action("claude_resume",
		fmt.Sprintf("claude -p --resume in %s", f.worktreePath),
		""))
	if err := f.openStreamFile(); err != nil {
		return fmt.Errorf("open stream file: %w", err)
	}
	defer f.closeStreamFile()

	// A non-empty prompt cues claude to continue rather than wait for input.
	// The actual continuation context lives in the resumed session itself.
	if err := f.runClaudeResume(f.resumeUserMessage()); err != nil {
		return fmt.Errorf("claude resume: %w", err)
	}

	f.postActivity(linear.Action("ensure_pr",
		fmt.Sprintf("gh pr (%s -> %s)", f.branch, f.baseBranch),
		""))
	prURL, err := f.ensurePR(issue)
	isNoop := errors.Is(err, errPRNoCommits)
	if err != nil && !isNoop {
		return fmt.Errorf("ensure PR: %w", err)
	}
	f.prURL = prURL

	now := time.Now().UTC().Format(time.RFC3339)
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateDone
		j.PRURL = prURL
		j.FinishedAt = now
	}); err != nil {
		return fmt.Errorf("update job to DONE: %w", err)
	}
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.PRURL = prURL
		t.FinishedAt = now
	})

	if !isNoop && prURL != "" && f.o.ciWatcher != nil {
		f.o.ciWatcher.WatchPR(f.ctx, prURL, f.repoDir, f.ev.SessionID, f.ev.IssueID, f.ghUser)
	}

	mention := f.creatorMention()
	var doneBody string
	if isNoop {
		doneBody = fmt.Sprintf(
			"%sResumed from timeout but produced no new diff.\n\nWorktree: `%s`\nBranch: `%s`",
			mention, f.worktreePath, f.branch)
	} else {
		doneBody = fmt.Sprintf(
			"%sResumed from timeout. PR: %s\n\nWorktree: `%s`\nBranch: `%s`",
			mention, prURL, f.worktreePath, f.branch)
	}
	if err := f.postActivityWithRetry(linear.Response(doneBody)); err != nil {
		f.o.logger.Error("final_activity_push_failed",
			"session", f.ev.SessionID, "err", err)
	}

	f.cleanupWorktree(cleanupDelete)
	return nil
}

// ensureWorktree re-enters the worktree if it still exists, or recreates it
// on the original branch if it was cleaned up. After the worktree is ready,
// it fetches origin/<branch> and refuses to proceed if origin has commits
// that are not ancestors of HEAD — i.e. someone pushed to the branch while
// admiral's previous run was timed out. Auto-rebase isn't safe (claude's
// unpushed work could conflict with the external commits), so this surfaces
// the divergence as an error and lets the caller mark the task failed.
func (f *flow) ensureWorktree() error {
	if _, err := os.Stat(f.job.WorktreePath); err == nil {
		f.worktreePath = f.job.WorktreePath
		f.branch = f.job.Branch
	} else {
		// Worktree was cleaned up; recreate it on the original branch.
		// Local refs/heads/<branch> still has admiral's prior commits in the
		// parent repo's object store (worktree removal doesn't delete refs),
		// so checking out the local branch ref preserves work in progress.
		cmd := exec.Command("git", "fetch", "origin", f.job.Branch)
		cmd.Dir = f.repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git fetch %s: %w (%s)", f.job.Branch, err, out)
		}

		cmd = exec.Command("git", "worktree", "add", f.job.WorktreePath, f.job.Branch)
		cmd.Dir = f.repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git worktree add: %w (%s)", err, out)
		}

		f.worktreePath = f.job.WorktreePath
		f.branch = f.job.Branch
	}

	if err := applyBotIdentityToWorktree(f.ctx, f.worktreePath, f.o.cfg.BotIdentity); err != nil {
		f.o.logger.Warn("autopilot_bot_identity_apply_failed",
			"session", f.ev.SessionID, "branch", f.branch, "err", err)
	}

	if err := f.checkBranchDiverged(); err != nil {
		return err
	}
	return nil
}

// errBranchDiverged is the sentinel wrapped into the error returned by
// checkBranchDiverged when origin has commits not in HEAD. Used by markFailed
// to keep the worktree on disk so the user can manually rebase and push.
var errBranchDiverged = errors.New("branch diverged")

// checkBranchDiverged fetches origin/<branch> and returns an error wrapping
// errBranchDiverged if origin has commits that are not in the worktree's HEAD.
// The reuse path of ensureWorktree doesn't fetch on its own, so this also
// covers the case where the worktree was kept across a timed-out run while
// someone pushed externally.
//
// If origin/<branch> does not exist (exit 128, stderr
// "couldn't find remote ref" — the normal state for a timed-out claude run
// that produced 0 commits, or for any never-pushed branch), the divergence
// check is vacuous: there is no remote state to compare against. We skip it
// with a warning and let the caller proceed, so resume works off the local
// session context rather than failing at this gate. Other fetch failures
// (network, auth, partial-clone errors) keep the original hard-error path.
func (f *flow) checkBranchDiverged() error {
	if f.branch == "" {
		return fmt.Errorf("checkBranchDiverged: f.branch is empty")
	}
	cmd := exec.Command("git", "fetch", "origin", f.branch)
	cmd.Dir = f.worktreePath
	fetchOut, fetchErr := cmd.CombinedOutput()
	if fetchErr != nil {
		// No remote ref for this branch (never pushed, or the remote branch
		// was deleted). Nothing to diverge against, so the divergence check
		// is vacuous — skip it and let resume continue against the local
		// session context. Other fetch failures (network, auth, partial-clone
		// errors) keep the original hard-error path so they remain visible.
		if strings.Contains(string(fetchOut), "couldn't find remote ref") {
			f.o.logger.Warn("branch_diverged_check_skipped_no_remote_ref",
				"branch", f.branch,
				"worktree", f.worktreePath)
			return nil
		}
		return fmt.Errorf("git fetch origin %s in worktree: %w (%s)", f.branch, fetchErr, fetchOut)
	}

	// `merge-base --is-ancestor origin/<branch> HEAD` exits 0 when origin is
	// an ancestor of HEAD (local equal or ahead — push will fast-forward) and
	// 1 when origin has commits HEAD doesn't have (push would be rejected).
	originRef := "origin/" + f.branch
	cmd = exec.Command("git", "merge-base", "--is-ancestor", originRef, "HEAD")
	cmd.Dir = f.worktreePath
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return fmt.Errorf(
			"%w: %s has commits not in the resume worktree at %s (external push?); "+
				"admiral will not auto-rebase. Inside that worktree, run "+
				"`git pull --rebase origin %s` and resolve conflicts, then "+
				"`git push origin %s`. admiral's task is marked failed and will not retry",
			errBranchDiverged, originRef, f.worktreePath, f.branch, f.branch)
	}
	return fmt.Errorf("git merge-base --is-ancestor %s HEAD: %w", originRef, err)
}

// runClaudeResume spawns `claude -p --resume` in stream-json mode inside the worktree.
//
// The argv construction is delegated to claudeclient.PrepareCmd so the
// argv-vs-argv-size-cap (E2BIG) defense lives in one place — see
// internal/claudeclient. The stream-json drain + the MCP-config
// lifecycle stay local because they fan out to per-event handlers and
// own a temp file outside the helper's purview.
func (f *flow) runClaudeResume(userMessage string) error {
	extraArgs := []string{
		"--resume", f.job.ClaudeSessionID,
		"--output-format", "stream-json",
		"--verbose",
		"--dangerously-skip-permissions",
	}
	var mcpCfgPath string
	if p, err := f.writeMCPConfig(); err != nil {
		f.o.logger.Warn("mcp_config_write_failed", "err", err)
	} else if p != "" {
		extraArgs = append(extraArgs, "--mcp-config", p)
		mcpCfgPath = p
	}
	cctx, cancel := context.WithTimeout(f.ctx, time.Duration(f.o.cfg.MaxRunSeconds)*time.Second)
	defer cancel()

	// The claude subprocess talks to GitHub too (it may inspect or push the
	// branch), so it inherits the repo's registered gh account — not
	// whichever account happens to be active on the host.
	env, err := f.ghEnv(f.ctx)
	if err != nil {
		return fmt.Errorf("resolve gh account %q: %w", f.ghUser, err)
	}
	env = appendBotIdentityEnv(append(env,
		"CLAUDE_AUTOPILOT_ISSUE="+f.ev.IssueIdentifier,
		"CLAUDE_AUTOPILOT_SESSION="+f.ev.SessionID,
		"ADMIRAL_DB_PATH="+f.o.dbPath,
		"ADMIRAL_ISSUE_ID="+f.ev.IssueID,
		"ADMIRAL_ISSUE_IDENTIFIER="+f.ev.IssueIdentifier,
		"ADMIRAL_LINEAR_SESSION="+f.ev.SessionID,
		"ADMIRAL_CLAUDE_SESSION="+f.job.ClaudeSessionID,
		"ADMIRAL_WORKTREE_PATH="+f.worktreePath,
	), f.o.cfg.BotIdentity)

	cmd, dumpPath := claudeclient.PrepareCmd(cctx, f.o.cfg.ClaudeBin,
		f.worktreePath, env, userMessage, extraArgs, "")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		// Pre-Start failures: keep dump + mcpCfg for debugging (the mcp cfg
		// is intentionally left in place too).
		if dumpPath != "" {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", err.Error())
		}
		return fmt.Errorf("claude stdout pipe: %w (prompt dumped to %s)", err, dumpPath)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		if dumpPath != "" {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", err.Error())
		}
		return fmt.Errorf("claude stderr pipe: %w (prompt dumped to %s)", err, dumpPath)
	}
	if err := cmd.Start(); err != nil {
		if dumpPath != "" {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", err.Error())
			return fmt.Errorf("%w (prompt dumped to %s)", err, dumpPath)
		}
		if mcpCfgPath != "" {
			os.Remove(mcpCfgPath)
		}
		return fmt.Errorf("claude start: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); f.drainStreamJSON(stdout) }()
	go func() {
		defer wg.Done()
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 0, 1024*1024), 4*1024*1024)
		for s.Scan() {
			f.o.logger.Warn("claude_stderr", "issue", f.ev.IssueIdentifier, "line", s.Text())
		}
	}()
	wg.Wait()

	waitErr := cmd.Wait()
	// mcpCfg is short-lived; safe to remove unconditionally.
	if mcpCfgPath != "" {
		os.Remove(mcpCfgPath)
	}
	// dumpPath only exists when the prompt overflowed the budget. The
	// E2BIG defence on the boundary check should make this rare; on
	// success, remove; on failure, log + keep.
	if dumpPath != "" {
		if waitErr != nil {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", waitErr.Error())
		} else if rerr := os.Remove(dumpPath); rerr != nil && !os.IsNotExist(rerr) {
			f.o.logger.Warn("claude_prompt_dump_remove_failed", "path", dumpPath, "err", rerr)
		}
	}
	if waitErr != nil {
		if errors.Is(cctx.Err(), context.Canceled) {
			// A cancelled run (shutdown) is not a timeout: callers route
			// DeadlineExceeded to the timeout path, which would report a
			// restart as "task timed out".
			return fmt.Errorf("claude exit: %w: %w", waitErr, context.Canceled)
		}
		if cctx.Err() != nil {
			return fmt.Errorf("claude exit: %w: %w", waitErr, context.DeadlineExceeded)
		}
		return fmt.Errorf("claude exit: %w", waitErr)
	}
	return nil
}

// pushBranch pushes the branch to origin without creating a PR.
func (f *flow) pushBranch() error {
	cmd := exec.Command("git", "push", "origin", f.branch)
	cmd.Dir = f.worktreePath
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push: %w (%s)", err, out)
	}
	return nil
}

// openStreamFile opens the per-job stream log file for appending. The file
// is created if it doesn't exist (0o644).
func (f *flow) openStreamFile() error {
	path := filepath.Join(f.o.cfg.JobStreamsDir, f.ev.SessionID+".jsonl")
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	f.streamFile = fh
	if f.o.db != nil {
		_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
			j.StreamLogPath = path
		})
	}
	return nil
}

// closeStreamFile closes the stream log file. Safe to call on nil.
func (f *flow) closeStreamFile() {
	if f.streamFile != nil {
		f.streamFile.Close()
		f.streamFile = nil
	}
}

// markAlreadyMerged is the success path for the "branch already in main"
// short-circuit. It posts a courtesy Linear response, marks the autopilot
// job DONE pointing at the existing PR, and skips worktree creation
// entirely. Returns nil so flow.run() treats the job as cleanly finished.
func (f *flow) markAlreadyMerged(prURL, mergeSHA string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateDone
		j.PRURL = prURL
		j.Branch = f.branch
		j.FinishedAt = now
	}); err != nil {
		f.o.logger.Warn("mark_already_merged_update_failed",
			"err", err, "session", f.ev.SessionID)
	}
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.PRURL = prURL
		t.Branch = f.branch
		t.FinishedAt = now
	})

	mention := f.creatorMention()
	shortSHA := mergeSHA
	if len(shortSHA) > 12 {
		shortSHA = shortSHA[:12]
	}
	body := fmt.Sprintf(
		"%sAlready merged. Nothing to do.\n\nPR: %s\nMerge: `%s`",
		mention, prURL, shortSHA)
	if err := f.postActivityWithRetry(linear.Response(body)); err != nil {
		f.o.logger.Warn("mark_already_merged_post_failed",
			"err", err, "session", f.ev.SessionID)
	}
	f.o.logger.Info("autopilot_already_merged",
		"issue", f.ev.IssueIdentifier, "session", f.ev.SessionID,
		"pr", prURL, "sha", mergeSHA)
	return nil
}

// creatorMention returns the "@<handle> " prefix used to ping the agent
// session creator on Linear thread replies. Linear's mention syntax is
// `@<displayName>` (the user's handle); using the user UUID does not
// trigger a notification. Falls back through DisplayName → Name → "" so
// we always emit something when the webhook payload omits a field, and
// returns "" when no human-readable identifier is known (in which case
// callers prepend nothing).
func (f *flow) creatorMention() string {
	handle := f.ev.CreatorDisplayName
	if handle == "" {
		handle = f.ev.CreatorName
	}
	if handle == "" {
		return ""
	}
	return "@" + handle + " "
}

// markActiveSessionDuplicate is the short-circuit path when another
// autopilot session for the same Linear issue is still in flight. The new
// session is recorded as CANCELLED (so it doesn't sit forever in
// RECEIVED), a courtesy reply is posted on the new thread, and no
// worktree is created. The prior session is left untouched — it owns the
// work.
func (f *flow) markActiveSessionDuplicate(priorSessionID string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateCancelled
		j.Branch = f.branch
		j.Error = "duplicate_active_session: prior session " + priorSessionID
		j.FinishedAt = now
	}); err != nil {
		f.o.logger.Warn("mark_active_session_duplicate_update_failed",
			"err", err, "session", f.ev.SessionID)
	}
	// Note: we do NOT update admiral_tasks here. The active prior session
	// owns the live admiral_tasks row and is mid-execute; mutating it from
	// this duplicate path would corrupt the prior run's state.

	body := fmt.Sprintf(
		"%sadmiral is already working on this issue (session `%s`). Not dispatching a duplicate. Wait for it to finish, or cancel the prior session and re-mention with /rerun.",
		f.creatorMention(), priorSessionID)
	if err := f.postActivityWithRetry(linear.Response(body)); err != nil {
		f.o.logger.Warn("mark_active_session_duplicate_post_failed",
			"err", err, "session", f.ev.SessionID)
	}
	f.o.logger.Info("autopilot_active_session_duplicate",
		"issue", f.ev.IssueIdentifier, "session", f.ev.SessionID,
		"prior_session", priorSessionID)
	return nil
}

// markOpenPRByOther is the short-circuit path when a human has already opened
// a PR for the deterministic branch. It posts a courtesy Linear response,
// marks the job DONE pointing at the existing PR, and skips worktree creation
// entirely. Returns nil so flow.run() treats the job as cleanly finished.
func (f *flow) markOpenPRByOther(prURL, author string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateDone
		j.PRURL = prURL
		j.Branch = f.branch
		j.FinishedAt = now
	}); err != nil {
		f.o.logger.Warn("mark_open_pr_by_other_update_failed",
			"err", err, "session", f.ev.SessionID)
	}
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.PRURL = prURL
		t.Branch = f.branch
		t.FinishedAt = now
	})

	body := fmt.Sprintf(
		"%sOpen PR already exists at %s by @%s — admiral is not duplicating work. Re-mention me with /rerun after that PR is merged or closed if you still need follow-up.",
		f.creatorMention(), prURL, author)
	if err := f.postActivityWithRetry(linear.Response(body)); err != nil {
		f.o.logger.Warn("mark_open_pr_by_other_post_failed",
			"err", err, "session", f.ev.SessionID)
	}
	f.o.logger.Info("autopilot_open_pr_by_other",
		"issue", f.ev.IssueIdentifier, "session", f.ev.SessionID,
		"pr", prURL, "author", author)
	return nil
}

// shuttingDown reports whether the process is winding down: main roots
// every run in the signal context, so a cancelled root means "stop", not
// "this work is broken".
func (o *Orchestrator) shuttingDown() bool {
	return o.rootCtx != nil && o.rootCtx.Err() != nil
}

// failTaskUnlessShuttingDown writes FAILED for a run failure, except while
// the process is winding down — there the task is resumable, and FAILED is
// terminal for /resume and the reconciler.
func (o *Orchestrator) failTaskUnlessShuttingDown(issueID string, runErr error) {
	now := time.Now().UTC().Format(time.RFC3339)
	_ = o.db.UpdateAdmiralTask(issueID, func(t *store.AdmiralTask) {
		if o.shuttingDown() {
			t.State = store.JobStateTimedOut
			t.Error = store.InterruptedByShutdown
			t.FinishedAt = now
			return
		}
		t.State = store.JobStateFailed
		t.Error = runErr.Error()
	})
}

// alreadyTerminal reports whether the row already reached a state that
// describes the work (e.g. the build gate persisted FAILED before the
// shutdown arrived). Overwriting that with "interrupted" would make the
// reconciler resume a task whose build genuinely fails.
func (f *flow) alreadyTerminal() bool {
	if f.ev.IssueID == "" {
		return false
	}
	t, err := f.o.db.GetAdmiralTaskByIssue(f.ev.IssueID)
	if err != nil || t == nil {
		return false
	}
	switch t.State {
	case store.JobStateFailed, store.JobStateDone, store.JobStateDoneMerged,
		store.JobStateCancelled, store.JobStateDoneThreadInconsistent:
		return true
	}
	return false
}

// markInterrupted records a run that was stopped by a shutdown: TIMED_OUT
// with the interrupted reason, which /resume accepts and the boot reconciler
// picks up to continue the same attempt automatically.
func (f *flow) markInterrupted(runErr error) {
	if f.gateFailed {
		// The gate did not pass on this run — the resume path skips the
		// verify gate, so interrupt-resumable (TIMED_OUT + marker) would
		// let the reconciler auto-resume gate-killed code past the gate.
		// Land FAILED with rerun guidance instead; a row this failure
		// already settled terminal is left alone.
		if !f.alreadyTerminal() {
			f.settleGateFailedByShutdown()
		}
		return
	}
	// A row that already reached a terminal state describes the work (the
	// build gate wrote FAILED, say). Overwriting it with "interrupted" makes
	// the reconciler resume a task whose build deterministically fails. The
	// guard lives HERE because markFailed and markTimedOut both delegate to
	// this function during shutdown.
	if f.alreadyTerminal() {
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	reason := store.InterruptedByShutdown
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		reason = store.InterruptedByShutdown + ": " + truncate(runErr.Error(), 200)
	}
	_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateTimedOut
		j.Error = reason
		j.FinishedAt = now
	})
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateTimedOut
		t.Error = reason
		t.FinishedAt = now
	})
	// A resume flow that was interrupted never actually retried the task;
	// give its credit back so restarts alone cannot exhaust the budget.
	if f.job != nil {
		f.o.db.RefundAutoResumeCount(f.ev.IssueID)
	}
	f.o.logger.Info("run_interrupted_by_shutdown",
		"issue", f.ev.IssueIdentifier, "session", f.ev.SessionID)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Only promise auto-resume when the reconciler will be able to: no
	// recorded claude session or worktree means it escalates instead, and
	// the thread must not hear two contradictory stories.
	// Decide from the PERSISTED row, which is what the reconciler checks.
	// The flow's in-memory fields lag (worktreePath is only set inside
	// ensureWorktree, resume flows keep the session on the job), so trusting
	// them made the notice contradict what happened on the next boot.
	outcome := "will resume automatically on the next start"
	if !f.resumableAfterRestart() {
		outcome = "could not be resumed automatically — reply `/rerun` on the issue after the restart"
	}
	body := f.creatorMention() + "admiral is restarting — this run was stopped mid-flight and " + outcome + ".\n\n"
	if f.branch != "" {
		body += "Branch: `" + f.branch + "`"
	}
	_ = f.o.lc.PostAgentActivity(ctx, f.ev.SessionID, linear.Response(body))
}

func (f *flow) markFailed(runErr error) {
	// A run killed by shutdown is not a failure: the work is resumable, and
	// FAILED is terminal for both /resume and the reconciler, so stamping it
	// would strand the task exactly when the next boot could have continued
	// it. Record it as interrupted instead.
	if f.o.shuttingDown() {
		f.markInterrupted(runErr)
		return
	}

	// A row that already reached a terminal state describes the work (the
	// build gate wrote FAILED with its own detailed thread message, say).
	// Re-stamping it and posting the generic "admiral failed" body would
	// duplicate the message and blur the specific diagnosis. The worktree
	// cleanup below still runs.
	if !f.alreadyTerminal() {
		now := time.Now().UTC().Format(time.RFC3339)
		_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
			j.State = store.JobStateFailed
			j.Error = runErr.Error()
			j.FinishedAt = now
		})
		f.persistAdmiralTask(func(t *store.AdmiralTask) {
			t.State = store.JobStateFailed
			t.Error = runErr.Error()
			t.FinishedAt = now
		})
		// Use a fresh short ctx in case the parent is already done.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		mention := f.creatorMention()
		body := mention + "admiral failed: " + truncate(runErr.Error(), 1500)
		if f.worktreePath != "" {
			body += "\n\nWorktree: `" + f.worktreePath + "`"
		}
		if f.branch != "" {
			body += "\nBranch: `" + f.branch + "`"
		}
		if j, err := f.o.db.GetAutopilotJob(f.ev.SessionID); err == nil && j.StreamLogPath != "" {
			body += "\n\nStream log: " + j.StreamLogPath
		}
		// Post on the fresh ctx, not flow.ctx: the failing error may have
		// raced budget expiry without wrapping it, and the budget ctx can be
		// dead while Linear is perfectly reachable.
		err := f.postActivityWithRetryCtx(ctx, linear.ErrorActivity(body))
		if err != nil {
			f.o.logger.Error("final_activity_push_failed",
				"session", f.ev.SessionID, "err", err)
			_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
				j.State = store.JobStateDoneThreadInconsistent
			})
			_ = f.addInconsistencyFooter(ctx)
		}
	}
	// On branch divergence the error message instructs the user to rebase
	// inside the worktree and push manually — keep it on disk so that
	// instruction is actionable. The worktree will be cleaned up on the next
	// admiral task lifecycle (e.g. /rerun) that reuses or replaces it.
	if errors.Is(runErr, errBranchDiverged) {
		f.o.logger.Info("mark_failed_keep_worktree_for_manual_rebase",
			"session", f.ev.SessionID, "worktree", f.worktreePath)
		return
	}
	f.cleanupWorktree(cleanupArchive)
}

func (f *flow) markTimedOut(runErr error) {
	f.markTimedOutWithMessage(runErr, f.timedOutMessage())
}

// timedOutMessage renders the /resume affordance message for a run-length
// timeout. A gate-expiry timeout is different: the build never passed, and
// the resume path does not re-run the verify gate, so the message steers to
// /rerun instead of advertising resume.
func (f *flow) timedOutMessage() string {
	truncatedSession := f.claudeSessionID
	if len(truncatedSession) > 8 {
		truncatedSession = truncatedSession[:8]
	}
	if f.gateExpired {
		body := "Run budget expired during the build gate. The worktree is preserved — " +
			"prefer /rerun over /resume: " + rerunSteerNote() + ".\n\n" +
			"Worktree (fix-forward commits there are discarded by /rerun): `" + f.worktreePath + "`"
		if f.gateExpiredBuildTail != "" {
			body += "\n\nLast build output tail:\n```\n" + f.gateExpiredBuildTail + "\n```"
		}
		if truncatedSession != "" {
			body += "\n\n(claude session: " + truncatedSession + "...)"
		}
		return body
	}
	if f.claudeSessionID == "" {
		// The run died before claude started (e.g. the pre-bindRepo window's
		// deadline): there is no session to resume, so no resume affordance.
		return "admiral hit a pre-run deadline before claude started. Reply `/rerun` to try again."
	}
	budget := time.Duration(f.o.cfg.MaxRunSeconds) * time.Second
	if f.outerBudget > 0 && errors.Is(f.ctx.Err(), context.DeadlineExceeded) {
		// The run budget itself expired — post-gate phases (ensurePR) run
		// under it, and the gate-expiry case is handled above. Name the
		// clock that actually fired, not the per-phase cap.
		budget = f.outerBudget
	}
	if f.verifyCmd != "" && f.outerBudget > 0 {
		// First run on a gated repo: steer to /rerun whichever clock fired.
		// (outerBudget is bindRepo's marker — resume-shaped flows know
		// verifyCmd too, but /rerun would abandon the PR a /fix is patching,
		// so they keep the historic wording.)
		return fmt.Sprintf(
			"Task timed out after %ds. The worktree is preserved — prefer /rerun over /resume: %s. (claude session: %s...)",
			int(budget.Seconds()), rerunSteerNote(), truncatedSession)
	}
	return fmt.Sprintf(
		"Task timed out after %ds. State preserved — re-mention me on this issue to resume from where I left off. (claude session: %s...)",
		int(budget.Seconds()), truncatedSession)
}

// rerunSteerNote renders the shared rationale for steering away from
// /resume when the verify gate has not passed. Used by the timeout
// messages, the /resume refusal, and the shutdown landing so the policy
// lives in one place and cannot drift between message and enforcement.
func rerunSteerNote() string {
	return "resuming continues without re-running the verify gate"
}

// deleteRemoteBranchBestEffort removes the branch from origin if claude
// defied the prompt and pushed. Best-effort: most calls no-op (branch never
// pushed) — a benign Debug log, not a warn. Callers whose run ctx is already
// dead (budget expiry, shutdown) pass a fresh short one; this cleanup must
// outlive the budget that expired. Latches only on SUCCESS: a transient
// push failure leaves the door open for a later caller with a healthy ctx;
// a successful push makes later calls no-ops (a deleted branch deletes
// twice without harm, but the tight shutdown window need not pay for it).
func (f *flow) deleteRemoteBranchBestEffort(ctx context.Context) {
	if f.remoteBranchCleaned {
		return
	}
	delErr := runCmd(ctx, f.worktreePath, "git", "push", "origin", "--delete", f.branch)
	if delErr == nil {
		f.remoteBranchCleaned = true
		f.o.logger.Info("first_run_gate_fail_cleaned_remote_branch", "branch", f.branch)
		return
	}
	f.o.logger.Debug("first_run_gate_fail_no_remote_branch_to_delete",
		"branch", f.branch, "err", delErr)
}

// gateExpiryErrPrefix marks a TIMED_OUT row whose run budget expired while
// the build gate was mid-verification (written by handleGateFailure).
// dispatchResume refuses these rows: resuming skips the verify gate. The
// writer and the check must change together.
const gateExpiryErrPrefix = "run budget expired during build gate"

// isGateExpiryTimeout reports whether a persisted task error describes a
// budget expiry that landed mid-gate.
func isGateExpiryTimeout(taskErr string) bool {
	return strings.HasPrefix(taskErr, gateExpiryErrPrefix)
}

// persistGateFailed writes the FAILED settlement shared by both gate-failure
// landings — the genuine failure and the shutdown landing — so the row pair
// (admiral_tasks + autopilot_jobs) stays in lockstep.
func (f *flow) persistGateFailed(errMsg string) {
	now := time.Now().UTC().Format(time.RFC3339)
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateFailed
		t.FinishedAt = now
		t.Error = errMsg
	})
	if jerr := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateFailed
		j.FinishedAt = now
		j.Error = errMsg
	}); jerr != nil {
		f.o.logger.Warn("update_job_state_on_gate_fail", "err", jerr)
	}
}

// settleGateFailedByShutdown lands a gate-killed run as FAILED with rerun
// guidance — used when shutdown and the gate's failure coincide (directly,
// or while the gate-expiry path was cleaning up). The resume path skips the
// verify gate, so the run must not stay auto-resumable: persisting FAILED
// makes runWithAttempt's markInterrupted no-op on the terminal row, keeping
// the reconciler away. All side work runs on a fresh short ctx — the run's
// own ctx is dead under shutdown (budget child of the canceled root).
func (f *flow) settleGateFailedByShutdown() {
	if f.gateSettled {
		return
	}
	f.gateSettled = true
	f.persistGateFailed("build gate interrupted by shutdown — verify gate did not pass")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f.deleteRemoteBranchBestEffort(ctx)
	body := f.creatorMention() +
		"The run was stopped by a restart while the build gate was mid-verification — " +
		"the verify gate did NOT pass, so this run will not auto-resume (" + rerunSteerNote() + "). " +
		"Reply `/rerun` to start over. Worktree: `" + f.worktreePath + "`"
	// One best-effort attempt on the fresh ctx: postActivityWithRetry would
	// retry against the dead run ctx and burn the shutdown window sleeping.
	if perr := f.o.lc.PostAgentActivity(ctx, f.ev.SessionID, linear.ErrorActivity(body)); perr != nil {
		f.o.logger.Warn("gate_shutdown_activity_push_failed",
			"session", f.ev.SessionID, "err", perr)
	}
}

// handleGateFailure settles a run whose build hard gate did not pass.
// Shutdown mid-gate lands the run as FAILED with rerun guidance (see
// settleGateFailedByShutdown). A run budget that expired mid-gate is a
// timeout, not a build failure — it flags the flow, cleans the remote
// branch under a fresh ctx, and returns the classified error for
// runWithAttempt to settle once; if shutdown lands during that cleanup, the
// run is settled FAILED too (leaving it unclassified would let runWithAttempt
// mark it interrupt-resumable, and the reconciler would auto-resume past the
// gate). Otherwise the gate genuinely failed: clean up any remote branch,
// surface the build tail on the thread, and persist FAILED.
func (f *flow) handleGateFailure(identifier string, gate VerifyRetryResult) error {
	// Set before anything else: every settle path below (and classification
	// via markInterrupted) must know the gate did not pass, no matter where
	// a shutdown lands.
	f.gateFailed = true
	if f.o.shuttingDown() {
		f.settleGateFailedByShutdown()
		return fmt.Errorf("build gate interrupted by shutdown — verify gate did not pass: %w", f.ctx.Err())
	}
	if errors.Is(f.ctx.Err(), context.DeadlineExceeded) {
		// The run budget expired mid-gate. Classification stays with
		// runWithAttempt — marking here AND returning a DeadlineExceeded
		// error would settle the row and post the message twice. The flag
		// steers timedOutMessage to /rerun guidance (resume skips the gate).
		f.o.logger.Warn("run_budget_expired_during_build_gate",
			"issue", identifier, "branch", f.branch, "attempts", gate.Attempts)
		f.gateExpired = true
		f.gateExpiredBuildTail = strings.TrimSpace(gate.LastBuildOutput)
		// Persist the timeout BEFORE the cleanup: a crash mid-cleanup must
		// not leave the row EXECUTING for the boot reconciler to auto-resume
		// past the verify gate. Classification upstream re-writes the same
		// TIMED_OUT row (benign) and posts once; a shutdown landing mid-
		// cleanup upgrades the row to FAILED via markInterrupted.
		f.persistTimedOut(fmt.Errorf("%s (attempts=%d)", gateExpiryErrPrefix, gate.Attempts))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		f.deleteRemoteBranchBestEffort(ctx)
		if f.o.shuttingDown() {
			// Shutdown landed while the cleanup ran — nothing is persisted
			// yet, so letting runWithAttempt classify would mark the row
			// interrupt-resumable and the reconciler would auto-resume a
			// run whose build never passed.
			f.settleGateFailedByShutdown()
			return fmt.Errorf("%s (attempts=%d), interrupted by shutdown: %w",
				gateExpiryErrPrefix, gate.Attempts, f.ctx.Err())
		}
		return fmt.Errorf("%s (attempts=%d): %w",
			gateExpiryErrPrefix, gate.Attempts, f.ctx.Err())
	}
	f.o.logger.Warn("first_run_build_gate_failed",
		"issue", identifier, "branch", f.branch,
		"attempts", gate.Attempts, "launch_err", gate.LaunchErr)
	gateErrMsg := fmt.Sprintf("build gate failed after %d attempt(s)", gate.Attempts)
	// Persist before ANY side work — the retried post (~7s ceiling) and the
	// remote-branch cleanup (a network call, up to the remaining budget) —
	// so a crash in either window cannot leave the gate-killed run
	// EXECUTING for the boot reconciler to auto-resume past the verify gate.
	f.persistGateFailed(gateErrMsg)
	f.deleteRemoteBranchBestEffort(f.ctx)
	body := fmt.Sprintf(
		"admiral could not get the build to pass after %d attempt(s). No PR opened.\n\n"+
			"Verify command: `%s`\nLast build output tail:\n```\n%s\n```",
		gate.Attempts, f.verifyCmd, strings.TrimSpace(gate.LastBuildOutput))
	if gate.LaunchErr != "" {
		body += fmt.Sprintf("\n\nadmiral launch error: %s", gate.LaunchErr)
	}
	// The detailed build report is this failure's only thread message
	// (markFailed skips already-terminal rows) — post it retried on a fresh
	// ctx so one transient blip cannot silence the failure entirely.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if perr := f.postActivityWithRetryCtx(ctx, linear.ErrorActivity(body)); perr != nil {
		f.o.logger.Warn("gate_fail_activity_push_failed", "issue", identifier, "err", perr)
		// FAILED rows have no thread-inconsistent stamp (that state is a
		// DONE variant) — record the delivery gap on the row's error text
		// instead, so the audit trail shows why no message arrived.
		f.persistGateFailed(gateErrMsg +
			fmt.Sprintf(" (thread report undelivered after retries: %v)", perr))
	}
	return fmt.Errorf("%s", gateErrMsg)
}

// markTimedOutBeforeStart records a /resume that failed its pre-flight, i.e.
// before claude ran. The state is TIMED_OUT so /resume stays available once
// the blocker is fixed, but the thread message names what actually happened:
// the run-length wording would tell the user a run timed out that never
// launched, hiding the real fix (e.g. registering the repo's gh account).
func (f *flow) markTimedOutBeforeStart(runErr error) {
	f.markTimedOutWithMessage(runErr, fmt.Sprintf("admiral: cannot resume — %v", runErr))
}

// markTimedOutWithMessage persists a TIMED_OUT run and reports body on the
// thread. Shared by the run-length timeout and the pre-flight failure above,
// which differ only in what they tell the user.
// persistTimedOut writes the TIMED_OUT dual-row settlement without posting.
// markTimedOutWithMessage uses it before its thread post; the gate-expiry
// branch of handleGateFailure uses it BEFORE its cleanup, so a crash
// mid-cleanup cannot leave the row EXECUTING for the boot reconciler to
// auto-resume past the verify gate.
func (f *flow) persistTimedOut(runErr error) {
	now := time.Now().UTC().Format(time.RFC3339)
	_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateTimedOut
		j.Error = runErr.Error()
		j.FinishedAt = now
	})
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateTimedOut
		t.Error = runErr.Error()
		t.FinishedAt = now
	})
}

func (f *flow) markTimedOutWithMessage(runErr error, body string) {
	// A run cut short by shutdown is resumable, and the reconciler only
	// recognises the interrupted marker: recording "fetch issue: context
	// canceled" here would drop the row out of automatic recovery.
	if f.o.shuttingDown() {
		f.markInterrupted(runErr)
		return
	}
	f.persistTimedOut(runErr)
	// Use a fresh short ctx in case the parent is already done.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Retry: on a gated repo this message is the only steer away from
	// /resume — a transient Linear blip must not silently drop it.
	_ = f.postActivityWithRetryCtx(ctx, linear.Response(f.creatorMention()+body))
	// NO cleanupWorktree: keep worktree for resume
}

// abortFixBeforeStart reports a /fix that failed before any work started
// (the issue, its repo, or the repo's gh account could not be resolved) and
// returns the task to DONE.
//
// FAILED would be wrong here: the prior run and its claude session are still
// valid, and /fix only dispatches from DONE — marking the task FAILED would
// force the user to /rerun (a new branch, the work redone) merely because,
// say, the repo's gh account had not been registered yet. DONE keeps /fix
// retryable once the blocker is fixed.
func (f *flow) abortFixBeforeStart(runErr error) {
	// A /fix stopped by shutdown never ran; recording it DONE would drop it
	// out of the reconciler's reach entirely. Route it to the interrupted
	// marker instead so the next boot continues it.
	if f.o.shuttingDown() {
		f.markInterrupted(runErr)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	// The per-session audit row did fail; only the aggregate task state is
	// rolled back.
	_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateFailed
		j.Error = runErr.Error()
		j.FinishedAt = now
	})
	f.persistAdmiralTask(func(t *store.AdmiralTask) {
		t.State = store.JobStateDone
		t.Error = ""
	})
	body := fmt.Sprintf("/fix did not start — %v\n\nThe previous run and its claude session are intact; mention me again with /fix once this is fixed.", runErr)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := f.o.lc.PostAgentActivity(ctx, f.ev.SessionID, linear.ErrorActivity(f.creatorMention()+body)); err != nil {
		f.o.logger.Error("fix_preflight_activity_failed",
			"session", f.ev.SessionID, "err", err)
	}
}

// cleanupMode controls whether cleanupWorktree deletes or archives the worktree.
type cleanupMode int

const (
	cleanupDelete cleanupMode = iota
	cleanupArchive
)

// cleanupWorktree removes or archives the worktree depending on mode.
// Best-effort: failures are logged at WARN but don't change job state.
// Order matters for delete: remove worktree before deleting branch (worktree
// references the branch). Archive mode preserves the branch.
func (f *flow) cleanupWorktree(mode cleanupMode) {
	if f.worktreePath == "" {
		return
	}
	switch mode {
	case cleanupDelete:
		f.removeWorktreeAndBranch()
	case cleanupArchive:
		f.archiveWorktree()
	}
}

// removeWorktreeAndBranch deletes the worktree and local branch.
// Order matters: remove worktree before deleting branch.
func (f *flow) removeWorktreeAndBranch() {
	cmd := exec.Command("git", "worktree", "remove", "--force", f.worktreePath)
	cmd.Dir = f.repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		f.o.logger.Warn("cleanup_worktree_remove_failed",
			"err", err, "out", string(out), "path", f.worktreePath)
	} else {
		f.o.logger.Info("cleanup_worktree_removed", "path", f.worktreePath)
	}

	if f.branch != "" {
		cmd := exec.Command("git", "branch", "-D", f.branch)
		cmd.Dir = f.repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			f.o.logger.Warn("cleanup_branch_delete_failed",
				"err", err, "out", string(out), "branch", f.branch)
		} else {
			f.o.logger.Info("cleanup_branch_deleted", "branch", f.branch)
		}
	}
}

// archiveWorktree copies the worktree to .worktrees-archive/ then removes
// the git registration. The branch is preserved for manual follow-up.
// Best-effort: if archive copy fails, the worktree is NOT removed to avoid
// data loss.
func (f *flow) archiveWorktree() {
	archiveRoot := filepath.Join(f.repoDir, ".worktrees-archive")
	if err := os.MkdirAll(archiveRoot, 0o755); err != nil {
		f.o.logger.Warn("archive_mkdir_failed", "err", err, "path", archiveRoot)
		return
	}

	issue := f.ev.IssueIdentifier
	if issue == "" {
		issue = f.ev.IssueID
	}
	if issue == "" {
		issue = "unknown"
	}
	archivePath := filepath.Join(
		archiveRoot,
		fmt.Sprintf("%s-%d", sanitizeForPath(issue), time.Now().Unix()),
	)

	// 1. Copy worktree to archive path.
	if err := copyDir(f.worktreePath, archivePath); err != nil {
		f.o.logger.Warn("archive_copy_failed",
			"err", err, "src", f.worktreePath, "dst", archivePath)
		return
	}

	// 2. Remove the worktree from git registration + filesystem.
	// 'git worktree remove --force' can fail in subtle ways: another
	// process still holds a handle to the dir, the directory drifted out
	// of git's metadata, fs permission flapped, etc. The archive copy
	// already succeeded so the diff is preserved; if git's cooperative
	// removal fails we fall back to a hard `os.RemoveAll` + `git worktree
	// prune` so the active worktrees dir doesn't leak (this was the
	// failure mode that motivated GEO-37 Bug B). If THAT also fails we
	// log loudly so a human can investigate.
	cmd := exec.Command("git", "worktree", "remove", "--force", f.worktreePath)
	cmd.Dir = f.repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		f.o.logger.Warn("archive_worktree_remove_failed",
			"err", err, "out", string(out), "path", f.worktreePath,
			"action", "falling back to os.RemoveAll + git worktree prune")
		if removeErr := os.RemoveAll(f.worktreePath); removeErr != nil {
			f.o.logger.Error("archive_worktree_force_remove_failed",
				"err", removeErr, "path", f.worktreePath,
				"action", "manual cleanup required — directory will leak")
		} else {
			pruneCmd := exec.Command("git", "worktree", "prune")
			pruneCmd.Dir = f.repoDir
			if pruneOut, pruneErr := pruneCmd.CombinedOutput(); pruneErr != nil {
				f.o.logger.Warn("archive_worktree_prune_failed",
					"err", pruneErr, "out", string(pruneOut),
					"hint", "git's worktree list may show a stale entry until the next prune")
			} else {
				f.o.logger.Info("archive_worktree_force_removed",
					"path", f.worktreePath)
			}
		}
	}

	// 3. Branch is intentionally NOT deleted — user can checkout later.

	f.o.logger.Info("archive_worktree_done",
		"issue", issue, "path", archivePath)
}

// copyDir copies src to dst recursively using pure Go (no external commands).
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		return copyFile(path, target, info.Mode())
	})
}

// copyFile copies a single file from src to dst.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

// configureWorktreeIgnores writes .git/info/exclude entries inside the
// worktree so claude's session artifacts (currently `.omc/`) don't get
// staged when the orchestrator does its post-run `git add -A`. Worktree
// ignores live alongside the worktree's gitdir, which we resolve via
// `git rev-parse --git-dir` (in a worktree, `.git` is a file, not a dir,
// so we can't hardcode the path).
func (f *flow) configureWorktreeIgnores() error {
	out, err := captureCmd(f.ctx, f.worktreePath, "git", "rev-parse", "--git-dir")
	if err != nil {
		return fmt.Errorf("git rev-parse --git-dir: %w (output: %s)", err, truncate(out, 200))
	}
	gitDir := strings.TrimSpace(out)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(f.worktreePath, gitDir)
	}
	infoDir := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return fmt.Errorf("mkdir info: %w", err)
	}
	excludeFile := filepath.Join(infoDir, "exclude")
	existing, _ := os.ReadFile(excludeFile)
	if strings.Contains(string(existing), "# admiral-autopilot") {
		return nil
	}
	fh, err := os.OpenFile(excludeFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open exclude: %w", err)
	}
	defer fh.Close()
	_, err = fh.WriteString("\n# admiral-autopilot — claude/omc session artifacts\n.omc/\n")
	return err
}

// createWorktree fetches origin/<base> and creates a fresh worktree. If the
// directory already exists (e.g. a prior failed run), it's removed first.
func (f *flow) createWorktree() error {
	repo := f.repoDir
	base := f.baseBranch
	if err := runCmd(f.ctx, repo, "git", "fetch", "origin", base); err != nil {
		return fmt.Errorf("git fetch origin %s: %w", base, err)
	}
	_ = runCmd(f.ctx, repo, "git", "worktree", "remove", "--force", f.worktreePath)
	_ = os.RemoveAll(f.worktreePath)
	_ = runCmd(f.ctx, repo, "git", "branch", "-D", f.branch)

	if err := os.MkdirAll(filepath.Dir(f.worktreePath), 0o755); err != nil {
		return fmt.Errorf("mkdir worktree parent: %w", err)
	}
	if err := runCmd(f.ctx, repo, "git", "worktree", "add",
		"-b", f.branch, f.worktreePath, "origin/"+base); err != nil {
		return fmt.Errorf("git worktree add: %w", err)
	}
	if err := applyBotIdentityToWorktree(f.ctx, f.worktreePath, f.o.cfg.BotIdentity); err != nil {
		f.o.logger.Warn("autopilot_bot_identity_apply_failed",
			"session", f.ev.SessionID, "branch", f.branch, "err", err)
	}
	return nil
}

// runClaude spawns `claude -p` in stream-json mode inside the worktree and
// drains stdout until exit.
func (f *flow) runClaude(issue *linear.Issue) error {
	prompt := buildPrompt(f.o.cfg.AutopilotSkill, issue, f.ev, f.branch, f.baseBranch)

	claudeSessionID := uuid.NewString()
	if err := f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.ClaudeSessionID = claudeSessionID
	}); err != nil {
		f.o.logger.Warn("update_claude_session_id_failed", "session", f.ev.SessionID, "err", err)
	}
	// Mirror the session id to admiral_tasks *immediately* (before launch).
	// The /resume precheck reads admiral_tasks.ClaudeSessionID; without this
	// mirror the field is only populated on the success path (line ~1397),
	// so a 30-min timeout leaves the field empty and /resume rejects with
	// "no claude session id" even though autopilot_jobs has it. Discovered
	// via GEO-276 attempt_n=1 (2026-06-30).
	if err := f.o.db.UpdateAdmiralTask(f.ev.IssueID, func(t *store.AdmiralTask) {
		t.ClaudeSessionID = claudeSessionID
	}); err != nil {
		f.o.logger.Warn("update_admiral_task_claude_session_id_failed",
			"session", f.ev.SessionID, "issue", f.ev.IssueID, "err", err)
	}
	f.claudeSessionID = claudeSessionID

	extraArgs := []string{
		"--session-id", claudeSessionID,
		"--output-format", "stream-json",
		"--verbose",
		// --dangerously-skip-permissions is Claude Code's canonical
		// "non-interactive headless" switch: auto-allows Edit/Write AND Bash
		// (so git/gh actually run). Without it, -p silently denies bash
		// because the permission prompt has nobody to answer it. Acceptable
		// here because the worktree is throwaway + the daemon already
		// chose this binary on purpose.
		"--dangerously-skip-permissions",
	}
	var mcpCfgPath string
	if p, err := f.writeMCPConfig(); err != nil {
		f.o.logger.Warn("mcp_config_write_failed", "err", err)
	} else if p != "" {
		extraArgs = append(extraArgs, "--mcp-config", p)
		mcpCfgPath = p
	}
	cctx, cancel := context.WithTimeout(f.ctx, time.Duration(f.o.cfg.MaxRunSeconds)*time.Second)
	defer cancel()

	// The claude subprocess talks to GitHub too (it may inspect or push the
	// branch), so it inherits the repo's registered gh account — not
	// whichever account happens to be active on the host.
	env, err := f.ghEnv(f.ctx)
	if err != nil {
		return fmt.Errorf("resolve gh account %q: %w", f.ghUser, err)
	}
	env = appendBotIdentityEnv(append(env,
		"CLAUDE_AUTOPILOT_ISSUE="+issue.Identifier,
		"CLAUDE_AUTOPILOT_SESSION="+f.ev.SessionID,
		// Inherited by admiral-mcp-ask subprocess (via claude's env).
		"ADMIRAL_DB_PATH="+f.o.dbPath,
		"ADMIRAL_ISSUE_ID="+f.ev.IssueID,
		"ADMIRAL_ISSUE_IDENTIFIER="+f.ev.IssueIdentifier,
		"ADMIRAL_LINEAR_SESSION="+f.ev.SessionID,
		"ADMIRAL_CLAUDE_SESSION="+claudeSessionID,
		"ADMIRAL_WORKTREE_PATH="+f.worktreePath,
	), f.o.cfg.BotIdentity)

	cmd, dumpPath := claudeclient.PrepareCmd(cctx, f.o.cfg.ClaudeBin,
		f.worktreePath, env, prompt, extraArgs, "")

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		if dumpPath != "" {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", err.Error())
		}
		return fmt.Errorf("claude stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		if dumpPath != "" {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", err.Error())
		}
		return fmt.Errorf("claude stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		if dumpPath != "" {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", err.Error())
			if mcpCfgPath != "" {
				os.Remove(mcpCfgPath)
			}
			return fmt.Errorf("%w (prompt dumped to %s)", err, dumpPath)
		}
		if mcpCfgPath != "" {
			os.Remove(mcpCfgPath)
		}
		return fmt.Errorf("claude start: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); f.drainStreamJSON(stdout) }()
	go func() {
		defer wg.Done()
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 0, 1024*1024), 4*1024*1024)
		for s.Scan() {
			f.o.logger.Warn("claude_stderr", "issue", issue.Identifier, "line", s.Text())
		}
	}()
	wg.Wait()

	waitErr := cmd.Wait()
	if mcpCfgPath != "" {
		os.Remove(mcpCfgPath)
	}
	if dumpPath != "" {
		if waitErr != nil {
			f.o.logger.Error("claude_prompt_dump", "path", dumpPath, "err", waitErr.Error())
		} else if rerr := os.Remove(dumpPath); rerr != nil && !os.IsNotExist(rerr) {
			f.o.logger.Warn("claude_prompt_dump_remove_failed", "path", dumpPath, "err", rerr)
		}
	}
	if waitErr != nil {
		if errors.Is(cctx.Err(), context.Canceled) {
			// A cancelled run (shutdown) is not a timeout: callers route
			// DeadlineExceeded to the timeout path, which would report a
			// restart as "task timed out".
			return fmt.Errorf("claude exit: %w: %w", waitErr, context.Canceled)
		}
		if cctx.Err() != nil {
			return fmt.Errorf("claude exit: %w: %w", waitErr, context.DeadlineExceeded)
		}
		return fmt.Errorf("claude exit: %w", waitErr)
	}
	return nil
}

// writeMCPConfig writes a temporary MCP server config JSON file for the
// admiral-ask-mcp server and returns its path. Returns ("", nil) when
// McpAskBin is not found on PATH — the caller omits --mcp-config gracefully.
func (f *flow) writeMCPConfig() (string, error) {
	bin, err := exec.LookPath(f.o.cfg.McpAskBin)
	if err != nil {
		// MCP ask binary not installed — skip gracefully.
		return "", nil
	}
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"admiral-ask": map[string]any{
				"command": bin,
				"args":    []string{},
			},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal mcp config: %w", err)
	}
	tmp, err := os.CreateTemp("", "admiral-mcp-*.json")
	if err != nil {
		return "", fmt.Errorf("create mcp config temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("write mcp config: %w", err)
	}
	tmp.Close()
	return tmp.Name(), nil
}

// parkAwaitingInput transitions the task to AWAITING_INPUT after claude has
// called ask_user and exited. The worktree is kept on disk so the resume
// path can continue file edits in the same directory.
func (f *flow) parkAwaitingInput() error {
	if err := f.o.db.SetAdmiralTaskAwaitingInput(f.ev.IssueID, f.awaitPendingID); err != nil {
		return fmt.Errorf("set task awaiting_input: %w", err)
	}
	_ = f.o.db.UpdateAutopilotJob(f.ev.SessionID, func(j *store.AutopilotJob) {
		j.State = store.JobStateAwaitingInput
	})
	f.o.logger.Info("task_awaiting_input",
		"issue", f.ev.IssueIdentifier,
		"pending_id", f.awaitPendingID)
	return nil
}

// streamMsg is the full structure emitted by claude -p stream-json.
// tool_use events live inside message.content[].type=="tool_use".
type streamMsg struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	IsError bool   `json:"is_error,omitempty"`

	// result event terminal fields
	DurationMs int    `json:"duration_ms,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`

	// assistant message wrapper (tool_use and text live here in Anthropic stream-json)
	Message struct {
		Content []struct {
			Type  string          `json:"type"`
			Name  string          `json:"name,omitempty"`
			Input json.RawMessage `json:"input,omitempty"`
			Text  string          `json:"text,omitempty"`
		} `json:"content,omitempty"`
	} `json:"message,omitempty"`

	// standalone error type
	Error struct {
		Message string `json:"message,omitempty"`
	} `json:"error,omitempty"`
}

// truncateString truncates a string to at most n characters,
// appending "(...truncated)" if it was cut.
func truncateString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "(...truncated)"
}

// summarizeToolUse builds a 1-line summary string for a tool_use event,
// truncating long fields to <= 200 chars.
func summarizeToolUse(name string, rawInput json.RawMessage) string {
	if len(rawInput) == 0 {
		return "input=<empty>"
	}

	switch name {
	case "Edit":
		{
			var inp struct {
				FilePath  string `json:"file_path"`
				OldString string `json:"old_string"`
				NewString string `json:"new_string"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			return fmt.Sprintf("file=%s (~%d chars old, ~%d chars new)",
				inp.FilePath, len(inp.OldString), len(inp.NewString))
		}
	case "Write":
		{
			var inp struct {
				FilePath string `json:"file_path"`
				Content  string `json:"content"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			return fmt.Sprintf("file=%s (~%d chars)", inp.FilePath, len(inp.Content))
		}
	case "Read":
		{
			var inp struct {
				FilePath string `json:"file_path"`
				Offset   int    `json:"offset,omitempty"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			if inp.Offset > 0 {
				return fmt.Sprintf("file=%s offset=%d", inp.FilePath, inp.Offset)
			}
			return fmt.Sprintf("file=%s", inp.FilePath)
		}
	case "Bash":
		{
			var inp struct {
				Command string `json:"command"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			return fmt.Sprintf("cmd=%s", truncateString(inp.Command, 200))
		}
	case "TodoWrite":
		{
			var inp struct {
				Todos []struct{} `json:"todos"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			return fmt.Sprintf("count=%d todos", len(inp.Todos))
		}
	case "Grep":
		{
			var inp struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path,omitempty"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			if inp.Path != "" {
				return fmt.Sprintf("pattern=%s path=%s", truncateString(inp.Pattern, 200), inp.Path)
			}
			return fmt.Sprintf("pattern=%s", truncateString(inp.Pattern, 200))
		}
	case "Glob":
		{
			var inp struct {
				Pattern string `json:"pattern"`
			}
			if err := json.Unmarshal(rawInput, &inp); err != nil {
				return truncateString(string(rawInput), 200)
			}
			return fmt.Sprintf("pattern=%s", inp.Pattern)
		}
	default:
		return fmt.Sprintf("input=%s", truncateString(string(rawInput), 200))
	}
}

func (f *flow) drainStreamJSON(r io.Reader) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024)
	for s.Scan() {
		line := s.Text()
		// Write raw line to stream file (do NOT re-marshal).
		if f.streamFile != nil {
			f.streamFile.WriteString(line + "\n")
		}
		var msg streamMsg
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			f.o.logger.Debug("claude_stream_nonjson",
				"issue", f.ev.IssueIdentifier, "line", truncate(line, 200))
			continue
		}
		f.o.logger.Info("claude_stream",
			"issue", f.ev.IssueIdentifier,
			"type", msg.Type,
			"subtype", msg.Subtype)

		// Emit structured logs for the 3 critical event types.

		// 1. tool_use and text events (nested inside assistant message.content)
		if msg.Type == "assistant" {
			for _, c := range msg.Message.Content {
				if c.Type == "tool_use" {
					f.o.logger.Info("claude_tool_use",
						"session", f.ev.SessionID,
						"issue", f.ev.IssueIdentifier,
						"tool", c.Name,
						"summary", summarizeToolUse(c.Name, c.Input))
				}
				if c.Type == "text" && f.awaitPendingID == "" {
					trimmed := strings.TrimSpace(c.Text)
					if strings.HasPrefix(trimmed, "ADMIRAL_AWAIT:") {
						f.awaitPendingID = strings.TrimSpace(
							strings.TrimPrefix(trimmed, "ADMIRAL_AWAIT:"))
					}
				}
			}
		}

		// 2. result events (terminal state)
		if msg.Type == "result" {
			if msg.IsError {
				f.o.logger.Warn("claude_error",
					"session", f.ev.SessionID,
					"issue", f.ev.IssueIdentifier,
					"subtype", msg.Subtype)
			} else {
				f.o.logger.Info("claude_result",
					"session", f.ev.SessionID,
					"issue", f.ev.IssueIdentifier,
					"success", true,
					"duration_ms", msg.DurationMs,
					"stop_reason", msg.StopReason,
					"subtype", msg.Subtype)
			}
		}

		// 3. standalone error type
		if msg.Type == "error" {
			f.o.logger.Warn("claude_error",
				"session", f.ev.SessionID,
				"issue", f.ev.IssueIdentifier,
				"err", truncateString(msg.Error.Message, 200))
		}
	}
}

// errPRNoCommits is returned by ensurePR when `gh pr create` fails with
// "No commits between <base> and <head>" — i.e. claude finished cleanly
// but produced no diff. The caller treats this as a soft success: mark
// the job DONE without a PR URL and post a noop reply on the thread.
var errPRNoCommits = errors.New("no commits between base and head — task understood as noop")

// ghCreateErrorKind classifies the (non-zero exit) result of `gh pr create`
// using stdout/stderr substring matching. gh has no typed error codes, so
// this is best-effort; unknown shapes fall through as fatal.
type ghCreateErrorKind int

const (
	ghCreateFatal ghCreateErrorKind = iota
	ghCreateNoCommits
	ghCreateAlreadyExists
)

// classifyGhCreateError inspects the combined stdout+stderr of a failed
// `gh pr create` invocation and tags the two known benign cases. Anything
// else is treated as a real failure to be surfaced to the caller.
//
// TODO: replace with structured-error parsing once gh CLI exposes typed
// error codes (https://github.com/cli/cli — none today).
func classifyGhCreateError(combined string) ghCreateErrorKind {
	s := strings.ToLower(combined)
	if strings.Contains(s, "no commits between") {
		return ghCreateNoCommits
	}
	if strings.Contains(s, "already exists") {
		return ghCreateAlreadyExists
	}
	return ghCreateFatal
}

// ghCreateWithRetry runs `gh pr create`, retrying ONLY on transient failures
// (EOF / 5xx / connection reset / i/o timeout) per the given backoff. Soft
// shapes classified by classifyGhCreateError (ghCreateNoCommits /
// ghCreateAlreadyExists) and any other non-transient error are returned on
// the first attempt — the caller still handles them via its existing dispatch.
//
// Retries are safe under all three transient-failure positions:
//   - EOF on the internal "check existing PR" GraphQL read (no mutation yet):
//     the retry is a fresh attempt.
//   - EOF after the create mutation reached the server but the response was
//     dropped: the retry sees "already exists" and ensurePR recovers the URL
//     via lookupPR — no duplicate PR.
//   - EOF before the mutation reached the server: the retry creates the PR
//     for the first time.
//
// Intentionally near-identical to ghReadWithRetry (admin_reset.go) — kept as
// a separate name so call-site reads carry the create-specific idempotency
// reasoning above. Any change to one should be mirrored in the other.
func ghCreateWithRetry(ctx context.Context, gh ghRunner, delays []time.Duration, args ...string) (string, error) {
	var (
		out string
		err error
	)
	for attempt := 0; attempt <= len(delays); attempt++ {
		out, err = gh(ctx, args...)
		if err == nil {
			return out, nil
		}
		if !ghpkg.IsTransientGhFailure(out, err) || attempt == len(delays) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
	return out, err
}

// buildAutopilotPRBody composes the autopilot PR body: a leading `Closes`
// line so merging the PR auto-moves the Linear issue to Done (a bare link
// does not), the run provenance line, and the truncated issue description.
// An issue without an Identifier skips the Closes line entirely — a
// dangling "Closes" keyword with no id would be noise, and the UUID is not
// a valid auto-close reference.
func buildAutopilotPRBody(issue *linear.Issue) string {
	provenance := fmt.Sprintf("Autopilot run for %s — %s\n\n%s",
		issue.Identifier, issue.URL, truncate(issue.Description, 4000))
	if issue.Identifier == "" {
		return provenance
	}
	return "Closes " + issue.Identifier + "\n\n" + provenance
}

// ensureClosesLine returns body with a leading `Closes <identifier>` line
// unless it already references that identifier with any GitHub closing
// keyword (close/closes/closed, fix/fixes/fixed, resolve/resolves/resolved,
// case-insensitive). The trailing word boundary matters: without it,
// "Fixes GEO-504" satisfies a check for GEO-50 and the line never gets
// added — the same silent no-auto-close failure this exists to prevent.
// The identifier is Linear's canonical form (e.g. GEO-504), never the UUID.
func ensureClosesLine(body, identifier string) string {
	if identifier == "" {
		return body
	}
	re, err := regexp.Compile(`(?i)\b(?:close[sd]?|fix(?:ed|es)?|resolve[sd]?)\s+` + regexp.QuoteMeta(identifier) + `\b`)
	if err != nil {
		// Unreachable for sane identifiers (QuoteMeta); fail open toward
		// adding the line only if the body clearly mentions nothing —
		// simplest safe behavior is passthrough.
		return body
	}
	if re.MatchString(body) {
		return body
	}
	return "Closes " + identifier + "\n\n" + body
}

// patchPRBodyCloses makes sure an existing PR's body carries the
// `Closes <IDENTIFIER>` auto-close line: Claude-authored bodies and PRs
// recovered from an already-exists race lack it, and ensurePR's old
// existing-PR branch returned the URL without touching the body — the
// issue then never moves to Done when the PR merges. Best-effort: a failed
// edit logs a warning and returns, since the code deliverable exists and
// only the auto-close link is missing.
func (f *flow) patchPRBodyCloses(issue *linear.Issue, prURL string) {
	env, err := f.ghEnv(f.ctx)
	if err != nil {
		f.o.logger.Warn("pr_body_patch_env_failed", "err", err, "pr", prURL)
		return
	}
	gh := func(ctx context.Context, args ...string) (string, error) {
		return captureCmdEnv(ctx, f.worktreePath, env, f.o.cfg.GhBin, args...)
	}
	out, err := ghReadWithRetry(f.ctx, gh, ghReadDelays,
		"pr", "view", extractPRNumber(prURL), "--json", "body", "--jq", ".body")
	if err != nil {
		f.o.logger.Warn("pr_body_patch_view_failed", "err", err, "pr", prURL)
		return
	}
	current := strings.TrimSpace(out)
	newBody := ensureClosesLine(current, issue.Identifier)
	if newBody == current {
		return
	}
	if _, err := gh(f.ctx, "pr", "edit", extractPRNumber(prURL), "--body", newBody); err != nil {
		f.o.logger.Warn("pr_body_patch_edit_failed", "err", err, "pr", prURL)
		return
	}
	f.o.logger.Info("pr_body_closes_added", "pr", prURL, "issue", issue.Identifier)
}

// ensurePR returns the URL of an open PR with HEAD = the working branch.
// If claude already opened one, we use that. Otherwise fall back to
// `gh pr create`. Two benign failure modes from `gh pr create` are
// translated into soft outcomes:
//   - "No commits between" → returns ("", errPRNoCommits) sentinel; caller
//     marks the job DONE with no PR URL.
//   - "already exists" → looks up the existing PR with `gh pr list` and
//     returns its URL. If the lookup fails, the original create error is
//     surfaced as fatal.
//
// Both outcomes route through patchPRBodyCloses so the PR body always ends
// up with the `Closes <IDENTIFIER>` auto-close line.
func (f *flow) ensurePR(issue *linear.Issue) (string, error) {
	url, err := f.lookupPR()
	if err != nil {
		return "", err
	}
	if url != "" {
		f.patchPRBodyCloses(issue, url)
		return url, nil
	}
	if err := runCmd(f.ctx, f.worktreePath, "git", "push", "-u", "origin", f.branch); err != nil {
		return "", fmt.Errorf("git push: %w", err)
	}
	body := buildAutopilotPRBody(issue)
	env, err := f.ghEnv(f.ctx)
	if err != nil {
		return "", fmt.Errorf("resolve gh account %q: %w", f.ghUser, err)
	}
	gh := func(ctx context.Context, args ...string) (string, error) {
		return captureCmdEnv(ctx, f.worktreePath, env, f.o.cfg.GhBin, args...)
	}
	out, err := ghCreateWithRetry(f.ctx, gh, ghReadDelays,
		"pr", "create",
		"--base", f.baseBranch,
		"--head", f.branch,
		"--title", fmt.Sprintf("[%s] %s", issue.Identifier, issue.Title),
		"--body", body,
	)
	if err != nil {
		switch classifyGhCreateError(out) {
		case ghCreateNoCommits:
			return "", errPRNoCommits
		case ghCreateAlreadyExists:
			if url2, lerr := f.lookupPR(); lerr == nil && url2 != "" {
				f.patchPRBodyCloses(issue, url2)
				return url2, nil
			}
			return "", fmt.Errorf("gh pr create reported already-exists but lookupPR could not recover URL: %w (output: %s)", err, truncate(out, 400))
		default:
			return "", fmt.Errorf("gh pr create: %w (output: %s)", err, truncate(out, 400))
		}
	}
	url = strings.TrimSpace(extractFirstURL(out))
	if url == "" {
		url2, lerr := f.lookupPR()
		if lerr == nil && url2 != "" {
			return url2, nil
		}
		return "", fmt.Errorf("gh pr create succeeded but no URL found in output: %s", truncate(out, 400))
	}
	return url, nil
}

func (f *flow) lookupPR() (string, error) {
	// Retry on transient gh failures (GitHub GraphQL EOF / 5xx / connection
	// reset): a single network blip here must not fail the whole job and leave
	// an already-created PR orphaned — which would also stall every sub-issue
	// blocked on this one. Mirrors the reset merged-PR guard's retry.
	env, err := f.ghEnv(f.ctx)
	if err != nil {
		return "", fmt.Errorf("resolve gh account %q: %w", f.ghUser, err)
	}
	gh := func(ctx context.Context, args ...string) (string, error) {
		return captureCmdEnv(ctx, f.worktreePath, env, f.o.cfg.GhBin, args...)
	}
	out, err := ghReadWithRetry(f.ctx, gh, ghReadDelays,
		"pr", "list",
		"--head", f.branch,
		"--state", "open",
		"--json", "url",
		"--jq", ".[0].url",
	)
	if err != nil {
		return "", fmt.Errorf("gh pr list: %w (output: %s)", err, truncate(out, 200))
	}
	return strings.TrimSpace(out), nil
}

// --- helpers ---

func absWorktreeRootWithRepo(c *config.Autopilot, repoDir string) string {
	if filepath.IsAbs(c.WorktreeRoot) {
		return c.WorktreeRoot
	}
	return filepath.Join(repoDir, c.WorktreeRoot)
}

func branchName(i *linear.Issue) string {
	if i.Identifier != "" {
		return "linear/" + sanitizeForPath(strings.ToLower(i.Identifier))
	}
	return "linear/" + sanitizeForPath(i.ID)
}

// sanitizeForPath collapses anything outside [a-z0-9-] to '-' and trims.
// Branch and worktree subdir names go through this so a hostile identifier
// can't escape into shell or filesystem traversal.
func sanitizeForPath(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := true
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// buildPrompt mirrors the existing TS demo's issueToContext + agent prompt.
// Format: full issue context (state / labels / description / recent comments)
// followed by whatever the user said when triggering the agent (mention
// text, delegate prompt, or "(assigned, no explicit prompt)" for raw
// assign), and a closing "Operating procedure" that tells claude exactly
// the shape of the deliverable: edit, then `git add` / `commit` / `push`
// the working branch, then `gh pr create`.
func buildPrompt(skill string, i *linear.Issue, ev linear.AgentEvent, branch, baseBranch string) string {
	var sb strings.Builder
	if skill != "" {
		sb.WriteString("/")
		sb.WriteString(skill)
		sb.WriteString("\n\n")
	}
	fmt.Fprintf(&sb, "# Issue %s: %s\n\n", i.Identifier, i.Title)
	if i.StateName != "" {
		fmt.Fprintf(&sb, "State: %s\n", i.StateName)
	}
	if len(i.Labels) > 0 {
		fmt.Fprintf(&sb, "Labels: %s\n", strings.Join(i.Labels, ", "))
	}
	sb.WriteString("\n## Description\n")
	if i.Description == "" {
		sb.WriteString("(empty)\n")
	} else {
		sb.WriteString(i.Description)
		sb.WriteString("\n")
	}
	if len(i.Comments) > 0 {
		sb.WriteString("\n## Recent comments\n")
		for _, c := range i.Comments {
			name := c.UserName
			if name == "" {
				name = "?"
			}
			fmt.Fprintf(&sb, "- %s: %s\n", name, truncate(c.Body, 400))
		}
	}
	sb.WriteString("\n## User trigger\n")
	if ev.PromptContext != "" {
		sb.WriteString(ev.PromptContext)
	} else {
		sb.WriteString("(assigned, no explicit prompt — act on the issue context above)")
	}
	fmt.Fprintf(&sb, `

## Operating procedure (you MUST follow this exactly)

You are running inside a fresh git worktree on branch %q, forked from %q.
Your job is to edit and commit the change LOCALLY. admiral will run the
project's build / tests (if configured) after you exit, then push + open
the PR itself.

1. Edit files as needed to address the issue above.
2. Stage your changes: `+"`git add -A`"+`
   (a `+"`.git/info/exclude`"+` is already configured to skip session-internal
   directories like `+"`.omc/`"+`; everything else is fair game.)
3. Commit with a clear conventional message referencing %s:
   `+"`git commit -m \"<type>(<scope>): <summary> (%s)\""+`
   (e.g. `+"`feat: add hello-world line to README (%s)`"+`).
4. Exit.

Do NOT run `+"`git push`"+` and do NOT run `+"`gh pr create`"+` yourself —
admiral owns those after its build/test hard gate. If you have nothing to
change, still create a tiny no-op commit (e.g. clarify a comment) so admiral
has something to ship — admiral's flow expects one commit per session.

## Asking the user a question (ask_user MCP tool)

If you genuinely cannot proceed without human input, call the `+"`ask_user`"+` tool
(provided by the admiral-ask MCP server). It posts your question to the Linear
thread and returns immediately with {"status":"pending","pending_id":"<id>"}.

When ask_user returns status=pending you MUST:
1. Stop all further work immediately.
2. Output exactly one line: `+"`ADMIRAL_AWAIT:<pending_id>`"+` (replace
   <pending_id> with the id value from the tool result).
3. Exit — do NOT commit, push, or open a PR.

Admiral will resume this session automatically once the user replies.
Only use ask_user when truly blocked; never use it as a confirmation step.
`,
		branch, baseBranch,
		i.Identifier, i.Identifier, i.Identifier)
	return sb.String()
}

func runCmd(ctx context.Context, dir, name string, args ...string) error {
	out, err := captureCmd(ctx, dir, name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w (output: %s)", name, strings.Join(args, " "), err, truncate(out, 400))
	}
	return nil
}

func captureCmd(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// captureCmdEnv runs a command with an explicit environment. env must be the
// complete child environment (ghpkg.Accounts.EnvFor builds one) — anything
// missing is invisible to the child. Use it for gh calls, which must
// authenticate as a specific account rather than inherit the host's.
//
// A nil env is refused: os/exec would inherit the parent's environment, i.e.
// run as whichever account happens to be logged in on the host.
func captureCmdEnv(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	if env == nil {
		return "", fmt.Errorf("%s: no environment given — refusing to inherit the host's gh identity", name)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func extractFirstURL(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "https://") {
			return line
		}
	}
	return ""
}

// truncate caps s at n runes without splitting a multi-byte character. Its
// callers cut text a human then reads (issue bodies into PR bodies, gh output
// and error strings into the Linear thread), so a byte cut would emit invalid
// UTF-8 for any CJK or emoji input.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

// relativeTime returns a human-friendly relative time string from an RFC3339
// timestamp. Falls back to the raw string on parse failure.
func relativeTime(rfc3339 string) string {
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return rfc3339
	}
	elapsed := time.Since(t)
	seconds := int(elapsed.Seconds())
	if seconds < 60 {
		return fmt.Sprintf("%ds ago", seconds)
	}
	minutes := seconds / 60
	if minutes < 60 {
		return fmt.Sprintf("%d min ago", minutes)
	}
	hours := minutes / 60
	if hours < 24 {
		remainingMin := minutes % 60
		return fmt.Sprintf("%dh %d min ago", hours, remainingMin)
	}
	days := hours / 24
	return fmt.Sprintf("%dd ago", days)
}

// parseMentionCommand inspects the leading non-empty, whitespace-trimmed
// token of text. Returns (name, remainder, ok) where:
//   - name is the lowercased command word without leading '/'
//   - remainder is text after the command line (may be empty)
//   - ok is true when text starts with a recognised /command
//
// Use this for ActionCreated (PromptContext) and ActionPrompted (UserMessage).
func parseMentionCommand(text string) (name, remainder string, ok bool) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			cmd := line
			if i := strings.IndexFunc(line, unicode.IsSpace); i >= 0 {
				cmd, remainder = line[:i], strings.TrimSpace(line[i:])
			}
			name = strings.ToLower(strings.TrimPrefix(cmd, "/"))
			return name, remainder, true
		}
		break // first non-empty line not starting with /, bare mention
	}
	return "", "", false
}

// parseUserRequest extracts what the user wrote from an ActionCreated
// PromptContext. Linear sends a context bundle (<issue>, every <comment>,
// <other-thread>, ...) whose trailing <user-request> element holds the
// request: the triggering comment ("@claudeagent /rerun") for an @mention,
// or the delegation prompt ("Work on [GEO-1](…)") for a delegate.
//
// errNoUserRequest is returned when text has no <user-request> at all
// (older payloads); body is then text unchanged. Comment bodies are not
// XML-escaped, so only tags alone on their line delimit the envelope;
// errUserRequestUnparsed is returned, with body "", when the envelope is
// present but cannot be located unambiguously, so a malformed bundle is
// never parsed as a command or recorded as an answer. mentioned reports
// whether the request starts with an @handle, which is stripped.
func parseUserRequest(text string) (body string, mentioned bool, err error) {
	const openTag, closeTag = "<user-request>", "</user-request>"
	if !strings.Contains(text, "<user-request") {
		return text, false, errNoUserRequest
	}
	lines := strings.Split(text, "\n")
	closeIdx := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == closeTag {
			closeIdx = i
			break
		}
	}
	openIdx := -1
	for i := closeIdx - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == openTag {
			openIdx = i
			break
		}
	}
	if closeIdx < 0 || openIdx < 0 {
		return "", false, errUserRequestUnparsed
	}
	inner := lines[openIdx+1 : closeIdx]
	// openIdx is the nearest open tag before closeIdx, so only a close tag
	// can sit in between: a pasted envelope makes the boundary ambiguous.
	for _, l := range inner {
		if strings.TrimSpace(l) == closeTag {
			return "", false, errUserRequestUnparsed
		}
	}
	body = strings.TrimSpace(strings.Join(inner, "\n"))
	mentioned = strings.HasPrefix(body, "@")
	return stripLeadingHandle(body), mentioned, nil
}

var (
	errNoUserRequest       = errors.New("no <user-request> envelope")
	errUserRequestUnparsed = errors.New("<user-request> envelope present but not locatable")
)

// stripLeadingHandle drops one leading @handle (the agent's, which Linear
// prepends to a mention) so the text after it can be parsed as a command.
func stripLeadingHandle(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "@") {
		return s
	}
	// unicode.IsSpace: rich editors put a non-breaking space after mentions.
	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(s[i:])
}

// userRequestUnparsedHelp is the reply when a comment's <user-request>
// envelope can't be located in the PromptContext.
const userRequestUnparsedHelp = "admiral could not read your request (unexpected Linear payload format), so it took no action. Reply in this agent thread instead, e.g. /rerun or your answer to a pending question; if you meant to assign the issue, unassign and assign it again."

// awaitingReplyEmptyHelp is the reply to an empty @mention (a lone @handle)
// while an ask_user question is pending.
const awaitingReplyEmptyHelp = "admiral is waiting for your answer to the pending question. Reply with the answer text; a message starting with /rerun, /fix or /resume is treated as a command."

// mentionCommandHelp is the reply sent when a bare @mention is rejected.
const mentionCommandHelp = `admiral does not respond to bare @mentions. Use one of:
  /rerun <optional notes>     — start over from scratch on this issue
  /fix <description>          — patch the previous run on the existing PR with these notes
  /resume                     — continue a TIMED_OUT run from where it stopped (same session, same worktree)`

// assignFirstHelp is the reply sent when admiral receives an @mention
// or thread-prompted event for an issue it has never seen before. The
// new model (GEO-50) requires assign as the explicit kickoff signal —
// admiral does not auto-dispatch on stray mentions.
const assignFirstHelp = `Issue not assigned to admiral. Assign the issue to me first to dispatch the task; @mentions and thread messages without prior assign are not actionable.`

// repeatAssignHelp is the reply sent when an assign event arrives for
// an issue that already has prior admiral activity. New runs require
// /rerun (start over) or /fix (patch the existing PR) instead of a
// second assign.
const repeatAssignHelp = `Task already exists for this issue. Use /rerun in a comment or thread to start over, or /fix <description> to patch the current PR (planned, see GEO-49).`

// rerunCurrentlyProcessingHelp builds the reply sent when /rerun is
// requested on an issue whose live admiral_tasks row is still in a
// non-terminal state. admiral runs are serial per issue; the user
// either waits for the current run to finish or cancels it before
// starting a new one.
func rerunCurrentlyProcessingHelp(issueIdentifier string) string {
	if issueIdentifier == "" {
		return "Cannot /rerun: admiral is currently processing this issue. Wait for it to finish before retrying."
	}
	return fmt.Sprintf(
		"Cannot /rerun: admiral is currently processing %s. Wait for it to finish before retrying.",
		issueIdentifier,
	)
}

// unknownCommandHelp is the reply sent when an unknown /command is received.
func unknownCommandHelp(cmd string) string {
	return fmt.Sprintf("admiral did not recognize %q. Currently supported: /rerun, /fix.", cmd)
}

// postRejection posts an ErrorActivity for early-exit rejection paths where
// no flow has been created yet. ErrorActivity (vs Response) signals to Linear
// that the AgentSession ended in failure, so user-visible rejections show as
// errored sessions rather than completed ones.
//
// MUST NOT be used while the issue's admiral_task is still in flight — Linear
// treats ActivityError as terminal and would mark the live working session as
// errored, killing the running flow's progress updates. Use postBusyAck for
// rejection-class responses on in-flight tasks instead.
func (o *Orchestrator) postRejection(sessionID, body string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = o.lc.PostAgentActivity(ctx, sessionID, linear.ErrorActivity(body))
}

// postBlockedNotice posts a non-terminal Thought activity when a task is
// parked in BLOCKED state. Thought keeps the AgentSession alive so the
// BlockerWatcher's "resuming now" post lands in the same thread later.
func (o *Orchestrator) postBlockedNotice(sessionID, body string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = o.lc.PostAgentActivity(ctx, sessionID, linear.Thought(body, false))
}

// postBusyAck posts a non-terminal Thought activity. Use this for
// rejection-class responses delivered while the task is in flight (bare
// @mention, unknown command, re-toggled delegate, /rerun or /fix while busy)
// — Thought keeps the AgentSession alive so the running flow's subsequent
// progress posts continue to land in the same Linear thread.
func (o *Orchestrator) postBusyAck(sessionID, body string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = o.lc.PostAgentActivity(ctx, sessionID, linear.Thought(body, false))
}

// taskInFlight reports whether the admiral_task is in a state where its
// AgentSession must stay open (non-terminal). Used by replyRejection to
// choose between terminal ErrorActivity and non-terminal Thought.
func taskInFlight(state string) bool {
	return state == store.JobStateReceived ||
		state == store.JobStateExecuting ||
		state == store.JobStateAwaitingInput
}

const availableCommandsHelp = `Available commands:
  /status — show admiral state (idle/busy + current job info)
  /help   — show this help`

func (o *Orchestrator) handleCommand(ev linear.AgentEvent, cmd string) {
	o.logger.Info("command_invoked",
		"session", ev.SessionID,
		"cmd", cmd,
		"creator_id", ev.CreatorID,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	reply := func(ctx context.Context, sessionID, body string) error {
		return o.lc.PostAgentActivity(ctx, sessionID, linear.Response(body))
	}
	if o.replier != nil {
		reply = o.replier.Reply
	}

	switch cmd {
	case "status":
		active, sessionID, err := o.db.AnyAutopilotJobActive()
		if err != nil {
			o.logger.Warn("any_autopilot_job_active_failed", "err", err)
		}

		if active && sessionID != "" {
			// busy state — show current job details
			job, _ := o.db.GetAutopilotJob(sessionID)
			body := "admiral status: busy\n\nCurrent job:\n"
			if job != nil {
				issueStr := job.IssueIdentifier
				if issueStr == "" {
					issueStr = job.IssueID
				}
				body += fmt.Sprintf("  - Issue: %s\n", issueStr)
				body += fmt.Sprintf("  - Started: %s\n", relativeTime(job.StartedAt))
				body += fmt.Sprintf("  - Worktree: %s\n", orDefault(job.WorktreePath, "(none)"))
				body += fmt.Sprintf("  - Branch: %s\n", orDefault(job.Branch, "(none)"))
				body += fmt.Sprintf("  - PR: %s\n", orDefault(job.PRURL, "(not yet)"))
				body += fmt.Sprintf("  - Stream log: %s\n", orDefault(job.StreamLogPath, "(none)"))
			} else {
				body += "  - (job details unavailable)\n"
			}
			_ = reply(ctx, ev.SessionID, body)
		} else {
			// idle state — show last job info
			lastJob, err := o.db.GetLastAutopilotJob()
			if err != nil {
				o.logger.Warn("get_last_autopilot_job_failed", "err", err)
			}
			if lastJob == nil {
				_ = reply(ctx, ev.SessionID, "admiral status: idle\n\n(no previous jobs)")
				return
			}
			body := "admiral status: idle\n\nLast job:\n"
			body += fmt.Sprintf("  - Issue: %s\n", lastJob.IssueIdentifier)
			body += fmt.Sprintf("  - State: %s\n", lastJob.State)
			if lastJob.FinishedAt == "" && lastJob.State == store.JobStateDone {
				body += "  - Finished: still running?\n"
			} else {
				body += fmt.Sprintf("  - Finished: %s\n", relativeTime(lastJob.FinishedAt))
			}
			body += fmt.Sprintf("  - PR: %s\n", orDefault(lastJob.PRURL, "(none)"))
			if lastJob.State == store.JobStateFailed && lastJob.Error != "" {
				errStr := lastJob.Error
				if len(errStr) > 200 {
					errStr = errStr[:200] + "..."
				}
				body += fmt.Sprintf("  - Error: %s\n", errStr)
			}
			_ = reply(ctx, ev.SessionID, body)
		}
	case "help":
		_ = reply(ctx, ev.SessionID, availableCommandsHelp)
	default:
		body := fmt.Sprintf("Unknown command: /%s\n\n%s", cmd, availableCommandsHelp)
		_ = reply(ctx, ev.SessionID, body)
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// addInconsistencyFooter appends a warning footer to the PR body when the final
// Linear activity could not be delivered, indicating the task completed successfully
// despite the thread inconsistency.
func (f *flow) addInconsistencyFooter(ctx context.Context) error {
	if f.prURL == "" {
		return nil
	}
	timestamp := time.Now().UTC().Format(time.RFC3339)
	footer := fmt.Sprintf("\n---\n\n> **Linear thread inconsistency**: admiral failed to post the final response activity to Linear thread (session: %q). The task itself completed successfully. Check admiral logs around %q for `final_activity_push_failed`.", f.ev.SessionID, timestamp)

	// Get current PR body via gh pr view.
	env, err := f.ghEnv(ctx)
	if err != nil {
		return fmt.Errorf("resolve gh account %q: %w", f.ghUser, err)
	}
	out, err := captureCmdEnv(ctx, f.repoDir, env, f.o.cfg.GhBin, "pr", "view", extractPRNumber(f.prURL), "--json", "body", "--jq", ".body")
	if err != nil {
		f.o.logger.Warn("pr_view_for_footer_failed", "err", err, "pr", f.prURL)
		return err
	}
	currentBody := strings.TrimSpace(out)
	// Route through ensureClosesLine so the footer path can never produce a
	// body without the auto-close line (e.g. a Claude-authored PR whose
	// patch in ensurePR failed earlier).
	newBody := ensureClosesLine(currentBody, f.ev.IssueIdentifier) + footer

	_, err = captureCmdEnv(ctx, f.repoDir, env, f.o.cfg.GhBin, "pr", "edit", extractPRNumber(f.prURL), "--body", newBody)
	if err != nil {
		f.o.logger.Warn("pr_edit_footer_failed", "err", err, "pr", f.prURL)
		return err
	}
	return nil
}

// extractPRNumber extracts the PR number from a PR URL like https://github.com/owner/repo/pull/123.
func extractPRNumber(prURL string) string {
	parts := strings.Split(prURL, "/")
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}
