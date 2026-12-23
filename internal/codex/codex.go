// Package codex runs `codex exec` non-interactively with a JSON output schema.
package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ctessum/codebot/internal/config"
)

// Run describes one codex invocation.
type Run struct {
	Binary   string
	Settings config.CodexSettings
	Dir      string // working root (the worktree)
	TaskDir  string // where prompt, schema, transcript and output are written
	Prompt   string
	Schema   any // JSON schema for the final message
	Timeout  time.Duration
	AddDirs  []string // extra writable dirs (workspace-write only)
}

// Result is what codex produced.
type Result struct {
	Output         json.RawMessage // final message, validated as JSON
	TranscriptPath string
	Duration       time.Duration
}

// ErrTimeout is returned when codex exceeds Run.Timeout.
var ErrTimeout = errors.New("codex timed out")

// Args builds the codex command line (exported for tests and logging).
func (r Run) Args(schemaPath, outPath string) []string {
	s := r.Settings
	args := []string{"exec",
		"--model", s.Model,
		"--sandbox", s.Sandbox,
		"--cd", r.Dir,
		"--output-schema", schemaPath,
		"--output-last-message", outPath,
		"--json",
		"--color", "never",
	}
	// Nobody is at a terminal to approve escalations: either route them to
	// codex's automatic reviewer, or don't ask at all (blocked commands fail).
	if s.Approval == "never" {
		args = append(args, "-c", `approval_policy="never"`)
	} else {
		args = append(args, "-c", `approval_policy="on-request"`, "-c", `approvals_reviewer="auto_review"`)
	}
	if s.ReasoningEffort != "" {
		args = append(args, "-c", "model_reasoning_effort="+s.ReasoningEffort)
	}
	if strings.TrimSpace(s.Instructions) != "" {
		// Sent as a developer message, next to any AGENTS.md codex finds itself.
		// The value is parsed as TOML, and a JSON string is a valid TOML string.
		q, _ := json.Marshal(s.Instructions) // a string always marshals
		args = append(args, "-c", "developer_instructions="+string(q))
	}
	if s.Sandbox == "workspace-write" && s.Network != nil {
		args = append(args, "-c", "sandbox_workspace_write.network_access="+strconv.FormatBool(*s.Network))
	}
	if s.Sandbox == "workspace-write" {
		dirs := append([]string{filepath.Join(r.TaskDir, "tmp")}, r.AddDirs...)
		for _, d := range append(dirs, s.WritableDirs...) {
			args = append(args, "--add-dir", expandHome(d))
		}
	}
	args = append(args, s.ExtraArgs...)
	return append(args, "-") // prompt on stdin
}

// Exec runs codex and returns its validated JSON output.
func (r Run) Exec(ctx context.Context) (*Result, error) {
	if err := os.MkdirAll(r.TaskDir, 0o755); err != nil {
		return nil, err
	}
	schemaPath := filepath.Join(r.TaskDir, "schema.json")
	outPath := filepath.Join(r.TaskDir, "output.json")
	transcript := filepath.Join(r.TaskDir, "transcript.jsonl")
	stderrPath := filepath.Join(r.TaskDir, "codex.stderr")
	schema, err := json.MarshalIndent(r.Schema, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(schemaPath, schema, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(r.TaskDir, "prompt.md"), []byte(r.Prompt), 0o644); err != nil {
		return nil, err
	}
	os.Remove(outPath)
	if err := os.MkdirAll(filepath.Join(r.TaskDir, "tmp"), 0o755); err != nil {
		return nil, err
	}

	tf, err := os.Create(transcript)
	if err != nil {
		return nil, err
	}
	defer tf.Close()
	ef, err := os.Create(stderrPath)
	if err != nil {
		return nil, err
	}
	defer ef.Close()

	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, r.Binary, r.Args(schemaPath, outPath)...)
	cmd.Dir = r.Dir
	cmd.Stdin = strings.NewReader(r.Prompt)
	cmd.Stdout, cmd.Stderr = tf, ef
	cmd.Env = Env(r.TaskDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// Kill the whole process group (codex and anything it spawned).
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second

	start := time.Now()
	runErr := cmd.Run()
	res := &Result{TranscriptPath: transcript, Duration: time.Since(start)}
	if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("%w after %s (transcript %s)", ErrTimeout, r.Timeout, transcript)
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if runErr != nil {
		if msg := TranscriptError(transcript); msg != "" {
			return res, fmt.Errorf("codex exec: %v: %s", runErr, msg)
		}
		return res, fmt.Errorf("codex exec: %v; stderr tail: %s", runErr, tail(stderrPath, 15))
	}
	out, err := os.ReadFile(outPath)
	if err != nil {
		return res, fmt.Errorf("codex produced no final message: %v", err)
	}
	out = []byte(strings.TrimSpace(string(out)))
	if !json.Valid(out) {
		return res, fmt.Errorf("codex final message is not JSON: %.300s", out)
	}
	res.Output = out
	return res, nil
}

// Env returns the environment for codex: the daemon's environment minus
// GitHub credentials, with gh pointed at an empty config dir and git unable to
// prompt or use ssh. This keeps the bot's credentials away from codex.
// (A determined agent with filesystem read access could still find
// ~/.config/gh; see DESIGN.md "Safety".)
func Env(taskDir string) []string {
	ghDir := filepath.Join(taskDir, "gh-empty")
	os.MkdirAll(ghDir, 0o700)
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "GH_TOKEN", k == "GITHUB_TOKEN", k == "GH_ENTERPRISE_TOKEN", k == "GITHUB_ENTERPRISE_TOKEN",
			k == "GH_CONFIG_DIR", k == "SSH_AUTH_SOCK", k == "TMPDIR", strings.HasPrefix(k, "GIT_CONFIG"):
			continue
		}
		out = append(out, kv)
	}
	tmp := filepath.Join(taskDir, "tmp")
	os.MkdirAll(tmp, 0o755)
	return append(out,
		"GH_CONFIG_DIR="+ghDir,
		"TMPDIR="+tmp, // keep builds out of RAM-backed /tmp
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=true",
		"GIT_SSH_COMMAND=false",
	)
}

// TranscriptError returns the last error message codex reported in its
// --json event stream (e.g. a provider refusal), or "".
func TranscriptError(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var last string
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.Contains(line, `"error"`) && !strings.Contains(line, `"turn.failed"`) {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "turn.failed" && ev.Error != nil && ev.Error.Message != "":
			last = ev.Error.Message
		case ev.Type == "error" && ev.Message != "":
			last = ev.Message
		}
	}
	return last
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func tail(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

var versionRE = regexp.MustCompile(`(\d+(?:\.\d+)*)`)

// ResolveModel turns "latest:<family>" into the newest model slug in codex's
// cached model list whose name ends in "-<family>". Other values pass through.
func ResolveModel(model string) (string, error) {
	family, ok := strings.CutPrefix(model, "latest:")
	if !ok {
		return model, nil
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		h, _ := os.UserHomeDir()
		home = filepath.Join(h, ".codex")
	}
	b, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", model, err)
	}
	var cache struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &cache); err != nil {
		return "", fmt.Errorf("resolving %s: %w", model, err)
	}
	var cands []string
	for _, m := range cache.Models {
		if strings.HasSuffix(m.Slug, "-"+family) {
			cands = append(cands, m.Slug)
		}
	}
	if len(cands) == 0 {
		return "", fmt.Errorf("no model in codex's list matches %s", model)
	}
	sort.Slice(cands, func(i, j int) bool { return versionLess(cands[j], cands[i]) })
	return cands[0], nil
}

func versionLess(a, b string) bool {
	va, vb := versionRE.FindString(a), versionRE.FindString(b)
	pa, pb := strings.Split(va, "."), strings.Split(vb, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return a < b
}
