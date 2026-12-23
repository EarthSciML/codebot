package gh

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// WorkflowRun is one GitHub Actions workflow run.
type WorkflowRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	WorkflowID int64     `json:"workflow_id"`
	HeadBranch string    `json:"head_branch"`
	Event      string    `json:"event"`
	HTMLURL    string    `json:"html_url"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ListRuns returns completed workflow runs created at or after since.
func (c *Client) ListRuns(ctx context.Context, owner, name string, since time.Time) ([]WorkflowRun, error) {
	var all []WorkflowRun
	q := url.Values{}
	q.Set("status", "completed")
	q.Set("created", ">="+since.UTC().Format(time.RFC3339))
	q.Set("per_page", "100")
	for page := 1; page <= 10; page++ { // the API returns at most 1000 runs per query
		q.Set("page", fmt.Sprint(page))
		var out struct {
			Runs []WorkflowRun `json:"workflow_runs"`
		}
		if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/runs?%s", owner, name, q.Encode()), nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Runs...)
		if len(out.Runs) < 100 {
			break
		}
	}
	return all, nil
}

// Step is one step of a job.
type Step struct {
	Name        string     `json:"name"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// Job is one job of a workflow run.
type Job struct {
	ID          int64      `json:"id"`
	RunID       int64      `json:"run_id"`
	RunAttempt  int        `json:"run_attempt"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	HTMLURL     string     `json:"html_url"`
	RunnerName  string     `json:"runner_name"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	Steps       []Step     `json:"steps"`
}

// Ran reports whether the job got a runner. A job cancelled while still
// queued has no runner or steps, and GitHub sets its started_at to its
// created_at, so its Duration is queue time.
func (j Job) Ran() bool { return j.RunnerName != "" && len(j.Steps) > 0 }

// Duration is how long the job ran (queue time excluded, if Ran); 0 if unknown.
func (j Job) Duration() time.Duration {
	return span(j.StartedAt, j.CompletedAt)
}

// Duration is how long the step ran; 0 if unknown.
func (s Step) Duration() time.Duration { return span(s.StartedAt, s.CompletedAt) }

func span(a, b *time.Time) time.Duration {
	if a == nil || b == nil || b.Before(*a) {
		return 0
	}
	return b.Sub(*a)
}

// RunJobs returns the jobs of every attempt of a workflow run.
func (c *Client) RunJobs(ctx context.Context, owner, name string, runID int64) ([]Job, error) {
	var all []Job
	for page := 1; page <= 10; page++ {
		var out struct {
			Jobs []Job `json:"jobs"`
		}
		if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?filter=all&per_page=100&page=%d",
			owner, name, runID, page), nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Jobs...)
		if len(out.Jobs) < 100 {
			break
		}
	}
	return all, nil
}

// JobLogRaw downloads up to maxBytes of a job's full log. (The API redirects
// to a signed URL; Go does not forward the Authorization header to it.)
func (c *Client) JobLogRaw(ctx context.Context, owner, name string, jobID int64, maxBytes int64) (string, error) {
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
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", &APIError{resp.StatusCode, "GET", req.URL.Path, string(body)}
	}
	return string(body), nil
}

// DefaultBranch returns a repository's default branch.
func (c *Client) DefaultBranch(ctx context.Context, owner, name string) (string, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
	}
	err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, name), nil, &out)
	return out.DefaultBranch, err
}

// OpenPRHeads returns the head branch names of a repository's open PRs.
func (c *Client) OpenPRHeads(ctx context.Context, owner, name string) ([]string, error) {
	var heads []string
	for page := 1; page <= 10; page++ {
		var out []struct {
			Head struct {
				Ref string `json:"ref"`
			} `json:"head"`
		}
		if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100&page=%d", owner, name, page), nil, &out); err != nil {
			return nil, err
		}
		for _, p := range out {
			heads = append(heads, p.Head.Ref)
		}
		if len(out) < 100 {
			break
		}
	}
	return heads, nil
}

// CreatedPR is a newly opened pull request.
type CreatedPR struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
}

// CreatePR opens a pull request from head (a branch in the same repo) into base.
func (c *Client) CreatePR(ctx context.Context, owner, name, head, base, title, body string) (CreatedPR, error) {
	var pr CreatedPR
	err := c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls", owner, name),
		map[string]any{"head": head, "base": base, "title": title, "body": body}, &pr)
	return pr, err
}

// PRSummary is a pull request from a repository's history.
type PRSummary struct {
	Number   int        `json:"number"`
	Title    string     `json:"title"`
	Body     *string    `json:"body"`
	State    string     `json:"state"`
	HTMLURL  string     `json:"html_url"`
	MergedAt *time.Time `json:"merged_at"`
	ClosedAt *time.Time `json:"closed_at"`
	Head     struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

// RecentPRs returns up to limit of a repository's PRs (any state), newest first.
func (c *Client) RecentPRs(ctx context.Context, owner, name string, limit int) ([]PRSummary, error) {
	var all []PRSummary
	for page := 1; len(all) < limit && page <= 20; page++ {
		var out []PRSummary
		if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?state=all&sort=created&direction=desc&per_page=100&page=%d",
			owner, name, page), nil, &out); err != nil {
			return nil, err
		}
		all = append(all, out...)
		if len(out) < 100 {
			break
		}
	}
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// PRComments returns the issue comments and review comments of a PR, as
// "author: body" strings (oldest first within each kind).
func (c *Client) PRComments(ctx context.Context, owner, name string, number int) ([]string, error) {
	var out []string
	for _, kind := range []string{"issues/%d/comments", "pulls/%d/comments", "pulls/%d/reviews"} {
		var cs []struct {
			Body string `json:"body"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/"+kind+"?per_page=100", owner, name, number), nil, &cs); err != nil {
			return nil, err
		}
		for _, x := range cs {
			if x.Body != "" {
				out = append(out, x.User.Login+": "+x.Body)
			}
		}
	}
	return out, nil
}

// ApproveRuns approves every workflow run of commit sha that is waiting for
// the given environment's required reviewers, and returns how many it approved.
func (c *Client) ApproveRuns(ctx context.Context, owner, name, sha, environment, comment string) (int, error) {
	var out struct {
		Runs []WorkflowRun `json:"workflow_runs"`
	}
	if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/runs?head_sha=%s&status=waiting&per_page=100",
		owner, name, sha), nil, &out); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range out.Runs {
		path := fmt.Sprintf("/repos/%s/%s/actions/runs/%d/pending_deployments", owner, name, r.ID)
		var pending []struct {
			Environment struct {
				ID   int64  `json:"id"`
				Name string `json:"name"`
			} `json:"environment"`
			CanApprove bool `json:"current_user_can_approve"`
		}
		if err := c.REST(ctx, http.MethodGet, path, nil, &pending); err != nil {
			return n, err
		}
		for _, p := range pending {
			if p.Environment.Name != environment {
				continue
			}
			if !p.CanApprove {
				return n, fmt.Errorf("not a required reviewer of environment %s in %s/%s", environment, owner, name)
			}
			if err := c.REST(ctx, http.MethodPost, path, map[string]any{
				"environment_ids": []int64{p.Environment.ID}, "state": "approved", "comment": comment,
			}, nil); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}
