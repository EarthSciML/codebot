package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ctessum/codebot/internal/codex"
	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/reconcile"
)

// NeedsHumanError means the task finished but concluded a human must act;
// the worker marks the PR stuck with Reason.
type NeedsHumanError struct{ Reason string }

func (e *NeedsHumanError) Error() string { return "needs a human: " + e.Reason }

// checkout is a prepared task workspace.
type checkout struct {
	wt           *gitws.Worktree
	head, base   string // fetched PR head and base tip
	mergeBase    string
	contextPath  string // PR description + threads
	fullDiffPath string // merge-base..head
	fullDiff     string
}

// prepare fetches the PR, verifies the head, creates a worktree and writes
// the context files every task gives codex. Call co.wt.Remove when done.
func (w *Worker) prepare(ctx context.Context, repo config.Repo, pr model.PR, taskID int64) (*checkout, error) {
	head, base, err := w.WS.Sync(ctx, repo.FullName(), pr.Number, pr.BaseRef)
	if err != nil {
		return nil, err
	}
	if head != pr.Head.OID {
		return nil, fmt.Errorf("%w: fetched %.8s, snapshot had %.8s", ErrRaced, head, pr.Head.OID)
	}
	wt, err := w.WS.AddWorktree(ctx, repo.FullName(), taskID, head)
	if err != nil {
		return nil, err
	}
	co := &checkout{wt: wt, head: head, base: base,
		contextPath:  filepath.Join(wt.TaskDir, "context.md"),
		fullDiffPath: filepath.Join(wt.TaskDir, "full.diff"),
	}
	fail := func(err error) (*checkout, error) {
		wt.Remove(context.WithoutCancel(ctx))
		return nil, err
	}
	if co.mergeBase, err = wt.Git(ctx, "merge-base", "refs/codebot/base/"+pr.BaseRef, head); err != nil {
		return fail(err)
	}
	if co.fullDiff, err = wt.Git(ctx, "diff", "--no-color", "--no-ext-diff", co.mergeBase, head); err != nil {
		return fail(err)
	}
	info, err := w.GH.PullRequest(ctx, repo.Owner, repo.Name, pr.Number)
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(co.fullDiffPath, []byte(co.fullDiff+"\n"), 0o644); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(co.contextPath, []byte(contextDoc(pr, info.Body)), 0o644); err != nil {
		return fail(err)
	}
	return co, nil
}

// runCodex runs codex for a task kind in the checkout.
func (w *Worker) runCodex(ctx context.Context, repo config.Repo, pr model.PR, kind string, taskID int64, co *checkout, prompt string, schema any) (*codex.Result, error) {
	pol := repo.Policy
	settings := pol.Codex.ForTask(kind)
	var err error
	if settings.Model, err = codex.ResolveModel(settings.Model); err != nil {
		return nil, err
	}
	w.Log.Info("codex "+kind+" starting", "pr", prRef(repo, pr), "task", taskID, "model", settings.Model,
		"effort", settings.ReasoningEffort, "dir", co.wt.TaskDir)
	cr, err := codex.Run{
		Binary: pol.Codex.Binary, Settings: settings, Dir: co.wt.Dir, TaskDir: co.wt.TaskDir,
		Prompt: prompt, Schema: schema, Timeout: pol.Limits.TaskTimeout.D(),
	}.Exec(ctx)
	if err == nil {
		w.Log.Info("codex "+kind+" finished", "pr", prRef(repo, pr), "task", taskID, "took", cr.Duration.Round(1e9))
	}
	return cr, err
}

// push pushes sha to the PR branch unless the PR moved on since head.
func (w *Worker) push(ctx context.Context, repo config.Repo, pr model.PR, co *checkout, sha string) error {
	info, err := w.GH.PullRequest(ctx, repo.Owner, repo.Name, pr.Number)
	if err != nil {
		return err
	}
	if info.HeadSHA != co.head || info.State != "open" {
		return fmt.Errorf("%w: head is now %.8s (%s)", ErrRaced, info.HeadSHA, info.State)
	}
	headRepo := pr.HeadRepo
	if headRepo == "" {
		headRepo = repo.FullName()
	}
	if err := co.wt.Push(ctx, headRepo, pr.HeadRef, sha); err != nil {
		if errors.Is(err, gitws.ErrRejected) {
			return fmt.Errorf("%w: %v", ErrRaced, err)
		}
		return err
	}
	w.Log.Info("pushed", "pr", prRef(repo, pr), "sha", sha)
	return nil
}

// saveShow writes `git show` of a commit into the task dir for the record.
func saveShow(ctx context.Context, co *checkout, sha string) {
	if d, err := co.wt.Git(ctx, "show", "--no-color", "--stat", "--patch", sha); err == nil {
		os.WriteFile(filepath.Join(co.wt.TaskDir, "changes.diff"), []byte(d+"\n"), 0o644)
	}
}

func trailer(pol config.Policy, taskID int64) string {
	return fmt.Sprintf("\n\n%s: %d", pol.Commit.Trailer, taskID)
}

// holdCI is added to the message of every commit codebot makes on a PR (before
// the trailer): the commit gets reviewed first, and CI runs once that's done
// (reconcile.ActRunCI).
func holdCI(pol config.Policy) string {
	if !pol.CI.SkipDuringReview {
		return ""
	}
	return "\n\n" + reconcile.SkipCIMarker + " (codebot runs CI once its reviews are done)"
}
