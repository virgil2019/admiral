package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	ghpkg "github.com/georgehuang/admiral/internal/github"
	"github.com/georgehuang/admiral/internal/store"
)

// pmRepair is created only for a verified, submitted review. Inline and
// conversation comments containing a copied marker must never start a run.
type pmRepair struct {
	review ghpkg.PMReview
	round  int
}

func pmRequest(row *store.EventInboxRow, task *store.AdmiralTask) (*pmRepair, string, error) {
	var p reviewPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &p); err != nil {
		return nil, "", err
	}
	if row.Source != "github" || (row.Action != "pull_request_review.submitted" && row.Action != "submitted") ||
		p.Review == nil || p.Comment != nil || task.PRURL != row.SessionID {
		return nil, "", errors.New("expecting a submitted GitHub review")
	}
	round, instructions, err := p.Review.Verify(task.PRURL, task.IssueIdentifier, task.Branch)
	if err != nil {
		return nil, "", err
	}
	return &pmRepair{*p.Review, round}, instructions, nil
}

// checkPMTask also runs after any wait on the branch lock. Never reset a
// superseded task's checkout, even if the new task has the same PR URL.
func (o *Orchestrator) checkPMTask(ctx context.Context, task *store.AdmiralTask, repo *store.Repo) error {
	current, err := o.db.GetAdmiralTaskByPRURL(task.PRURL)
	if err != nil {
		return err
	}
	if current == nil || task.IssueID == "" || task.IssueID != current.IssueID || task.PRURL != current.PRURL ||
		task.IssueIdentifier != current.IssueIdentifier || task.Branch != current.Branch ||
		task.WorktreePath != current.WorktreePath || task.AttemptN != current.AttemptN ||
		(current.State != store.JobStateDone && current.State != store.JobStateDoneThreadInconsistent) {
		return errors.New("PM repair task is no longer ready")
	}
	issue, err := o.lc.GetIssue(ctx, task.IssueID)
	if err != nil {
		return err
	}
	if issue == nil || issue.ID != task.IssueID || issue.Identifier != task.IssueIdentifier ||
		issue.ProjectID == "" || issue.ProjectID != repo.ProjectID || issue.StateType != "started" || strings.EqualFold(issue.StateName, "Blocked") {
		return errors.New("PM repair issue has changed or closed")
	}
	// The review can arrive late or wait for another run. A live handoff
	// must still exist both before coding and before the guarded push.
	for _, label := range issue.Labels {
		switch strings.ToLower(strings.TrimSpace(label)) {
		case "blocked:execution", "hold", "blocked", "manual-only":
			return errors.New("PM repair issue is on hold")
		}
	}
	delegate, err := o.lc.GetIssueDelegate(ctx, issue.ID)
	if err != nil {
		return err
	}
	if delegate == "" || delegate != o.botUserID {
		return errors.New("PM repair delegation has changed")
	}
	active, err := o.db.GetRepoByProjectID(issue.ProjectID)
	if err != nil {
		return err
	}
	if active == nil || !active.Enabled || active.RepoDir != repo.RepoDir || active.BaseBranch != repo.BaseBranch ||
		active.GhUser != repo.GhUser || active.VerifyCmd != repo.VerifyCmd {
		return errors.New("PM repair registration changed")
	}
	if err := ghpkg.PMReviewOrigin(ctx, repo.RepoDir, task.PRURL); err != nil {
		return err
	}
	// ensureReviewWorktree resets an existing checkout. Reject a stale
	// recorded path before it can touch a different repository or branch.
	if task.WorktreePath != "" {
		if _, err := os.Stat(task.WorktreePath); err == nil {
			return checkPMBranch(ctx, task, task.WorktreePath)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// checkRemote re-reads both objects using the project's registered account.
// A stale webhook or edited review cannot authorize work on another head.
func (pm *pmRepair) checkRemote(ctx context.Context, task *store.AdmiralTask, deps *prFixDeps, gh string) error {
	slug, number, _ := strings.Cut(strings.TrimPrefix(task.PRURL, "https://github.com/"), "/pull/")
	base := "repos/" + slug + "/pulls/" + number
	read := func(path string, dest any) error {
		run := func(ctx context.Context, args ...string) (string, error) {
			return captureCmdEnv(ctx, deps.worktree, deps.env, gh, args...)
		}
		out, err := ghReadWithRetry(ctx, run, ghReadDelays, "api", "--hostname", "github.com", path)
		if err != nil {
			return fmt.Errorf("read PM repair target: %w", err)
		}
		return json.Unmarshal([]byte(out), dest)
	}
	var r ghpkg.PMReview
	if err := read(fmt.Sprintf("%s/reviews/%d", base, pm.review.ID), &r); err != nil {
		return err
	}
	if r.ID != pm.review.ID || r.CommitID != pm.review.CommitID || !strings.EqualFold(r.User.Login, pm.review.User.Login) ||
		!strings.EqualFold(r.State, pm.review.State) || strings.ReplaceAll(r.Body, "\r\n", "\n") != strings.ReplaceAll(pm.review.Body, "\r\n", "\n") {
		return errors.New("PM review changed")
	}
	var pr struct {
		State              string
		Draft              bool
		Locked             bool
		Labels             []json.RawMessage `json:"labels"`
		RequestedReviewers []json.RawMessage `json:"requested_reviewers"`
		RequestedTeams     []json.RawMessage `json:"requested_teams"`
		Comments           *int              `json:"comments"`
		ReviewComments     *int              `json:"review_comments"`
		URL                string            `json:"html_url"`
		Head               struct {
			Ref, SHA string
			Repo     struct {
				Name string `json:"full_name"`
			}
		}
		Base struct{ Ref string }
	}
	if err := read(base, &pr); err != nil {
		return err
	}
	if pr.Locked || pr.Labels == nil || len(pr.Labels) > 0 || pr.RequestedReviewers == nil || len(pr.RequestedReviewers) > 0 ||
		pr.RequestedTeams == nil || len(pr.RequestedTeams) > 0 || pr.Comments == nil || *pr.Comments != 0 || pr.ReviewComments == nil || *pr.ReviewComments != 0 {
		return errors.New("PM repair needs a current undisputed PR")
	}
	if pr.State != "open" || pr.Draft || pr.URL != task.PRURL || pr.Head.Ref != task.Branch ||
		pr.Head.SHA != pm.review.CommitID || !strings.EqualFold(pr.Head.Repo.Name, slug) ||
		pr.Base.Ref != deps.baseBranch || pr.Base.Ref == "" || pr.Base.Ref == task.Branch {
		return errors.New("PM repair target changed, closed or became a draft")
	}
	return nil
}

// The branch lock serializes this daemon's claim, and the SQLite record
// survives restarts. A failed or interrupted round stays consumed. A human
// can explicitly recover with /fix without creating a retry loop.
func (o *Orchestrator) pmRound(task *store.AdmiralTask, pm *pmRepair, claim bool) error {
	key := "pm_repair:" + strings.ToLower(task.PRURL)
	history, err := o.db.KVGet(key)
	if err != nil {
		return err
	}
	heads := strings.Fields(history)
	if len(heads)+1 != pm.round || (len(heads) == 1 && heads[0] == pm.review.CommitID) {
		return errors.New("unexpected or duplicate PM repair round")
	}
	if claim {
		return o.db.KVSet(key, strings.Join(append(heads, pm.review.CommitID), " "))
	}
	return nil
}

func checkPMBranch(ctx context.Context, task *store.AdmiralTask, dir string) error {
	if err := ghpkg.PMReviewOrigin(ctx, dir, task.PRURL); err != nil {
		return err
	}
	branch, err := captureCmd(ctx, dir, "git", "branch", "--show-current")
	if err != nil || strings.TrimSpace(branch) != task.Branch {
		return errors.New("wrong PM repair worktree branch")
	}
	return nil
}

func (pm *pmRepair) checkWorktree(ctx context.Context, task *store.AdmiralTask, dir string, beforePush bool) error {
	if err := checkPMBranch(ctx, task, dir); err != nil {
		return err
	}
	head, err := captureCmd(ctx, dir, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	same := strings.TrimSpace(head) == pm.review.CommitID
	if beforePush {
		if same {
			return errors.New("PM repair produced no new commit")
		}
		return runCmd(ctx, dir, "git", "merge-base", "--is-ancestor", pm.review.CommitID, "HEAD")
	}
	if !same {
		return errors.New("PM repair worktree differs from reviewed commit")
	}
	return nil
}
