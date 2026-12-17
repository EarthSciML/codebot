// Package daemon is codebot's long-running poll loop.
//
// Each pass snapshots every repo, runs the reconciler on every open PR, and
// acts: label/approve/stuck changes happen inline; tasks start in goroutines
// up to max_concurrent_tasks. A PR whose task can't start for lack of a slot
// still gets its labels updated (so it shows as queued). When a task finishes
// the daemon runs another pass right away instead of waiting for the timer.
package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ctessum/codebot/internal/config"
	"github.com/ctessum/codebot/internal/gh"
	"github.com/ctessum/codebot/internal/model"
	"github.com/ctessum/codebot/internal/reconcile"
	"github.com/ctessum/codebot/internal/store"
	"github.com/ctessum/codebot/internal/worker"
)

// Daemon holds the loop's state.
type Daemon struct {
	CfgPath string
	W       *worker.Worker
	Store   *store.Store
	GH      *gh.Client
	Log     *slog.Logger

	mu     sync.Mutex
	cfg    *config.Config
	busy   map[string]string    // "owner/name#N" -> running task kind
	queued map[string]time.Time // PRs waiting for a slot -> since when
	sem    chan struct{}
	// draining (SIGUSR1): start no new tasks; exit once running ones finish.
	draining atomic.Bool
	wg       sync.WaitGroup
	kick     chan struct{}
	ci       map[string]*ciScan // repo -> CI speed check state (guarded by mu)

	// pauseUntil holds off polling, even when kicked, while the GraphQL
	// budget is used up. Only the Run goroutine touches it.
	pauseUntil time.Time
}

// ciScan tracks one repo's periodic CI speed check: a scan of recently
// completed jobs, then one ci-speed task per slow workflow. The window is
// recorded as checked once every task has run, so a restart rescans it
// (workflows that got a PR are skipped as already handled).
type ciScan struct {
	scanning bool
	until    time.Time // end of the window being handled
	pending  []*ciJob  // slow workflows whose task hasn't finished
	running  int
	aborted  bool // a task was killed by shutdown: don't mark the window checked
	failedAt time.Time
}

type ciJob struct {
	sw      worker.SlowWorkflow
	since   time.Time
	started bool
}

// New returns a daemon for cfg.
func New(cfg *config.Config, w *worker.Worker, st *store.Store, client *gh.Client, log *slog.Logger) *Daemon {
	client.ThreadMaxAge = cfg.ThreadRefresh.D()
	return &Daemon{
		CfgPath: cfg.Path, W: w, Store: st, GH: client, Log: log, cfg: cfg,
		busy:   map[string]string{},
		queued: map[string]time.Time{},
		sem:    make(chan struct{}, cfg.MaxConcurrentTasks),
		kick:   make(chan struct{}, 1),
		ci:     map[string]*ciScan{},
	}
}

func (d *Daemon) config() *config.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg
}

// Run polls until ctx is cancelled, then waits (up to shutdown_grace) for
// running tasks, which see the same cancellation and abort.
func (d *Daemon) Run(ctx context.Context) error {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	defer signal.Stop(usr1)

	cfg := d.config()
	d.Log.Info("codebot started", "repos", len(cfg.Repos), "poll", cfg.PollInterval.D(),
		"max_tasks", cfg.MaxConcurrentTasks, "pid", os.Getpid())
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return d.shutdown()
		case <-hup:
			d.reload()
			continue
		case <-usr1:
			d.draining.Store(true)
			d.Log.Info("draining: no new tasks; will exit when running tasks finish")
		case <-d.kick:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		if d.draining.Load() && d.idle() {
			d.Log.Info("drained; exiting")
			return nil
		}
		timer.Reset(d.pass(ctx))
	}
}

func (d *Daemon) idle() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.busy) == 0
}

func (d *Daemon) shutdown() error {
	grace := d.config().ShutdownGrace.D()
	d.Log.Info("shutting down; waiting for running tasks to stop", "grace", grace)
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
		d.Log.Info("all tasks stopped")
	case <-time.After(grace):
		d.Log.Warn("tasks still running after grace period; exiting anyway (they are marked aborted at next start)")
	}
	return nil
}

// reload re-reads the config file (SIGHUP). Policies and the repo list take
// effect on the next pass; daemon-level settings need a restart.
func (d *Daemon) reload() {
	cfg, err := config.Load(d.CfgPath)
	if err != nil {
		d.Log.Error("config reload failed; keeping the old config", "err", err)
		return
	}
	old := d.config()
	if cfg.DataDir != old.DataDir || cfg.GitHubUser != old.GitHubUser || cfg.MaxConcurrentTasks != old.MaxConcurrentTasks {
		d.Log.Warn("data_dir, github_user and max_concurrent_tasks changes need a restart; ignoring them")
		cfg.DataDir, cfg.GitHubUser, cfg.MaxConcurrentTasks = old.DataDir, old.GitHubUser, old.MaxConcurrentTasks
	}
	d.mu.Lock()
	d.cfg = cfg
	d.mu.Unlock()
	d.W.Cfg = cfg
	d.GH.ThreadMaxAge = cfg.ThreadRefresh.D()
	d.Log.Info("config reloaded", "repos", len(cfg.Repos))
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// candidate is a PR whose next action is a task that isn't running.
type candidate struct {
	key     string
	repo    config.Repo
	perm    model.Permission
	in      reconcile.Input
	dec     reconcile.Decision
	since   time.Time // when it was first seen waiting for a slot
	lastRun time.Time // when its last task finished (zero: never)
	ci      *ciJob    // set for a ci-speed task instead of a PR task
}

// pass reconciles every PR once and returns how long to wait before the next.
// Non-task actions happen inline. Task candidates from all repos are then
// started oldest-waiting first, so no repo or PR can hog the slots.
func (d *Daemon) pass(ctx context.Context) time.Duration {
	cfg := d.config()
	if until := time.Until(d.pauseUntil); until > 0 {
		return until
	}
	wait := cfg.PollInterval.D()
	var cands []candidate
	cost, remaining, resetAt := 0, -1, ""
	for _, repo := range cfg.Repos {
		if ctx.Err() != nil {
			return wait
		}
		snap, rl, err := d.GH.Snapshot(ctx, repo.Owner, repo.Name)
		cost += rl.Cost
		if rl.ResetAt != "" {
			remaining, resetAt = rl.Remaining, rl.ResetAt
		}
		if gh.IsRateLimited(err) {
			// Retrying won't help until the window resets.
			reset := time.Now().Add(5 * time.Minute)
			if _, r, rerr := d.GH.GraphQLRateLimit(ctx); rerr == nil && r.After(time.Now()) {
				reset = r
			}
			d.pauseUntil = reset.Add(5 * time.Second)
			d.Log.Warn("GitHub GraphQL rate limit used up; pausing until it resets",
				"repo", repo.FullName(), "resume_at", d.pauseUntil.Format(time.TimeOnly))
			return time.Until(d.pauseUntil)
		}
		if err != nil {
			d.Log.Error("snapshot failed", "repo", repo.FullName(), "err", err)
			continue
		}
		for _, pr := range snap.PRs {
			c, err := d.evaluate(ctx, repo, snap.Permission, pr)
			if err != nil {
				d.Log.Error("acting on PR", "pr", key(repo, pr.Number), "err", err)
			} else if c != nil {
				cands = append(cands, *c)
			}
		}
	}
	if reset, err := time.Parse(time.RFC3339, resetAt); err == nil && remaining >= 0 {
		paced, pause := paceWait(wait, cost, remaining, time.Until(reset), cfg.GraphQLReserve)
		if pause {
			d.pauseUntil = time.Now().Add(paced)
		}
		if paced > wait {
			d.Log.Warn("GitHub GraphQL budget low; slowing down", "remaining", remaining, "pass_cost", cost,
				"reserve", cfg.GraphQLReserve, "next_pass_in", paced.Round(time.Second))
			wait = paced
		}
	}

	cands = append(cands, d.ciSpeedCandidates(ctx, cfg)...)

	// Forget queue positions of PRs that no longer want a task.
	d.mu.Lock()
	want := map[string]bool{}
	for _, c := range cands {
		want[c.key] = true
	}
	for k := range d.queued {
		if !want[k] {
			delete(d.queued, k)
		}
	}
	d.mu.Unlock()

	sortCandidates(cands)
	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		if err := d.startOrQueue(ctx, c); err != nil {
			d.Log.Error("acting on PR", "pr", c.key, "err", err)
		}
	}
	return wait
}

// paceWait spreads the GraphQL points left in this window, minus reserve,
// over the time until it resets, assuming each pass costs about cost. It
// returns the wait before the next pass (never less than poll), and pause
// when not even one more pass fits, so the wait lasts until the reset.
func paceWait(poll time.Duration, cost, remaining int, untilReset time.Duration, reserve int) (time.Duration, bool) {
	if cost <= 0 || untilReset <= 0 {
		return poll, false
	}
	usable := remaining - reserve
	if usable < cost {
		return untilReset + 5*time.Second, true
	}
	if spread := untilReset / time.Duration(usable/cost); spread > poll {
		return spread, false
	}
	return poll, false
}

// sortCandidates orders by time waiting, then by time since the PR last had
// a task (never-touched PRs first).
func sortCandidates(cs []candidate) {
	sort.SliceStable(cs, func(i, j int) bool {
		if !cs[i].since.Equal(cs[j].since) {
			return cs[i].since.Before(cs[j].since)
		}
		return cs[i].lastRun.Before(cs[j].lastRun)
	})
}

func key(repo config.Repo, n int) string { return fmt.Sprintf("%s#%d", repo.FullName(), n) }

// evaluate decides for one PR, acts on non-task decisions, and returns a
// candidate if the PR is waiting to start a task.
func (d *Daemon) evaluate(ctx context.Context, repo config.Repo, perm model.Permission, pr model.PR) (*candidate, error) {
	k := key(repo, pr.Number)
	st, err := d.Store.PR(repo.FullName(), pr.Number)
	if err != nil {
		return nil, err
	}
	threads, err := d.Store.Threads(repo.FullName(), pr.Number)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	running := d.busy[k]
	d.mu.Unlock()
	in := reconcile.Input{
		PR: pr, State: st, Threads: threads, Policy: repo.Policy,
		BotUser: d.W.BotUser, Perm: perm, Running: running,
	}
	dec := reconcile.Decide(in)
	if !dec.Action.IsTask() {
		return nil, d.W.Act(ctx, repo, perm, in, dec, worker.ActOptions{})
	}
	if last, err := d.Store.LastFailure(repo.FullName(), pr.Number, string(dec.Action)); err != nil {
		return nil, err
	} else if !last.IsZero() && time.Since(last) < repo.Policy.Limits.RetryBackoff.D() {
		// Failed recently: back off before retrying.
		return nil, d.W.Act(ctx, repo, perm, in, dec, worker.ActOptions{NoTasks: true})
	}
	lastRun, err := d.Store.LastTaskFinished(repo.FullName(), pr.Number)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	since, ok := d.queued[k]
	if !ok {
		since = time.Now()
		d.queued[k] = since
	}
	d.mu.Unlock()
	return &candidate{key: k, repo: repo, perm: perm, in: in, dec: dec, since: since, lastRun: lastRun}, nil
}

// startOrQueue starts a candidate's task if a slot is free (and the daemon
// isn't draining); otherwise it only updates labels so the PR shows as queued.
func (d *Daemon) startOrQueue(ctx context.Context, c candidate) error {
	acquired := false
	if !d.draining.Load() {
		select {
		case d.sem <- struct{}{}:
			acquired = true
		default:
		}
	}
	if c.ci != nil {
		if acquired {
			d.startCISpeed(ctx, c)
		}
		return nil
	}
	if !acquired {
		return d.W.Act(ctx, c.repo, c.perm, c.in, c.dec, worker.ActOptions{NoTasks: true})
	}
	d.mu.Lock()
	d.busy[c.key] = string(c.dec.Action)
	delete(d.queued, c.key)
	d.mu.Unlock()
	d.Log.Info("starting task", "pr", c.key, "task", c.dec.Action, "reason", c.dec.Reason,
		"waited", time.Since(c.since).Round(time.Second))
	d.wg.Add(1)
	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.busy, c.key)
			idle := len(d.busy) == 0
			d.mu.Unlock()
			<-d.sem
			d.GH.ForgetThreads(c.repo.FullName(), c.in.PR.Number) // the task may have replied to or resolved threads
			d.wg.Done()
			if idle && d.draining.Load() {
				d.Log.Info("drained: no tasks running")
			}
			select { // re-poll soon to pick up the result
			case d.kick <- struct{}{}:
			default:
			}
		}()
		if err := d.W.Act(ctx, c.repo, c.perm, c.in, c.dec, worker.ActOptions{}); err != nil {
			d.Log.Error("task ended with error", "pr", c.key, "task", c.dec.Action, "err", err)
		}
	}()
	return nil
}

// ciSpeedCandidates starts any due CI speed scans (in the background) and
// returns the slow workflows waiting for a task slot.
func (d *Daemon) ciSpeedCandidates(ctx context.Context, cfg *config.Config) []candidate {
	var out []candidate
	for _, repo := range cfg.Repos {
		pol := repo.Policy.CISpeed
		if !pol.Enabled {
			continue
		}
		name := repo.FullName()
		d.mu.Lock()
		sc := d.ci[name]
		if sc == nil {
			sc = &ciScan{}
			d.ci[name] = sc
		}
		idle := !sc.scanning && len(sc.pending) == 0 && sc.running == 0
		backoff := time.Since(sc.failedAt) < repo.Policy.Limits.RetryBackoff.D()
		for _, j := range sc.pending {
			if !j.started {
				out = append(out, candidate{key: name + " ci-speed " + j.sw.Path, repo: repo, ci: j, since: j.since})
			}
		}
		d.mu.Unlock()
		if !idle || backoff || d.draining.Load() {
			continue
		}
		checked, err := d.Store.CISpeedCheckedUntil(name)
		if err != nil {
			d.Log.Error("ci-speed: reading last check", "repo", name, "err", err)
			continue
		}
		now := time.Now()
		if !checked.IsZero() && now.Before(checked.Add(pol.Interval.D())) {
			continue
		}
		since := checked
		if since.IsZero() {
			since = now.Add(-pol.Interval.D())
		}
		d.startCIScan(ctx, repo, sc, since, now)
	}
	return out
}

// startCIScan looks for slow jobs in [since, until) in the background.
func (d *Daemon) startCIScan(ctx context.Context, repo config.Repo, sc *ciScan, since, until time.Time) {
	name := repo.FullName()
	busyKey := name + " ci-speed-scan"
	d.mu.Lock()
	sc.scanning, sc.until, sc.aborted = true, until, false
	d.busy[busyKey] = "ci-speed-scan"
	d.mu.Unlock()
	d.Log.Info("ci-speed: checking CI jobs", "repo", name, "since", since.Round(time.Second), "until", until.Round(time.Second))
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		slow, err := d.W.FindSlowWorkflows(ctx, repo, since, until)
		d.mu.Lock()
		sc.scanning = false
		delete(d.busy, busyKey)
		switch {
		case err != nil:
			sc.failedAt = time.Now()
		case len(slow) > 0:
			for _, sw := range slow {
				sc.pending = append(sc.pending, &ciJob{sw: sw, since: time.Now()})
			}
		}
		d.mu.Unlock()
		switch {
		case err != nil:
			d.Log.Error("ci-speed: scan failed; will retry", "repo", name, "err", err)
		case len(slow) == 0:
			d.Log.Info("ci-speed: no slow workflows", "repo", name)
			if err := d.Store.SetCISpeedCheckedUntil(name, until); err != nil {
				d.Log.Error("ci-speed: recording check", "repo", name, "err", err)
			}
		default:
			for _, sw := range slow {
				d.Log.Info("ci-speed: slow workflow", "repo", name, "workflow", sw.Path,
					"slow_jobs", len(sw.Slow), "slowest", sw.Slow[0].Duration().Round(time.Second))
			}
		}
		select {
		case d.kick <- struct{}{}:
		default:
		}
	}()
}

// startCISpeed runs a ci-speed task in the slot the caller acquired.
func (d *Daemon) startCISpeed(ctx context.Context, c candidate) {
	name := c.repo.FullName()
	d.mu.Lock()
	sc := d.ci[name]
	c.ci.started = true
	sc.running++
	d.busy[c.key] = "ci-speed"
	d.mu.Unlock()
	d.Log.Info("starting task", "repo", name, "task", "ci-speed", "workflow", c.ci.sw.Path,
		"waited", time.Since(c.since).Round(time.Second))
	d.wg.Add(1)
	go func() {
		res, err := d.W.CISpeed(ctx, c.repo, c.ci.sw, true)
		d.mu.Lock()
		delete(d.busy, c.key)
		sc.running--
		for i, j := range sc.pending {
			if j == c.ci {
				sc.pending = append(sc.pending[:i], sc.pending[i+1:]...)
				break
			}
		}
		if ctx.Err() != nil {
			sc.aborted = true
		}
		done := len(sc.pending) == 0 && sc.running == 0
		aborted, until := sc.aborted, sc.until
		d.mu.Unlock()
		<-d.sem
		d.wg.Done()
		switch {
		case err != nil:
			d.Log.Error("ci-speed task ended with error", "repo", name, "workflow", c.ci.sw.Path, "err", err)
		default:
			d.Log.Info("ci-speed task done", "repo", name, "workflow", c.ci.sw.Path, "status", res.Status,
				"pr", res.PRURL, "summary", res.Summary)
		}
		if done && !aborted {
			if err := d.Store.SetCISpeedCheckedUntil(name, until); err != nil {
				d.Log.Error("ci-speed: recording check", "repo", name, "err", err)
			}
		}
		select {
		case d.kick <- struct{}{}:
		default:
		}
	}()
}
