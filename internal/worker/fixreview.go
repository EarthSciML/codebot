package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
	"github.com/ctessum/codebot/internal/reconcile"
	"github.com/ctessum/codebot/internal/store"
)

// FixOutput is codex's final message for a fix-review task.
type FixOutput struct {
	Threads []struct {
		ThreadID      string `json:"thread_id"`
		Status        string `json:"status"`
		Reply         string `json:"reply"`
		FollowUpIssue struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		} `json:"follow_up_issue"`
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
				"required": []string{"thread_id", "status", "reply", "follow_up_issue"},
				"properties": map[string]any{
					"thread_id": str,
					"status":    map[string]any{"type": "string", "enum": []string{"fixed", "declined", "needs_human", "deferred", "accepted"}},
					"reply":     str,
					"follow_up_issue": map[string]any{
						"type": "object", "additionalProperties": false,
						"required":   []string{"title", "body"},
						"properties": map[string]any{"title": str, "body": str},
					},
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
	Deferred  []string // URLs of follow-up issues opened
	Pushed    bool
	TaskDir   string
}

type fixPromptData struct {
	Repo, Title, HeadRef, BaseRef, HeadSHA string
	Number                                 int
	ContextPath, FullDiffPath              string
	Threads                                []model.Thread
	LineBudget                             int // lines codebot may still add (-1: no cap)
}

// FixReview has codex address review threads, then commits, pushes, replies
// to and resolves them. With post=false it stops after committing locally.
func (w *Worker) FixReview(ctx context.Context, repo config.Repo, pr model.PR, threads []model.Thread, taskID int64, post bool) (*FixResult, error) {
	pol := repo.Policy
	co, err := w.prepare(ctx, repo, pr, taskID)
	if err != nil {
		return nil, err
	}
	defer co.wt.Remove(context.WithoutCancel(ctx))
	wt, head := co.wt, co.head
	res := &FixResult{TaskDir: wt.TaskDir}

	budget := -1 // lines codebot may still add; -1 = no cap
	if lim := pol.Limits; lim.MaxBotLineRatio > 0 {
		cl, err := wt.LinesByAuthor(ctx, co.mergeBase, head, pol.Commit.Trailer)
		if err != nil {
			return nil, err
		}
		allowed := int(lim.MaxBotLineRatio*float64(cl.HumanAdded)) + lim.BotLineAllowance
		if cl.BotAdded >= allowed {
			return nil, &NeedsHumanError{Reason: fmt.Sprintf("codebot's commits have added %d lines to this PR, "+
				"against %d added by humans (cap: %.3g × human + %d = %d). Stopping before its changes outgrow the PR; "+
				"please review the remaining threads and codebot's commits by hand.",
				cl.BotAdded, cl.HumanAdded, lim.MaxBotLineRatio, lim.BotLineAllowance, allowed)}
		}
		budget = allowed - cl.BotAdded
	}

	prompt, err := prompts.Render(pol.PromptsDir, config.TaskFixReview, fixPromptData{
		Repo: repo.FullName(), Number: pr.Number, Title: pr.Title, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef,
		HeadSHA: head, Threads: threads, ContextPath: co.contextPath, FullDiffPath: co.fullDiffPath,
		LineBudget: budget,
	})
	if err != nil {
		return nil, err
	}
	cr, err := w.runCodex(ctx, repo, pr, config.TaskFixReview, taskID, co, prompt, fixSchema())
	if err != nil {
		return nil, err
	}
	var out FixOutput
	if err := json.Unmarshal(cr.Output, &out); err != nil {
		return nil, fmt.Errorf("decoding fix-review output: %w", err)
	}
	w.Log.Info("fix-review summary", "pr", prRef(repo, pr), "task", taskID, "summary", out.Summary)

	// Commit whatever codex changed.
	who, err := w.identity(ctx, pol)
	if err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(out.CommitMessage)
	if msg == "" {
		msg = "fix: address review feedback"
	}
	if pol.CI.SkipDuringReview {
		msg += "\n\n" + reconcile.SkipCIMarker + " (codebot runs CI once its reviews are done)"
	}
	sha, files, err := wt.CommitAll(ctx, who, msg+trailer(pol, taskID))
	if err != nil {
		return nil, err
	}
	res.CommitSHA, res.Files = sha, files
	if sha != "" {
		saveShow(ctx, co, sha)
	}
	valid := map[string]bool{}
	byID := map[string]model.Thread{}
	for _, t := range threads {
		valid[t.ID] = true
		byID[t.ID] = t
	}
	for i, t := range out.Threads {
		// Only defer to an issue when a maintainer took part in the thread
		// (the prompt says only when one asked); otherwise ask a human.
		if t.Status == "deferred" && (strings.TrimSpace(t.FollowUpIssue.Title) == "" || requester(pol, w.BotUser, byID[t.ThreadID]) == "") {
			out.Threads[i].Status = "needs_human"
			t = out.Threads[i]
		}
		// Only a maintainer can accept code as is; otherwise it's a plain decline.
		if t.Status == "accepted" && requester(pol, w.BotUser, byID[t.ThreadID]) == "" {
			out.Threads[i].Status = "declined"
			t = out.Threads[i]
		}
		switch {
		case !valid[t.ThreadID]:
		case t.Status == "deferred":
		case t.Status == "fixed":
			res.Fixed++
		case t.Status == "declined", t.Status == "accepted":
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
		if err := w.push(ctx, repo, pr, co, sha); err != nil {
			return nil, err
		}
		res.Pushed = true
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
		if t.Status == "accepted" {
			status = store.ThreadDeclined // kept as is, and resolved below
		}
		issueRef := ""
		if status == store.ThreadDeferred {
			th := byID[t.ThreadID]
			is, err := w.GH.CreateIssue(ctx, repo.Owner, repo.Name, strings.TrimSpace(t.FollowUpIssue.Title),
				followUpBody(t.FollowUpIssue.Body, pr, th, requester(pol, w.BotUser, th)))
			if err != nil {
				w.Log.Warn("creating follow-up issue; asking a human instead", "thread", t.ThreadID, "err", err)
				status, t.Status = store.ThreadNeedsHuman, "needs_human"
				res.NeedHuman++
			} else {
				issueRef = fmt.Sprintf("#%d", is.Number)
				res.Deferred = append(res.Deferred, is.HTMLURL)
				w.Log.Info("opened follow-up issue", "thread", t.ThreadID, "issue", is.HTMLURL)
			}
		}
		if pol.Comments.ReplyToThreads {
			if err := w.GH.ReplyToThread(ctx, t.ThreadID, threadReply(t.Status, t.Reply, sha, issueRef, repo, taskID)); err != nil {
				w.Log.Warn("replying to thread", "thread", t.ThreadID, "err", err)
			}
		}
		if (status == store.ThreadFixed && pol.Comments.ResolveFixedThreads) || status == store.ThreadDeferred || t.Status == "accepted" {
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

// requester returns the login of the last maintainer (a non-bot commenter
// whose association the bot acts on) in a thread, or "".
func requester(pol config.Policy, bot string, t model.Thread) string {
	for i := len(t.Comments) - 1; i >= 0; i-- {
		c := t.Comments[i]
		if !strings.EqualFold(c.Author, bot) && slices.Contains(pol.Comments.ActOnAuthorAssociations, c.Association) {
			return c.Author
		}
	}
	return ""
}

// followUpBody is the body of a follow-up issue opened from a review thread.
func followUpBody(body string, pr model.PR, t model.Thread, by string) string {
	src := fmt.Sprintf("#%d", pr.Number)
	if len(t.Comments) > 0 && t.Comments[0].URL != "" {
		src = fmt.Sprintf("[a review thread](%s) on #%d", t.Comments[0].URL, pr.Number)
	}
	return fmt.Sprintf("%s\n\n---\n<sub>🤖 Opened by [codebot](%s) from %s, as requested by %s.</sub>",
		strings.TrimSpace(body), config.ProjectURL, src, by)
}

func threadReply(status, reply, sha, issueRef string, repo config.Repo, taskID int64) string {
	var head string
	switch status {
	case "deferred":
		head = fmt.Sprintf("📝 Moved to follow-up issue %s.", issueRef)
	case "fixed":
		if sha != "" {
			head = fmt.Sprintf("✅ Fixed in %s.", sha)
		} else {
			head = "✅ Already addressed; no change needed."
		}
	case "declined":
		head = "🙅 Not changed."
	case "accepted":
		head = "👍 Leaving the code as is, as decided."
	default:
		head = "🙋 Needs a maintainer's decision."
		reply = strings.TrimSpace(reply) + "\n\n**To answer:** reply in this thread. Codebot picks up replies from " +
			"maintainers automatically: it will make the code change you choose in this PR, or, if you ask, open a " +
			"follow-up issue for it and resolve this thread. To leave the code as is, say so or just resolve the thread."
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
