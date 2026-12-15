package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ctessum/codebot/internal/codex"
	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
	"github.com/ctessum/codebot/internal/store"
)

// FixOutput is codex's final message for a fix-review task.
type FixOutput struct {
	Threads []struct {
		ThreadID string `json:"thread_id"`
		Status   string `json:"status"`
		Reply    string `json:"reply"`
	} `json:"threads"`
	CommitMessage string   `json:"commit_message"`
	Tests         []string `json:"tests"`
	Summary       string   `json:"summary"`
}

func fixSchema() map[string]any {
	str := map[string]any{"type": "string"}
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"threads", "commit_message", "tests", "summary"},
		"properties": map[string]any{
			"threads": map[string]any{"type": "array", "items": map[string]any{
				"type": "object", "additionalProperties": false,
				"required": []string{"thread_id", "status", "reply"},
				"properties": map[string]any{
					"thread_id": str,
					"status":    map[string]any{"type": "string", "enum": []string{"fixed", "declined", "needs_human"}},
					"reply":     str,
				},
			}},
			"commit_message": str,
			"tests":          map[string]any{"type": "array", "items": str},
			"summary":        str,
		},
	}
}

// FixResult is the outcome of a fix-review task.
type FixResult struct {
	CommitSHA string // "" if nothing was committed
	Files     []string
	Fixed     int
	Declined  int
	NeedHuman int
	Pushed    bool
	TaskDir   string
}

type fixPromptData struct {
	Repo, Title, HeadRef, BaseRef, HeadSHA string
	Number                                 int
	ContextPath, FullDiffPath              string
	Threads                                []model.Thread
}

// FixReview has codex address review threads, then commits, pushes, replies
// to and resolves them. With post=false it stops after committing locally.
func (w *Worker) FixReview(ctx context.Context, repo config.Repo, pr model.PR, threads []model.Thread, taskID int64, post bool) (*FixResult, error) {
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
	res := &FixResult{TaskDir: wt.TaskDir}

	mergeBase, err := wt.Git(ctx, "merge-base", "refs/codebot/base/"+pr.BaseRef, head)
	if err != nil {
		return nil, err
	}
	fullDiff, err := wt.Git(ctx, "diff", "--no-color", "--no-ext-diff", mergeBase, head)
	if err != nil {
		return nil, err
	}
	info, err := w.GH.PullRequest(ctx, repo.Owner, repo.Name, pr.Number)
	if err != nil {
		return nil, err
	}
	data := fixPromptData{
		Repo: repo.FullName(), Number: pr.Number, Title: pr.Title, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef,
		HeadSHA: head, Threads: threads,
		ContextPath:  filepath.Join(wt.TaskDir, "context.md"),
		FullDiffPath: filepath.Join(wt.TaskDir, "full.diff"),
	}
	os.WriteFile(data.FullDiffPath, []byte(fullDiff+"\n"), 0o644)
	os.WriteFile(data.ContextPath, []byte(contextDoc(pr, info.Body)), 0o644)

	prompt, err := prompts.Render(pol.PromptsDir, config.TaskFixReview, data)
	if err != nil {
		return nil, err
	}
	settings := pol.Codex.ForTask(config.TaskFixReview)
	if settings.Model, err = codex.ResolveModel(settings.Model); err != nil {
		return nil, err
	}
	w.Log.Info("codex fix-review starting", "pr", prRef(repo, pr), "task", taskID, "threads", len(threads),
		"model", settings.Model, "effort", settings.ReasoningEffort, "dir", wt.TaskDir)
	cr, err := codex.Run{
		Binary: pol.Codex.Binary, Settings: settings, Dir: wt.Dir, TaskDir: wt.TaskDir,
		Prompt: prompt, Schema: fixSchema(), Timeout: pol.Limits.TaskTimeout.D(),
	}.Exec(ctx)
	if err != nil {
		return nil, err
	}
	var out FixOutput
	if err := json.Unmarshal(cr.Output, &out); err != nil {
		return nil, fmt.Errorf("decoding fix-review output: %w", err)
	}
	w.Log.Info("codex fix-review finished", "pr", prRef(repo, pr), "task", taskID, "took", cr.Duration.Round(1e9),
		"summary", out.Summary)

	// Commit whatever codex changed.
	who, err := w.identity(ctx, pol)
	if err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(out.CommitMessage)
	if msg == "" {
		msg = "fix: address review feedback"
	}
	msg += fmt.Sprintf("\n\n%s: %d", pol.Commit.Trailer, taskID)
	sha, files, err := wt.CommitAll(ctx, who, msg)
	if err != nil {
		return nil, err
	}
	res.CommitSHA, res.Files = sha, files
	if sha != "" {
		if d, err := wt.Git(ctx, "show", "--no-color", "--stat", "--patch", sha); err == nil {
			os.WriteFile(filepath.Join(wt.TaskDir, "changes.diff"), []byte(d+"\n"), 0o644)
		}
	}
	valid := map[string]bool{}
	for _, t := range threads {
		valid[t.ID] = true
	}
	for _, t := range out.Threads {
		switch {
		case !valid[t.ThreadID]:
		case t.Status == "fixed":
			res.Fixed++
		case t.Status == "declined":
			res.Declined++
		default:
			res.NeedHuman++
		}
	}
	if !post {
		return res, nil
	}

	// Push, unless the PR moved on while codex worked.
	if sha != "" {
		if info, err = w.GH.PullRequest(ctx, repo.Owner, repo.Name, pr.Number); err != nil {
			return nil, err
		}
		if info.HeadSHA != head || info.State != "open" {
			return nil, fmt.Errorf("%w: head is now %.8s (%s)", ErrRaced, info.HeadSHA, info.State)
		}
		headRepo := pr.HeadRepo
		if headRepo == "" {
			headRepo = repo.FullName()
		}
		if err := wt.Push(ctx, headRepo, pr.HeadRef, sha); err != nil {
			if errors.Is(err, gitws.ErrRejected) {
				return nil, fmt.Errorf("%w: %v", ErrRaced, err)
			}
			return nil, err
		}
		res.Pushed = true
		w.Log.Info("pushed fix", "pr", prRef(repo, pr), "sha", sha, "files", len(files))
	}

	// Reply to and resolve threads.
	newHead := head
	if sha != "" {
		newHead = sha
	}
	for _, t := range out.Threads {
		if !valid[t.ThreadID] {
			continue
		}
		status := store.ThreadStatus(t.Status)
		if pol.Comments.ReplyToThreads {
			if err := w.GH.ReplyToThread(ctx, t.ThreadID, threadReply(t.Status, t.Reply, sha, repo, taskID)); err != nil {
				w.Log.Warn("replying to thread", "thread", t.ThreadID, "err", err)
			}
		}
		if status == store.ThreadFixed && pol.Comments.ResolveFixedThreads {
			if err := w.GH.ResolveThread(ctx, t.ThreadID); err != nil {
				w.Log.Warn("resolving thread", "thread", t.ThreadID, "err", err)
			}
		}
		if err := w.Store.SaveThread(repo.FullName(), pr.Number, store.ThreadRecord{
			ThreadID: t.ThreadID, Status: status, Note: truncate(t.Reply, 500), HeadSHA: newHead,
		}); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func threadReply(status, reply, sha string, repo config.Repo, taskID int64) string {
	var head string
	switch status {
	case "fixed":
		if sha != "" {
			head = fmt.Sprintf("✅ Fixed in %s.", sha)
		} else {
			head = "✅ Already addressed; no change needed."
		}
	case "declined":
		head = "🙅 Not changed."
	default:
		head = "🙋 Needs a maintainer's decision."
	}
	return fmt.Sprintf("%s\n\n%s\n\n<sub>🤖 codebot task %d</sub>", head, strings.TrimSpace(reply), taskID)
}

// identity returns the commit author for a policy.
func (w *Worker) identity(ctx context.Context, pol config.Policy) (gitws.Identity, error) {
	name, email := pol.Commit.AuthorName, pol.Commit.AuthorEmail
	if name == "" {
		name = w.BotUser
	}
	if email == "" {
		w.labelsMu.Lock()
		id := w.botID
		w.labelsMu.Unlock()
		if id == 0 {
			var err error
			if id, err = w.GH.UserID(ctx, w.BotUser); err != nil {
				return gitws.Identity{}, fmt.Errorf("looking up %s's id for the noreply email: %w", w.BotUser, err)
			}
			w.labelsMu.Lock()
			w.botID = id
			w.labelsMu.Unlock()
		}
		email = fmt.Sprintf("%d+%s@users.noreply.github.com", id, w.BotUser)
	}
	return gitws.Identity{Name: name, Email: email}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
