package worker

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/depgraph"
	"github.com/ctessum/codebot/internal/gh"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/store"
)

// TestLivePlanGraph makes a dependency graph of the real open PRs, without
// touching GitHub or the daemon's state. It runs codex. Run with
// CODEBOT_LIVE_GRAPH=<empty scratch dir, not in /tmp> (mirrors are cloned there).
func TestLivePlanGraph(t *testing.T) {
	dir := os.Getenv("CODEBOT_LIVE_GRAPH")
	if dir == "" {
		t.Skip("set CODEBOT_LIVE_GRAPH=dir to run")
	}
	ctx := context.Background()
	cfg, err := config.Load("../../codebot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dir
	tok, err := gh.TokenFromGH(ctx, cfg.GitHubUser)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	w := &Worker{Cfg: cfg, GH: gh.New(tok), WS: gitws.New(dir, tok), Store: st, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	var prs []model.PR
	for _, r := range cfg.Repos {
		snap, _, err := w.GH.Snapshot(ctx, r.Owner, r.Name)
		if err != nil {
			t.Fatal(err)
		}
		prs = append(prs, snap.PRs...)
	}
	g, err := w.PlanGraph(ctx, cfg, prs, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, pr := range prs {
		k := depgraph.Key(pr)
		why, _ := g.Hold(k, func(string) bool { return true })
		t.Logf("%s %s\n    %s", k, pr.Title, why)
	}
}
