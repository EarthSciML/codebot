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
	botID       int64
}

// Implemented reports whether an action can be carried out by this build.
func Implemented(a reconcile.Action) bool { return true }

// ActOptions tunes Act.
type ActOptions struct {
	// NoPost runs tasks but posts nothing, pushes nothing, and changes
	// nothing on GitHub or in PR state.
	NoPost bool
	// NoTasks applies labels/state/approval/stuck but starts no tasks.
	NoTasks bool
}

// Act carries out one decision for one PR. Tasks run synchronously.
func (w *Worker) Act(ctx context.Context, repo config.Repo, perm model.Permission, in reconcile.Input, d reconcile.Decision, opt ActOptions) error {
	pr := in.PR
	log := w.Log.With("pr", prRef(repo, pr), "action", d.Action)
	startTask := d.Action.IsTask() && !opt.NoTasks && Implemented(d.Action)
	if d.Action.IsTask() && !Implemented(d.Action) {
		log.Info("action not implemented yet; skipping", "reason", d.Reason)
	}
	if d.Action.IsTask() && !startTask {
		if opt.NoPost {
			return nil
		}
		// Keep labels and bookkeeping current even when not starting the task.
		if d.ClearThreads {
			if err := w.forget(repo, pr.Number); err != nil {
				return err
			}
		}
		if err := w.applyLabels(ctx, repo, pr, d.Labels, log); err != nil {
			return err
		}
		if d.StateChanged {
			return w.Store.SavePR(d.State)
		}
		return nil
	}
	if opt.NoPost {
		if d.Action.IsTask() {
			return w.runTask(ctx, repo, in, d, opt, log)
		}
		log.Info("no-post: would act", "reason", d.Reason, "labels", d.Labels)
		return nil
	}

	if d.ClearThreads {
		if err := w.forget(repo, pr.Number); err != nil {
			return err
		}
	}
	// Refuse to start a task that keeps failing at this head.
	if d.Action.IsTask() {
		n, err := w.Store.ConsecutiveFailures(repo.FullName(), pr.Number, string(d.Action), pr.Head.OID)
		if err != nil {
			return err
		}
		if n >= repo.Policy.Limits.MaxTaskFailures {
			return w.markStuck(ctx, repo, perm, in, d.State, reconcile.TrackOf(d.Action),
				fmt.Sprintf("%s task failed %d time(s) in a row at %.8s", d.Action, n, pr.Head.OID), nil, log)
		}
	}

	if d.Action == reconcile.ActMarkStuck {
		return w.markStuck(ctx, repo, perm, in, d.State, d.StuckTrack, d.Reason, &d.Labels, log)
	}
	if err := w.applyLabels(ctx, repo, pr, d.Labels, log); err != nil {
		return err
	}
	if d.StateChanged {
		if err := w.Store.SavePR(d.State); err != nil {
			return err
		}
	}
	switch {
	case d.Action == reconcile.ActApprove:
		log.Info("approved", "head", pr.Head.OID)
	case d.Action == reconcile.ActRunCI:
		return w.runHeldCI(ctx, repo, pr, d.State, log)
	case d.Action.IsTask():
		return w.runTask(ctx, repo, in, d, opt, log)
	}
	return nil
}

// runTask runs one codex task with its bookkeeping: task record, budget
// counters, PR state, and removing the progress label afterwards.
func (w *Worker) runTask(ctx context.Context, repo config.Repo, in reconcile.Input, d reconcile.Decision, opt ActOptions, log *slog.Logger) error {
	pr := in.PR
	post := !opt.NoPost
	st := d.State
	if post {
		// Count the attempt up front so crashes and failures use up budget too.
		switch d.Action {
		case reconcile.ActFixReview:
			st.Rounds++
		case reconcile.ActFixCI:
			st.CIAttempts++
			st.LastCISignature = d.CISignature
		case reconcile.ActResolveConflicts:
			st.ConflictAttempts++
		}
		if err := w.Store.SavePR(st); err != nil {
			return err
		}
	}
	taskID, err := w.Store.StartTask(repo.FullName(), pr.Number, string(d.Action), pr.Head.OID)
	if err != nil {
		return err
	}

	var result, stuckReason string
	switch d.Action {
	case reconcile.ActReview:
		var res *ReviewResult
		if res, err = w.Review(ctx, repo, pr, st.LastReviewedSHA, st.Rounds+1, taskID, post); err == nil {
			result = fmt.Sprintf(`{"findings":%d,"posted":%v,"url":%q,"dir":%q}`, res.Findings, res.Posted, res.ReviewURL, res.TaskDir)
			log.Info("review done", "findings", res.Findings, "posted", res.Posted, "url", res.ReviewURL,
				"improving", res.Improving.Verdict, "dir", res.TaskDir)
			if post {
				st.LastReviewedSHA = pr.Head.OID
				if res.Improving.Verdict == "not_improving" {
					stuckReason = fmt.Sprintf("the reviewer judged that the review process is not improving this PR ([review](%s)): %s",
						res.ReviewURL, strings.TrimSpace(res.Improving.Explanation))
				}
			}
		}
	case reconcile.ActFixReview:
		var res *FixResult
		if res, err = w.FixReview(ctx, repo, pr, d.Threads, taskID, post); err == nil {
			result = fmt.Sprintf(`{"commit":%q,"files":%d,"fixed":%d,"declined":%d,"needs_human":%d,"deferred":%d,"pushed":%v,"dir":%q}`,
				res.CommitSHA, len(res.Files), res.Fixed, res.Declined, res.NeedHuman, len(res.Deferred), res.Pushed, res.TaskDir)
			log.Info("fix-review done", "commit", res.CommitSHA, "files", len(res.Files), "fixed", res.Fixed,
				"declined", res.Declined, "needs_human", res.NeedHuman, "deferred", res.Deferred, "pushed", res.Pushed, "dir", res.TaskDir)
		}
	case reconcile.ActResolveConflicts:
		var res *ConflictResult
		if res, err = w.ResolveConflicts(ctx, repo, pr, taskID, post); err == nil {
			result = fmt.Sprintf(`{"commit":%q,"conflicts":%d,"codex":%v,"pushed":%v,"dir":%q}`,
				res.CommitSHA, len(res.Conflicts), res.UsedCodex, res.Pushed, res.TaskDir)
			log.Info("resolve-conflicts done", "commit", res.CommitSHA, "conflicts", res.Conflicts,
				"codex", res.UsedCodex, "pushed", res.Pushed, "dir", res.TaskDir)
		}
	case reconcile.ActFixCI:
		var res *CIResult
		if res, err = w.FixCI(ctx, repo, pr, d.FailedChecks, taskID, post); err == nil {
			result = fmt.Sprintf(`{"status":%q,"commit":%q,"reran":%d,"pushed":%v,"dir":%q}`,
				res.Status, res.CommitSHA, res.Reran, res.Pushed, res.TaskDir)
			log.Info("fix-ci done", "status", res.Status, "commit", res.CommitSHA, "reran", res.Reran,
				"pushed", res.Pushed, "summary", res.Summary, "dir", res.TaskDir)
		}
	default:
		err = fmt.Errorf("task %s not implemented", d.Action)
	}

	var needsHuman *NeedsHumanError
	if errors.As(err, &needsHuman) {
		w.Store.FinishTask(taskID, store.TaskFailed, err.Error())
		if !post {
			log.Info("no-post: task concluded a human is needed", "reason", needsHuman.Reason)
			return nil
		}
		w.removeProgressLabel(ctx, repo, in, d, log)
		return w.markStuck(ctx, repo, in.Perm, in, st, reconcile.TrackOf(d.Action), needsHuman.Reason, nil, log)
	}

	status := store.TaskSucceeded
	switch {
	case errors.Is(err, ErrRaced), errors.Is(err, context.Canceled), err != nil && ctx.Err() != nil:
		// ctx.Err: shutdown killed a subprocess, whose error doesn't wrap context.Canceled.
		status, result = store.TaskAborted, err.Error()
		log.Warn("task aborted", "err", err)
	case err != nil:
		status, result = store.TaskFailed, err.Error()
		log.Error("task failed", "err", err)
	}
	if ferr := w.Store.FinishTask(taskID, status, result); ferr != nil {
		return ferr
	}
	if post {
		if status == store.TaskSucceeded {
			if err := w.Store.SavePR(st); err != nil {
				return err
			}
		}
		w.removeProgressLabel(ctx, repo, in, d, log)
		if stuckReason != "" && status == store.TaskSucceeded {
			return w.markStuck(ctx, repo, in.Perm, in, st, store.TrackReview, stuckReason, nil, log)
		}
	}
	if status == store.TaskFailed {
		return fmt.Errorf("%s %s: %s", d.Action, prRef(repo, pr), result)
	}
	return nil
}

// removeProgressLabel drops the reviewing/fixing label once a task ends.
func (w *Worker) removeProgressLabel(ctx context.Context, repo config.Repo, in reconcile.Input, d reconcile.Decision, log *slog.Logger) {
	if !in.Perm.CanLabel() {
		return
	}
	label := repo.Policy.Labels.Fixing
	if d.Action == reconcile.ActReview {
		label = repo.Policy.Labels.Reviewing
	}
	if err := w.GH.RemoveLabel(context.WithoutCancel(ctx), repo.Owner, repo.Name, in.PR.Number, label); err != nil {
		log.Warn("removing progress label", "err", err)
	}
}

// markStuck stops one track of work on a PR: it labels the PR, explains
// why in a comment, and saves the state. plan, if given, is the full label
// change to apply (from the reconciler); otherwise the track's label is added
// and the approved label removed.
func (w *Worker) markStuck(ctx context.Context, repo config.Repo, perm model.Permission, in reconcile.Input, st store.PRState,
	track store.Track, reason string, plan *reconcile.LabelPlan, log *slog.Logger) error {
	pr, l := in.PR, repo.Policy.Labels
	label := reconcile.StuckLabel(l, track)
	st.SetStuck(track, reason, pr.Head.OID)
	if perm.CanLabel() {
		if plan == nil {
			plan = &reconcile.LabelPlan{}
			if !pr.HasLabel(label) {
				plan.Add = append(plan.Add, label)
			}
			if l.Approved != "" && pr.HasLabel(l.Approved) {
				plan.Remove = append(plan.Remove, l.Approved)
			}
		}
		// Label before saving state: the reconciler treats "stuck in state but
		// no label" as a human having removed the label.
		if err := w.applyLabels(ctx, repo, pr, *plan, log); err != nil {
			return err
		}
	}
	what := map[store.Track]string{
		store.TrackReview:    "reviewing this PR and fixing review threads",
		store.TrackCI:        "fixing this PR's failing CI",
		store.TrackConflicts: "resolving this PR's merge conflicts",
	}[track]
	retry := fmt.Sprintf("To have codebot try again, push a new commit or remove the `%s` label.", label)
	switch track {
	case store.TrackReview:
		retry += " If codebot asked a question in a review thread, a maintainer's reply there (or resolving the thread) also restarts it."
	case store.TrackCI:
		retry += " It also starts again by itself once all checks pass."
	case store.TrackConflicts:
		retry += " It also starts again by itself once the conflict is gone."
	}
	body := fmt.Sprintf("🤖 **Codebot has stopped %s** (`%s`). It keeps working on everything else.\n\n"+
		"**Reason:** %s\n\n%s\n\n<!-- codebot:stuck track=%s head=%s -->", what, label, reason, retry, track, pr.Head.OID)
	if err := w.GH.Comment(ctx, repo.Owner, repo.Name, pr.Number, body); err != nil {
		log.Warn("posting stuck comment", "err", err)
	}
	log.Warn("marked stuck", "track", track, "reason", reason)
	return w.Store.SavePR(st)
}

var labelColors = map[string][2]string{
	"changes_requested":      {"e99695", "Codebot: findings, failing CI or conflicts outstanding"},
	"waiting_for_ci":         {"bfd4f2", "Codebot: everything else done; waiting for checks"},
	"waiting_for_dependency": {"c5def5", "Codebot: waiting for another open PR to be merged or closed first"},
	"reviewing":              {"fbca04", "Codebot is reviewing this PR"},
	"fixing":                 {"1d76db", "Codebot is pushing fixes to this PR"},
	"approved":               {"0e8a16", "Codebot: reviewed, findings fixed, CI green"},
	"stuck_review":           {"d93f0b", "Codebot stopped reviewing/fixing review threads; needs a human"},
	"stuck_ci":               {"d93f0b", "Codebot stopped fixing CI; needs a human"},
	"stuck_conflicts":        {"d93f0b", "Codebot stopped resolving merge conflicts; needs a human"},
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
	for role, name := range map[string]string{"changes_requested": l.ChangesRequested, "waiting_for_ci": l.WaitingForCI, "waiting_for_dependency": l.WaitingForDependency, "reviewing": l.Reviewing, "fixing": l.Fixing, "approved": l.Approved,
		"stuck_review": l.StuckReview, "stuck_ci": l.StuckCI, "stuck_conflicts": l.StuckConflicts} {
		if name == "" {
			continue // disabled optional label
		}
		c := labelColors[role]
		if err := w.GH.EnsureLabel(ctx, repo.Owner, repo.Name, name, c[0], c[1]); err != nil {
			log.Warn("creating label", "label", name, "err", err)
			ok = false
		}
	}
	w.labelsReady[key] = ok
}

// forget drops thread records and past failures after a human push or a
// manual unstick, so the PR gets a clean slate.
func (w *Worker) forget(repo config.Repo, number int) error {
	if err := w.Store.ClearThreads(repo.FullName(), number); err != nil {
		return err
	}
	return w.Store.ResetFailures(repo.FullName(), number)
}

// runHeldCI starts CI on a reviewed PR. If workflow runs wait for
// approval, it approves them. Otherwise it pushes an empty commit on top of a codebot [skip ci] head, so CI
// runs once on the reviewed code. The commit counts as reviewed: it changes
// nothing.
func (w *Worker) runHeldCI(ctx context.Context, repo config.Repo, pr model.PR, st store.PRState, log *slog.Logger) error {
	owner, name := repo.Owner, repo.Name
	if reconcile.CIWaiting(pr, repo.Policy.CI) {
		n, err := w.GH.ApproveRuns(ctx, owner, name, pr.Head.OID, repo.Policy.CI.ApprovalEnvironment, "Codebot has reviewed this commit.")
		if err != nil {
			return fmt.Errorf("approving CI: %w", err)
		}
		log.Info("approved CI held back during review", "runs", n, "head", pr.Head.OID)
		return nil
	}
	if pr.HeadRepo != "" {
		owner, name, _ = strings.Cut(pr.HeadRepo, "/")
	}
	msg := "Run CI after codebot's review\n\n" +
		"Codebot skipped CI on its review-fix commits while it reviewed this PR. " +
		"This empty commit runs CI on the reviewed code." + trailer(repo.Policy, 0)
	sha, err := w.GH.EmptyCommit(ctx, owner, name, pr.HeadRef, pr.Head.OID, msg)
	if err != nil {
		return fmt.Errorf("pushing the commit that runs CI: %w", err)
	}
	if st.LastReviewedSHA == pr.Head.OID {
		st.LastReviewedSHA = sha
	}
	st.LastSeenHead = sha
	log.Info("pushed an empty commit to run CI held back during review", "commit", sha)
	return w.Store.SavePR(st)
}
