// Package gh talks to the GitHub API on behalf of the bot account.
package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Client is a minimal GitHub API client.
type Client struct {
	token   string
	http    *http.Client
	baseURL string // https://api.github.com

	// ThreadMaxAge bounds how long Snapshot reuses an unchanged PR's review
	// threads; 0 means DefaultThreadMaxAge.
	ThreadMaxAge time.Duration
	threadMu     sync.Mutex
	threads      map[string]*threadEntry // "owner/name#N"
}

// TokenFromGH gets the stored token for a gh account without printing it.
func TokenFromGH(ctx context.Context, user string) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com", "--user", user).Output()
	if err != nil {
		var stderr string
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("gh auth token --user %s: %v %s", user, err, stderr)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", fmt.Errorf("gh returned an empty token for %s", user)
	}
	return tok, nil
}

// New returns a client using token.
func New(token string) *Client {
	return &Client{token: token, http: &http.Client{Timeout: 60 * time.Second}, baseURL: "https://api.github.com",
		threads: map[string]*threadEntry{}}
}

// Viewer returns the login the token belongs to.
func (c *Client) Viewer(ctx context.Context) (string, error) {
	var out struct {
		Viewer struct{ Login string } `json:"viewer"`
	}
	if err := c.GraphQL(ctx, `query{viewer{login}}`, nil, &out); err != nil {
		return "", err
	}
	return out.Viewer.Login, nil
}

// GraphQL runs a query and decodes `data` into out.
func (c *Client) GraphQL(ctx context.Context, query string, vars map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"errors"`
	}
	if err := c.do(ctx, http.MethodPost, "/graphql", body, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, len(resp.Errors))
		limited := false
		for i, e := range resp.Errors {
			msgs[i] = e.Message
			limited = limited || e.Type == "RATE_LIMITED" || strings.Contains(strings.ToLower(e.Message), "rate limit")
		}
		err := fmt.Errorf("graphql: %s", strings.Join(msgs, "; "))
		if limited {
			return &RateLimitError{err}
		}
		return err
	}
	return json.Unmarshal(resp.Data, out)
}

// RateLimitError means GitHub refused a request because the account's rate
// limit is used up.
type RateLimitError struct{ err error }

func (e *RateLimitError) Error() string { return e.err.Error() }
func (e *RateLimitError) Unwrap() error { return e.err }

// IsRateLimited reports whether err is GitHub refusing a request for rate
// limiting, as a GraphQL error or a 403/429 response.
func IsRateLimited(err error) bool {
	var rle *RateLimitError
	if errors.As(err, &rle) {
		return true
	}
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusTooManyRequests) &&
		strings.Contains(strings.ToLower(ae.Body), "rate limit")
}

// GraphQLRateLimit reads the account's GraphQL budget. The rate_limit
// endpoint does not count against any limit.
func (c *Client) GraphQLRateLimit(ctx context.Context) (remaining int, reset time.Time, err error) {
	var out struct {
		Resources struct {
			GraphQL struct {
				Remaining int   `json:"remaining"`
				Reset     int64 `json:"reset"`
			} `json:"graphql"`
		} `json:"resources"`
	}
	if err := c.REST(ctx, http.MethodGet, "/rate_limit", nil, &out); err != nil {
		return 0, time.Time{}, err
	}
	return out.Resources.GraphQL.Remaining, time.Unix(out.Resources.GraphQL.Reset, 0), nil
}

// REST performs a REST call; body and out may be nil.
func (c *Client) REST(ctx context.Context, method, path string, body, out any) error {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return err
		}
	}
	return c.do(ctx, method, path, b, out)
}

// APIError is a non-2xx response.
type APIError struct {
	Status int
	Method string
	Path   string
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github %s %s: %d %s", e.Method, e.Path, e.Status, truncate(e.Body, 300))
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 2 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "codebot")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusBadGateway {
			lastErr = &APIError{resp.StatusCode, method, path, string(data)}
			continue
		}
		if resp.StatusCode >= 300 {
			return &APIError{resp.StatusCode, method, path, string(data)}
		}
		if out == nil || len(data) == 0 {
			return nil
		}
		return json.Unmarshal(data, out)
	}
	return lastErr
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
