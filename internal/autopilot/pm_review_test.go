package autopilot

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ghpkg "github.com/georgehuang/admiral/internal/github"
	"github.com/georgehuang/admiral/internal/linear"
	"github.com/georgehuang/admiral/internal/store"
)

func TestPMRepairSamePR(t *testing.T) {
	ctx := t.Context()
	f := setupReviewWorktreeFixture(t)
	dir := t.TempDir()
	file := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// Validate the configured slug using an SSH alias. Both fetches and
	// pushes stay local to this test's bare repository.
	t.Setenv("GIT_SSH_COMMAND", file("local-ssh", "#!/bin/sh\nexec git-receive-pack \"$PM_BARE\"\n"))
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("PM_BARE", f.originDir)
	if err := runCmd(ctx, f.localDir, "git", "remote", "set-url", "--push", "origin", "git@fictional.invalid:owner/repo.git"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PM_FIXTURE", dir)
	priv := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	t.Setenv("ADMIRAL_PM_REVIEW_LOGIN", defaultTestGhUser)
	t.Setenv("ADMIRAL_PM_REVIEW_PUBLIC_KEY", hex.EncodeToString(priv.Public().(ed25519.PublicKey)))

	task := &store.AdmiralTask{IssueID: "iss", IssueIdentifier: "DEV-1", Branch: f.branch,
		PRURL: "https://github.com/owner/repo/pull/1", State: store.JobStateDone, LastEventSessionID: "session"}
	db := &mockStore{AdmiralTaskByPRURL: task, Repo: &store.Repo{ProjectID: "project", RepoDir: f.localDir,
		Enabled: true, BaseBranch: "main", VerifyCmd: "grep -q 'repaired' README"}}
	lc := &mockLinearClient{GetIssueResult: &linear.Issue{ID: "iss", ProjectID: "project", Identifier: "DEV-1", StateType: "started"}}
	client := &mockPRClient{}
	const bot = "review-executor"
	lc.DelegateByIssue = map[string]string{task.IssueID: bot}
	o := newReviewOrchestrator(db, lc, client)
	o.SetBotUserID(bot)
	o.cfg.GhBin = file("gh", `#!/bin/sh
set -eu
[ "$GH_TOKEN" = tok-admiral ]
case "$*" in
  "api --hostname github.com repos/owner/repo/pulls/1/reviews/9") cat "$PM_FIXTURE/review" ;;
  "api --hostname github.com repos/owner/repo/pulls/1") cat "$PM_FIXTURE/pr" ;;
  *) exit 1 ;;
esac
`)
	o.cfg.ClaudeBin = file("claude", `#!/bin/sh
set -eu
echo "$*" >>"$PM_FIXTURE/prompts"
echo repaired >>README
git commit -am repair
if [ -f "$PM_FIXTURE/change-state" ]; then echo '{}' >"$PM_FIXTURE/pr"; fi
`)
	originHead := func() string {
		t.Helper()
		head, err := captureCmd(ctx, f.originDir, "git", "rev-parse", task.Branch)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(head)
	}

	first := originHead()
	request := func(n int, head string) (*pmRepair, string) {
		t.Helper()
		r := ghpkg.PMReview{ID: 9, State: "COMMENTED", CommitID: head}
		r.User.Login = defaultTestGhUser
		text := fmt.Sprintf("Repository: owner/repo\nPR: 1\nIssue: DEV-1\nBranch: %s\nHead: %s\nRound: %d\n\nRepair this case.", f.branch, head, n)
		r.Body = fmt.Sprintf("<!-- omni-forge:repair:v1 %x -->\n%s", ed25519.Sign(priv, []byte("omni-forge:repair:v1\n"+text)), text)
		live, _ := json.Marshal(r)
		file("review", string(live))
		r.State = "commented"
		r.Body = strings.ReplaceAll(r.Body, "\n", "\r\n")
		raw, _ := json.Marshal(map[string]any{"review": r})
		row := &store.EventInboxRow{Source: "github", SessionID: task.PRURL, Action: "pull_request_review.submitted", PayloadJSON: string(raw)}
		pm, instructions, err := pmRequest(row, task)
		if err != nil {
			t.Fatal(err)
		}
		row.Action = "issue_comment.created"
		if _, _, err := pmRequest(row, task); err == nil {
			t.Fatal("conversation comment accepted")
		}
		return pm, instructions
	}
	pr := fmt.Sprintf(`{"state":"open","labels":[],"requested_teams":[],"requested_reviewers":[],"comments":0,"review_comments":0,"html_url":%q,"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/repo"}},"base":{"ref":"main"}}`,
		task.PRURL, task.Branch, first)
	pm, instructions := request(1, first)
	for name, bad := range map[string]string{
		"closed":         strings.Replace(pr, "open", "closed", 1),
		"new discussion": strings.Replace(pr, `"comments":0`, `"comments":1`, 1),
		"new label":      strings.Replace(pr, `"labels":[]`, `"labels":[{}]`, 1),
		"draft":          strings.Replace(pr, "{", `{"draft":true,`, 1),
		"foreign":        strings.Replace(pr, `"full_name":"owner/repo"`, `"full_name":"other/repo"`, 1),
		"changed head":   strings.Replace(pr, first, strings.Repeat("a", 40), 1),
		"changed base":   strings.Replace(pr, "main", "other", 1),
		"changed branch": strings.Replace(pr, task.Branch, "other", 1),
	} {
		file("pr", bad)
		o.runReview(task, instructions, pm)
		if err := o.pmRound(task, pm, false); err != nil {
			t.Fatalf("consumed invalid request %q: %v", name, err)
		}
	}
	file("pr", pr)
	file("review", "{}")
	o.runReview(task, instructions, pm)
	if err := o.pmRound(task, pm, false); err != nil {
		t.Fatal("consumed edited review")
	}
	pm, instructions = request(1, first)
	lc.GetIssueResult.StateType = "completed"
	o.runReview(task, instructions, pm)
	lc.GetIssueResult.StateType = "started"
	lc.GetIssueResult.Labels = []string{"blocked:execution"}
	o.runReview(task, instructions, pm)
	lc.GetIssueResult.Labels = []string{"owner-review"}
	lc.DelegateByIssue[task.IssueID] = "another-executor"
	o.runReview(task, instructions, pm)
	if err := o.pmRound(task, pm, false); err != nil {
		t.Fatal("consumed blocked or reassigned repair")
	}
	lc.DelegateByIssue[task.IssueID] = bot
	o.runReview(task, instructions, pm)
	second := originHead()
	if first == second || len(client.postedComments) != 0 || lc.GetPostedBody() != "" {
		t.Fatalf("first repair: new commit = %v, comments = %v, Linear = %q", first != second, client.postedComments, lc.GetPostedBody())
	}
	// The same event cannot spend another slot, including across restart.
	o = newReviewOrchestrator(db, lc, client)
	o.SetBotUserID(bot)
	o.cfg.GhBin, o.cfg.ClaudeBin = filepath.Join(dir, "gh"), filepath.Join(dir, "claude")
	o.runReview(task, instructions, pm)
	same, _ := request(2, first)
	if o.pmRound(task, same, false) == nil {
		t.Fatal("allowed a second round on the same head")
	}
	pm, instructions = request(2, second)
	file("pr", strings.Replace(pr, first, second, 1))
	file("change-state", "")
	o.runReview(task, instructions, pm)
	if originHead() != second || len(client.postedComments) != 1 || !strings.Contains(client.postedComments[0], "PM repair failed") {
		t.Fatalf("stale push did not fail closed, comments = %v", client.postedComments)
	}
	if o.pmRound(task, pm, false) == nil {
		t.Fatal("failed round replayable")
	}
	prompts, err := os.ReadFile(filepath.Join(dir, "prompts"))
	if err != nil || strings.Count(string(prompts), "Repair this case.") != 2 || strings.Contains(string(prompts), "omni-forge:repair") {
		t.Fatalf("unexpected coder input %q (%v)", prompts, err)
	}
}
