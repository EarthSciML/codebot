package depgraph

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ctessum/codebot/internal/model"
)

func pr(repo string, n int) model.PR {
	return model.PR{Repo: repo, Number: n, Title: "t", Head: model.Commit{OID: "h1"}}
}

var prs = []model.PR{pr("o/a", 1), pr("o/a", 2), pr("o/b", 3)}

func build(t *testing.T, js string) (*Graph, []string) {
	t.Helper()
	var out Output
	if err := json.Unmarshal([]byte(js), &out); err != nil {
		t.Fatal(err)
	}
	g, dropped, err := Build(out, prs, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	return g, dropped
}

// 3 -> 2 -> 1, across repos.
const chain = `{"prs":[{"pr":"o/a#1"},{"pr":"O/A#2","depends_on":[{"pr":"o/a#1","kind":"explicit","reason":"stacked"}]},
	{"pr":"o/b#3","depends_on":[{"pr":"o/a#2","kind":"implicit","reason":"uses its API"}]}]}`

func TestHold(t *testing.T) {
	g, dropped := build(t, chain)
	if len(dropped) > 0 {
		t.Fatalf("dropped %v", dropped)
	}
	closed := map[string]bool{}
	open := func(k string) bool { return !closed[k] }
	hold := func(k, want string) {
		t.Helper()
		got, dep := g.Hold(k, open)
		if dep != strings.Contains(want, "o/a#") {
			t.Errorf("Hold(%s): dependency = %v", k, dep)
		}
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("Hold(%s) = %q, want %q", k, got, want)
		}
	}
	hold("o/a#1", "")
	hold("o/a#2", "o/a#1 (explicit: stacked)")
	hold("o/b#3", "o/a#2 (implicit: uses its API)")
	hold("o/b#9", "waiting to be added")
	closed["o/a#2"] = true
	hold("o/b#3", "o/a#1") // through the closed PR
	closed["o/a#1"] = true
	hold("o/b#3", "")
	g = nil
	hold("o/a#1", "waiting for the PR dependency graph")
}

func TestBuildDropsBadEdges(t *testing.T) {
	g, dropped := build(t, `{"prs":[
		{"pr":"o/a#1","depends_on":[{"pr":"o/a#2","kind":"implicit"},{"pr":"o/a#1","kind":"implicit"},{"pr":"o/a#77","kind":"explicit"}]},
		{"pr":"o/a#2","depends_on":[{"pr":"o/b#3","kind":"implicit"}]},
		{"pr":"o/b#3","depends_on":[{"pr":"o/a#1","kind":"explicit"}]}]}`)
	if len(dropped) != 3 { // unknown PR, self edge, cycle
		t.Errorf("dropped = %v", dropped)
	}
	if len(g.Nodes["o/b#3"].DependsOn) != 1 {
		t.Error("the explicit edge should survive")
	}
	ready := 0
	for k := range g.Nodes {
		if why, _ := g.Hold(k, func(string) bool { return true }); why == "" {
			ready++
		}
	}
	if ready == 0 {
		t.Error("no PR is ready: the graph has a cycle")
	}
	if _, _, err := Build(Output{}, prs, time.Now()); err == nil {
		t.Error("want an error when PRs are left out")
	}
}

func TestStale(t *testing.T) {
	g, _ := build(t, chain)
	bot := func(p model.PR) bool { return p.Head.Message == "bot" }
	with := func(mut func([]model.PR) []model.PR) []model.PR { return mut(append([]model.PR(nil), prs...)) }
	for _, tc := range []struct {
		name string
		prs  []model.PR
		age  time.Duration
		want string
	}{
		{"unchanged", prs, time.Minute, ""},
		{"old", prs, 7 * time.Hour, "periodic"},
		{"new PR", with(func(p []model.PR) []model.PR { return append(p, pr("o/b", 4)) }), 0, "o/b#4 is new"},
		{"closed PR", prs[:2], 0, "o/b#3 was closed"},
		{"edited", with(func(p []model.PR) []model.PR { p[0].Body = "Depends on #2"; return p }), 0, "o/a#1 was edited"},
		{"human push", with(func(p []model.PR) []model.PR { p[1].Head.OID = "h2"; return p }), 0, "o/a#2 has new commits"},
		{"codebot push", with(func(p []model.PR) []model.PR { p[1].Head = model.Commit{OID: "h2", Message: "bot"}; return p }), 0, ""},
	} {
		got := g.Stale(tc.prs, bot, g.AsOf.Add(tc.age), 6*time.Hour)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: Stale = %q, want %q", tc.name, got, tc.want)
		}
	}
	if (*Graph)(nil).Stale(prs, bot, time.Now(), time.Hour) == "" {
		t.Error("a missing graph is stale")
	}
}
