package worker

import (
	"strings"
	"testing"
	"time"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gh"
)

func TestSlowWorkflows(t *testing.T) {
	t0 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	since, until := t0, t0.Add(24*time.Hour)
	job := func(id int64, name string, start time.Time, d time.Duration, concl string) gh.Job {
		end := start.Add(d)
		return gh.Job{ID: id, Name: name, StartedAt: &start, CompletedAt: &end, Conclusion: concl,
			RunnerName: "r", Steps: []gh.Step{{Name: "s"}}}
	}
	runs := []gh.WorkflowRun{
		{ID: 1, Name: "CI", Path: ".github/workflows/CI.yml", HeadBranch: "main"},
		{ID: 2, Name: "Docs", Path: ".github/workflows/Docs.yml"},
		{ID: 3, Name: "Bench", Path: ".github/workflows/bench.yml"},
		{ID: 4, Name: "CodeQL", Path: "dynamic/github-code-scanning/codeql"},
	}
	jobs := map[int64][]gh.Job{
		1: {
			job(10, "test 1.11", t0.Add(time.Hour), 45*time.Minute, "success"),
			job(11, "test 1.10", t0.Add(time.Hour), 20*time.Minute, "success"),
			job(12, "test old", t0.Add(-3*time.Hour), 50*time.Minute, "success"), // completed before the window
			job(13, "skipped", t0.Add(time.Hour), 0, "skipped"),
			job(14, "test 1.12", t0.Add(2*time.Hour), 70*time.Minute, "failure"),
			{ID: 15, Name: "never ran", Conclusion: "cancelled", // cancelled in the queue
				StartedAt: ptr(t0.Add(time.Hour)), CompletedAt: ptr(t0.Add(3 * time.Hour))},
		},
		2: {job(20, "docs", t0.Add(time.Hour), 25*time.Minute, "success")},
		3: {job(30, "bench", t0.Add(time.Hour), 3*time.Hour, "success")},
		4: {job(40, "analyze", t0.Add(time.Hour), 3*time.Hour, "success")},
	}
	pol := config.CISpeed{IgnoreWorkflows: []string{"^Bench$"}}
	got := slowWorkflows(runs, jobs, since, until, 30*time.Minute, pol)
	if len(got) != 1 || got[0].Path != ".github/workflows/CI.yml" {
		t.Fatalf("got %+v", got)
	}
	sw := got[0]
	if len(sw.Jobs) != 3 || len(sw.Slow) != 2 || sw.Slow[0].ID != 14 || sw.Slow[1].ID != 10 {
		t.Fatalf("jobs %d slow %+v", len(sw.Jobs), sw.Slow)
	}
	doc := ciJobsDoc(sw, 30*time.Minute)
	for _, w := range []string{"| test 1.12 | 1h 10m | failure | main |", "| test 1.10 | 1 | 20 min | 20 min |"} {
		if !strings.Contains(doc, w) {
			t.Errorf("jobs doc missing %q:\n%s", w, doc)
		}
	}
	if f := ciSpeedFooter(sw, 30*time.Minute); !strings.Contains(f, "[codebot]("+config.ProjectURL+")") || !strings.Contains(f, "`.github/workflows/CI.yml`") {
		t.Errorf("footer: %s", f)
	}
	if p := ciSpeedBranchPrefix(".github/workflows/CI tests.yml"); p != "codebot/ci-speed/CI-tests-" {
		t.Errorf("prefix %q", p)
	}
}

func ptr[T any](v T) *T { return &v }
