// Package worker runs codebot's tasks and applies reconcile decisions.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gh"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/reconcile"
	"github.com/ctessum/codebot/internal/store"
)

// Worker holds the shared dependencies.
type Worker struct {
	Cfg     *config.Config
	GH      *gh.Client
	WS      *gitws.Workspace
	Store   *store.Store
	Log     *slog.Logger
	BotUser string

	labelsMu    sync.Mutex
	labelsReady map[string]bool
}

// Implemented reports whether an action can be carried out by this build.
func Implemented(a reconcile.Action) bool {
	switch a {
	case reconcile.ActFixReview, reconcile.ActFixCI, reconcile.ActResolveConflicts:
		return false
	}
	return true
}

// ActOptions tunes Act.
type ActOptions struct {
	NoPost bool // run tasks but post nothing and change nothing on GitHub or in PR state
}

// Act carries out one decision for one PR. Tasks run synchronously.
func (w *Worker) Act(ctx context.Context, repo config.Repo, perm model.Permission, in reconcile.Input, d reconcile.Decision, opt ActOptions) error {
	pr := in.PR
	log := w.Log.With("pr", prRef(repo, pr), "action", d.Action)
	if !Implemented(d.Action) {
		log.Info("action not implemented yet; skipping", "reason", d.Reason)
		return nil
	}
	if opt.NoPost {
		if d.Action == reconcile.ActReview {
			return w.runReview(ctx, repo, in, d, opt, log)
		}
		log.Info("no-post: would act", "reason", d.Reason, "labels", d.Labels)
		return nil
	}

	// Refuse to start a task that keeps failing at this head.
	if d.Action.IsTask() {
		n, err := w.Store.ConsecutiveFailures(repo.FullName(), pr.Number, string(d.Action), pr.Head.OID)
		if err != nil {
			return err
		}
		if n >= repo.Policy.Limits.MaxTaskFailures {
			return w.markStuck(ctx, repo, perm, in, d.State,
				fmt.Sprintf("%s task failed %d time(s) in a row at %.8s", d.Action, n, pr.Head.OID), log)
		}
	}

	if d.Action == reconcile.ActMarkStuck {
		return w.markStuck(ctx, repo, perm, in, d.State, d.State.StuckReason, log)
	}
	if d.ClearThreads {
		if err := w.Store.ClearThreads(repo.FullName(), pr.Number); err != nil {
			return err
		}
	}
	if err := w.applyLabels(ctx, repo, pr, d.Labels, log); err != nil {
		return err
	}
	if d.StateChanged {
		if err := w.Store.SavePR(d.State); err != nil {
			return err
		}
	}
	switch d.Action {
	case reconcile.ActApprove:
		log.Info("approved", "head", pr.Head.OID)
	case reconcile.ActReview:
		return w.runReview(ctx, repo, in, d, opt, log)
	}
	return nil
}

func (w *Worker) runReview(ctx context.Context, repo config.Repo, in reconcile.Input, d reconcile.Decision, opt ActOptions, log *slog.Logger) error {
	pr := in.PR
	taskID, err := w.Store.StartTask(repo.FullName(), pr.Number, string(d.Action), pr.Head.OID)
	if err != nil {
		return err
	}
	res, err := w.Review(ctx, repo, pr, d.State.LastReviewedSHA, taskID, !opt.NoPost)
	status, result := store.TaskSucceeded, ""
	switch {
	case errors.Is(err, ErrRaced), errors.Is(err, context.Canceled):
		status, result = store.TaskAborted, err.Error()
		log.Warn("review aborted", "err", err)
	case err != nil:
		status, result = store.TaskFailed, err.Error()
		log.Error("review failed", "err", err)
	case res.Posted:
		result = fmt.Sprintf(`{"findings":%d,"url":%q}`, res.Findings, res.ReviewURL)
		log.Info("review posted", "findings", res.Findings, "url", res.ReviewURL)
	default:
		result = fmt.Sprintf(`{"findings":%d,"posted":false}`, res.Findings)
		log.Info("review not posted (no-post)", "findings", res.Findings, "payload", res.TaskDir+"/review.json")
	}
	if ferr := w.Store.FinishTask(taskID, status, result); ferr != nil {
		return ferr
	}
	if status == store.TaskSucceeded && !opt.NoPost {
		st := d.State
		st.LastReviewedSHA = pr.Head.OID
		if err := w.Store.SavePR(st); err != nil {
			return err
		}
	}
	if !opt.NoPost && in.Perm.CanLabel() {
		// The task is over either way; drop the progress label.
		if err := w.GH.RemoveLabel(ctx, repo.Owner, repo.Name, pr.Number, repo.Policy.Labels.Reviewing); err != nil {
			log.Warn("removing reviewing label", "err", err)
		}
	}
	if status == store.TaskFailed {
		return fmt.Errorf("review %s: %s", prRef(repo, pr), result)
	}
	return nil
}

func (w *Worker) markStuck(ctx context.Context, repo config.Repo, perm model.Permission, in reconcile.Input, st store.PRState, reason string, log *slog.Logger) error {
	pr, l := in.PR, repo.Policy.Labels
	st.StuckReason, st.StuckHead = reason, pr.Head.OID
	if perm.CanLabel() {
		plan := reconcile.LabelPlan{Add: []string{l.Stuck}}
		for _, x := range []string{l.Reviewing, l.Fixing, l.Approved} {
			if pr.HasLabel(x) {
				plan.Remove = append(plan.Remove, x)
			}
		}
		// Label before saving state: the reconciler treats "stuck in state but
		// no label" as a human having removed the label.
		if err := w.applyLabels(ctx, repo, pr, plan, log); err != nil {
			return err
		}
	}
	body := fmt.Sprintf("🤖 **Codebot is stuck on this PR** and has stopped working on it.\n\n"+
		"**Reason:** %s\n\n"+
		"To have codebot try again, push a new commit or remove the `%s` label.\n\n"+
		"<!-- codebot:stuck head=%s -->", reason, l.Stuck, pr.Head.OID)
	if err := w.GH.Comment(ctx, repo.Owner, repo.Name, pr.Number, body); err != nil {
		log.Warn("posting stuck comment", "err", err)
	}
	log.Warn("marked stuck", "reason", reason)
	return w.Store.SavePR(st)
}

var labelColors = map[string][2]string{
	"reviewing": {"fbca04", "Codebot is reviewing this PR"},
	"fixing":    {"1d76db", "Codebot is pushing fixes to this PR"},
	"approved":  {"0e8a16", "Codebot: reviewed, findings fixed, CI green"},
	"stuck":     {"d93f0b", "Codebot gave up; needs a human"},
}

func (w *Worker) applyLabels(ctx context.Context, repo config.Repo, pr model.PR, plan reconcile.LabelPlan, log *slog.Logger) error {
	if plan.Empty() {
		return nil
	}
	if len(plan.Add) > 0 && repo.Policy.Labels.CreateMissing {
		w.ensureLabels(ctx, repo, log)
	}
	if err := w.GH.AddLabels(ctx, repo.Owner, repo.Name, pr.Number, plan.Add); err != nil {
		return fmt.Errorf("adding labels %v: %w", plan.Add, err)
	}
	for _, l := range plan.Remove {
		if err := w.GH.RemoveLabel(ctx, repo.Owner, repo.Name, pr.Number, l); err != nil {
			return fmt.Errorf("removing label %q: %w", l, err)
		}
	}
	log.Info("labels", "add", plan.Add, "remove", plan.Remove)
	return nil
}

func (w *Worker) ensureLabels(ctx context.Context, repo config.Repo, log *slog.Logger) {
	w.labelsMu.Lock()
	defer w.labelsMu.Unlock()
	if w.labelsReady == nil {
		w.labelsReady = map[string]bool{}
	}
	key := strings.ToLower(repo.FullName())
	if w.labelsReady[key] {
		return
	}
	l := repo.Policy.Labels
	ok := true
	for role, name := range map[string]string{"reviewing": l.Reviewing, "fixing": l.Fixing, "approved": l.Approved, "stuck": l.Stuck} {
		c := labelColors[role]
		if err := w.GH.EnsureLabel(ctx, repo.Owner, repo.Name, name, c[0], c[1]); err != nil {
			log.Warn("creating label", "label", name, "err", err)
			ok = false
		}
	}
	w.labelsReady[key] = ok
}
