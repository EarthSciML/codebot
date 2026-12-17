// Package review turns codex review findings into a GitHub pull request review.
package review

import (
	"bufio"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/reconcile"
)

// Finding is one problem codex reported.
type Finding struct {
	Path     string `json:"path"`
	Line     *int   `json:"line"`
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Body     string `json:"body"`
}

// FixAssessment is the reviewer's verdict on codebot's own fix commits in
// an incremental review.
type FixAssessment struct {
	Verdict     string `json:"verdict"` // not_applicable | improvement | mixed | regression
	Explanation string `json:"explanation"`
}

// Convergence is the reviewer's judgment, in reviews after the first,
// whether the review→fix process is heading toward production-ready code
// with a reasonable number of added lines. not_converging stops the review.
type Convergence struct {
	Verdict     string `json:"verdict"` // not_applicable | converging | not_converging
	Explanation string `json:"explanation"`
}

// Output is codex's final message for a review task.
type Output struct {
	Summary       string        `json:"summary"`
	Findings      []Finding     `json:"findings"`
	FixAssessment FixAssessment `json:"fix_assessment"`
	Convergence   Convergence   `json:"convergence"`
}

// Schema is the JSON schema given to codex --output-schema.
// (Structured outputs require every property to be listed as required and
// additionalProperties false; optional values are expressed as nullable.)
func Schema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"summary", "findings", "fix_assessment", "convergence"},
		"properties": map[string]any{
			"summary": map[string]any{"type": "string"},
			"fix_assessment": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"verdict", "explanation"},
				"properties": map[string]any{
					"verdict":     map[string]any{"type": "string", "enum": []string{"not_applicable", "improvement", "mixed", "regression"}},
					"explanation": map[string]any{"type": "string"},
				},
			},
			"convergence": map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"verdict", "explanation"},
				"properties": map[string]any{
					"verdict":     map[string]any{"type": "string", "enum": []string{"not_applicable", "converging", "not_converging"}},
					"explanation": map[string]any{"type": "string"},
				},
			},
			"findings": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"path", "line", "severity", "title", "body"},
					"properties": map[string]any{
						"path":     map[string]any{"type": "string"},
						"line":     map[string]any{"type": []string{"integer", "null"}},
						"severity": map[string]any{"type": "string", "enum": []string{"blocking", "important", "nit"}},
						"title":    map[string]any{"type": "string"},
						"body":     map[string]any{"type": "string"},
					},
				},
			},
		},
	}
}

// Commentable maps file path -> set of head-side line numbers that appear in
// the PR diff (added or context lines), i.e. where GitHub accepts a RIGHT-side
// review comment.
type Commentable map[string]map[int]bool

// ParseDiff reads `git diff` output (any -U context) into Commentable.
func ParseDiff(diff string) Commentable {
	c := Commentable{}
	var cur map[int]bool
	newLine := 0
	sc := bufio.NewScanner(strings.NewReader(diff))
	sc.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "diff --git "):
			cur = nil
		case strings.HasPrefix(l, "+++ "):
			p := strings.TrimPrefix(l, "+++ ")
			if p == "/dev/null" {
				cur = nil
				continue
			}
			p = strings.TrimPrefix(unquote(p), "b/")
			if c[p] == nil {
				c[p] = map[int]bool{}
			}
			cur = c[p]
		case strings.HasPrefix(l, "--- "):
			// old side header; ignore
		case strings.HasPrefix(l, "@@"):
			// @@ -a,b +c,d @@
			newLine = 0
			if i := strings.Index(l, " +"); i >= 0 {
				f := strings.Fields(l[i+2:])
				if len(f) > 0 {
					start, _, _ := strings.Cut(f[0], ",")
					newLine, _ = strconv.Atoi(start)
				}
			}
		case cur == nil || newLine == 0:
		case strings.HasPrefix(l, "+"), strings.HasPrefix(l, " "):
			cur[newLine] = true
			newLine++
		case strings.HasPrefix(l, "-"), strings.HasPrefix(l, `\`):
			// deleted line or "\ No newline": no new-side line
		}
	}
	return c
}

func unquote(p string) string {
	if strings.HasPrefix(p, `"`) {
		if s, err := strconv.Unquote(p); err == nil {
			return s
		}
	}
	return p
}

// firstLine returns the smallest commentable line in a file, or 0.
func (c Commentable) firstLine(path string) int {
	best := 0
	for l := range c[path] {
		if best == 0 || l < best {
			best = l
		}
	}
	return best
}

// anyAnchor returns a deterministic (path, line) to hang general comments on.
func (c Commentable) anyAnchor() (string, int) {
	paths := make([]string, 0, len(c))
	for p := range c {
		if len(c[p]) > 0 {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return "", 0
	}
	return paths[0], c.firstLine(paths[0])
}

// Comment is a review comment in the GitHub "create review" API shape.
type Comment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// Payload is the body of POST /repos/{o}/{r}/pulls/{n}/reviews.
type Payload struct {
	CommitID string    `json:"commit_id"`
	Event    string    `json:"event"`
	Body     string    `json:"body"`
	Comments []Comment `json:"comments,omitempty"`
}

// BuildParams is the context Build needs.
type BuildParams struct {
	HeadSHA      string
	SinceSHA     string // "" for a full review
	Policy       config.Review
	SelfAuthored bool // PR opened by the bot: GitHub forbids REQUEST_CHANGES/APPROVE
	TaskID       int64
	Round        int // review round (1 = first since the last human push)
}

// Build turns codex output into a review payload. Every finding becomes an
// inline comment (so it is a resolvable thread); findings that don't land on
// a diff line are anchored to the nearest sensible diff line and say where
// they really refer to.
func Build(out Output, diff Commentable, p BuildParams) Payload {
	pl := Payload{CommitID: p.HeadSHA, Event: "COMMENT"}
	var overflow []string
	anchorPath, anchorLine := diff.anyAnchor()

	findings := append([]Finding(nil), out.Findings...)
	sort.SliceStable(findings, func(i, j int) bool { return sevRank(findings[i].Severity) < sevRank(findings[j].Severity) })

	for _, f := range findings {
		body := FormatFinding(f, p.Round, p.Policy.Blocks(f.Severity, p.Round))
		path, line := f.Path, 0
		if f.Line != nil {
			line = *f.Line
		}
		switch {
		case line > 0 && diff[path][line]:
			// exact
		case diff.firstLine(path) > 0:
			body = fmt.Sprintf("📍 Refers to `%s`%s (outside this PR's diff).\n\n%s", path, lineSuffix(line), body)
			line = diff.firstLine(path)
		case anchorLine > 0:
			ref := "the PR as a whole"
			if path != "" {
				ref = "`" + path + "`" + lineSuffix(line)
			}
			body = fmt.Sprintf("📍 Refers to %s (outside this PR's diff).\n\n%s", ref, body)
			path, line = anchorPath, anchorLine
		default:
			overflow = append(overflow, body)
			continue
		}
		if p.Policy.MaxInlineComments > 0 && len(pl.Comments) >= p.Policy.MaxInlineComments {
			overflow = append(overflow, fmt.Sprintf("`%s`%s: %s", f.Path, lineSuffix(line), body))
			continue
		}
		pl.Comments = append(pl.Comments, Comment{Path: path, Line: line, Side: "RIGHT", Body: body})
	}

	var b strings.Builder
	if p.SinceSHA != "" {
		fmt.Fprintf(&b, "### 🤖 [Codebot](%s) adversarial review of `%.8s..%.8s`\n\n", config.ProjectURL, p.SinceSHA, p.HeadSHA)
	} else {
		fmt.Fprintf(&b, "### 🤖 [Codebot](%s) adversarial review of `%.8s`\n\n", config.ProjectURL, p.HeadSHA)
	}
	if s := strings.TrimSpace(out.Summary); s != "" {
		b.WriteString(s + "\n\n")
	}
	blocking := 0
	for _, f := range out.Findings {
		if p.Policy.Blocks(f.Severity, p.Round) {
			blocking++
		}
	}
	if n := len(out.Findings); n == 0 {
		b.WriteString("No findings.\n")
	} else {
		counts := map[string]int{}
		for _, f := range out.Findings {
			counts[f.Severity]++
		}
		fmt.Fprintf(&b, "**%d finding(s):** %d blocking, %d important, %d nit. ", n, counts["blocking"], counts["important"], counts["nit"])
		switch {
		case blocking == n:
			b.WriteString("Each is an inline thread; codebot will push fixes and resolve them.\n")
		case blocking == 0:
			fmt.Fprintf(&b, "In review round %d these are advisory only: they don't block approval and codebot won't fix them.\n", p.Round)
		default:
			fmt.Fprintf(&b, "Codebot will fix the %d that block approval; the rest are advisory in review round %d.\n", blocking, p.Round)
		}
	}
	if fa := out.FixAssessment; fa.Verdict != "" && fa.Verdict != "not_applicable" {
		icon := map[string]string{"improvement": "✅", "mixed": "⚖️", "regression": "⚠️"}[fa.Verdict]
		fmt.Fprintf(&b, "\n**Codebot's own fix commits since the last review:** %s %s. %s\n", icon, fa.Verdict, strings.TrimSpace(fa.Explanation))
	}
	switch cv := out.Convergence; cv.Verdict {
	case "converging":
		fmt.Fprintf(&b, "\n**Review process:** 📉 converging. %s\n", strings.TrimSpace(cv.Explanation))
	case "not_converging":
		fmt.Fprintf(&b, "\n**Review process:** 🛑 not converging, so codebot stops reviewing and fixing this PR. %s\n", strings.TrimSpace(cv.Explanation))
	}
	if len(overflow) > 0 {
		b.WriteString("\n#### Findings that could not be posted inline\n\n")
		for _, o := range overflow {
			b.WriteString("- " + strings.ReplaceAll(o, "\n", "\n  ") + "\n")
		}
	}
	fmt.Fprintf(&b, "\n<!-- codebot:review task=%d head=%s -->", p.TaskID, p.HeadSHA)
	pl.Body = b.String()

	if blocking > 0 && !p.SelfAuthored {
		pl.Event = p.Policy.PostEventWithFindings
	}
	return pl
}

// FormatFinding renders a finding as a comment body with the severity and
// round markers the reconciler reads back.
func FormatFinding(f Finding, round int, blocks bool) string {
	note := ""
	if !blocks {
		note = "_Advisory: doesn't block approval; codebot won't fix it unless asked._\n\n"
	}
	return fmt.Sprintf("**[%s] %s**\n\n%s\n\n%s<!-- %s%s --><!-- %s%d -->",
		f.Severity, strings.TrimSpace(f.Title), strings.TrimSpace(f.Body), note,
		reconcile.SeverityMarker, f.Severity, reconcile.RoundMarker, round)
}

func lineSuffix(line int) string {
	if line > 0 {
		return ":" + strconv.Itoa(line)
	}
	return ""
}

func sevRank(s string) int {
	switch s {
	case "blocking":
		return 0
	case "important":
		return 1
	}
	return 2
}
