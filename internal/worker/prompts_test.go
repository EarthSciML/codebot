package worker

import (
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
	}
	want := map[string][]string{
		config.TaskReview:           {"changes made since then", "merge of the base branch", "/inc"},
		config.TaskFixReview:        {"PRRT_1", "a.go`:3", "rev** (OWNER)"},
		config.TaskResolveConflicts: {"- `a.go`", "git log --oneline mb..h"},
		config.TaskFixCI:            {"### test — FAILURE", "`/log`", "boom"},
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
	rv := reviewPromptData{Repo: "o/r", Number: 1, Incremental: true, SinceSHA: "old", HeadSHA: "new",
		BotCommits: []string{"abc1234 fix: a", "def5678 fix: b"}, BotLines: 120, HumanLines: 3}
	out, err := prompts.Render("", config.TaskReview, rv)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"- abc1234 fix: a\n- def5678 fix: b", "added 120 lines", "better than\nit was at old", "Calibrate to realistic use"} {
		if !strings.Contains(out, w) {
			t.Errorf("review prompt missing %q", w)
		}
	}
	rv.BotCommits = nil
	if out, _ = prompts.Render("", config.TaskReview, rv); !strings.Contains(out, "verdict `not_applicable`") {
		t.Error("review prompt without bot commits should ask for not_applicable")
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
