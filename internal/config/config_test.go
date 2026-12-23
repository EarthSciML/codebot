package config

import (
	"os"
	"testing"
	"time"
)

const minimal = `
data_dir: /projects/x/codebot-data
github_user: bot
repos:
  - name: o/a
`

func TestDefaultsApplied(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollInterval.D() != 90*time.Second || cfg.MaxConcurrentTasks != 4 {
		t.Errorf("daemon defaults not applied: %+v", cfg)
	}
	p := cfg.Repos[0].Policy
	if p.Limits.MaxRounds != 0 || p.Codex.Model != "gpt-6.3-astra" || p.Codex.ReasoningEffort != "low" {
		t.Errorf("builtin policy not applied: %+v", p)
	}
	if p.Codex.ForTask(TaskReview).Sandbox != "read-only" {
		t.Errorf("review sandbox = %q", p.Codex.ForTask(TaskReview).Sandbox)
	}
}

func TestThreeLayerMerge(t *testing.T) {
	cfg, err := Parse([]byte(`
data_dir: /projects/x
github_user: bot
max_concurrent_tasks: 2
defaults:
  limits: {max_rounds: 5}
  scope: {fork_owner_allowlist: [alice]}
  codex:
    tasks:
      review: {reasoning_effort: max}
repos:
  - name: o/a
  - name: o/b
    overrides:
      limits: {max_ci_attempts: 1}
      scope: {fork_owner_allowlist: [bob, carol]}
      labels: {approved: "LGTM bot"}
`))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := cfg.Repo("o/a")
	b, _ := cfg.Repo("O/B")
	if cfg.MaxConcurrentTasks != 2 {
		t.Error("max_concurrent_tasks not read")
	}
	if a.Policy.Limits.MaxRounds != 5 || a.Policy.Limits.MaxCIAttempts != 3 {
		t.Errorf("a limits = %+v", a.Policy.Limits)
	}
	if b.Policy.Limits.MaxRounds != 5 || b.Policy.Limits.MaxCIAttempts != 1 {
		t.Errorf("b limits = %+v (maps should merge)", b.Policy.Limits)
	}
	if got := b.Policy.Scope.ForkOwnerAllowlist; len(got) != 2 || got[0] != "bob" {
		t.Errorf("lists should replace, got %v", got)
	}
	if b.Policy.Labels.Approved != "LGTM bot" || b.Policy.Labels.StuckReview != "bot review stuck" {
		t.Errorf("labels = %+v", b.Policy.Labels)
	}
	r := a.Policy.Codex.ForTask(TaskReview)
	if r.ReasoningEffort != "max" || r.Sandbox != "read-only" || r.Model != "gpt-6.3-astra" {
		t.Errorf("review codex = %+v", r)
	}
	if f := a.Policy.Codex.ForTask(TaskFixCI); f.ReasoningEffort != "low" || f.Network == nil || !*f.Network {
		t.Errorf("fix-ci codex = %+v", f)
	}
}

func TestInstructions(t *testing.T) {
	cfg, err := Parse([]byte(minimal + `
  - name: o/b
    overrides: {codex: {instructions: "repo", tasks: {review: {instructions: "review only"}}}}
  - name: o/c
    overrides: {codex: {instructions: ""}}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ repo, task, want string }{
		{"o/a", TaskReview, DefaultInstructions},
		{"o/a", TaskGraph, DefaultInstructions},
		{"o/b", TaskFixCI, "repo"},
		{"o/b", TaskReview, "review only"},
		{"o/c", TaskFixCI, ""},
	} {
		r, _ := cfg.Repo(c.repo)
		if got := r.Policy.Codex.ForTask(c.task).Instructions; got != c.want {
			t.Errorf("%s %s instructions = %q, want %q", c.repo, c.task, got, c.want)
		}
	}
}

func TestErrors(t *testing.T) {
	cases := map[string]string{
		"unknown top key":    minimal + "bogus: 1\n",
		"unknown policy key": minimal + "defaults: {limits: {max_round: 2}}\n",
		"unknown override":   "data_dir: /p\ngithub_user: b\nrepos:\n  - name: o/a\n    overrides: {review: {mood: x}}\n",
		"tmp data dir":       "data_dir: /tmp/x\ngithub_user: b\nrepos: [{name: o/a}]\n",
		"bad repo name":      "data_dir: /p\ngithub_user: b\nrepos: [{name: oa}]\n",
		"dup repo":           "data_dir: /p\ngithub_user: b\nrepos: [{name: o/a}, {name: O/a}]\n",
		"bad severity":       minimal + "defaults: {review: {blocking_severities: [critical]}}\n",
		"bad strategy":       minimal + "defaults: {conflicts: {strategy: rebase}}\n",
		"bad regex":          minimal + "defaults: {ci: {ignore_checks: ['(']}}\n",
		"bad duration":       minimal + "poll_interval: 5\n",
		"same labels":        minimal + "defaults: {labels: {fixing: bot reviewing}}\n",
		"unknown task":       minimal + "defaults: {codex: {tasks: {deploy: {sandbox: read-only}}}}\n",
		"bad effort":         minimal + "defaults: {codex: {reasoning_effort: very-high}}\n",
		"no repos":           "data_dir: /p\ngithub_user: b\n",
	}
	for name, in := range cases {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestShippedConfigLoads(t *testing.T) {
	if _, err := os.Stat("../../codebot.yaml"); err != nil {
		t.Skip("no codebot.yaml")
	}
	cfg, err := Load("../../codebot.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Repos) == 0 {
		t.Fatal("no repos")
	}
	if _, err := Effective(cfg.Repos[0].Policy); err != nil {
		t.Fatal(err)
	}
}

func TestOptionalLabels(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "defaults: {labels: {changes_requested: \"\", waiting_for_ci: \"\"}}\n"))
	if err != nil {
		t.Fatalf("empty optional labels should be allowed: %v", err)
	}
	if cfg.Defaults.Labels.WaitingForCI != "" {
		t.Error("not disabled")
	}
	if _, err := Parse([]byte(minimal + "defaults: {labels: {stuck_ci: \"\"}}\n")); err == nil {
		t.Error("required label may not be empty")
	}
	if _, err := Parse([]byte(minimal + "defaults: {labels: {waiting_for_ci: bot CI stuck}}\n")); err == nil {
		t.Error("duplicate label names should be rejected")
	}
}
