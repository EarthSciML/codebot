package gh

import (
	"context"
	"os"
	"testing"
)

// TestLiveSnapshot hits the real API. Run with CODEBOT_LIVE=owner/repo.
func TestLiveSnapshot(t *testing.T) {
	full := os.Getenv("CODEBOT_LIVE")
	if full == "" {
		t.Skip("set CODEBOT_LIVE=owner/repo to run")
	}
	ctx := context.Background()
	tok, err := TokenFromGH(ctx, envOr("CODEBOT_USER", "ctessum-claude"))
	if err != nil {
		t.Fatal(err)
	}
	c := New(tok)
	owner, name, _ := cut(full)
	repo, rl, err := c.Snapshot(ctx, owner, name)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("perm=%s prs=%d ratelimit=%d", repo.Permission, len(repo.PRs), rl.Remaining)
	for _, pr := range repo.PRs {
		t.Logf("#%d draft=%v cross=%v head=%.8s mergeable=%s labels=%v threads=%d checks=%d",
			pr.Number, pr.IsDraft, pr.IsCrossRepo, pr.Head.OID, pr.Mergeable, pr.Labels, len(pr.Threads), len(pr.Checks))
		for _, ch := range pr.Checks {
			t.Logf("    %-40s %s (%s) run=%d", ch.Name, ch.State, ch.Conclusion, ch.RunID)
		}
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func cut(s string) (string, string, bool) {
	for i := range s {
		if s[i] == '/' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}
