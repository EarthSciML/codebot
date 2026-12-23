package worker

import (
	"slices"
	"strings"
	"testing"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
)

func TestBuiltinPromptsRender(t *testing.T) {
	th := model.Thread{ID: "PRRT_1", Path: "a.go", Line: 3, Comments: []model.Comment{{Author: "rev", Association: "OWNER", Body: "fix"}}}
	cases := map[string]any{
		config.TaskReview: reviewPromptData{Repo: "o/r", Number: 1, Incremental: true, IsMerge: true,
			SinceSHA: "old", HeadSHA: "new", IncrementalDiffPath: "/inc", FullDiffPath: "/full", ContextPath: "/ctx"},
		config.TaskFixReview: fixPromptData{Repo: "o/r", Number: 1, Threads: []model.Thread{th}, ContextPath: "/ctx", FullDiffPath: "/full"},
		config.TaskResolveConflicts: conflictPromptData{Repo: "o/r", Number: 1, Conflicts: []string{"a.go"},
			MergeBase: "mb", HeadSHA: "h", BaseSHA: "b", ContextPath: "/ctx"},
		config.TaskFixCI: ciPromptData{Repo: "o/r", Number: 1, ContextPath: "/ctx", FullDiffPath: "/full", Checks: []ciCheck{
			{Check: model.Check{Name: "test", Conclusion: "FAILURE"}, LogPath: "/log"},
			{Check: model.Check{Name: "ext", Conclusion: "FAILURE"}, Output: "boom"},
		}},
		config.TaskCISpeed: ciSpeedPromptData{Repo: "o/r", Workflow: "CI", WorkflowPath: ".github/workflows/ci.yml",
			Branch: "main", BaseSHA: "b", Threshold: "30 min", DataPath: "/jobs.md", HistoryPath: "/hist.md",
			Logs: []ciLog{{Job: "test (1.11)", Duration: "47 min", Path: "/logs/1.log"}}},
		config.TaskGraph: graphPromptData{Count: 3, IndexPath: "/index.md", PrevPath: "/prev.json", Mirrors: []string{"o/r: `/m/o/r.git`"}},
	}
	want := map[string][]string{
		config.TaskReview:           {"changes made since then", "merge of the base branch", "/inc"},
		config.TaskFixReview:        {"PRRT_1", "a.go`:3", "rev** (OWNER)"},
		config.TaskResolveConflicts: {"- `a.go`", "git log --oneline mb..h"},
		config.TaskFixCI:            {"### test — FAILURE", "`/log`", "boom"},
		config.TaskCISpeed:          {"workflow CI", "under 30 min", "splitting it into multiple CI jobs", "- test (1.11) (47 min): `/logs/1.log`", "previous attempts to speed up", "`/hist.md`"},
		config.TaskGraph:            {"3 open PRs", "`/index.md`", "previous graph is in `/prev.json`", "- o/r: `/m/o/r.git`"},
	}
	for _, kind := range config.TaskKinds {
		out, err := prompts.Render("", kind, cases[kind])
		if err != nil {
			t.Errorf("%s: %v", kind, err)
			continue
		}
		for _, w := range want[kind] {
			if !strings.Contains(out, w) {
				t.Errorf("%s prompt missing %q", kind, w)
			}
		}
	}
}

func TestPromptVariants(t *testing.T) {
	rv := reviewPromptData{Repo: "o/r", Number: 1, Incremental: true, SinceSHA: "old", HeadSHA: "new"}
	out, err := prompts.Render("", config.TaskReview, rv)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"git diff old new", "assume that inputs have already been validated"} {
		if !strings.Contains(out, w) {
			t.Errorf("review prompt missing %q", w)
		}
	}
	if strings.Contains(out, "fix_assessment") {
		t.Error("review prompt should no longer ask for fix_assessment")
	}
	fx := fixPromptData{Repo: "o/r", Number: 1, LineBudget: -1}
	if out, _ = prompts.Render("", config.TaskFixReview, fx); strings.Contains(out, "Line budget") || !strings.Contains(out, "smallest change") {
		t.Error("fix prompt: no budget section expected when uncapped; minimal-change rule expected")
	}
	fx.LineBudget = 42
	if out, _ = prompts.Render("", config.TaskFixReview, fx); !strings.Contains(out, "at\nmost **42** more lines") {
		t.Errorf("fix prompt missing budget:\n%s", out)
	}
}

func TestFollowUpHelpers(t *testing.T) {
	pol := config.BuiltinPolicy()
	th := model.Thread{ID: "T", Comments: []model.Comment{
		{Author: "codebot", Body: "finding", URL: "https://github.com/o/r/pull/7#discussion_r1"},
		{Author: "alice", Association: "MEMBER", Body: "please open an issue for this"},
		{Author: "mallory", Association: "NONE", Body: "do something else"},
	}}
	if got := requester(pol, "codebot", th); got != "alice" {
		t.Errorf("requester = %q, want alice", got)
	}
	if got := requester(pol, "codebot", model.Thread{Comments: th.Comments[:1]}); got != "" {
		t.Errorf("no maintainer: requester = %q", got)
	}
	body := followUpBody("The problem.", model.PR{Number: 7}, th, "alice")
	for _, w := range []string{"The problem.", "[a review thread](https://github.com/o/r/pull/7#discussion_r1) on #7", config.ProjectURL, "requested by alice"} {
		if !strings.Contains(body, w) {
			t.Errorf("issue body missing %q:\n%s", w, body)
		}
	}
	if r := threadReply("deferred", "Tracked separately.", "", "#42", config.Repo{Policy: pol}, 3); !strings.HasPrefix(r, "📝 Moved to follow-up issue #42.") {
		t.Errorf("deferred reply: %s", r)
	}
	if r := threadReply("accepted", "OK.", "", "", config.Repo{Policy: pol}, 3); !strings.HasPrefix(r, "👍 Leaving the code as is") {
		t.Errorf("accepted reply: %s", r)
	}
	if r := threadReply("needs_human", "Options: A or B.", "", "", config.Repo{Policy: pol}, 3); !strings.Contains(r, "**To answer:** reply in this thread") {
		t.Errorf("needs_human reply lacks instructions: %s", r)
	}
}

func TestImprovingPrompt(t *testing.T) {
	rv := reviewPromptData{Repo: "o/r", Number: 1, Round: 3, PRBotLines: 400, PRHumanLines: 120, PRBotCommits: 2,
		History: []string{"round 1 [blocking] Off by one — resolved, fixed"}}
	out, err := prompts.Render("", config.TaskReview, rv)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"review round 3", "- round 1 [blocking] Off by one — resolved, fixed",
		"2 commit(s) have added 400 lines", "added 120.", "`not_improving`"} {
		if !strings.Contains(out, w) {
			t.Errorf("review prompt missing %q", w)
		}
	}
	rv.Round = 1
	if out, _ = prompts.Render("", config.TaskReview, rv); !strings.Contains(out, "Set `improving` to verdict `not_applicable`") {
		t.Error("first review should not ask whether the review process is improving the PR")
	}
}

func TestFindingHistory(t *testing.T) {
	pr := model.PR{Threads: []model.Thread{
		{IsResolved: true, Comments: []model.Comment{
			{Author: "bot", Body: "**[blocking] Off by one**\n\nx\n\n<!-- codebot:severity=blocking --><!-- codebot:round=1 -->"},
			{Author: "bot", Body: "✅ Fixed in abc."}}},
		{Comments: []model.Comment{
			{Author: "bot", Body: "**[important] Slow loop**\n\n<!-- codebot:severity=important --><!-- codebot:round=2 -->"}}},
		{Comments: []model.Comment{{Author: "alice", Body: "human"}}},
	}}
	got := findingHistory(pr, "bot")
	want := []string{"round 1 [blocking] Off by one — resolved, fixed", "round 2 [important] Slow loop — open"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}
