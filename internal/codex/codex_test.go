package codex

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ctessum/codebot/internal/config"
)

func TestArgs(t *testing.T) {
	net := true
	r := Run{Dir: "/wt", TaskDir: "/task", Settings: config.CodexSettings{
		Model: "m", ReasoningEffort: "xhigh", Sandbox: "workspace-write", Network: &net, ExtraArgs: []string{"--x"},
		WritableDirs: []string{"/cache"},
	}}
	got := strings.Join(r.Args("/s.json", "/o.json"), " ")
	for _, want := range []string{"exec --model m --sandbox workspace-write --cd /wt",
		"--output-schema /s.json", `-c approval_policy="on-request" -c approvals_reviewer="auto_review"`, "--output-last-message /o.json", "-c model_reasoning_effort=xhigh",
		"-c sandbox_workspace_write.network_access=true", "--add-dir /task/tmp --add-dir /cache", "--x -"} {
		if !strings.Contains(got, want) {
			t.Errorf("args %q missing %q", got, want)
		}
	}
	r.Settings.Approval = "never"
	if !strings.Contains(strings.Join(r.Args("a", "b"), " "), `approval_policy="never"`) {
		t.Error("approval never not passed")
	}
	r.Settings.Sandbox = "read-only"
	if strings.Contains(strings.Join(r.Args("a", "b"), " "), "network_access") {
		t.Error("network flag only applies to workspace-write")
	}
}

func TestArgsInstructions(t *testing.T) {
	r := Run{Settings: config.CodexSettings{Instructions: "say \"hi\"\nthen stop"}}
	if got, want := r.Args("a", "b"), `developer_instructions="say \"hi\"\nthen stop"`; !slices.Contains(got, want) {
		t.Errorf("args %q missing %q", got, want)
	}
	r.Settings.Instructions = ""
	if got := strings.Join(r.Args("a", "b"), " "); strings.Contains(got, "developer_instructions") {
		t.Errorf("empty instructions should not be passed: %q", got)
	}
}

func TestEnvScrubsCredentials(t *testing.T) {
	t.Setenv("GH_TOKEN", "secret")
	t.Setenv("GITHUB_TOKEN", "secret")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	env := Env(t.TempDir())
	for _, kv := range env {
		if strings.Contains(kv, "secret") || strings.HasPrefix(kv, "GIT_CONFIG_COUNT") {
			t.Errorf("leaked %s", kv)
		}
	}
	if !slices.ContainsFunc(env, func(s string) bool { return strings.HasPrefix(s, "GH_CONFIG_DIR=") }) {
		t.Error("GH_CONFIG_DIR not set")
	}
}

func TestResolveModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(`{"models":[
		{"slug":"gpt-6.1-sol"},{"slug":"gpt-6.3-astra"},{"slug":"gpt-6.2-sol"},{"slug":"gpt-5.6-sol"},{"slug":"gpt-6-sol"}]}`), 0o644)
	if m, err := ResolveModel("latest:sol"); err != nil || m != "gpt-6.2-sol" {
		t.Errorf("got %q %v", m, err)
	}
	if m, _ := ResolveModel("gpt-x"); m != "gpt-x" {
		t.Errorf("passthrough got %q", m)
	}
	if _, err := ResolveModel("latest:nope"); err == nil {
		t.Error("want error")
	}
}

func TestTranscriptError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	os.WriteFile(p, []byte(`{"type":"item.completed","item":{"text":"error"}}
{"type":"error","message":"flagged"}
{"type":"turn.failed","error":{"message":"flagged for possible risk"}}
`), 0o644)
	if got := TranscriptError(p); got != "flagged for possible risk" {
		t.Errorf("got %q", got)
	}
}
