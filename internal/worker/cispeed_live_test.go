package worker

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gh"
)

// TestLiveFindSlowWorkflows scans a real repo's last day of CI (read-only).
// Run with CODEBOT_LIVE=owner/repo.
func TestLiveFindSlowWorkflows(t *testing.T) {
	full := os.Getenv("CODEBOT_LIVE")
	if full == "" {
		t.Skip("set CODEBOT_LIVE=owner/repo to run")
	}
	ctx := context.Background()
	tok, err := gh.TokenFromGH(ctx, "ctessum-claude")
	if err != nil {
		t.Fatal(err)
	}
	owner, name, _ := strings.Cut(full, "/")
	pol := config.BuiltinPolicy()
	w := &Worker{GH: gh.New(tok), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	until := time.Now()
	slow, err := w.FindSlowWorkflows(ctx, config.Repo{Owner: owner, Name: name, Policy: pol}, until.Add(-24*time.Hour), until)
	if err != nil {
		t.Fatal(err)
	}
	for _, sw := range slow {
		t.Logf("%s: %d jobs, %d slow, slowest %s %s", sw.Path, len(sw.Jobs), len(sw.Slow), sw.Slow[0].Name, sw.Slow[0].Duration())
	}
	if len(slow) > 0 {
		t.Log("\n" + ciJobsDoc(slow[0], pol.CISpeed.MaxJobDuration.D())[:2000])
	}
}

// TestLivePRHistory renders a real repo's PR history doc (read-only).
func TestLivePRHistory(t *testing.T) {
	full := os.Getenv("CODEBOT_LIVE")
	if full == "" {
		t.Skip("set CODEBOT_LIVE=owner/repo to run")
	}
	ctx := context.Background()
	tok, err := gh.TokenFromGH(ctx, "ctessum-claude")
	if err != nil {
		t.Fatal(err)
	}
	owner, name, _ := strings.Cut(full, "/")
	w := &Worker{GH: gh.New(tok), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	doc, err := w.prHistoryDoc(ctx, config.Repo{Owner: owner, Name: name, Policy: config.BuiltinPolicy()})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(os.Getenv("CODEBOT_OUT"), []byte(doc), 0o644)
	t.Logf("%d bytes", len(doc))
}
