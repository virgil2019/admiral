package autopilot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/georgehuang/admiral/internal/store"
)

func TestPMCompensationSharedLoginAndLatePage(t *testing.T) {
	db := &mockStore{}
	o := newReviewOrchestrator(db, &mockLinearClient{}, &mockPRClient{})
	dir := t.TempDir()
	o.cfg.GhBin = filepath.Join(dir, "gh")
	t.Setenv("ADMIRAL_PM_REVIEW_LOGIN", "pm")
	t.Setenv("ADMIRAL_PM_REVIEW_PUBLIC_KEY", "fixture")
	script := `#!/bin/sh
[ "$GH_TOKEN" = tok-pm ] || exit 1
case "$*" in
  *"/reviews"*"--paginate"*) echo '[{"id":10,"user":{"login":"pm"},"state":"COMMENTED","body":"ignore self"}]
[{"id":11,"user":{"login":"pm"},"state":"COMMENTED","body":"<!-- omni-forge:repair:v1 ... -->","commit_id":"abcdef"},{"id":12,"user":{"login":"other"},"state":"COMMENTED","body":"old feedback"}]' ;;
  *"/comments"*) echo '[]' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(o.cfg.GhBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	row := store.AdmiralTask{PRURL: "https://github.com/owner/repo/pull/1"}
	env, err := o.ghEnvForAccount(t.Context(), "pm")
	if err != nil {
		t.Fatal(err)
	}
	reviews, comments, err := o.fetchRecentFeedback(t.Context(), dir, row.PRURL, env)
	if err != nil {
		t.Fatal(err)
	}
	o.processFeedback(row, "pm", reviews, comments)
	if len(db.Enqueued) != 1 || db.Enqueued[0].WebhookID != "gh-recon-review-11" {
		t.Fatalf("unexpected events: %+v", db.Enqueued)
	}
	var p reviewPayload
	if err := json.Unmarshal([]byte(db.Enqueued[0].Payload), &p); err != nil || p.Review == nil ||
		p.Review.CommitID != "abcdef" || p.Review.User.Login != "pm" || p.Review.ID != 11 || p.Review.State != "commented" {
		t.Fatalf("poll lost verification fields: %+v, %v", p.Review, err)
	}
}
