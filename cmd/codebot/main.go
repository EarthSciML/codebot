// Command codebot shepherds GitHub pull requests using codex. See DESIGN.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/daemon"
	"github.com/ctessum/codebot/internal/depgraph"
	"github.com/ctessum/codebot/internal/gh"
	"github.com/ctessum/codebot/internal/gitws"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/reconcile"
	"github.com/ctessum/codebot/internal/store"
	"github.com/ctessum/codebot/internal/worker"
)

const usage = `codebot — shepherd GitHub PRs with codex

Usage:
  codebot run          [-config FILE]
  codebot status       [-config FILE] [-repo owner/name]
  codebot once         [-config FILE] [-dry-run | -no-post] [-pr owner/name#N]
  codebot config check [-config FILE]
  codebot config show  [-config FILE] [owner/name]

The config file defaults to $CODEBOT_CONFIG, then ./codebot.yaml.

run: the daemon. Polls every poll_interval, runs up to max_concurrent_tasks
codex tasks at once, logs to stderr and <data_dir>/logs/codebot.log.
SIGHUP reloads the config; SIGINT/SIGTERM stop it (running tasks abort).

once: one reconcile pass. -dry-run prints decisions and runs nothing;
-no-post runs codex tasks but posts nothing and changes nothing on GitHub.
Without -pr it skips PRs that depend on another open PR, going by the
dependency graph the daemon last made; -pr ignores the graph.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(ctx, os.Args[2:])
	case "status":
		err = cmdStatus(ctx, os.Args[2:])
	case "once":
		err = cmdOnce(ctx, os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "codebot:", err)
		os.Exit(1)
	}
}

func defaultConfigPath() string {
	if p := os.Getenv("CODEBOT_CONFIG"); p != "" {
		return p
	}
	return "codebot.yaml"
}

func configFlag(fs *flag.FlagSet) *string {
	return fs.String("config", defaultConfigPath(), "config file")
}

// ---- config ----

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: codebot config check|show")
	}
	fs := flag.NewFlagSet("config "+args[0], flag.ExitOnError)
	cfgPath := configFlag(fs)
	fs.Parse(args[1:])
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	switch args[0] {
	case "check":
		fmt.Printf("%s: OK (%d repos)\n", cfg.Path, len(cfg.Repos))
		return nil
	case "show":
		pol, name := cfg.Defaults, "defaults"
		if fs.NArg() > 0 {
			r, ok := cfg.Repo(fs.Arg(0))
			if !ok {
				return fmt.Errorf("repo %s not in config", fs.Arg(0))
			}
			pol, name = r.Policy, r.FullName()
		}
		y, err := config.Effective(pol)
		if err != nil {
			return err
		}
		fmt.Printf("# effective policy: %s\n", name)
		fmt.Printf("# daemon: data_dir=%s github_user=%s poll_interval=%s max_concurrent_tasks=%d\n",
			cfg.DataDir, cfg.GitHubUser, cfg.PollInterval.D(), cfg.MaxConcurrentTasks)
		fmt.Print(y)
		return nil
	}
	return fmt.Errorf("unknown config subcommand %q", args[0])
}

// ---- shared setup ----

type env struct {
	cfg    *config.Config
	client *gh.Client
	token  string
	st     *store.Store // nil if read-only and no state yet
	unlock func()

	// hold says why a PR must wait for others; nil means never (see loadGraph).
	hold  func(model.PR) (why string, dependency bool)
	snaps map[string]model.Repo // fetched by loadGraph, each used once
}

// loadGraph makes evaluate hold PRs according to the daemon's saved
// dependency graph. It snapshots every repo to see which PRs are still open.
func (e *env) loadGraph(ctx context.Context) (*depgraph.Graph, error) {
	b, err := e.st.Graph()
	if err != nil {
		return nil, err
	}
	g, err := depgraph.Decode(b)
	if err != nil {
		return nil, err
	}
	open, unknown := map[string]bool{}, map[string]bool{}
	e.snaps = map[string]model.Repo{}
	for _, r := range e.cfg.Repos {
		snap, _, err := e.client.Snapshot(ctx, r.Owner, r.Name)
		if err != nil {
			unknown[r.FullName()] = true // evaluate reports the error
			continue
		}
		e.snaps[r.FullName()] = snap
		for _, pr := range snap.PRs {
			open[depgraph.Key(pr)] = true
		}
	}
	e.hold = func(pr model.PR) (string, bool) {
		return g.Hold(depgraph.Key(pr), func(k string) bool {
			repo, _, _ := strings.Cut(k, "#")
			return open[k] || unknown[repo]
		})
	}
	return g, nil
}

// setupRW is setup plus the data-dir lock and a writable store.
func setupRW(ctx context.Context, cfgPath string) (*env, error) {
	e, err := setup(ctx, cfgPath)
	if err != nil {
		return nil, err
	}
	if e.st != nil {
		e.st.Close()
		e.st = nil
	}
	if err := os.MkdirAll(e.cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	if e.unlock, err = lockDataDir(e.cfg.DataDir); err != nil {
		return nil, err
	}
	if e.st, err = store.Open(filepath.Join(e.cfg.DataDir, "state.db")); err != nil {
		e.unlock()
		return nil, err
	}
	return e, nil
}

func lockDataDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, "codebot.lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another codebot is using %s (lock held)", dir)
	}
	f.Truncate(0)
	fmt.Fprintf(f, "pid %d on %s\n", os.Getpid(), hostname())
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}

func setup(ctx context.Context, cfgPath string) (*env, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, err
	}
	tok, err := gh.TokenFromGH(ctx, cfg.GitHubUser)
	if err != nil {
		return nil, err
	}
	client := gh.New(tok)
	who, err := client.Viewer(ctx)
	if err != nil {
		return nil, fmt.Errorf("checking GitHub auth: %w", err)
	}
	if !strings.EqualFold(who, cfg.GitHubUser) {
		return nil, fmt.Errorf("token belongs to %s, config says github_user: %s", who, cfg.GitHubUser)
	}
	st, err := store.OpenReadOnly(filepath.Join(cfg.DataDir, "state.db"))
	if err != nil {
		return nil, err
	}
	return &env{cfg: cfg, client: client, token: tok, st: st}, nil
}

func (e *env) close() {
	if e.st != nil {
		e.st.Close()
	}
	if e.unlock != nil {
		e.unlock()
	}
}

type evaluated struct {
	pr  model.PR
	in  reconcile.Input
	dec reconcile.Decision
}

// evaluate snapshots a repo and runs the reconciler on each PR without
// changing anything.
func (e *env) evaluate(ctx context.Context, r config.Repo, only int) (model.Repo, []evaluated, error) {
	snap, ok := e.snaps[r.FullName()]
	delete(e.snaps, r.FullName())
	if !ok {
		var err error
		if snap, _, err = e.client.Snapshot(ctx, r.Owner, r.Name); err != nil {
			return snap, nil, err
		}
	}
	var out []evaluated
	for _, pr := range snap.PRs {
		if only != 0 && pr.Number != only {
			continue
		}
		st, err := e.st.PR(r.FullName(), pr.Number)
		if err != nil {
			return snap, nil, err
		}
		threads, err := e.st.Threads(r.FullName(), pr.Number)
		if err != nil {
			return snap, nil, err
		}
		running, err := e.st.RunningTask(r.FullName(), pr.Number)
		if err != nil {
			return snap, nil, err
		}
		in := reconcile.Input{
			PR: pr, State: st, Threads: threads, Policy: r.Policy,
			BotUser: e.cfg.GitHubUser, Perm: snap.Permission, Running: running,
		}
		if e.hold != nil {
			in.Held, in.Dependency = e.hold(pr)
		}
		out = append(out, evaluated{pr: pr, in: in, dec: reconcile.Decide(in)})
	}
	return snap, out, nil
}

// ---- status ----

func cmdStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := configFlag(fs)
	repoFilter := fs.String("repo", "", "only this owner/name")
	fs.Parse(args)

	e, err := setup(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer e.close()

	fmt.Printf("github_user: %s   data_dir: %s", e.cfg.GitHubUser, e.cfg.DataDir)
	if e.st == nil {
		fmt.Print("   (no state yet)")
	}
	fmt.Println()
	g, err := e.loadGraph(ctx)
	if err != nil {
		return err
	}
	if g != nil {
		fmt.Printf("dependency graph: %d PR(s), as of %s\n", len(g.Nodes), g.AsOf.Format(time.DateTime))
	}

	for _, r := range e.cfg.Repos {
		if *repoFilter != "" && !strings.EqualFold(*repoFilter, r.FullName()) {
			continue
		}
		snap, evs, err := e.evaluate(ctx, r, 0)
		if err != nil {
			fmt.Printf("\n%s  ERROR: %v\n", r.FullName(), err)
			continue
		}
		fmt.Printf("\n%s — permission %s%s — %d open PR(s)\n", r.FullName(), snap.Permission, permNote(snap.Permission), len(evs))
		if len(evs) == 0 {
			continue
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  PR\tHEAD\tMERGE\tCHECKS\tTHREADS\tLABELS\tNEXT\tWHY")
		for _, ev := range evs {
			pr := ev.pr
			num := "#" + strconv.Itoa(pr.Number)
			if pr.IsDraft {
				num += " (draft)"
			}
			fmt.Fprintf(tw, "  %s\t%.8s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				num, pr.Head.OID, strings.ToLower(string(pr.Mergeable)), checkSummary(pr.Checks),
				threadSummary(pr.Threads), strings.Join(pr.Labels, ","), ev.dec.Action, ev.dec.Reason)
		}
		tw.Flush()
	}

	tasks, err := e.st.RecentTasks(10)
	if err != nil {
		return err
	}
	if len(tasks) > 0 {
		fmt.Println("\nRecent tasks:")
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, t := range tasks {
			if t.Kind == config.TaskGraph {
				t.Repo = "(all repos)"
			}
			fmt.Fprintf(tw, "  %d\t%s#%d\t%s\t%s\t%s\t%.8s\n", t.ID, t.Repo, t.Number, t.Kind, t.Status,
				t.StartedAt.Format(time.DateTime), t.HeadSHA)
		}
		tw.Flush()
	}
	return nil
}

func permNote(p model.Permission) string {
	switch {
	case p.CanPush():
		return ""
	case p.CanLabel():
		return " (review + labels only; cannot push)"
	default:
		return " (REVIEW-ONLY: cannot label or push)"
	}
}

func checkSummary(cs []model.Check) string {
	var ok, fail, pend int
	for _, c := range cs {
		switch c.State {
		case model.CheckSuccess, model.CheckNeutral:
			ok++
		case model.CheckFailure:
			fail++
		case model.CheckPending:
			pend++
		}
	}
	if len(cs) == 0 {
		return "none"
	}
	s := fmt.Sprintf("%d✓", ok)
	if fail > 0 {
		s += fmt.Sprintf(" %d✗", fail)
	}
	if pend > 0 {
		s += fmt.Sprintf(" %d…", pend)
	}
	return s
}

func threadSummary(ts []model.Thread) string {
	open := 0
	for _, t := range ts {
		if !t.IsResolved {
			open++
		}
	}
	return fmt.Sprintf("%d/%d open", open, len(ts))
}

// ---- once ----

func cmdOnce(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("once", flag.ExitOnError)
	cfgPath := configFlag(fs)
	dry := fs.Bool("dry-run", false, "print decisions; run and change nothing")
	noPost := fs.Bool("no-post", false, "run codex tasks but post nothing and change nothing on GitHub")
	prRef := fs.String("pr", "", "only this PR, as owner/name#N")
	fs.Parse(args)

	var onlyRepo string
	var onlyNum int
	if *prRef != "" {
		repo, num, ok := strings.Cut(*prRef, "#")
		n, err := strconv.Atoi(num)
		if !ok || err != nil {
			return fmt.Errorf("-pr must look like owner/name#123")
		}
		onlyRepo, onlyNum = repo, n
	}
	if onlyRepo != "" {
		if _, ok := mustLoad(*cfgPath).Repo(onlyRepo); !ok {
			return fmt.Errorf("repo %s not in config", onlyRepo)
		}
	}

	var e *env
	var err error
	if *dry {
		e, err = setup(ctx, *cfgPath)
	} else {
		e, err = setupRW(ctx, *cfgPath)
	}
	if err != nil {
		return err
	}
	defer e.close()
	if onlyRepo == "" {
		if _, err := e.loadGraph(ctx); err != nil {
			return err
		}
	}

	var w *worker.Worker
	if !*dry {
		if w, err = e.newWorker(ctx, newLogger(e.cfg.LogLevel, os.Stderr)); err != nil {
			return err
		}
	}

	var failures []string
	ranTask := false
	pass := func(settle bool) error {
		for _, r := range e.cfg.Repos {
			if onlyRepo != "" && !strings.EqualFold(onlyRepo, r.FullName()) {
				continue
			}
			snap, evs, err := e.evaluate(ctx, r, onlyNum)
			if err != nil {
				return err
			}
			if !settle {
				fmt.Printf("== %s (permission %s%s)\n", r.FullName(), snap.Permission, permNote(snap.Permission))
				if onlyNum != 0 && len(evs) == 0 {
					fmt.Printf("   #%d is not an open PR\n", onlyNum)
				}
			}
			for _, ev := range evs {
				if !settle {
					printDecision(ev)
				}
				if *dry {
					continue
				}
				if ev.dec.Action.IsTask() && worker.Implemented(ev.dec.Action) {
					ranTask = true
				}
				opt := worker.ActOptions{NoPost: *noPost, NoTasks: settle}
				if err := w.Act(ctx, r, snap.Permission, ev.in, ev.dec, opt); err != nil {
					failures = append(failures, err.Error())
					fmt.Fprintf(os.Stderr, "   ERROR: %v\n", err)
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		return nil
	}
	if err := pass(false); err != nil {
		return err
	}
	if ranTask && !*dry && !*noPost {
		// Bring labels and state up to date with what the tasks did.
		if err := pass(true); err != nil {
			return err
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("%d PR(s) failed", len(failures))
	}
	return nil
}

func mustLoad(path string) *config.Config {
	cfg, err := config.Load(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "codebot:", err)
		os.Exit(1)
	}
	return cfg
}

func newLogger(level string, out io.Writer) *slog.Logger {
	var l slog.Level
	l.UnmarshalText([]byte(level))
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: l}))
}

// newWorker does startup cleanup (stale tasks, leftover worktrees) and
// returns a worker. Requires setupRW.
func (e *env) newWorker(ctx context.Context, log *slog.Logger) (*worker.Worker, error) {
	if n, err := e.st.AbortRunning("aborted: codebot restarted"); err != nil {
		return nil, err
	} else if n > 0 {
		log.Info("marked stale running tasks aborted", "count", n)
	}
	ws := gitws.New(e.cfg.DataDir, e.token)
	ws.PruneAll(ctx)
	return &worker.Worker{Cfg: e.cfg, GH: e.client, WS: ws, Store: e.st, Log: log, BotUser: e.cfg.GitHubUser}, nil
}

// ---- run ----

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := configFlag(fs)
	fs.Parse(args)

	e, err := setupRW(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer e.close()
	logDir := filepath.Join(e.cfg.DataDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return err
	}
	lf, err := os.OpenFile(filepath.Join(logDir, "codebot.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()
	log := newLogger(e.cfg.LogLevel, io.MultiWriter(os.Stderr, lf))
	w, err := e.newWorker(ctx, log)
	if err != nil {
		return err
	}
	return daemon.New(e.cfg, w, e.st, e.client, log).Run(ctx)
}

func printDecision(ev evaluated) {
	pr, d := ev.pr, ev.dec
	fmt.Printf("\n#%d %s\n   %s\n", pr.Number, pr.Title, pr.URL)
	fmt.Printf("   head %.8s  base %s  mergeable %s  draft %v  fork %v\n",
		pr.Head.OID, pr.BaseRef, pr.Mergeable, pr.IsDraft, pr.IsCrossRepo)
	fmt.Printf("   checks %s  threads %s  labels [%s]\n",
		checkSummary(pr.Checks), threadSummary(pr.Threads), strings.Join(pr.Labels, ", "))
	fmt.Printf("   → %s: %s\n", d.Action, d.Reason)
	for _, t := range d.Threads {
		c := t.First()
		fmt.Printf("     thread %s:%d by %s: %s\n", t.Path, t.Line, c.Author, firstLine(c.Body))
	}
	for _, c := range d.FailedChecks {
		fmt.Printf("     failed: %s (%s) %s\n", c.Name, c.Conclusion, c.DetailsURL)
	}
	if !d.Labels.Empty() {
		fmt.Printf("     labels: +%v -%v\n", d.Labels.Add, d.Labels.Remove)
	}
	if d.StateChanged {
		fmt.Printf("     state: %+v\n", d.State)
	}
	if d.ClearThreads {
		fmt.Println("     would forget thread records")
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 100 {
		s = s[:100] + "…"
	}
	return s
}
