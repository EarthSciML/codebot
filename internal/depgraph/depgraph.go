// Package depgraph holds the graph of dependencies between the open pull
// requests of all monitored repos. An agent (the "graph" codex task) decides
// what the edges are; this package validates its answer, says when the graph
// needs another look, and answers which open PRs a PR has to wait for.
package depgraph

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/ctessum/codebot/internal/model"
)

// Edge kinds.
const (
	Explicit = "explicit" // stated by the author, or a stacked branch
	Implicit = "implicit" // inferred from what the PRs change
)

// Dep is one antecedent of a PR.
type Dep struct {
	PR     string `json:"pr"` // owner/name#N
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// Node is one PR and its direct antecedents.
type Node struct {
	Summary   string `json:"summary"`
	DependsOn []Dep  `json:"depends_on"`
	// What the PR looked like when the agent saw it.
	Head        string `json:"head"`
	Fingerprint string `json:"fingerprint"`
}

// Graph is acyclic; Build makes sure of that.
type Graph struct {
	AsOf  time.Time       `json:"as_of"` // when its PRs were read from GitHub
	Nodes map[string]Node `json:"nodes"` // by owner/name#N
}

// Key names a PR in the graph.
func Key(pr model.PR) string { return fmt.Sprintf("%s#%d", pr.Repo, pr.Number) }

// Decode parses a stored graph; empty input gives nil.
func Decode(b []byte) (*Graph, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var g Graph
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, fmt.Errorf("decoding dependency graph: %w", err)
	}
	return &g, nil
}

// fingerprint covers what a human can edit about a PR without pushing.
func fingerprint(pr model.PR) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %v %q", pr.Title, pr.BaseRef, pr.HeadRef, pr.IsDraft, pr.Body)
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// Stale says why g needs to be redone for the open PRs prs, or "" if it
// doesn't. Pushes for which botHead is true (codebot's own) don't count: they
// don't change what a PR is about, and would otherwise redo it all the time.
func (g *Graph) Stale(prs []model.PR, botHead func(model.PR) bool, now time.Time, refresh time.Duration) string {
	if g == nil {
		if len(prs) == 0 {
			return ""
		}
		return "no graph yet"
	}
	open := map[string]bool{}
	for _, pr := range prs {
		k := Key(pr)
		open[k] = true
		n, ok := g.Nodes[k]
		switch {
		case !ok:
			return k + " is new"
		case n.Fingerprint != fingerprint(pr):
			return k + " was edited"
		case n.Head != pr.Head.OID && !botHead(pr):
			return k + " has new commits"
		}
	}
	for k := range g.Nodes {
		if !open[k] {
			return k + " was closed or merged"
		}
	}
	if len(prs) > 0 && now.Sub(g.AsOf) >= refresh {
		return "periodic refresh"
	}
	return ""
}

// Blockers returns the open PRs that k has to wait for. A closed antecedent
// no longer counts, but its own antecedents do until the graph is redone.
func (g *Graph) Blockers(k string, open func(string) bool) []Dep {
	var out []Dep
	seen := map[string]bool{k: true}
	var walk func(string)
	walk = func(k string) {
		for _, d := range g.Nodes[k].DependsOn {
			if seen[d.PR] {
				continue
			}
			seen[d.PR] = true
			if open(d.PR) {
				out = append(out, d)
			} else {
				walk(d.PR)
			}
		}
	}
	walk(k)
	return out
}

// Hold says why codebot must not work on PR k now, or "" if it may. dependency
// is whether that's because of an open antecedent, not a graph without k.
func (g *Graph) Hold(k string, open func(string) bool) (why string, dependency bool) {
	if g == nil {
		return "waiting for the PR dependency graph", false
	}
	if _, ok := g.Nodes[k]; !ok {
		return "waiting to be added to the PR dependency graph", false
	}
	var deps []string
	for _, d := range g.Blockers(k, open) {
		deps = append(deps, fmt.Sprintf("%s (%s: %s)", d.PR, d.Kind, d.Reason))
	}
	if len(deps) == 0 {
		return "", false
	}
	return "depends on " + strings.Join(deps, "; "), true
}

// Output is the agent's answer.
type Output struct {
	PRs []struct {
		PR        string `json:"pr"`
		Summary   string `json:"summary"`
		DependsOn []Dep  `json:"depends_on"`
	} `json:"prs"`
}

// Schema is the JSON schema of Output.
func Schema() map[string]any {
	str := map[string]any{"type": "string"}
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"required": []string{"prs"},
		"properties": map[string]any{
			"prs": map[string]any{"type": "array", "items": map[string]any{
				"type": "object", "additionalProperties": false,
				"required": []string{"pr", "summary", "depends_on"},
				"properties": map[string]any{
					"pr": str, "summary": str,
					"depends_on": map[string]any{"type": "array", "items": map[string]any{
						"type": "object", "additionalProperties": false,
						"required": []string{"pr", "kind", "reason"},
						"properties": map[string]any{
							"pr": str, "reason": str,
							"kind": map[string]any{"type": "string", "enum": []string{Explicit, Implicit}},
						},
					}},
				},
			}},
		},
	}
}

// Build turns the agent's answer about prs into a graph. Every PR must be
// there. Edges to anything else are dropped, and so are edges that would close
// a cycle (implicit ones first), since a cycle would block its PRs forever;
// dropped edges are described in the second result.
func Build(out Output, prs []model.PR, asOf time.Time) (*Graph, []string, error) {
	g := &Graph{AsOf: asOf, Nodes: map[string]Node{}}
	canon := map[string]string{} // lower-cased key -> key
	for _, pr := range prs {
		canon[strings.ToLower(Key(pr))] = Key(pr)
	}
	type edge struct {
		from string
		dep  Dep
	}
	var edges []edge
	var dropped []string
	for _, p := range out.PRs {
		k, ok := canon[strings.ToLower(p.PR)]
		if !ok {
			dropped = append(dropped, fmt.Sprintf("%s: not an open PR", p.PR))
			continue
		}
		g.Nodes[k] = Node{Summary: p.Summary}
		for _, d := range p.DependsOn {
			on, ok := canon[strings.ToLower(d.PR)]
			if !ok {
				dropped = append(dropped, fmt.Sprintf("%s -> %s: not an open PR", k, d.PR))
				continue
			}
			d.PR = on
			edges = append(edges, edge{k, d})
		}
	}
	for _, pr := range prs {
		n, ok := g.Nodes[Key(pr)]
		if !ok {
			return nil, dropped, fmt.Errorf("the agent left out %s", Key(pr))
		}
		n.Head, n.Fingerprint = pr.Head.OID, fingerprint(pr)
		g.Nodes[Key(pr)] = n
	}
	for _, explicit := range []bool{true, false} {
		for _, e := range edges {
			if (e.dep.Kind == Explicit) != explicit {
				continue
			}
			if g.reaches(e.dep.PR, e.from) {
				dropped = append(dropped, fmt.Sprintf("%s -> %s: would make a cycle", e.from, e.dep.PR))
				continue
			}
			n := g.Nodes[e.from]
			n.DependsOn = append(n.DependsOn, e.dep)
			g.Nodes[e.from] = n
		}
	}
	return g, dropped, nil
}

// reaches reports whether to is from or one of its direct or indirect antecedents.
func (g *Graph) reaches(from, to string) bool {
	seen := map[string]bool{}
	var walk func(string) bool
	walk = func(k string) bool {
		if k == to {
			return true
		}
		if seen[k] {
			return false
		}
		seen[k] = true
		for _, d := range g.Nodes[k].DependsOn {
			if walk(d.PR) {
				return true
			}
		}
		return false
	}
	return walk(from)
}
