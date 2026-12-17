package review

import (
	"slices"
	"strings"
	"testing"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/reconcile"
)

const diff = `diff --git a/a.go b/a.go
index 1..2 100644
--- a/a.go
+++ b/a.go
@@ -10,4 +10,5 @@ func x() {
 ctx10
-old11
+new11
+new12
 ctx13
\ No newline at end of file
diff --git a/gone.go b/gone.go
deleted file mode 100644
--- a/gone.go
+++ /dev/null
@@ -1,2 +0,0 @@
-x
-y
diff --git a/new.go b/new.go
new file mode 100644
--- /dev/null
+++ b/new.go
@@ -0,0 +1,2 @@
+one
+two
`

func TestParseDiff(t *testing.T) {
	c := ParseDiff(diff)
	for _, l := range []int{10, 11, 12, 13} {
		if !c["a.go"][l] {
			t.Errorf("a.go:%d should be commentable", l)
		}
	}
	if c["a.go"][14] || c["a.go"][9] {
		t.Error("lines outside hunk marked commentable")
	}
	if _, ok := c["gone.go"]; ok {
		t.Error("deleted file should not be commentable")
	}
	if !c["new.go"][1] || !c["new.go"][2] {
		t.Error("new file lines missing")
	}
}

func ip(i int) *int { return &i }

func TestBuild(t *testing.T) {
	c := ParseDiff(diff)
	out := Output{Summary: "Mostly fine.", Findings: []Finding{
		{Path: "a.go", Line: ip(20), Severity: "nit", Title: "outside diff", Body: "b"},
		{Path: "a.go", Line: ip(11), Severity: "blocking", Title: "exact", Body: "b"},
		{Path: "other.go", Line: ip(3), Severity: "important", Title: "file not in diff", Body: "b"},
		{Path: "", Line: nil, Severity: "important", Title: "general", Body: "b"},
	}}
	pol := config.BuiltinPolicy().Review
	p := Build(out, c, BuildParams{HeadSHA: "headsha123", SinceSHA: "oldsha456", Policy: pol, TaskID: 9})

	if p.Event != "REQUEST_CHANGES" || p.CommitID != "headsha123" {
		t.Errorf("event/commit = %s/%s", p.Event, p.CommitID)
	}
	if len(p.Comments) != 4 {
		t.Fatalf("want every finding inline, got %d", len(p.Comments))
	}
	if p.Comments[0].Line != 11 || !strings.Contains(p.Comments[0].Body, "[blocking] exact") {
		t.Errorf("blocking finding should be first and exact: %+v", p.Comments[0])
	}
	for _, cm := range p.Comments {
		if !c[cm.Path][cm.Line] {
			t.Errorf("comment on non-commentable %s:%d", cm.Path, cm.Line)
		}
		if reconcile.FindingSeverity(cm.Body) == "" {
			t.Errorf("missing severity marker: %s", cm.Body)
		}
	}
	all := p.Comments[1].Body + p.Comments[2].Body + p.Comments[3].Body
	for _, want := range []string{"`a.go`:20", "`other.go`:3", "the PR as a whole"} {
		if !strings.Contains(all, want) {
			t.Errorf("relocated comments should mention %q", want)
		}
	}
	if !strings.Contains(p.Body, "oldsha45..headsha1") || !strings.Contains(p.Body, "4 finding(s)") {
		t.Errorf("body: %s", p.Body)
	}

	self := Build(out, c, BuildParams{HeadSHA: "h", Policy: pol, SelfAuthored: true})
	if self.Event != "COMMENT" {
		t.Error("self-authored PRs can only get COMMENT reviews")
	}
	none := Build(Output{Summary: "ok"}, c, BuildParams{HeadSHA: "h", Policy: pol})
	if none.Event != "COMMENT" || len(none.Comments) != 0 || !strings.Contains(none.Body, "No findings") {
		t.Errorf("empty review: %+v", none)
	}

	pol.MaxInlineComments = 1
	capped := Build(out, c, BuildParams{HeadSHA: "h", Policy: pol})
	if len(capped.Comments) != 1 || !strings.Contains(capped.Body, "could not be posted inline") {
		t.Errorf("cap not applied: %d comments", len(capped.Comments))
	}
}

func TestBuildLaterRoundAdvisory(t *testing.T) {
	pol := config.BuiltinPolicy().Review
	pol.LaterRoundBlockingSeverities = []string{"blocking"}
	c := ParseDiff("diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1,1 +1,2 @@\n a\n+b\n")
	one := 2
	out := Output{Findings: []Finding{{Path: "x.go", Line: &one, Severity: "important", Title: "t", Body: "b"}}}
	p := Build(out, c, BuildParams{HeadSHA: "h", Policy: pol, Round: 2})
	if p.Event != "COMMENT" {
		t.Errorf("advisory-only review should be COMMENT, got %s", p.Event)
	}
	if !strings.Contains(p.Comments[0].Body, "Advisory") || !strings.Contains(p.Comments[0].Body, "codebot:round=2") {
		t.Errorf("missing advisory note or round marker: %s", p.Comments[0].Body)
	}
	if reconcile.FindingRound(p.Comments[0].Body) != 2 {
		t.Errorf("round not read back")
	}
	out.Findings[0].Severity = "blocking"
	if p := Build(out, c, BuildParams{HeadSHA: "h", Policy: pol, Round: 2}); p.Event != "REQUEST_CHANGES" || strings.Contains(p.Comments[0].Body, "Advisory") {
		t.Errorf("blocking finding in round 2 should request changes: %s %s", p.Event, p.Comments[0].Body)
	}
}

func TestBuildFixAssessment(t *testing.T) {
	pol := config.BuiltinPolicy().Review
	out := Output{Summary: "s", FixAssessment: FixAssessment{Verdict: "regression", Explanation: "It broke X."}}
	p := Build(out, Commentable{}, BuildParams{HeadSHA: "h", Policy: pol})
	if !strings.Contains(p.Body, "[Codebot](https://github.com/EarthSciML/codebot) adversarial review") {
		t.Errorf("header missing link: %s", p.Body)
	}
	if !strings.Contains(p.Body, "⚠️ regression. It broke X.") {
		t.Errorf("body missing verdict: %s", p.Body)
	}
	out.FixAssessment.Verdict = "not_applicable"
	if p := Build(out, Commentable{}, BuildParams{HeadSHA: "h", Policy: pol}); strings.Contains(p.Body, "fix commits") {
		t.Errorf("not_applicable should be omitted: %s", p.Body)
	}
}

func TestBuildConvergence(t *testing.T) {
	pol := config.BuiltinPolicy().Review
	out := Output{Summary: "s", Convergence: Convergence{Verdict: "not_converging", Explanation: "Round 4 found as much as round 2."}}
	p := Build(out, Commentable{}, BuildParams{HeadSHA: "h", Policy: pol, Round: 4})
	if !strings.Contains(p.Body, "🛑 not converging") || !strings.Contains(p.Body, "Round 4 found as much") {
		t.Errorf("body missing convergence: %s", p.Body)
	}
	out.Convergence.Verdict = "not_applicable"
	if p := Build(out, Commentable{}, BuildParams{HeadSHA: "h", Policy: pol}); strings.Contains(p.Body, "Review process") {
		t.Errorf("not_applicable should be omitted: %s", p.Body)
	}
	if req := Schema()["required"].([]string); !slices.Contains(req, "convergence") {
		t.Errorf("schema required = %v", req)
	}
}
