package gh

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// JobLog downloads a GitHub Actions job's log and returns its last n lines.
// (The API redirects to a signed URL; Go does not forward the Authorization
// header to the other host.)
func (c *Client) JobLog(ctx context.Context, owner, name string, jobID int64, n int) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/%s/actions/jobs/%d/logs", c.baseURL, owner, name, jobID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "codebot")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", &APIError{resp.StatusCode, "GET", req.URL.Path, string(body)}
	}
	return FailureExcerpt(string(body), n), nil
}

// FailureExcerpt returns about n lines of an Actions log around the failure:
// ending shortly after the last "##[error]" line (Actions' failure marker),
// so post-job cleanup noise is left out. Without a marker it returns the
// last n lines before any "Post job cleanup." section.
func FailureExcerpt(log string, n int) string {
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	cleanup := len(lines)
	for i, l := range lines {
		if strings.Contains(l, "Post job cleanup.") {
			cleanup = i
			break
		}
	}
	end := cleanup
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "##[error]") {
			end = min(len(lines), i+1+10)
			if cleanup > i {
				end = min(end, cleanup)
			}
			break
		}
	}
	start := max(0, end-n)
	out := lines[start:end]
	if start > 0 {
		out = append([]string{fmt.Sprintf("[… %d earlier lines omitted …]", start)}, out...)
	}
	if end < len(lines) {
		out = append(out, fmt.Sprintf("[… %d later lines omitted …]", len(lines)-end))
	}
	return strings.Join(out, "\n")
}

// TailLines returns the last n lines of s.
func TailLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = append([]string{fmt.Sprintf("[… %d earlier lines omitted …]", len(lines)-n)}, lines[len(lines)-n:]...)
	}
	return strings.Join(lines, "\n")
}

// CheckOutput is a check run's reported output.
type CheckOutput struct {
	Title, Summary, Text string
}

// CheckRunOutput fetches the title/summary/text a check run reported.
func (c *Client) CheckRunOutput(ctx context.Context, owner, name string, id int64) (CheckOutput, error) {
	var out struct {
		Output struct {
			Title   *string `json:"title"`
			Summary *string `json:"summary"`
			Text    *string `json:"text"`
		} `json:"output"`
	}
	err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/check-runs/%d", owner, name, id), nil, &out)
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	return CheckOutput{deref(out.Output.Title), deref(out.Output.Summary), deref(out.Output.Text)}, err
}

// RerunFailedJobs re-runs the failed jobs of a workflow run.
func (c *Client) RerunFailedJobs(ctx context.Context, owner, name string, runID int64) error {
	return c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, name, runID), nil, nil)
}
