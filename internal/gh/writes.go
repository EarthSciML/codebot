package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// PRInfo is the subset of GET /pulls/{n} codebot needs.
type PRInfo struct {
	HeadSHA string
	Body    string
	State   string
}

// PullRequest fetches a PR's current head SHA and description.
func (c *Client) PullRequest(ctx context.Context, owner, name string, number int) (PRInfo, error) {
	var out struct {
		Body  *string `json:"body"`
		State string  `json:"state"`
		Head  struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, name, number), nil, &out); err != nil {
		return PRInfo{}, err
	}
	info := PRInfo{HeadSHA: out.Head.SHA, State: out.State}
	if out.Body != nil {
		info.Body = *out.Body
	}
	return info, nil
}

// Review is a posted review.
type Review struct {
	ID      int64  `json:"id"`
	HTMLURL string `json:"html_url"`
}

// PostReview creates and submits a pull request review. payload must have the
// shape of the "create a review" API body.
func (c *Client) PostReview(ctx context.Context, owner, name string, number int, payload any) (Review, error) {
	var r Review
	err := c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", owner, name, number), payload, &r)
	return r, err
}

// Comment posts an issue comment on a PR.
func (c *Client) Comment(ctx context.Context, owner, name string, number int, body string) error {
	return c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, name, number),
		map[string]string{"body": body}, nil)
}

// AddLabels adds labels to a PR (GitHub creates unknown labels with a default colour).
func (c *Client) AddLabels(ctx context.Context, owner, name string, number int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	return c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, name, number),
		map[string][]string{"labels": labels}, nil)
}

// RemoveLabel removes a label from a PR; a missing label is not an error.
func (c *Client) RemoveLabel(ctx context.Context, owner, name string, number int, label string) error {
	err := c.REST(ctx, http.MethodDelete,
		fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%s", owner, name, number, url.PathEscape(label)), nil, nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// EnsureLabel creates a repo label if it doesn't exist.
func (c *Client) EnsureLabel(ctx context.Context, owner, name, label, color, description string) error {
	err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/labels/%s", owner, name, url.PathEscape(label)), nil, nil)
	var ae *APIError
	if err == nil {
		return nil
	}
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound {
		return err
	}
	err = c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/labels", owner, name),
		map[string]string{"name": label, "color": color, "description": description}, nil)
	if errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity {
		return nil // created concurrently
	}
	return err
}

// ReplyToThread adds a reply to a pull request review thread.
func (c *Client) ReplyToThread(ctx context.Context, threadID, body string) error {
	var out struct{}
	return c.GraphQL(ctx, `mutation($id: ID!, $body: String!) {
  addPullRequestReviewThreadReply(input: {pullRequestReviewThreadId: $id, body: $body}) { comment { id } }
}`, map[string]any{"id": threadID, "body": body}, &out)
}

// ResolveThread marks a review thread resolved.
func (c *Client) ResolveThread(ctx context.Context, threadID string) error {
	var out struct{}
	return c.GraphQL(ctx, `mutation($id: ID!) {
  resolveReviewThread(input: {threadId: $id}) { thread { isResolved } }
}`, map[string]any{"id": threadID}, &out)
}

// UserID returns the numeric id of a login (for noreply commit emails).
func (c *Client) UserID(ctx context.Context, login string) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.REST(ctx, http.MethodGet, "/users/"+url.PathEscape(login), nil, &out)
	return out.ID, err
}

// Issue is a created issue.
type Issue struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
}

// CreateIssue opens an issue.
func (c *Client) CreateIssue(ctx context.Context, owner, name, title, body string) (Issue, error) {
	var is Issue
	err := c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues", owner, name),
		map[string]string{"title": title, "body": body}, &is)
	return is, err
}

// EmptyCommit adds a commit with parent's tree on top of branch, moving the
// branch only if it still points at parent (a fast-forward; never forced).
func (c *Client) EmptyCommit(ctx context.Context, owner, name, branch, parent, message string) (string, error) {
	var pc struct {
		Tree struct {
			SHA string `json:"sha"`
		} `json:"tree"`
	}
	if err := c.REST(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/git/commits/%s", owner, name, parent), nil, &pc); err != nil {
		return "", err
	}
	var nc struct {
		SHA string `json:"sha"`
	}
	body := map[string]any{"message": message, "tree": pc.Tree.SHA, "parents": []string{parent}}
	if err := c.REST(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/git/commits", owner, name), body, &nc); err != nil {
		return "", err
	}
	ref := fmt.Sprintf("/repos/%s/%s/git/refs/heads/%s", owner, name, branch)
	if err := c.REST(ctx, http.MethodPatch, ref, map[string]any{"sha": nc.SHA, "force": false}, nil); err != nil {
		return "", err
	}
	return nc.SHA, nil
}
