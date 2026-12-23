package gh

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestApproveRuns(t *testing.T) {
	canApprove := true
	var approved []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			approved = append(approved, r.URL.Path+" "+string(b))
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/pending_deployments"):
			// Run 2 waits for some other environment.
			env := map[bool]string{true: "pr-ci", false: "pypi"}[strings.Contains(r.URL.Path, "/runs/1/")]
			fmt.Fprintf(w, `[{"environment":{"id":9,"name":%q},"current_user_can_approve":%v}]`, env, canApprove)
		default:
			if q := r.URL.Query(); q.Get("head_sha") != "abc" || q.Get("status") != "waiting" {
				t.Errorf("query %v", q)
			}
			fmt.Fprint(w, `{"workflow_runs":[{"id":1},{"id":2}]}`)
		}
	}))
	defer srv.Close()
	c := New("t")
	c.baseURL = srv.URL
	n, err := c.ApproveRuns(context.Background(), "o", "r", "abc", "pr-ci", "ok")
	if err != nil || n != 1 || len(approved) != 1 || !strings.Contains(approved[0], "/runs/1/") || !strings.Contains(approved[0], `"environment_ids":[9]`) {
		t.Errorf("n=%d err=%v approved=%v", n, err, approved)
	}
	canApprove = false
	if _, err := c.ApproveRuns(context.Background(), "o", "r", "abc", "pr-ci", "ok"); err == nil {
		t.Error("want an error when the bot is not a reviewer")
	}
}
