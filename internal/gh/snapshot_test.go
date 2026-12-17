package gh

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGitHub serves the snapshot and thread queries for one repo.
type fakeGitHub struct {
	mu          sync.Mutex
	updatedAt   map[int]string
	threadCalls map[int]int
	rateLimited bool
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/rate_limit" {
		fmt.Fprintf(w, `{"resources":{"graphql":{"remaining":0,"reset":%d}}}`, time.Now().Add(time.Hour).Unix())
		return
	}
	if f.rateLimited {
		fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded for user ID 1."}]}`)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	json.Unmarshal(body, &req)
	rl := `"rateLimit":{"remaining":4000,"resetAt":"2030-01-01T00:00:00Z","cost":%d}`
	if strings.Contains(req.Query, "pullRequests(") {
		var nodes []string
		for n, u := range f.updatedAt {
			nodes = append(nodes, fmt.Sprintf(`{"number":%d,"updatedAt":%q,"labels":{"nodes":[]},"commits":{"nodes":[]}}`, n, u))
		}
		fmt.Fprintf(w, `{"data":{`+rl+`,"repository":{"viewerPermission":"WRITE","pullRequests":{"pageInfo":{"hasNextPage":false},"nodes":[%s]}}}}`,
			1, strings.Join(nodes, ","))
		return
	}
	n := int(req.Variables["number"].(float64))
	f.threadCalls[n]++
	c := func(i int) string { return fmt.Sprintf(`{"author":{"login":"u"},"body":"c%d","url":"u%d"}`, i, i) }
	// Thread A: 3 comments (all in the tail). Thread B: 25 comments, of which
	// the tail holds the last 20.
	var tailB []string
	for i := 6; i <= 25; i++ {
		tailB = append(tailB, c(i))
	}
	fmt.Fprintf(w, `{"data":{`+rl+`,"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[
		{"id":"A","head":{"nodes":[%s]},"tail":{"totalCount":3,"nodes":[%s,%s,%s]}},
		{"id":"B","head":{"nodes":[%s]},"tail":{"totalCount":25,"nodes":[%s]}}]}}}}}`,
		2, c(1), c(1), c(2), c(3), c(1), strings.Join(tailB, ","))
}

func TestSnapshotCachesThreads(t *testing.T) {
	f := &fakeGitHub{updatedAt: map[int]string{1: "t1", 2: "t1"}, threadCalls: map[int]int{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := New("tok")
	c.baseURL = srv.URL

	repo, rl, err := c.Snapshot(t.Context(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if rl.Cost != 1+2+2 || rl.Remaining != 4000 {
		t.Errorf("rate limit = %+v, want cost 5", rl)
	}
	var pr1 = repo.PRs[0]
	for _, p := range repo.PRs {
		if p.Number == 1 {
			pr1 = p
		}
	}
	if len(pr1.Threads) != 2 {
		t.Fatalf("threads = %+v", pr1.Threads)
	}
	if a := pr1.Threads[0]; len(a.Comments) != 3 || a.First().Body != "c1" || a.Comments[2].Body != "c3" {
		t.Errorf("short thread = %+v", a.Comments)
	}
	if b := pr1.Threads[1]; len(b.Comments) != 21 || b.First().Body != "c1" || b.Comments[1].Body != "c6" || b.Comments[20].Body != "c25" {
		t.Errorf("long thread should be the opening comment plus the last 20: %+v", b.Comments)
	}

	// Unchanged PRs reuse their threads.
	if _, rl, _ = c.Snapshot(t.Context(), "o", "r"); rl.Cost != 1 || f.threadCalls[1] != 1 || f.threadCalls[2] != 1 {
		t.Errorf("second snapshot: cost %d, thread calls %v", rl.Cost, f.threadCalls)
	}
	// A PR that changed is refetched; so is one codebot forgot.
	f.updatedAt[1] = "t2"
	c.ForgetThreads("o/r", 2)
	if _, rl, _ = c.Snapshot(t.Context(), "o", "r"); rl.Cost != 5 || f.threadCalls[1] != 2 || f.threadCalls[2] != 2 {
		t.Errorf("after change: cost %d, thread calls %v", rl.Cost, f.threadCalls)
	}
	// Old entries expire.
	c.ThreadMaxAge = time.Nanosecond
	if _, _, _ = c.Snapshot(t.Context(), "o", "r"); f.threadCalls[1] != 3 {
		t.Errorf("expired entry not refetched: %v", f.threadCalls)
	}
	// Closed PRs are dropped from the cache.
	delete(f.updatedAt, 2)
	c.Snapshot(t.Context(), "o", "r")
	if _, ok := c.threads["o/r#2"]; ok {
		t.Error("closed PR still cached")
	}

	f.rateLimited = true
	_, _, err = c.Snapshot(t.Context(), "o", "r")
	if !IsRateLimited(err) {
		t.Errorf("want a rate-limit error, got %v", err)
	}
	if _, reset, err := c.GraphQLRateLimit(t.Context()); err != nil || time.Until(reset) < 50*time.Minute {
		t.Errorf("GraphQLRateLimit = %v, %v", reset, err)
	}
}

func TestIsRateLimited(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&APIError{Status: 403, Body: `{"message":"API rate limit exceeded"}`}, true},
		{&APIError{Status: 429, Body: "secondary rate limit"}, true},
		{&APIError{Status: 403, Body: "Resource not accessible by integration"}, false},
		{fmt.Errorf("graphql: Could not resolve to a PullRequest"), false},
		{fmt.Errorf("o/r: %w", &RateLimitError{fmt.Errorf("graphql: x")}), true},
		{nil, false},
	} {
		if got := IsRateLimited(tc.err); got != tc.want {
			t.Errorf("IsRateLimited(%v) = %v", tc.err, got)
		}
	}
}

func TestEmptyCommit(t *testing.T) {
	var calls []string
	var patch map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet:
			fmt.Fprint(w, `{"tree":{"sha":"tree1"}}`)
		case r.Method == http.MethodPost:
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			if body["tree"] != "tree1" || body["parents"].([]any)[0] != "parent1" {
				t.Errorf("commit body = %v", body)
			}
			fmt.Fprint(w, `{"sha":"new1"}`)
		case r.Method == http.MethodPatch:
			json.NewDecoder(r.Body).Decode(&patch)
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()
	c := New("tok")
	c.baseURL = srv.URL
	sha, err := c.EmptyCommit(t.Context(), "o", "r", "feat/x", "parent1", "msg")
	if err != nil || sha != "new1" {
		t.Fatalf("EmptyCommit = %q, %v", sha, err)
	}
	want := []string{"GET /repos/o/r/git/commits/parent1", "POST /repos/o/r/git/commits", "PATCH /repos/o/r/git/refs/heads/feat/x"}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls = %v", calls)
	}
	if patch["sha"] != "new1" || patch["force"] != false {
		t.Errorf("ref update = %v, want a fast-forward to new1", patch)
	}
}
