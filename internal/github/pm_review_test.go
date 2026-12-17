package github

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
)

func TestVerifyPMReview(t *testing.T) {
	seed, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f")
	priv := ed25519.NewKeyFromSeed(seed)
	t.Setenv("ADMIRAL_PM_REVIEW_PUBLIC_KEY", hex.EncodeToString(priv.Public().(ed25519.PublicKey)))
	t.Setenv("ADMIRAL_PM_REVIEW_LOGIN", "PM")

	const pr = "https://github.com/owner/repo/pull/53"
	const issue = "DEV-543"
	const branch = "linear/dev-543"
	const instructions = "Repair the missing case."
	r := PMReview{ID: 11, State: "COMMENTED", CommitID: strings.Repeat("a", 40)}
	r.User.Login = "pm"
	text := "Repository: owner/repo\nPR: 53\nIssue: DEV-543\nBranch: linear/dev-543\nHead: " + r.CommitID + "\nRound: 1\n\n" + instructions
	sign := func(msg string) string {
		sig := ed25519.Sign(priv, []byte("omni-forge:repair:v1\n"+msg))
		return fmt.Sprintf("<!-- omni-forge:repair:v1 %x -->\n%s", sig, msg)
	}
	r.Body = sign(text)
	for _, body := range []string{r.Body, strings.ReplaceAll(r.Body, "\n", "\r\n")} {
		review := r
		review.Body = body
		if n, got, err := review.Verify(pr, issue, branch); n != 1 || got != instructions || err != nil {
			t.Fatalf("verified round = %d, instructions = %q, err = %v", n, got, err)
		}
	}
	for name, change := range map[string]func(*PMReview){
		"wrong author":         func(r *PMReview) { r.User.Login = "stranger" },
		"wrong head":           func(r *PMReview) { r.CommitID = strings.Repeat("b", 40) },
		"dismissed":            func(r *PMReview) { r.State = "DISMISSED" },
		"no ID":                func(r *PMReview) { r.ID = 0 },
		"tampered":             func(r *PMReview) { r.Body += " changed" },
		"trailing newline":     func(r *PMReview) { r.Body += "\n" },
		"unrecognized version": func(r *PMReview) { r.Body = strings.Replace(r.Body, "v1", "v2", 1) },
		"quoted":               func(r *PMReview) { r.Body = "> " + r.Body },
		"other issue":          func(r *PMReview) { r.Body = sign(strings.Replace(text, issue, "DEV-555", 1)) },
		"other branch":         func(r *PMReview) { r.Body = sign(strings.Replace(text, branch, "main", 1)) },
		"other repo":           func(r *PMReview) { r.Body = sign(strings.Replace(text, "owner/repo", "owner/other", 1)) },
		"other PR":             func(r *PMReview) { r.Body = sign(strings.Replace(text, "PR: 53", "PR: 50", 1)) },
		"third round":          func(r *PMReview) { r.Body = sign(strings.Replace(text, "Round: 1", "Round: 3", 1)) },
	} {
		t.Run(name, func(t *testing.T) {
			review := r
			change(&review)
			if !IsPMReview(review.Body) {
				t.Fatal("reserved marker could fall back to ordinary feedback")
			}
			if _, _, err := review.Verify(pr, issue, branch); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
	t.Setenv("ADMIRAL_PM_REVIEW_PUBLIC_KEY", strings.Repeat("a", 64))
	if _, _, err := r.Verify(pr, issue, branch); err == nil {
		t.Fatal("wrong public key accepted")
	}
	t.Setenv("ADMIRAL_PM_REVIEW_PUBLIC_KEY", hex.EncodeToString(priv.Public().(ed25519.PublicKey)))
	t.Setenv("ADMIRAL_PM_REVIEW_LOGIN", "")
	if _, _, err := r.Verify(pr, issue, branch); err == nil {
		t.Fatal("missing account accepted")
	}
}
