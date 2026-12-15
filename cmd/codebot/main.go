// Command codebot shepherds GitHub pull requests using codex. See DESIGN.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gh"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/reconcile"
	"github.com/ctessum/codebot/internal/store"
)

const usage = `codebot — shepherd GitHub PRs with codex

Usage:
  codebot status       [-config FILE] [-repo owner/name]
  codebot once         [-config FILE] -dry-run [-pr owner/name#N]
  codebot config check [-config FILE]
  codebot config show  [-config FILE] [owner/name]

The config file defaults to $CODEBOT_CONFIG, then ./codebot.yaml.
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
	st     *store.Store // read-only; nil if no state yet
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
	return &env{cfg: cfg, client: client, st: st}, nil
}

func (e *env) close() {
	if e.st != nil {
		e.st.Close()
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
	snap, _, err := e.client.Snapshot(ctx, r.Owner, r.Name)
	if err != nil {
		return snap, nil, err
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
		in := reconcile.Input{
			PR: pr, State: st, Threads: threads, Policy: r.Policy,
			BotUser: e.cfg.GitHubUser, Perm: snap.Permission,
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
	dry := fs.Bool("dry-run", false, "print decisions without acting (required for now)")
	prRef := fs.String("pr", "", "only this PR, as owner/name#N")
	fs.Parse(args)
	if !*dry {
		return errors.New("acting is not implemented yet; pass -dry-run")
	}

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

	e, err := setup(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer e.close()

	found := false
	for _, r := range e.cfg.Repos {
		if onlyRepo != "" && !strings.EqualFold(onlyRepo, r.FullName()) {
			continue
		}
		found = true
		snap, evs, err := e.evaluate(ctx, r, onlyNum)
		if err != nil {
			return err
		}
		fmt.Printf("== %s (permission %s%s)\n", r.FullName(), snap.Permission, permNote(snap.Permission))
		if onlyNum != 0 && len(evs) == 0 {
			fmt.Printf("   #%d is not an open PR\n", onlyNum)
		}
		for _, ev := range evs {
			printDecision(ev)
		}
	}
	if !found {
		return fmt.Errorf("repo %s not in config", onlyRepo)
	}
	return nil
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
