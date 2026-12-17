package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/georgehuang/admiral/internal/claudeclient"
	"github.com/georgehuang/admiral/internal/config"
	ghpkg "github.com/georgehuang/admiral/internal/github"
	"github.com/georgehuang/admiral/internal/linear"
	"github.com/georgehuang/admiral/internal/store"
)

// reviewPayload is the minimal subset of GitHub PR-feedback webhook
// payloads the dispatcher needs. Covers pull_request_review,
// pull_request_review_comment, and issue_comment — comment.body is
// shared across the latter two; review.body / review.state live under
// "review" for the first.
type reviewPayload struct {
	Review  *ghpkg.PMReview `json:"review,omitempty"`
	Comment *struct {
		Body string `json:"body"`
	} `json:"comment,omitempty"`
}

// GitHub PR review states (lowercase in webhook payloads).
const (
	reviewStateApproved         = "approved"
	reviewStateChangesRequested = "changes_requested"
	reviewStateCommented        = "commented"
)

// HandleReviewEvent processes a source='github' event from events_inbox.
// Called by the worker; returns quickly — the claude run is dispatched to a
// background goroutine via runReview.
func (o *Orchestrator) HandleReviewEvent(ctx context.Context, row *store.EventInboxRow) {
	prURL := row.SessionID
	if prURL == "" {
		o.logger.Warn("review_dispatch_empty_pr_url", "webhook_id", row.WebhookID)
		return
	}

	task, err := o.db.GetAdmiralTaskByPRURL(prURL)
	if err != nil {
		o.logger.Error("review_dispatch_lookup_failed",
			"pr", prURL, "err", err, "webhook_id", row.WebhookID)
		return
	}
	if task == nil {
		o.logger.Info("review_dispatch_no_task", "pr", prURL)
		return
	}
	// Terminal-state PRs (merged / failed / cancelled) keep their
	// admiral_tasks row for audit, but their branch and worktree may
	// already be gone. A drive-by comment on a merged PR would
	// otherwise burn a claude run that ends in a failed push.
	if isTerminalTaskState(task.State) {
		o.logger.Info("review_dispatch_skip_terminal_task",
			"pr", prURL, "state", task.State, "issue", task.IssueIdentifier)
		return
	}
	if task.Branch == "" {
		o.logger.Warn("review_dispatch_no_branch",
			"pr", prURL, "issue", task.IssueIdentifier)
		return
	}

	reviewBody := extractReviewBody(row.PayloadJSON, row.Action)
	if ghpkg.IsPMReview(reviewBody) {
		pm, instructions, err := pmRequest(row, task)
		if err != nil {
			o.logger.Warn("pm_review_rejected", "pr", prURL, "err", err)
			return
		}
		go o.runReview(task, instructions, pm)
		return
	}
	reviewState := extractReviewState(row.PayloadJSON, row.Action)

	// APPROVED with no body has no code feedback to address. Skip the claude
	// run and just notify the Linear thread that the PR is ready for human
	// verification. Reviewers who Approve *and* leave inline comments produce
	// pull_request_review_comment events separately, so that feedback is not
	// dropped on the floor.
	if reviewState == reviewStateApproved && reviewBody == "" {
		go o.postReviewApprovedNotice(task)
		return
	}

	go o.runReview(task, reviewBody, nil)
}

// runReview is the background goroutine for a GitHub review event. Steps:
//  1. Resolve the repo (and its registered gh account) via the Linear issue.
//  2. Fetch the PR diff for context (non-fatal if unavailable).
//  3. Run one fix round on the PR branch (claude + build gate + push) via
//     runPRFix — the same tail a CI-failure fix round uses.
//  4. Post the claude output as a PR comment and a notice to the Linear
//     thread.
//
// The PR client authenticates as the account the repo registered
// (repos.gh_user): the reply has to land on the PR as that account, not as
// whichever one happens to be active on the host.
//
// Events_inbox lifecycle: the events_inbox row is marked done by the worker
// immediately after HandleReviewEvent returns — same as the Linear dispatch
// model where events_inbox tracks delivery only, not task completion. Failures
// inside runReview are surfaced on the PR as a comment reply (best-effort),
// and — when the run cannot even resolve the repo or its gh account, so there
// is no PR client to reply with — on the Linear thread instead.
func (o *Orchestrator) runReview(task *store.AdmiralTask, reviewBody string, pm *pmRepair) {
	defer o.beginRun(task.IssueID)()
	defer func() {
		if r := recover(); r != nil {
			o.logger.Error("review_run_panic", "pr", task.PRURL, "panic", r)
		}
	}()

	// Branch lock BEFORE the run slot: a caller blocked on another round's
	// lock must not hold claude capacity while it waits (run slots exist to
	// bound live claude processes, and lock waiting runs none). All three
	// callers use the same order, so no lock-order inversion.
	unlockPRFix := o.lockPRFix(task.Branch)
	defer unlockPRFix()
	release := o.acquireRunSlot()
	defer release()

	ctx, cancel := context.WithTimeout(o.baseCtx(), prFixBudget(o.cfg.MaxRunSeconds, o.cfg.VerifyMaxRetries))
	defer cancel()

	if pm != nil {
		if err := o.pmRound(task, pm, false); err != nil {
			o.logger.Info("pm_review_skipped", "pr", task.PRURL, "err", err)
			return
		}
	}
	deps, stage, err := o.preparePRFix(ctx, task, pm)
	if err != nil {
		o.logger.Error("review_run_prepare_failed",
			"stage", stage, "issue", task.IssueIdentifier, "err", err)
		switch stage {
		case prFixStagePMTarget:
			// A stale or withdrawn review must not create fresh discussion
			// on a PR. The publisher can escalate a missing commit.
			return
		case prFixStageRepo:
			// err carries the actionable reason (no repo, or a disabled repo
			// with the PATCH that re-enables it); dropping it leaves the
			// reviewer unable to tell a stop switch from a missing config.
			o.postReviewLinearNotice(task, linear.Response(fmt.Sprintf(
				"admiral: cannot address review — %v", err)))
		case prFixStageIdentity:
			o.postReviewLinearNotice(task, linear.Response(fmt.Sprintf(
				"admiral: cannot address review — %v", err)))
		case prFixStageWorktree:
			// On a cancelled ctx the reply would be dropped silently; a
			// restart must still tell the reviewer to re-trigger.
			rctx := ctx
			if o.shuttingDown() || errors.Is(err, context.Canceled) {
				var rcancel context.CancelFunc
				rctx, rcancel = context.WithTimeout(context.Background(), 30*time.Second)
				defer rcancel()
			}
			_ = deps.replier.Fail(rctx, fmt.Sprintf(
				"admiral: cannot address review — failed to prepare worktree for branch %s: %v",
				task.Branch, err))
		}
		return
	}

	// Fetch the PR diff inside the goroutine so the worker's drain loop is
	// not blocked by the network call.
	diff, err := deps.client.GetDiff(ctx, task.PRURL)
	if err != nil {
		o.logger.Warn("review_run_get_diff_failed", "pr", task.PRURL, "err", err)
		// Non-fatal: proceed without diff context.
	}

	prompt := buildReviewPrompt(o.cfg.ReviewSkill, task.PRURL, task.Branch, deps.baseBranch, reviewBody, diff)

	if pm != nil {
		if err := pm.checkWorktree(ctx, task, deps.worktree, false); err != nil {
			o.logger.Warn("pm_review_worktree_rejected", "pr", task.PRURL, "err", err)
			return
		}
		if err := o.pmRound(task, pm, true); err != nil {
			o.logger.Error("pm_review_claim_failed", "pr", task.PRURL, "err", err)
			return
		}
		prompt += "\nCommit locally only. Admiral will push after validation. Do not post replies."
	}
	out, err := o.runPRFix(ctx, task, deps, prompt)
	if err != nil {
		var gateFail *gateFailureError
		if errors.As(err, &gateFail) {
			_ = deps.replier.Fail(ctx, gateFail.message())
			// Mirror the PR-side notice on the Linear thread so the issue
			// creator is aware without having to watch the PR tab.
			o.postReviewLinearNotice(task, linear.Response(fmt.Sprintf(
				"admiral build gate failed for PR %s after %d attempt(s). Manual review needed.",
				task.PRURL, gateFail.Attempts)))
			return
		}
		if o.shuttingDown() || errors.Is(err, context.Canceled) {
			// The daemon is going down mid-round. Report on a fresh context
			// (ctx is already cancelled) so the reviewer is not left
			// wondering why nothing happened; the feedback must be
			// re-triggered after the restart.
			o.logger.Info("review_run_interrupted_by_shutdown", "pr", task.PRURL)
			nctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = deps.replier.Fail(nctx, "admiral is restarting — this review round was stopped before it finished. Comment again to re-trigger it.")
			return
		}
		o.logger.Error("review_run_claude_failed", "pr", task.PRURL, "err", err)
		if pm != nil {
			_ = deps.replier.Fail(ctx, "admiral: PM repair failed. Check the daemon log before retrying manually.")
			return
		}
		_ = deps.replier.Fail(ctx, fmt.Sprintf("admiral: review run failed: %v", err))
		return
	}

	if pm != nil {
		if out.Pushed {
			// The new commit is the PM's re-review signal. An automatic reply
			// would also look like an unresolved human discussion.
			o.logger.Info("pm_review_pushed", "pr", task.PRURL, "round", pm.round)
		} else {
			_ = deps.replier.Fail(ctx, "admiral: PM repair push failed. Manual review needed.")
		}
		return
	}
	output := out.Output
	if !out.Pushed {
		if o.shuttingDown() || errors.Is(ctx.Err(), context.Canceled) {
			// The push was cut short by the restart, not rejected by origin.
			// ctx is already cancelled, so reply on a fresh one or the
			// reviewer hears nothing at all.
			o.logger.Info("review_run_interrupted_by_shutdown", "pr", task.PRURL, "stage", "push")
			nctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = deps.replier.Fail(nctx, "admiral is restarting — this review round was stopped before it finished. Comment again to re-trigger it.")
			return
		}
		output += "\n\n(note: push to origin failed — `" + task.Branch +
			"` on origin has commits admiral didn't see. " +
			"Local commits were discarded; trigger the review again to retry.)"
	}
	output = renderFixReply(output, "addressed", out.GateAttempts)
	_ = deps.replier.Reply(ctx, output)

	// Best-effort: notify the Linear thread that the review has been
	// addressed so the issue creator knows to come re-review — only when the
	// fix actually landed on origin. A discarded push is already reported
	// on the PR above; "please re-review" would send the human to a PR that
	// contains none of the fix.
	if out.Pushed {
		o.postReviewHandledNotice(task)
	}
}

// Stages resolvePRFixDeps can fail at. The caller phrases the human-facing
// message per stage: repo/identity failures have no PR client to reply with
// (Linear thread only); a worktree failure can still fail the PR comment.
const (
	prFixStagePMTarget = "pm_target"
	prFixStageRepo     = "repo"
	prFixStageIdentity = "identity"
	prFixStageWorktree = "worktree"
)

// lockPRFix returns an unlock func for the task's branch. The runPRFix
// callers hold it for the whole round so two rounds never share one
// worktree — concurrent `git reset --hard` / `git clean -fd` would discard
// the other round's in-flight claude edits, or trip git's index.lock.
func (o *Orchestrator) lockPRFix(branch string) func() {
	o.prFixLocksMu.Lock()
	defer o.prFixLocksMu.Unlock()
	if o.prFixLocks == nil {
		o.prFixLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := o.prFixLocks[branch]
	if !ok {
		mu = &sync.Mutex{}
		o.prFixLocks[branch] = mu
	}
	mu.Lock()
	return mu.Unlock
}

// renderFixReply finalizes a fix round's PR comment: fallback text when
// claude produced no output, and the gate-attempts note when the gate ran.
// Shared by the review and CI callers so the suffix stays in one place.
func renderFixReply(output, emptyFallback string, gateAttempts int) string {
	if output == "" {
		output = emptyFallback
	}
	if gateAttempts > 0 {
		// Surface the attempt count so reviewers can tell at a glance
		// whether the fix landed cleanly (1 attempt) or needed retries (2+).
		output += fmt.Sprintf("\n\n_(admiral build gate: passed after %d attempt(s))_", gateAttempts)
	}
	return output
}

// fixBuildInstructions is the build-and-commit guidance shared by the two
// fix-round prompt builders (review feedback, CI failure) so the paths
// cannot drift apart.
const fixBuildInstructions = "run the project's build / test command " +
	"(e.g. `swift build`, `go build ./...`, `cargo build`, `npm test` — whichever this repo uses; " +
	"check the repo's README or common build files if unsure) and ensure it passes. " +
	"Do not commit broken code. "

// prFixBudget returns the wall-clock budget for one PR fix round: the
// initial claude run plus every build-gate retry the verify gate allows,
// each individually budgeted maxRunSeconds (+ slack). A single
// MaxRunSeconds+120 budget would be mostly consumed by the initial run and
// the outer ctx would kill the gate mid-build — the gate's retries would
// be unreachable in practice (worst on CI fix rounds, whose verify_cmd is
// precisely the thing that is failing).
func prFixBudget(maxRunSeconds, verifyMaxRetries int) time.Duration {
	retries := verifyMaxRetries
	if retries < 0 {
		retries = 0
	}
	// (2+2*retries) per-run units: the initial claude run, then for each
	// allowed retry a verify run plus a claude fix-forward run.
	return time.Duration(maxRunSeconds+120) * time.Second * time.Duration(2+2*retries)
}

// prFixDeps is everything one fix round on a task's PR needs, resolved once:
// a PR client that authenticates as the repo's registered account, the child
// env for claude/gh subprocesses, and a synced worktree on the task's branch.
type prFixDeps struct {
	pm         *pmRepair
	repo       *store.Repo
	client     ghpkg.PRClient
	replier    Replier
	env        []string
	baseBranch string
	verifyCmd  string
	worktree   string
}

// resolvePRFixDeps resolves the repo via the task's Linear issue, builds the
// PR client + subprocess env for its registered gh account, and prepares the
// worktree (rebuilt from origin when missing, always synced to the fresh tip).
//
// Returns the deps and the stage the resolution reached; on error, deps is
// non-nil once the client exists (worktree stage) so the caller can still
// reply on the PR.
func (o *Orchestrator) resolvePRFixDeps(ctx context.Context, task *store.AdmiralTask) (*prFixDeps, string, error) {
	return o.preparePRFix(ctx, task, nil)
}

func (o *Orchestrator) preparePRFix(ctx context.Context, task *store.AdmiralTask, pm *pmRepair) (*prFixDeps, string, error) {
	repo, err := o.resolveRepoForReview(ctx, task)
	if err != nil {
		return nil, prFixStageRepo, err
	}
	// A disabled repo is the operator's "stop working here" switch; new runs,
	// /fix and /resume already honour it, so review and CI fix rounds must
	// too — they spawn claude and push to origin exactly like those paths.
	if !repo.Enabled {
		return nil, prFixStageRepo, fmt.Errorf(
			"the repo for project %s is disabled — re-enable it with `PATCH /admin/repos/%s {\"enabled\":true}` before retrying",
			repo.ProjectID, repo.ProjectID)
	}

	client, err := o.prClientFor(ctx, repo)
	if err != nil {
		return nil, prFixStageIdentity, err
	}
	deps := &prFixDeps{
		pm:         pm,
		repo:       repo,
		client:     client,
		replier:    NewGitHubReplier(client, task.PRURL),
		baseBranch: repo.BaseBranch,
		// Trim once, matching bindRepoFields: gating decisions and the gate
		// itself must agree on what counts as configured.
		verifyCmd: strings.TrimSpace(repo.VerifyCmd),
	}

	// The claude subprocess below reads and pushes GitHub state too, so it
	// runs under the same account as the PR client — not the host's.
	env, err := o.accounts.EnvFor(ctx, strings.TrimSpace(repo.GhUser))
	if err != nil {
		return deps, prFixStageIdentity, err
	}
	deps.env = env
	if pm != nil {
		if err := o.checkPMTask(ctx, task, repo); err != nil {
			return deps, prFixStagePMTarget, err
		}
		if err := pm.checkRemote(ctx, task, deps, o.cfg.GhBin); err != nil {
			return deps, prFixStagePMTarget, err
		}
	}

	worktreePath, err := ensureReviewWorktree(ctx, repo.RepoDir, task)
	if err != nil {
		o.logger.Error("pr_fix_worktree_failed",
			"pr", task.PRURL, "branch", task.Branch, "err", err)
		return deps, prFixStageWorktree, err
	}
	if err := applyBotIdentityToWorktree(ctx, worktreePath, o.cfg.BotIdentity); err != nil {
		o.logger.Warn("pr_fix_bot_identity_apply_failed",
			"pr", task.PRURL, "branch", task.Branch, "err", err)
	}
	deps.worktree = worktreePath
	return deps, "", nil
}

// gateFailureError reports a build gate that never passed, with the fields
// the human-facing message needs. The change has NOT been pushed.
type gateFailureError struct {
	Attempts    int
	VerifyCmd   string
	BuildOutput string
	LaunchErr   string
}

func (e *gateFailureError) Error() string {
	msg := fmt.Sprintf("build gate failed after %d attempt(s) (verify cmd: %s)", e.Attempts, e.VerifyCmd)
	if e.LaunchErr != "" {
		msg += "; launch error: " + e.LaunchErr
	}
	return msg
}

// message renders the PR-comment form of the failure, matching the format
// the review path has always posted.
func (e *gateFailureError) message() string {
	msg := fmt.Sprintf(
		"admiral could not get the build to pass after %d attempt(s). The change has NOT been pushed.\n\n"+
			"Verify command: `%s`\nLast build output tail:\n```\n%s\n```",
		e.Attempts, e.VerifyCmd, e.BuildOutput)
	if e.LaunchErr != "" {
		msg += fmt.Sprintf("\n\nadmiral launch error: %s", e.LaunchErr)
	}
	return msg
}

// prFixOutcome reports what one fix round produced.
type prFixOutcome struct {
	// Output is claude's reply, refreshed from the gate's retry when the
	// gate had to run (its summary reflects the FINAL passing commit).
	Output string
	// Pushed is false when the push to origin failed; the branch's local
	// commits were discarded so the next round starts from origin.
	Pushed bool
	// PushErr is the underlying push failure (non-fast-forward, auth,
	// network) — surfaced so escalation messages can name the actual cause
	// instead of claude's fix summary.
	PushErr string
	// GateAttempts counts verify-command executions the gate ran (initial
	// pass + fix-forward retries; 0 when the repo has no verify_cmd) — NOT
	// claude runs, which are at most Attempts-1.
	GateAttempts int
}

// runPRFix runs one claude fix round on a task's PR branch: claude with the
// given prompt in deps.worktree, the build hard gate when the repo has
// verify_cmd (retries claude up to VerifyMaxRetries with a fix-forward
// prompt; only a clean exit 0 gets pushed), then the push with divergence
// cleanup. Shared by the review-feedback path and the CI-failure path.
//
// A gate that never passes returns a *gateFailureError. A claude launch or
// run failure returns the raw error. Push failure is NOT an error — the
// outcome reports Pushed=false and the caller phrases the note.
func (o *Orchestrator) runPRFix(ctx context.Context, task *store.AdmiralTask, deps *prFixDeps, prompt string) (prFixOutcome, error) {
	output, err := runClaudeForReview(ctx, o.cfg.ClaudeBin, o.cfg.MaxRunSeconds, deps.worktree, prompt, o.cfg.BotIdentity, deps.env, o.logger)
	if err != nil {
		return prFixOutcome{}, err
	}

	// Build hard gate (closes the review-dispatch slice of #161 / 漏洞 2 hard
	// form). When the repo has verify_cmd set, admiral runs it AFTER claude's
	// initial pass. On a non-passing build the gate retries claude up to
	// VerifyMaxRetries times with a fix-forward prompt; only on a clean exit 0
	// does the change get pushed. Repos without verify_cmd skip the gate
	// entirely (preserves pre-PR behavior; prompt-level layers from #163/#165
	// remain).
	gateAttempts := 0
	if deps.verifyCmd != "" {
		claudeRunner := func(ctx context.Context, wt, retryPrompt string) (string, error) {
			fullPrompt := retryPrompt
			if o.cfg.ReviewSkill != "" {
				fullPrompt = "/" + o.cfg.ReviewSkill + "\n\n" + retryPrompt
			}
			return runClaudeForReview(ctx, o.cfg.ClaudeBin, o.cfg.MaxRunSeconds, wt, fullPrompt, o.cfg.BotIdentity, deps.env, o.logger)
		}
		gate := runVerifyWithRetry(ctx, deps.worktree, deps.verifyCmd, o.cfg.MaxRunSeconds, o.cfg.VerifyMaxRetries, deps.env, claudeRunner)
		gateAttempts = gate.Attempts
		if !gate.Passed {
			o.logger.Warn("pr_fix_build_gate_failed",
				"pr", task.PRURL, "branch", task.Branch,
				"attempts", gate.Attempts,
				"launch_err", gate.LaunchErr)
			return prFixOutcome{GateAttempts: gate.Attempts}, &gateFailureError{
				Attempts:    gate.Attempts,
				VerifyCmd:   deps.verifyCmd,
				BuildOutput: strings.TrimSpace(gate.LastBuildOutput),
				LaunchErr:   gate.LaunchErr,
			}
		}
		o.logger.Info("pr_fix_build_gate_passed",
			"pr", task.PRURL, "branch", task.Branch, "attempts", gate.Attempts)
		// Retry produced a fresher summary that reflects the FINAL passing
		// commit; surface it to the reviewer.
		if gate.LastClaudeReply != "" {
			output = gate.LastClaudeReply
		}
	}

	if pm := deps.pm; pm != nil {
		if err := o.checkPMTask(ctx, task, deps.repo); err != nil {
			return prFixOutcome{}, err
		}
		if err := pm.checkWorktree(ctx, task, deps.worktree, true); err != nil {
			return prFixOutcome{}, err
		}
		if err := pm.checkRemote(ctx, task, deps, o.cfg.GhBin); err != nil {
			return prFixOutcome{}, err
		}
	}
	pushed := true
	pushErrMsg := ""
	if pushErr := runCmd(ctx, deps.worktree, "git", "push", "origin", task.Branch); pushErr != nil {
		pushed = false
		pushErrMsg = pushErr.Error()
		o.logger.Error("pr_fix_push_failed",
			"pr", task.PRURL, "branch", task.Branch, "err", pushErr)
		// Discard claude's local-only commits so the next fix round starts
		// from origin instead of compounding the divergence.
		// ensureReviewWorktree already fetched at the start of this run;
		// fetch once more in case the remote moved between then and now.
		if fetchErr := runCmd(ctx, deps.worktree, "git", "fetch", "origin", task.Branch); fetchErr != nil {
			o.logger.Warn("pr_fix_push_cleanup_fetch_failed",
				"pr", task.PRURL, "branch", task.Branch, "err", fetchErr)
		}
		if resetErr := runCmd(ctx, deps.worktree, "git", "reset", "--hard", "origin/"+task.Branch); resetErr != nil {
			o.logger.Warn("pr_fix_push_cleanup_reset_failed",
				"pr", task.PRURL, "branch", task.Branch, "err", resetErr)
		}
		if cleanErr := runCmd(ctx, deps.worktree, "git", "clean", "-fd"); cleanErr != nil {
			o.logger.Warn("pr_fix_push_cleanup_clean_failed",
				"pr", task.PRURL, "branch", task.Branch, "err", cleanErr)
		}
	}

	return prFixOutcome{Output: output, Pushed: pushed, PushErr: pushErrMsg, GateAttempts: gateAttempts}, nil
}

// resolveRepoForReview fetches the Linear issue for the task and returns the
// repo registered for its project. The repo carries the gh account admiral
// must act as (repos.gh_user) — the caller turns it into a PR client.
func (o *Orchestrator) resolveRepoForReview(ctx context.Context, task *store.AdmiralTask) (*store.Repo, error) {
	issue, err := o.lc.GetIssue(ctx, task.IssueID)
	if err != nil {
		return nil, fmt.Errorf("get issue: %w", err)
	}
	repo, err := o.db.GetRepoByProjectID(issue.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("get repo for project %s: %w", issue.ProjectID, err)
	}
	if repo == nil {
		return nil, fmt.Errorf("no repo configured for project %s", issue.ProjectID)
	}
	return repo, nil
}

// ensureReviewWorktree returns a ready worktree path for task.Branch synced
// to origin/<branch>. Both the reuse path (worktree already on disk) and the
// rebuild path force the worktree to the freshly-fetched origin tip — if the
// review run worked off a stale base, `git push` later would be rejected as
// non-fast-forward and claude's edits would be wasted.
func ensureReviewWorktree(ctx context.Context, repoDir string, task *store.AdmiralTask) (string, error) {
	if err := runCmd(ctx, repoDir, "git", "fetch", "origin", task.Branch); err != nil {
		return "", fmt.Errorf("git fetch %s: %w", task.Branch, err)
	}

	originRef := "origin/" + task.Branch
	worktreePath := task.WorktreePath
	if worktreePath != "" {
		if _, err := os.Stat(worktreePath); err == nil {
			// Reuse: hard-reset to origin. The review worktree is admiral-owned;
			// any residue from a prior run must be discarded so claude edits
			// the actual current tip, not yesterday's snapshot.
			if err := runCmd(ctx, worktreePath, "git", "reset", "--hard", originRef); err != nil {
				return "", fmt.Errorf("git reset --hard %s: %w", originRef, err)
			}
			if err := runCmd(ctx, worktreePath, "git", "clean", "-fd"); err != nil {
				return "", fmt.Errorf("git clean -fd: %w", err)
			}
			return worktreePath, nil
		}
	}

	// Derive a path from the branch name when none is recorded or the
	// recorded one was cleaned up.
	if worktreePath == "" {
		name := strings.TrimPrefix(task.Branch, "linear/")
		worktreePath = filepath.Join(repoDir, ".worktrees", "review-"+name)
	}

	if err := os.MkdirAll(filepath.Dir(worktreePath), 0o755); err != nil {
		return "", fmt.Errorf("mkdir worktree parent: %w", err)
	}
	// Remove any stale worktree registration before recreating.
	_ = runCmd(ctx, repoDir, "git", "worktree", "remove", "--force", worktreePath)

	// -B resets refs/heads/<branch> to origin/<branch>. Without it, an
	// existing local branch ref that fell behind origin would be used as
	// the checkout point — the exact stale-base bug that triggers
	// non-fast-forward push rejection later.
	if err := runCmd(ctx, repoDir, "git", "worktree", "add", "-B", task.Branch, worktreePath, originRef); err != nil {
		return "", fmt.Errorf("git worktree add: %w", err)
	}
	return worktreePath, nil
}

// runClaudeForReview runs `claude -p <prompt> --dangerously-skip-permissions`
// in the worktree and captures stdout as the text reply. Plain text output
// mode is used (no stream-json) because progress streaming to a PR comment
// doesn't apply.
//
// The actual spawn is delegated to claudeclient.Run so argv-vs-argv-size-cap
// (E2BIG) handling lives in one place — see internal/claudeclient. The
// review path's prompt is a single PR's worth of commentary and is rarely
// at risk today, but routing it through the same helper means future
// agents that produce larger prompts automatically inherit the stdin
// fallback.
func runClaudeForReview(ctx context.Context, claudeBin string, maxRunSeconds int, worktreePath, prompt string, botIdentity config.BotIdentity, env []string, logger *slog.Logger) (string, error) {
	return claudeclient.Run(ctx, claudeBin, maxRunSeconds, worktreePath,
		appendBotIdentityEnv(env, botIdentity), prompt,
		[]string{"--dangerously-skip-permissions"},
		"", logger)
}

// isCommentLikeAction reports whether action is an inline-review or
// generic PR-conversation comment event. These payloads carry the body
// under comment.body (no review state). The trailing dot anchors the
// match so a hypothetical future event named "issue_comment_v2" does
// not silently slip into this branch.
func isCommentLikeAction(action string) bool {
	return strings.HasPrefix(action, "pull_request_review_comment.") ||
		strings.HasPrefix(action, "issue_comment.")
}

// isTerminalTaskState reports whether the admiral_tasks state is one
// admiral truly cannot act on anymore:
//   - DONE_MERGED: the PR was merged; branch may be deleted, no more
//     work possible.
//   - FAILED / TIMED_OUT / CANCELLED: admiral gave up.
//
// DONE and DONE_THREAD_INCONSISTENT are NON-terminal: they mean
// "admiral's first pass completed, PR is open and awaiting human
// review" — incoming review/comment events should still trigger a
// claude run. The task-lifecycle refactor narrowed this set so an
// issue_comment on a PR admiral made (the common case) actually
// reaches the dispatcher.
func isTerminalTaskState(state string) bool {
	switch state {
	case store.JobStateDoneMerged,
		store.JobStateFailed,
		store.JobStateTimedOut,
		store.JobStateCancelled:
		return true
	}
	return false
}

// extractReviewBody returns the human-readable text from the GitHub
// webhook payload JSON. row.Action is one of:
//
//	pull_request_review.submitted     → review.body
//	pull_request_review_comment.created → comment.body
//	issue_comment.created             → comment.body
func extractReviewBody(payloadJSON, action string) string {
	var p reviewPayload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		return ""
	}
	if isCommentLikeAction(action) {
		if p.Comment != nil {
			return strings.TrimSpace(p.Comment.Body)
		}
	}
	if p.Review != nil {
		return strings.TrimSpace(p.Review.Body)
	}
	return ""
}

// extractReviewState returns the lowercased review state ("approved",
// "changes_requested", "commented") for pull_request_review.submitted
// events. Returns "" for comment-like events (no review state).
func extractReviewState(payloadJSON, action string) string {
	if isCommentLikeAction(action) {
		return ""
	}
	var p reviewPayload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		return ""
	}
	if p.Review == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(p.Review.State))
}

// postReviewApprovedNotice notifies the Linear thread that an external
// reviewer approved the PR. No claude run happens — the PR is awaiting human
// verification + merge.
func (o *Orchestrator) postReviewApprovedNotice(task *store.AdmiralTask) {
	body := fmt.Sprintf(
		"Reviewer approved PR — human verify and merge: %s",
		task.PRURL,
	)
	o.postReviewLinearNotice(task, linear.Response(body))
}

// postReviewHandledNotice notifies the Linear thread that admiral addressed a
// reviewer's feedback by pushing follow-up commits. Reviewer is invited to
// re-review.
func (o *Orchestrator) postReviewHandledNotice(task *store.AdmiralTask) {
	body := fmt.Sprintf(
		"Addressed review feedback — please re-review: %s",
		task.PRURL,
	)
	o.postReviewLinearNotice(task, linear.Response(body))
}

// postReviewLinearNotice posts a single activity to the Linear agent session
// recorded on the admiral task. Skips silently when no session id is recorded
// (e.g. task created by a pre-LastEventSessionID-flow path).
func (o *Orchestrator) postReviewLinearNotice(task *store.AdmiralTask, a linear.AgentActivity) {
	if task.LastEventSessionID == "" {
		o.logger.Info("review_notice_skip_no_session",
			"pr", task.PRURL, "issue", task.IssueIdentifier)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := o.lc.PostAgentActivity(ctx, task.LastEventSessionID, a); err != nil {
		o.logger.Warn("review_notice_post_failed",
			"pr", task.PRURL, "issue", task.IssueIdentifier, "err", err)
	}
}

// buildReviewPrompt constructs the prompt passed to claude when addressing a
// PR review comment. When skill is non-empty, the prompt starts with
// "/<skill>\n\n" so claude enters that skill's flow before reading the
// reviewer feedback below — typically used to plug in OMC's UltraQA
// (`oh-my-claudecode:ultraqa`) for a real build/test/fix loop on the fix
// worktree. Empty skill leaves the prompt unprefixed (pre-PR behavior).
func buildReviewPrompt(skill, prURL, branch, baseBranch, reviewBody, diff string) string {
	var b strings.Builder
	if skill != "" {
		fmt.Fprintf(&b, "/%s\n\n", skill)
	}
	fmt.Fprintf(&b, "A reviewer has left feedback on PR %s (branch: %s, base: %s).\n\n",
		prURL, branch, baseBranch)
	if reviewBody != "" {
		fmt.Fprintf(&b, "Review comment:\n%s\n\n", reviewBody)
	}
	if diff != "" {
		fmt.Fprintf(&b, "PR diff for context:\n```diff\n%s\n```\n\n", diff)
	}
	b.WriteString("Please address the review feedback by making the appropriate code changes in this repository. Before committing, ")
	b.WriteString(fixBuildInstructions)
	fmt.Fprintf(&b, "Stage and commit your changes to branch %q. Do NOT open a new PR.\n", branch)
	b.WriteString("Summarize what you changed in 1–3 sentences for the review reply.")
	return b.String()
}
