package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
)

type conflictOutput struct {
	Resolved bool `json:"resolved"`
	Files    []struct {
		Path       string `json:"path"`
		Resolution string `json:"resolution"`
	} `json:"files"`
	Tests   []string `json:"tests"`
	Summary string   `json:"summary"`
}

func conflictSchema() map[string]any {
	str := map[string]any{"type": "string"}
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"resolved", "files", "tests", "summary"},
		"properties": map[string]any{
			"resolved": map[string]any{"type": "boolean"},
			"files": map[string]any{"type": "array", "items": map[string]any{
				"type": "object", "additionalProperties": false,
				"required":   []string{"path", "resolution"},
				"properties": map[string]any{"path": str, "resolution": str},
			}},
			"tests":   map[string]any{"type": "array", "items": str},
			"summary": str,
		},
	}
}

// ConflictResult is the outcome of a resolve-conflicts task.
type ConflictResult struct {
	CommitSHA string
	Conflicts []string // files that conflicted ("" when the merge was clean)
	UsedCodex bool
	Pushed    bool
	TaskDir   string
}

type conflictPromptData struct {
	Repo, Title, HeadRef, BaseRef, HeadSHA, BaseSHA, MergeBase string
	Number                                                     int
	ContextPath                                                string
	Conflicts                                                  []string
}

// ResolveConflicts merges the base branch into the PR branch, asking codex to
// resolve conflicts, then pushes the merge commit (never rebases or forces).
func (w *Worker) ResolveConflicts(ctx context.Context, repo config.Repo, pr model.PR, taskID int64, post bool) (*ConflictResult, error) {
	pol := repo.Policy
	co, err := w.prepare(ctx, repo, pr, taskID)
	if err != nil {
		return nil, err
	}
	defer co.wt.Remove(context.WithoutCancel(ctx))
	res := &ConflictResult{TaskDir: co.wt.TaskDir}

	who, err := w.identity(ctx, pol)
	if err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("Merge branch '%s' into %s", pr.BaseRef, pr.HeadRef) + holdCI(pol) + trailer(pol, taskID)
	sha, conflicts, err := co.wt.Merge(ctx, who, "refs/codebot/base/"+pr.BaseRef, msg)
	if err != nil {
		return nil, err
	}
	res.Conflicts = conflicts

	if sha == "" {
		prompt, err := prompts.Render(pol.PromptsDir, config.TaskResolveConflicts, conflictPromptData{
			Repo: repo.FullName(), Number: pr.Number, Title: pr.Title, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef,
			HeadSHA: co.head, BaseSHA: co.base, MergeBase: co.mergeBase, ContextPath: co.contextPath,
			Conflicts: conflicts,
		})
		if err != nil {
			return nil, err
		}
		cr, err := w.runCodex(ctx, repo, pr, config.TaskResolveConflicts, taskID, co, prompt, conflictSchema())
		if err != nil {
			return nil, err
		}
		res.UsedCodex = true
		var out conflictOutput
		if err := json.Unmarshal(cr.Output, &out); err != nil {
			return nil, fmt.Errorf("decoding resolve-conflicts output: %w", err)
		}
		if !out.Resolved {
			return nil, &NeedsHumanError{Reason: fmt.Sprintf("merge conflict with %s in %s: %s",
				pr.BaseRef, strings.Join(conflicts, ", "), out.Summary)}
		}
		var lines []string
		for _, f := range out.Files {
			lines = append(lines, fmt.Sprintf("- %s: %s", f.Path, f.Resolution))
		}
		body := fmt.Sprintf("Merge branch '%s' into %s\n\n%s\n\nResolved conflicts:\n%s",
			pr.BaseRef, pr.HeadRef, strings.TrimSpace(out.Summary), strings.Join(lines, "\n"))
		if sha, err = co.wt.FinishMerge(ctx, who, conflicts, body+holdCI(pol)+trailer(pol, taskID)); err != nil {
			return nil, err
		}
	}
	res.CommitSHA = sha
	saveShow(ctx, co, sha)
	if !post {
		return res, nil
	}
	if err := w.push(ctx, repo, pr, co, sha); err != nil {
		return nil, err
	}
	res.Pushed = true
	return res, nil
}
