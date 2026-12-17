package github

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// PMReview holds the same fields in a submitted review event and in REST.
// The signature never authorizes a conversation comment or inline comment.
type PMReview struct {
	ID       int    `json:"id"`
	State    string `json:"state"`
	Body     string `json:"body"`
	CommitID string `json:"commit_id"`
	User     struct {
		Login string `json:"login"`
	} `json:"user"`
}

const pmProtocol = "omni-forge:repair:v1"

// IsPMReview reserves the whole namespace, including malformed or unknown
// versions. A failed verification must never fall back to ordinary feedback.
func IsPMReview(body string) bool {
	return strings.Contains(strings.ToLower(body), "omni-forge:repair")
}

var pmTarget = regexp.MustCompile(`^https://github\.com/([a-zA-Z0-9-]+/[a-zA-Z0-9_.-]+)/pull/([1-9][0-9]*)$`)
var pmHead = regexp.MustCompile(`^[a-f0-9]{40}$`)

// Verify checks the operator's trusted account and public key, then binds
// the signed text to the existing task and GitHub's actual reviewed commit.
func (r PMReview) Verify(prURL, issue, branch string) (round int, instructions string, err error) {
	login := strings.TrimSpace(os.Getenv("ADMIRAL_PM_REVIEW_LOGIN"))
	key, err := hex.DecodeString(strings.TrimSpace(os.Getenv("ADMIRAL_PM_REVIEW_PUBLIC_KEY")))
	if err != nil || len(key) != ed25519.PublicKeySize || login == "" {
		return 0, "", errors.New("PM review trust is disabled or misconfigured")
	}
	target := pmTarget.FindStringSubmatch(prURL)
	if target == nil || issue == "" || branch == "" || r.ID <= 0 || !pmHead.MatchString(r.CommitID) ||
		!strings.EqualFold(r.User.Login, login) || !strings.EqualFold(r.State, "commented") {
		return 0, "", errors.New("unexpected PM reviewer, state or target")
	}
	first, text, _ := strings.Cut(strings.ReplaceAll(r.Body, "\r\n", "\n"), "\n")
	sigHex := strings.TrimSuffix(strings.TrimPrefix(first, "<!-- "+pmProtocol+" "), " -->")
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize || first != "<!-- "+pmProtocol+" "+hex.EncodeToString(sig)+" -->" ||
		!ed25519.Verify(key, []byte(pmProtocol+"\n"+text), sig) {
		return 0, "", errors.New("invalid PM review signature")
	}

	metadata, instructions, ok := strings.Cut(text, "\n\n")
	if ok && strings.TrimSpace(instructions) != "" && !strings.HasSuffix(instructions, "\n") {
		for _, n := range []int{1, 2} {
			want := fmt.Sprintf("Repository: %s\nPR: %s\nIssue: %s\nBranch: %s\nHead: %s\nRound: %d",
				target[1], target[2], issue, branch, r.CommitID, n)
			if metadata == want {
				return n, instructions, nil
			}
		}
	}
	return 0, "", errors.New("PM review does not match the task, revision or allowed rounds")
}

// PMReviewOrigin checks the registered push destination, including SSH
// aliases. The PR URL's repository must own the target branch.
func PMReviewOrigin(ctx context.Context, dir, prURL string) error {
	target := pmTarget.FindStringSubmatch(prURL)
	if dir == "" || target == nil {
		return errors.New("missing PM repair repository or target")
	}
	origin, err := repoOriginURL(ctx, dir)
	if err != nil {
		return err
	}
	owner, name, ok := parseGitHubRepo(origin)
	if !ok || !strings.EqualFold(owner+"/"+name, target[1]) {
		return errors.New("PM review repository differs from origin")
	}
	return nil
}
