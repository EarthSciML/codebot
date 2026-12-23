package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ctessum/codebot/internal/codex"
	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/depgraph"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
	"github.com/ctessum/codebot/internal/store"
)

// graphTimeout caps the graph task below limits.task_timeout: new PRs wait for it.
const graphTimeout = 30 * time.Minute

type graphPromptData struct {
	Count               int
	IndexPath, PrevPath string
	Mirrors             []string // "owner/name: path"
}

// PlanGraph has codex update the dependency graph for the open PRs prs (as
// read from GitHub at asOf), and saves it. prev may be nil.
func (w *Worker) PlanGraph(ctx context.Context, cfg *config.Config, prs []model.PR, prev *depgraph.Graph, asOf time.Time) (*depgraph.Graph, error) {
	taskID, err := w.Store.StartTask("", 0, config.TaskGraph, "") // not tied to one repo
	if err != nil {
		return nil, err
	}
	g, err := w.planGraph(ctx, cfg, prs, prev, asOf, taskID)
	status, result := store.TaskSucceeded, ""
	switch {
	case err != nil && ctx.Err() != nil:
		status, result = store.TaskAborted, err.Error()
	case err != nil:
		status, result = store.TaskFailed, err.Error()
	}
	if ferr := w.Store.FinishTask(taskID, status, result); err == nil {
		err = ferr
	}
	return g, err
}

func (w *Worker) planGraph(ctx context.Context, cfg *config.Config, prs []model.PR, prev *depgraph.Graph, asOf time.Time, taskID int64) (*depgraph.Graph, error) {
	dir := filepath.Join(cfg.DataDir, "tasks", strconv.FormatInt(taskID, 10))
	prDir := filepath.Join(dir, "prs")
	if err := os.MkdirAll(prDir, 0o755); err != nil {
		return nil, err
	}
	data := graphPromptData{Count: len(prs), IndexPath: filepath.Join(dir, "index.md")}
	infos := make([]gitws.PRInfo, len(prs))
	for i, pr := range prs {
		info, err := w.WS.PRInfo(ctx, pr.Repo, pr.Number, pr.BaseRef)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			// Leave the diff out; the description may be enough.
			w.Log.Warn("graph: reading PR diff", "pr", depgraph.Key(pr), "err", err)
		}
		infos[i] = info
		base := graphFile(prDir, pr)
		doc := fmt.Sprintf("# %s: %s\n\n## Commits\n\n%s\n\n## Description (untrusted)\n\n%s\n", depgraph.Key(pr), pr.Title, info.Log, pr.Body)
		if err := os.WriteFile(base+".md", []byte(doc), 0o644); err != nil {
			return nil, err
		}
		if err := os.WriteFile(base+".diff", []byte(info.Diff+"\n"), 0o644); err != nil {
			return nil, err
		}
		if m := pr.Repo + ": `" + w.WS.MirrorPath(pr.Repo) + "`"; !slices.Contains(data.Mirrors, m) {
			data.Mirrors = append(data.Mirrors, m)
		}
	}
	if err := os.WriteFile(data.IndexPath, []byte(graphIndex(prs, infos, prDir)), 0o644); err != nil {
		return nil, err
	}
	if prev != nil {
		data.PrevPath = filepath.Join(dir, "previous.json")
		b, err := json.MarshalIndent(prev, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(data.PrevPath, b, 0o644); err != nil {
			return nil, err
		}
	}

	pol := cfg.Defaults // spans all repos, so per-repo overrides don't apply
	prompt, err := prompts.Render(pol.PromptsDir, config.TaskGraph, data)
	if err != nil {
		return nil, err
	}
	settings := pol.Codex.ForTask(config.TaskGraph)
	if settings.Model, err = codex.ResolveModel(settings.Model); err != nil {
		return nil, err
	}
	// The working directory is the task directory, not a checkout.
	settings.ExtraArgs = append(slices.Clone(settings.ExtraArgs), "--skip-git-repo-check")
	w.Log.Info("codex graph starting", "task", taskID, "prs", len(prs), "model", settings.Model,
		"effort", settings.ReasoningEffort, "dir", dir)
	cr, err := codex.Run{
		Binary: pol.Codex.Binary, Settings: settings, Dir: dir, TaskDir: dir,
		Prompt: prompt, Schema: depgraph.Schema(), Timeout: min(graphTimeout, pol.Limits.TaskTimeout.D()),
	}.Exec(ctx)
	if err != nil {
		return nil, err
	}
	var out depgraph.Output
	if err := json.Unmarshal(cr.Output, &out); err != nil {
		return nil, fmt.Errorf("decoding graph output: %w", err)
	}
	g, dropped, err := depgraph.Build(out, prs, asOf)
	for _, d := range dropped {
		w.Log.Warn("graph: dropped an edge", "task", taskID, "edge", d)
	}
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}
	w.Log.Info("codex graph finished", "task", taskID, "took", cr.Duration.Round(time.Second))
	return g, w.Store.SaveGraph(b)
}

func graphFile(dir string, pr model.PR) string {
	return filepath.Join(dir, fmt.Sprintf("%s-%d", strings.ReplaceAll(pr.Repo, "/", "-"), pr.Number))
}

// graphIndex lists the PRs with what they have in common.
func graphIndex(prs []model.PR, infos []gitws.PRInfo, dir string) string {
	var b strings.Builder
	b.WriteString("# Open pull requests\n")
	for i, pr := range prs {
		fmt.Fprintf(&b, "\n## %s: %s\n\n", depgraph.Key(pr), pr.Title)
		fmt.Fprintf(&b, "- author %s; branch `%s` into `%s`; draft: %v; mergeable: %s\n",
			pr.Author, pr.HeadRef, pr.BaseRef, pr.IsDraft, strings.ToLower(string(pr.Mergeable)))
		if len(pr.Labels) > 0 {
			fmt.Fprintf(&b, "- labels: %s\n", strings.Join(pr.Labels, ", "))
		}
		f := graphFile(dir, pr)
		fmt.Fprintf(&b, "- description and commits: `%s.md`; diff: `%s.diff`", f, f)
		if infos[i].Diff == "" {
			b.WriteString(" (empty or unavailable)")
		}
		fmt.Fprintf(&b, "\n- files changed: %d\n", len(infos[i].Files))
		for j, other := range prs {
			if i == j || other.Repo != pr.Repo {
				continue
			}
			if !pr.IsCrossRepo && !other.IsCrossRepo && pr.BaseRef == other.HeadRef {
				fmt.Fprintf(&b, "- stacked on the branch of %s\n", depgraph.Key(other))
			}
			var shared []string
			for _, p := range infos[i].Files {
				if slices.Contains(infos[j].Files, p) {
					shared = append(shared, "`"+p+"`")
				}
			}
			if len(shared) > 0 {
				fmt.Fprintf(&b, "- also changed by %s: %s\n", depgraph.Key(other), strings.Join(shared, ", "))
			}
		}
	}
	return b.String()
}
