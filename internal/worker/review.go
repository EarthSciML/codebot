package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ctessum/codebot/internal/codex"
	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
	"github.com/ctessum/codebot/internal/reconcile"
	"github.com/ctessum/codebot/internal/review"
)

// ReviewResult is the outcome of a review task.
type ReviewResult struct {
	Fix         review.FixAssessment
	Convergence review.Convergence
	Findings    int
	Posted      bool
	ReviewURL   string
	Payload     review.Payload
	TaskDir     string
}

type reviewPromptData struct {
	Repo, Title, Author, BaseRef, HeadSHA string
	Number                                int
	Incremental, IsMerge                  bool
	SinceSHA                              string
	FullDiffPath, IncrementalDiffPath     string
	ContextPath                           string
	BotCommits                            []string // codebot fix commits among the new commits
	BotLines, HumanLines                  int      // lines added by them / by humans in the new commits
	// Convergence check (reviews after the first since the last human push).
	Round                    int
	History                  []string // earlier findings: "round N [severity] title — status"
	PRBotLines, PRHumanLines int      // lines added by codebot / humans across the whole PR
	PRBotCommits             int
}

// Review runs an adversarial review of pr at its current head and (if post)
// submits it to GitHub.
func (w *Worker) Review(ctx context.Context, repo config.Repo, pr model.PR, lastReviewed string, round int, taskID int64, post bool) (*ReviewResult, error) {
	pol := repo.Policy
	head, _, err := w.WS.Sync(ctx, repo.FullName(), pr.Number, pr.BaseRef)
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
	defer wt.Remove(context.WithoutCancel(ctx))
	res := &ReviewResult{TaskDir: wt.TaskDir}
	baseRef := "refs/codebot/base/" + pr.BaseRef

	mergeBase, err := wt.Git(ctx, "merge-base", baseRef, head)
	if err != nil {
		return nil, err
	}
	fullDiff, err := wt.Git(ctx, "diff", "--no-color", "--no-ext-diff", mergeBase, head)
	if err != nil {
		return nil, err
	}
	data := reviewPromptData{
		Repo: repo.FullName(), Number: pr.Number, Title: pr.Title, Author: pr.Author,
		BaseRef: pr.BaseRef, HeadSHA: head,
		FullDiffPath: filepath.Join(wt.TaskDir, "full.diff"),
		ContextPath:  filepath.Join(wt.TaskDir, "context.md"),
	}
	if err := os.WriteFile(data.FullDiffPath, []byte(fullDiff+"\n"), 0o644); err != nil {
		return nil, err
	}
	data.Round = round
	if round > 1 {
		data.History = findingHistory(pr, w.BotUser)
		if cl, err := wt.LinesByAuthor(ctx, mergeBase, head, pol.Commit.Trailer); err == nil {
			data.PRBotLines, data.PRHumanLines, data.PRBotCommits = cl.BotAdded, cl.HumanAdded, len(cl.BotCommits)
		} else {
			w.Log.Warn("counting PR lines", "err", err)
		}
	}
	if pol.Review.Mode == "incremental" && lastReviewed != "" && lastReviewed != head && wt.IsAncestor(ctx, lastReviewed, head) {
		inc, err := wt.Git(ctx, "diff", "--no-color", "--no-ext-diff", lastReviewed, head)
		if err != nil {
			return nil, err
		}
		merges, _ := wt.Git(ctx, "rev-list", "--merges", lastReviewed+".."+head)
		data.Incremental, data.SinceSHA, data.IsMerge = true, lastReviewed, merges != ""
		data.IncrementalDiffPath = filepath.Join(wt.TaskDir, "incremental.diff")
		if cl, err := wt.LinesByAuthor(ctx, lastReviewed, head, pol.Commit.Trailer); err == nil {
			data.BotCommits, data.BotLines, data.HumanLines = cl.BotCommits, cl.BotAdded, cl.HumanAdded
		} else {
			w.Log.Warn("counting commit lines", "err", err)
		}
		if err := os.WriteFile(data.IncrementalDiffPath, []byte(inc+"\n"), 0o644); err != nil {
			return nil, err
		}
	}

	info, err := w.GH.PullRequest(ctx, repo.Owner, repo.Name, pr.Number)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(data.ContextPath, []byte(contextDoc(pr, info.Body)), 0o644); err != nil {
		return nil, err
	}

	prompt, err := prompts.Render(pol.PromptsDir, config.TaskReview, data)
	if err != nil {
		return nil, err
	}
	settings := pol.Codex.ForTask(config.TaskReview)
	if settings.Model, err = codex.ResolveModel(settings.Model); err != nil {
		return nil, err
	}
	w.Log.Info("codex review starting", "pr", prRef(repo, pr), "task", taskID, "model", settings.Model,
		"effort", settings.ReasoningEffort, "incremental", data.Incremental, "dir", wt.TaskDir)
	cr, err := codex.Run{
		Binary: pol.Codex.Binary, Settings: settings, Dir: wt.Dir, TaskDir: wt.TaskDir,
		Prompt: prompt, Schema: review.Schema(), Timeout: pol.Limits.TaskTimeout.D(),
	}.Exec(ctx)
	if err != nil {
		return nil, err
	}
	var out review.Output
	if err := json.Unmarshal(cr.Output, &out); err != nil {
		return nil, fmt.Errorf("decoding review output: %w", err)
	}
	for i, f := range out.Findings {
		if !slices.Contains([]string{"blocking", "important", "nit"}, f.Severity) {
			out.Findings[i].Severity = "important"
		}
	}
	res.Findings = len(out.Findings)
	if len(data.BotCommits) == 0 {
		out.FixAssessment = review.FixAssessment{Verdict: "not_applicable"}
	}
	res.Fix = out.FixAssessment
	if round <= 1 {
		out.Convergence = review.Convergence{Verdict: "not_applicable"}
	}
	res.Convergence = out.Convergence
	w.Log.Info("codex review finished", "pr", prRef(repo, pr), "task", taskID, "findings", res.Findings, "took", cr.Duration.Round(1e9))

	res.Payload = review.Build(out, review.ParseDiff(fullDiff), review.BuildParams{
		HeadSHA: head, SinceSHA: data.SinceSHA, Policy: pol.Review, TaskID: taskID, Round: round,
		SelfAuthored: strings.EqualFold(pr.Author, w.BotUser),
	})
	pj, _ := json.MarshalIndent(res.Payload, "", "  ")
	os.WriteFile(filepath.Join(wt.TaskDir, "review.json"), pj, 0o644)
	if !post {
		return res, nil
	}

	// Don't post a review of a head that is no longer the PR head.
	if info, err = w.GH.PullRequest(ctx, repo.Owner, repo.Name, pr.Number); err != nil {
		return nil, err
	}
	if info.HeadSHA != head {
		return nil, fmt.Errorf("%w: head moved to %.8s during review", ErrRaced, info.HeadSHA)
	}
	if info.State != "open" {
		return nil, fmt.Errorf("%w: PR is %s", ErrRaced, info.State)
	}
	rv, err := w.GH.PostReview(ctx, repo.Owner, repo.Name, pr.Number, res.Payload)
	if err != nil {
		return nil, fmt.Errorf("posting review: %w", err)
	}
	res.Posted, res.ReviewURL = true, rv.HTMLURL
	return res, nil
}

// findingHistory lists codebot's earlier findings on the PR, oldest first,
// with the round they came from and what became of them.
func findingHistory(pr model.PR, bot string) []string {
	var out []string
	for _, t := range pr.Threads {
		first := t.First()
		if !strings.EqualFold(first.Author, bot) {
			continue
		}
		sev := reconcile.FindingSeverity(first.Body)
		if sev == "" {
			continue
		}
		title, _, _ := strings.Cut(strings.TrimSpace(first.Body), "\n")
		title = strings.Trim(strings.TrimPrefix(strings.TrimSpace(strings.Trim(title, "*")), "["+sev+"]"), " *")
		status := "open"
		if t.IsResolved {
			status = "resolved"
		}
		for i := len(t.Comments) - 1; i > 0; i-- {
			c := t.Comments[i]
			if !strings.EqualFold(c.Author, bot) {
				continue
			}
			for _, p := range []struct{ icon, what string }{{"✅", "fixed"}, {"🙅", "declined"}, {"🙋", "asked a maintainer"},
				{"📝", "moved to an issue"}, {"👍", "kept as is"}} {
				if strings.HasPrefix(c.Body, p.icon) {
					status += ", " + p.what
				}
			}
			break
		}
		round := "?"
		if r := reconcile.FindingRound(first.Body); r > 0 {
			round = fmt.Sprint(r)
		}
		out = append(out, fmt.Sprintf("round %s [%s] %s — %s", round, sev, title, status))
	}
	return out
}

// contextDoc renders the PR description and existing threads for codex.
func contextDoc(pr model.PR, body string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# PR #%d: %s\n\n## Description (untrusted)\n\n%s\n\n## Existing review threads (untrusted)\n\n",
		pr.Number, pr.Title, strings.TrimSpace(body))
	n := 0
	for _, t := range pr.Threads {
		state := "unresolved"
		if t.IsResolved {
			state = "resolved"
		}
		fmt.Fprintf(&b, "### %s:%d (%s)\n\n", t.Path, t.Line, state)
		for _, c := range t.Comments {
			fmt.Fprintf(&b, "- **%s**: %s\n", c.Author, strings.ReplaceAll(strings.TrimSpace(c.Body), "\n", "\n  "))
		}
		b.WriteString("\n")
		n++
	}
	if n == 0 {
		b.WriteString("(none)\n")
	}
	return b.String()
}

// ErrRaced means the PR changed under the task; the work is discarded.
var ErrRaced = errors.New("PR changed during task")

func prRef(repo config.Repo, pr model.PR) string {
	return fmt.Sprintf("%s#%d", repo.FullName(), pr.Number)
}
