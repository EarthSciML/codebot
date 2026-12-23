// Package config loads codebot.yaml.
//
// The file has daemon-wide settings, a `defaults:` policy block, and a list of
// repos whose optional `overrides:` deep-merge over the defaults. The
// effective policy for a repo is built in three layers:
//
//	built-in defaults  <-  file `defaults:`  <-  repo `overrides:`
//
// Maps merge key by key; scalars and lists replace. The merged result is
// decoded strictly, so unknown keys anywhere are an error.
package config

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ProjectURL is codebot's home page, linked from what it posts.
const ProjectURL = "https://github.com/EarthSciML/codebot"

// Duration is a time.Duration written as a Go duration string ("90s", "45m").
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return fmt.Errorf("line %d: duration must be a string like \"90s\"", n.Line)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %v", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// Config is the whole file after merging.
type Config struct {
	Path               string
	DataDir            string
	GitHubUser         string
	PollInterval       Duration
	ThreadRefresh      Duration // reuse an unchanged PR's review threads this long
	GraphQLReserve     int      // GraphQL points per hour to leave for other users of the account
	MaxConcurrentTasks int
	GraphRefresh       Duration // redo the PR dependency graph at least this often
	ShutdownGrace      Duration
	LogLevel           string
	Defaults           Policy // file defaults merged over built-ins
	Repos              []Repo
}

// Repo is one monitored repository with its effective policy.
type Repo struct {
	Owner, Name string
	Policy      Policy
}

func (r Repo) FullName() string { return r.Owner + "/" + r.Name }

// Repo looks a repo up by owner/name (case-insensitive).
func (c *Config) Repo(fullName string) (Repo, bool) {
	for _, r := range c.Repos {
		if strings.EqualFold(r.FullName(), fullName) {
			return r, true
		}
	}
	return Repo{}, false
}

// Policy is everything that may differ per repo.
type Policy struct {
	Scope      Scope     `yaml:"scope"`
	Comments   Comments  `yaml:"comments"`
	Review     Review    `yaml:"review"`
	CI         CI        `yaml:"ci"`
	Conflicts  Conflicts `yaml:"conflicts"`
	CISpeed    CISpeed   `yaml:"ci_speed"`
	Limits     Limits    `yaml:"limits"`
	Codex      Codex     `yaml:"codex"`
	PromptsDir string    `yaml:"prompts_dir"`
	Labels     Labels    `yaml:"labels"`
	Commit     Commit    `yaml:"commit"`
}

type Scope struct {
	ProcessDrafts      bool     `yaml:"process_drafts"`
	ForkOwnerAllowlist []string `yaml:"fork_owner_allowlist"`
	BaseBranches       []string `yaml:"base_branches"`
	SkipLabels         []string `yaml:"skip_labels"`
	IgnoreAuthors      []string `yaml:"ignore_authors"`
}

type Comments struct {
	ActOnAuthorAssociations []string `yaml:"act_on_author_associations"`
	ActOnBotFindings        bool     `yaml:"act_on_bot_findings"`
	ResolveFixedThreads     bool     `yaml:"resolve_fixed_threads"`
	ReplyToThreads          bool     `yaml:"reply_to_threads"`
}

type Review struct {
	Mode               string   `yaml:"mode"` // incremental | full
	BlockingSeverities []string `yaml:"blocking_severities"`
	// LaterRoundBlockingSeverities applies to findings from review rounds
	// after the first (a round = one review→fix cycle since the last human
	// push). Others are posted as advisory and don't block approval.
	LaterRoundBlockingSeverities []string `yaml:"later_round_blocking_severities"`
	PostEventWithFindings        string   `yaml:"post_event_with_findings"` // REQUEST_CHANGES | COMMENT
	MaxInlineComments            int      `yaml:"max_inline_comments"`
}

type CI struct {
	FixFailures bool `yaml:"fix_failures"`
	// SkipDuringReview marks codebot's commits on PRs [skip ci], so CI
	// doesn't start and get cancelled on every review round, and pushes one
	// empty commit to run CI once the reviews are done or stuck.
	SkipDuringReview bool `yaml:"skip_during_review"`
	// ApprovalEnvironment is the GitHub environment whose approval the repo's
	// pull request workflows wait for (codebot must be a required reviewer).
	// Codebot approves once its reviews are done or stuck, which holds CI for everyone's
	// pushes. SkipDuringReview is then unnecessary, but works together with it.
	// It has no effect in a repo whose workflows have no gate.
	ApprovalEnvironment string   `yaml:"approval_environment"`
	IgnoreChecks        []string `yaml:"ignore_checks"`   // regexes
	RequiredChecks      []string `yaml:"required_checks"` // regexes; empty = all reported
	LogTailLines        int      `yaml:"log_tail_lines"`
}

type Conflicts struct {
	Proactive bool   `yaml:"proactive"`
	Strategy  string `yaml:"strategy"` // merge
}

// CISpeed is the periodic check for slow CI jobs. Every interval, codebot
// looks at the Actions jobs that completed since its last check; for each
// workflow with a job that ran longer than max_job_duration it runs a codex
// task that tries to speed the workflow up, and opens a PR with the result.
type CISpeed struct {
	Enabled        bool     `yaml:"enabled"`
	Interval       Duration `yaml:"interval"`
	MaxJobDuration Duration `yaml:"max_job_duration"`
	// IgnoreWorkflows are regexes matched against workflow names and paths.
	IgnoreWorkflows []string `yaml:"ignore_workflows"`
	// LogsPerWorkflow is how many of the slowest jobs' full logs are given
	// to codex (one per distinct job name).
	LogsPerWorkflow int `yaml:"logs_per_workflow"`
	// MaxWorkflowsPerCheck caps the ci-speed tasks (and PRs) one check
	// starts, slowest workflows first; 0 = no cap. The rest are picked up
	// by later checks.
	MaxWorkflowsPerCheck int `yaml:"max_workflows_per_check"`
}

type Limits struct {
	// MaxRounds is an optional backstop on review→fix cycles since the last
	// human push; 0 = none. Normally each review after the first decides
	// whether the process is improving the PR (see review.md).
	MaxRounds                  int      `yaml:"max_rounds"`
	MaxCIAttempts              int      `yaml:"max_ci_attempts"`
	MaxConflictAttempts        int      `yaml:"max_conflict_attempts"`
	MaxTaskFailures            int      `yaml:"max_task_failures"` // consecutive errors of one task kind at one head
	StuckOnRepeatedCISignature bool     `yaml:"stuck_on_repeated_ci_signature"`
	TaskTimeout                Duration `yaml:"task_timeout"`
	RetryBackoff               Duration `yaml:"retry_backoff"` // wait after a failed task before retrying it
	// Growth cap: before a fix-review, stop (bot stuck) if lines added by
	// codebot's commits exceed max_bot_line_ratio × lines added by humans
	// + bot_line_allowance. A ratio of 0 disables the cap.
	MaxBotLineRatio  float64 `yaml:"max_bot_line_ratio"`
	BotLineAllowance int     `yaml:"bot_line_allowance"`
}

// CodexSettings are the knobs that can be set globally or per task.
type CodexSettings struct {
	// Approval is "auto" (escalation requests go to codex's automatic
	// reviewer) or "never" (no escalations; blocked commands just fail).
	Approval        string   `yaml:"approval,omitempty"`
	Model           string   `yaml:"model,omitempty"`
	ReasoningEffort string   `yaml:"reasoning_effort,omitempty"`
	Sandbox         string   `yaml:"sandbox,omitempty"`
	Network         *bool    `yaml:"network,omitempty"`
	ExtraArgs       []string `yaml:"extra_args,omitempty"`
	// WritableDirs are extra directories codex may write in workspace-write
	// mode (e.g. ~/.julia, ~/.cargo for package caches). ~ is expanded.
	WritableDirs []string `yaml:"writable_dirs,omitempty"`
	// Instructions are standing instructions for the agent, like an AGENTS.md.
	// They are given in addition to the repo's own AGENTS.md.
	Instructions string `yaml:"instructions,omitempty"`
}

type Codex struct {
	Binary          string                   `yaml:"binary"`
	Approval        string                   `yaml:"approval"`
	Model           string                   `yaml:"model"`
	ReasoningEffort string                   `yaml:"reasoning_effort"`
	ExtraArgs       []string                 `yaml:"extra_args"`
	Instructions    string                   `yaml:"instructions"` // "" = none
	Tasks           map[string]CodexSettings `yaml:"tasks"`
}

// Task kinds understood by codebot.
const (
	TaskReview           = "review"
	TaskFixReview        = "fix-review"
	TaskFixCI            = "fix-ci"
	TaskResolveConflicts = "resolve-conflicts"
	TaskCISpeed          = "ci-speed"
	TaskGraph            = "graph" // PR dependency graph; spans repos, so uses `defaults:` only
)

var TaskKinds = []string{TaskReview, TaskFixReview, TaskFixCI, TaskResolveConflicts, TaskCISpeed, TaskGraph}

// ForTask returns the effective codex settings for a task kind.
func (c Codex) ForTask(kind string) CodexSettings {
	out := CodexSettings{Approval: c.Approval, Model: c.Model, ReasoningEffort: c.ReasoningEffort, ExtraArgs: c.ExtraArgs, Instructions: c.Instructions}
	t := c.Tasks[kind]
	if t.Approval != "" {
		out.Approval = t.Approval
	}
	if t.Model != "" {
		out.Model = t.Model
	}
	if t.ReasoningEffort != "" {
		out.ReasoningEffort = t.ReasoningEffort
	}
	out.Sandbox = t.Sandbox
	out.Network = t.Network
	if t.ExtraArgs != nil {
		out.ExtraArgs = t.ExtraArgs
	}
	out.WritableDirs = t.WritableDirs
	if t.Instructions != "" {
		out.Instructions = t.Instructions
	}
	return out
}

type Labels struct {
	// ChangesRequested stays on while the PR has outstanding work (unresolved
	// findings, failing CI, conflicts) and is neither approved nor stuck.
	ChangesRequested string `yaml:"changes_requested"`
	// WaitingForCI is on while pending checks are all that is left. This,
	// ChangesRequested and WaitingForDependency are disabled by an empty name.
	WaitingForCI string `yaml:"waiting_for_ci"`
	// WaitingForDependency is on while the PR depends on another open PR.
	WaitingForDependency string `yaml:"waiting_for_dependency"`
	Reviewing            string `yaml:"reviewing"`
	Fixing               string `yaml:"fixing"`
	Approved             string `yaml:"approved"`
	// Stuck labels, one per kind of work. Each stops only its own kind:
	// review (reviews and review-thread fixes), CI fixes, or conflict merges.
	StuckReview    string `yaml:"stuck_review"`
	StuckCI        string `yaml:"stuck_ci"`
	StuckConflicts string `yaml:"stuck_conflicts"`
	CreateMissing  bool   `yaml:"create_missing"`
}

type Commit struct {
	AuthorName  string `yaml:"author_name"`
	AuthorEmail string `yaml:"author_email"`
	Trailer     string `yaml:"trailer"`
}

func boolp(b bool) *bool { return &b }

// DefaultInstructions is the built-in value of codex.instructions.
const DefaultInstructions = "do not store large amounts of data in /tmp because it is backed by RAM. Use /scratch/ctessum/codebot instead."

// BuiltinPolicy is the policy used for anything the file leaves out.
func BuiltinPolicy() Policy {
	return Policy{
		Scope: Scope{
			ProcessDrafts:      true,
			ForkOwnerAllowlist: []string{},
			BaseBranches:       []string{},
			SkipLabels:         []string{"bot skip"},
			IgnoreAuthors:      []string{},
		},
		Comments: Comments{
			ActOnAuthorAssociations: []string{"OWNER", "MEMBER", "COLLABORATOR"},
			ActOnBotFindings:        true,
			ResolveFixedThreads:     true,
			ReplyToThreads:          true,
		},
		Review: Review{
			Mode:                         "incremental",
			BlockingSeverities:           []string{"blocking", "important", "nit"},
			LaterRoundBlockingSeverities: []string{"blocking", "important", "nit"},
			PostEventWithFindings:        "REQUEST_CHANGES",
			MaxInlineComments:            50,
		},
		CI: CI{
			FixFailures:    true,
			IgnoreChecks:   []string{},
			RequiredChecks: []string{},
			LogTailLines:   400,
		},
		Conflicts: Conflicts{Proactive: true, Strategy: "merge"},
		CISpeed: CISpeed{
			Enabled:              false,
			Interval:             Duration(24 * time.Hour),
			MaxJobDuration:       Duration(30 * time.Minute),
			IgnoreWorkflows:      []string{},
			LogsPerWorkflow:      3,
			MaxWorkflowsPerCheck: 2,
		},
		Limits: Limits{
			MaxRounds:                  0,
			MaxBotLineRatio:            0,
			BotLineAllowance:           150,
			MaxCIAttempts:              3,
			MaxConflictAttempts:        2,
			MaxTaskFailures:            2,
			StuckOnRepeatedCISignature: true,
			TaskTimeout:                Duration(2 * time.Hour),
			RetryBackoff:               Duration(10 * time.Minute),
		},
		Codex: Codex{
			Binary:          "codex",
			Approval:        "auto",
			Model:           "gpt-6.3-astra",
			ReasoningEffort: "low",
			ExtraArgs:       []string{},
			Instructions:    DefaultInstructions,
			Tasks: map[string]CodexSettings{
				TaskReview:           {Sandbox: "read-only"},
				TaskFixReview:        {Sandbox: "workspace-write", Network: boolp(true)},
				TaskFixCI:            {Sandbox: "workspace-write", Network: boolp(true)},
				TaskResolveConflicts: {Sandbox: "workspace-write", Network: boolp(true)},
				TaskCISpeed:          {Sandbox: "workspace-write", Network: boolp(true)},
				TaskGraph:            {Sandbox: "read-only"},
			},
		},
		Labels: Labels{
			ChangesRequested:     "bot changes requested",
			WaitingForCI:         "bot waiting for CI",
			WaitingForDependency: "codebot waiting for dependency",
			Reviewing:            "bot reviewing",
			Fixing:               "bot fixing",
			Approved:             "bot approved",
			StuckReview:          "bot review stuck",
			StuckCI:              "bot CI stuck",
			StuckConflicts:       "bot conflicts stuck",
			CreateMissing:        true,
		},
		Commit: Commit{AuthorName: "", AuthorEmail: "", Trailer: "Codebot-Task"},
	}
}

// fileConfig is the on-disk shape; policy blocks stay raw until merged.
type fileConfig struct {
	DataDir            string    `yaml:"data_dir"`
	GitHubUser         string    `yaml:"github_user"`
	PollInterval       *Duration `yaml:"poll_interval"`
	ThreadRefresh      *Duration `yaml:"thread_refresh"`
	GraphQLReserve     *int      `yaml:"graphql_reserve"`
	MaxConcurrentTasks *int      `yaml:"max_concurrent_tasks"`
	GraphRefresh       *Duration `yaml:"graph_refresh"`
	ShutdownGrace      *Duration `yaml:"shutdown_grace"`
	LogLevel           string    `yaml:"log_level"`
	Defaults           yaml.Node `yaml:"defaults"`
	Repos              []struct {
		Name      string    `yaml:"name"`
		Overrides yaml.Node `yaml:"overrides"`
	} `yaml:"repos"`
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	cfg.Path = path
	return cfg, nil
}

// Parse parses config bytes.
func Parse(b []byte) (*Config, error) {
	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil {
		return nil, err
	}

	cfg := &Config{
		DataDir:            fc.DataDir,
		GitHubUser:         fc.GitHubUser,
		PollInterval:       Duration(90 * time.Second),
		ThreadRefresh:      Duration(10 * time.Minute),
		GraphQLReserve:     500,
		MaxConcurrentTasks: 4,
		GraphRefresh:       Duration(6 * time.Hour),
		ShutdownGrace:      Duration(60 * time.Second),
		LogLevel:           fc.LogLevel,
	}
	if fc.PollInterval != nil {
		cfg.PollInterval = *fc.PollInterval
	}
	if fc.ThreadRefresh != nil {
		cfg.ThreadRefresh = *fc.ThreadRefresh
	}
	if fc.GraphQLReserve != nil {
		cfg.GraphQLReserve = *fc.GraphQLReserve
	}
	if fc.MaxConcurrentTasks != nil {
		cfg.MaxConcurrentTasks = *fc.MaxConcurrentTasks
	}
	if fc.GraphRefresh != nil {
		cfg.GraphRefresh = *fc.GraphRefresh
	}
	if fc.ShutdownGrace != nil {
		cfg.ShutdownGrace = *fc.ShutdownGrace
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = "info"
	}

	base, err := toMap(BuiltinPolicy())
	if err != nil {
		return nil, err
	}
	fileDefaults, err := nodeMap(&fc.Defaults, "defaults")
	if err != nil {
		return nil, err
	}
	defMap := merge(base, fileDefaults)
	if cfg.Defaults, err = fromMap(defMap, "defaults"); err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	for i, r := range fc.Repos {
		owner, name, ok := strings.Cut(r.Name, "/")
		if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
			return nil, fmt.Errorf("repos[%d]: name %q must be owner/repo", i, r.Name)
		}
		key := strings.ToLower(r.Name)
		if seen[key] {
			return nil, fmt.Errorf("repos[%d]: duplicate repo %s", i, r.Name)
		}
		seen[key] = true
		ov, err := nodeMap(&r.Overrides, r.Name+".overrides")
		if err != nil {
			return nil, err
		}
		pol, err := fromMap(merge(defMap, ov), r.Name+".overrides")
		if err != nil {
			return nil, err
		}
		cfg.Repos = append(cfg.Repos, Repo{Owner: owner, Name: name, Policy: pol})
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func toMap(p Policy) (map[string]any, error) {
	b, err := yaml.Marshal(p)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, yaml.Unmarshal(b, &m)
}

func nodeMap(n *yaml.Node, where string) (map[string]any, error) {
	if n.Kind == 0 {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := n.Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", where, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func fromMap(m map[string]any, where string) (Policy, error) {
	b, err := yaml.Marshal(m)
	if err != nil {
		return Policy{}, err
	}
	var p Policy
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return Policy{}, fmt.Errorf("%s: %w", where, err)
	}
	return p, nil
}

// merge returns a deep copy of base with over applied: maps merge, everything
// else replaces.
func merge(base, over map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		bm, bok := out[k].(map[string]any)
		om, ook := v.(map[string]any)
		if bok && ook {
			out[k] = merge(bm, om)
		} else {
			out[k] = v
		}
	}
	return out
}

var (
	validSeverities   = []string{"blocking", "important", "nit"}
	validAssociations = []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE"}
	validSandboxes    = []string{"read-only", "workspace-write", "danger-full-access"}
	validEfforts      = []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}
)

func (c *Config) validate() error {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, fmt.Sprintf(f, a...)) }

	if c.DataDir == "" {
		add("data_dir is required")
	} else if strings.HasPrefix(c.DataDir, "/tmp") {
		add("data_dir must not be under /tmp (RAM-backed on this cluster)")
	}
	if c.GitHubUser == "" {
		add("github_user is required")
	}
	if c.PollInterval.D() < 15*time.Second {
		add("poll_interval must be at least 15s")
	}
	if c.ThreadRefresh.D() < time.Minute {
		add("thread_refresh must be at least 1m")
	}
	if c.GraphQLReserve < 0 || c.GraphQLReserve >= 5000 {
		add("graphql_reserve must be between 0 and 4999")
	}
	if c.GraphRefresh.D() < 10*time.Minute {
		add("graph_refresh must be at least 10m")
	}
	if c.MaxConcurrentTasks < 1 {
		add("max_concurrent_tasks must be >= 1")
	}
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, c.LogLevel) {
		add("log_level must be debug, info, warn or error")
	}
	if len(c.Repos) == 0 {
		add("at least one repo is required")
	}
	errs = append(errs, validatePolicy("defaults", c.Defaults)...)
	for _, r := range c.Repos {
		errs = append(errs, validatePolicy(r.FullName(), r.Policy)...)
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid config:\n  %s", strings.Join(dedupe(errs), "\n  "))
	}
	return nil
}

func validatePolicy(where string, p Policy) []string {
	var errs []string
	add := func(f string, a ...any) { errs = append(errs, where+": "+fmt.Sprintf(f, a...)) }

	for _, a := range p.Comments.ActOnAuthorAssociations {
		if !slices.Contains(validAssociations, a) {
			add("comments.act_on_author_associations: unknown association %q", a)
		}
	}
	if !slices.Contains([]string{"incremental", "full"}, p.Review.Mode) {
		add("review.mode must be incremental or full")
	}
	for _, s := range p.Review.BlockingSeverities {
		if !slices.Contains(validSeverities, s) {
			add("review.blocking_severities: unknown severity %q (want %v)", s, validSeverities)
		}
	}
	for _, s := range p.Review.LaterRoundBlockingSeverities {
		if !slices.Contains(validSeverities, s) {
			add("review.later_round_blocking_severities: unknown severity %q (want %v)", s, validSeverities)
		}
	}
	if !slices.Contains([]string{"REQUEST_CHANGES", "COMMENT"}, p.Review.PostEventWithFindings) {
		add("review.post_event_with_findings must be REQUEST_CHANGES or COMMENT")
	}
	if p.Review.MaxInlineComments < 0 {
		add("review.max_inline_comments must be >= 0")
	}
	for _, list := range [][]string{p.CI.IgnoreChecks, p.CI.RequiredChecks} {
		for _, re := range list {
			if _, err := regexp.Compile(re); err != nil {
				add("ci: bad check regex %q: %v", re, err)
			}
		}
	}
	if p.CI.LogTailLines < 1 {
		add("ci.log_tail_lines must be >= 1")
	}
	for _, re := range p.CISpeed.IgnoreWorkflows {
		if _, err := regexp.Compile(re); err != nil {
			add("ci_speed: bad workflow regex %q: %v", re, err)
		}
	}
	if p.CISpeed.Interval.D() < time.Hour || p.CISpeed.MaxJobDuration.D() < time.Minute || p.CISpeed.LogsPerWorkflow < 0 || p.CISpeed.MaxWorkflowsPerCheck < 0 {
		add("ci_speed: interval must be >= 1h, max_job_duration >= 1m, logs_per_workflow and max_workflows_per_check >= 0")
	}
	if p.Conflicts.Strategy != "merge" {
		add("conflicts.strategy must be merge (rebase/force-push is not supported)")
	}
	if p.Limits.MaxBotLineRatio < 0 || p.Limits.BotLineAllowance < 0 {
		add("limits.max_bot_line_ratio and limits.bot_line_allowance must be >= 0")
	}
	if p.Limits.MaxRounds < 0 || p.Limits.MaxTaskFailures < 1 || p.Limits.MaxCIAttempts < 0 || p.Limits.MaxConflictAttempts < 0 {
		add("limits: max_rounds and max_task_failures must be >= 1, other caps >= 0")
	}
	if p.Limits.TaskTimeout.D() < time.Minute {
		add("limits.task_timeout must be at least 1m")
	}
	if p.Codex.Binary == "" || p.Codex.Model == "" {
		add("codex.binary and codex.model are required")
	}
	for kind := range p.Codex.Tasks {
		if !slices.Contains(TaskKinds, kind) {
			add("codex.tasks: unknown task %q (want %v)", kind, TaskKinds)
		}
		if sb := p.Codex.ForTask(kind).Sandbox; !slices.Contains(validSandboxes, sb) {
			add("codex.tasks.%s.sandbox must be one of %v", kind, validSandboxes)
		}
	}
	for _, kind := range TaskKinds {
		if _, ok := p.Codex.Tasks[kind]; !ok {
			add("codex.tasks.%s is missing", kind)
		}
		if a := p.Codex.ForTask(kind).Approval; !slices.Contains([]string{"auto", "never"}, a) {
			add("codex approval %q for %s must be auto or never", a, kind)
		}
		if e := p.Codex.ForTask(kind).ReasoningEffort; e != "" && !slices.Contains(validEfforts, e) {
			add("codex reasoning_effort %q for %s is not one of %v", e, kind, validEfforts)
		}
	}
	l := p.Labels
	required := []string{l.Reviewing, l.Fixing, l.Approved, l.StuckReview, l.StuckCI, l.StuckConflicts}
	for _, n := range required {
		if strings.TrimSpace(n) == "" {
			add("labels: reviewing, fixing, approved, stuck_review, stuck_ci and stuck_conflicts must all be set")
			break
		}
	}
	names := required
	for _, n := range []string{l.ChangesRequested, l.WaitingForCI, l.WaitingForDependency} {
		if n != "" {
			names = append(names, n)
		}
	}
	if len(dedupe(lower(names))) != len(names) {
		add("labels: label names must be distinct")
	}
	if p.Commit.Trailer == "" || strings.ContainsAny(p.Commit.Trailer, ": \n") {
		add("commit.trailer must be a non-empty token without spaces or colons")
	}
	return errs
}

func lower(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strings.ToLower(s)
	}
	return out
}

func dedupe(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Effective renders a policy back to YAML, for `codebot config show`.
func Effective(p Policy) (string, error) {
	b, err := yaml.Marshal(p)
	return string(b), err
}

// Blocks reports whether a finding of severity sev from review round
// (1-based; 0 = unknown, treated as 1) blocks approval.
func (r Review) Blocks(sev string, round int) bool {
	if round > 1 {
		return slices.Contains(r.LaterRoundBlockingSeverities, sev)
	}
	return slices.Contains(r.BlockingSeverities, sev)
}

// IgnoresWorkflow reports whether a workflow (by name or path) is excluded
// from the CI speed check.
func (c CISpeed) IgnoresWorkflow(name, path string) bool {
	for _, p := range c.IgnoreWorkflows {
		if re, err := regexp.Compile(p); err == nil && (re.MatchString(name) || re.MatchString(path)) {
			return true
		}
	}
	return false
}
