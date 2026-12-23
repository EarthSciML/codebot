package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/prompts"
)

type ciOutput struct {
	Status        string   `json:"status"` // fixed | infrastructure | needs_human
	CommitMessage string   `json:"commit_message"`
	Tests         []string `json:"tests"`
	Summary       string   `json:"summary"`
}

func ciSchema() map[string]any {
	str := map[string]any{"type": "string"}
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"status", "commit_message", "tests", "summary"},
		"properties": map[string]any{
			"status":         map[string]any{"type": "string", "enum": []string{"fixed", "infrastructure", "needs_human"}},
			"commit_message": str,
			"tests":          map[string]any{"type": "array", "items": str},
			"summary":        str,
		},
	}
}

// CIResult is the outcome of a fix-ci task.
type CIResult struct {
	Status    string
	CommitSHA string
	Reran     int // workflow runs re-run
	Pushed    bool
	Summary   string
	TaskDir   string
}

type ciCheck struct {
	model.Check
	LogPath string
	Output  string
}

type ciPromptData struct {
	Repo, Title, HeadRef, BaseRef, HeadSHA string
	Number                                 int
	ContextPath, FullDiffPath              string
	Checks                                 []ciCheck
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// FixCI has codex diagnose failing checks and push a fix; failures it judges
// to be infrastructure/flaky are re-run instead.
func (w *Worker) FixCI(ctx context.Context, repo config.Repo, pr model.PR, failed []model.Check, taskID int64, post bool) (*CIResult, error) {
	pol := repo.Policy
	co, err := w.prepare(ctx, repo, pr, taskID)
	if err != nil {
		return nil, err
	}
	defer co.wt.Remove(context.WithoutCancel(ctx))
	res := &CIResult{TaskDir: co.wt.TaskDir}

	// Gather logs / reported output for each failing check.
	logDir := filepath.Join(co.wt.TaskDir, "ci")
	os.MkdirAll(logDir, 0o755)
	var checks []ciCheck
	for i, ch := range failed {
		c := ciCheck{Check: ch}
		if ch.RunID != 0 && ch.ID != 0 {
			if log, err := w.GH.JobLog(ctx, repo.Owner, repo.Name, ch.ID, pol.CI.LogTailLines); err == nil {
				c.LogPath = filepath.Join(logDir, fmt.Sprintf("%02d-%s.log", i, unsafeName.ReplaceAllString(ch.Name, "_")))
				os.WriteFile(c.LogPath, []byte(log+"\n"), 0o644)
			} else {
				w.Log.Warn("fetching job log", "check", ch.Name, "err", err)
			}
		}
		if c.LogPath == "" && ch.ID != 0 {
			if out, err := w.GH.CheckRunOutput(ctx, repo.Owner, repo.Name, ch.ID); err == nil {
				c.Output = strings.TrimSpace(strings.Join([]string{out.Title, out.Summary, out.Text}, "\n\n"))
			}
		}
		checks = append(checks, c)
	}

	prompt, err := prompts.Render(pol.PromptsDir, config.TaskFixCI, ciPromptData{
		Repo: repo.FullName(), Number: pr.Number, Title: pr.Title, HeadRef: pr.HeadRef, BaseRef: pr.BaseRef,
		HeadSHA: co.head, ContextPath: co.contextPath, FullDiffPath: co.fullDiffPath, Checks: checks,
	})
	if err != nil {
		return nil, err
	}
	cr, err := w.runCodex(ctx, repo, pr, config.TaskFixCI, taskID, co, prompt, ciSchema())
	if err != nil {
		return nil, err
	}
	var out ciOutput
	if err := json.Unmarshal(cr.Output, &out); err != nil {
		return nil, fmt.Errorf("decoding fix-ci output: %w", err)
	}
	res.Status, res.Summary = out.Status, out.Summary

	who, err := w.identity(ctx, pol)
	if err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(out.CommitMessage)
	if msg == "" {
		msg = "fix: make CI pass"
	}
	sha, _, err := co.wt.CommitAll(ctx, who, msg+holdCI(pol)+trailer(pol, taskID))
	if err != nil {
		return nil, err
	}
	res.CommitSHA = sha
	if sha != "" {
		saveShow(ctx, co, sha)
	}
	if !post {
		return res, nil
	}

	switch {
	case sha != "":
		// Any code change gets pushed, whatever codex called the status.
		if err := w.push(ctx, repo, pr, co, sha); err != nil {
			return nil, err
		}
		res.Pushed = true
	case out.Status == "infrastructure":
		runs := map[int64]bool{}
		for _, ch := range failed {
			if ch.RunID != 0 && !runs[ch.RunID] {
				runs[ch.RunID] = true
				if err := w.GH.RerunFailedJobs(ctx, repo.Owner, repo.Name, ch.RunID); err != nil {
					w.Log.Warn("re-running failed jobs", "run", ch.RunID, "err", err)
				} else {
					res.Reran++
				}
			}
		}
		if res.Reran == 0 {
			return nil, &NeedsHumanError{Reason: "CI failure looks unrelated to the PR and could not be re-run: " + out.Summary}
		}
		body := fmt.Sprintf("🤖 Codebot thinks the failing checks hit a transient problem (runner, network or flakiness) and re-ran them.\n\n%s\n\n<sub>codebot task %d</sub>",
			out.Summary, taskID)
		if err := w.GH.Comment(ctx, repo.Owner, repo.Name, pr.Number, body); err != nil {
			w.Log.Warn("posting CI comment", "err", err)
		}
	default:
		return nil, &NeedsHumanError{Reason: "could not fix failing checks: " + out.Summary}
	}
	return res, nil
}
