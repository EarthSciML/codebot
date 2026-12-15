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
	"sync"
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

	mu   sync.Mutex
	cfg  *config.Config
	busy map[string]string // "owner/name#N" -> running task kind
	sem  chan struct{}
	wg   sync.WaitGroup
	kick chan struct{}
}

// New returns a daemon for cfg.
func New(cfg *config.Config, w *worker.Worker, st *store.Store, client *gh.Client, log *slog.Logger) *Daemon {
	return &Daemon{
		CfgPath: cfg.Path, W: w, Store: st, GH: client, Log: log, cfg: cfg,
		busy: map[string]string{},
		sem:  make(chan struct{}, cfg.MaxConcurrentTasks),
		kick: make(chan struct{}, 1),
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
		case <-d.kick:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		wait := d.pass(ctx)
		timer.Reset(wait)
	}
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
	d.Log.Info("config reloaded", "repos", len(cfg.Repos))
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// pass reconciles every PR once and returns how long to wait before the next.
func (d *Daemon) pass(ctx context.Context) time.Duration {
	cfg := d.config()
	wait := cfg.PollInterval.D()
	for _, repo := range cfg.Repos {
		if ctx.Err() != nil {
			return wait
		}
		snap, rl, err := d.GH.Snapshot(ctx, repo.Owner, repo.Name)
		if err != nil {
			d.Log.Error("snapshot failed", "repo", repo.FullName(), "err", err)
			continue
		}
		for _, pr := range snap.PRs {
			if err := d.handle(ctx, repo, snap.Permission, pr); err != nil {
				d.Log.Error("acting on PR", "pr", key(repo, pr.Number), "err", err)
			}
		}
		if rl.Remaining > 0 && rl.Remaining < 200 {
			if reset, err := time.Parse(time.RFC3339, rl.ResetAt); err == nil && time.Until(reset) > wait {
				wait = time.Until(reset) + 5*time.Second
				d.Log.Warn("GitHub rate limit low; slowing down", "remaining", rl.Remaining, "next_pass_in", wait.Round(time.Second))
			}
		}
	}
	return wait
}

func key(repo config.Repo, n int) string { return fmt.Sprintf("%s#%d", repo.FullName(), n) }

func (d *Daemon) handle(ctx context.Context, repo config.Repo, perm model.Permission, pr model.PR) error {
	k := key(repo, pr.Number)
	st, err := d.Store.PR(repo.FullName(), pr.Number)
	if err != nil {
		return err
	}
	threads, err := d.Store.Threads(repo.FullName(), pr.Number)
	if err != nil {
		return err
	}
	d.mu.Lock()
	running := d.busy[k]
	d.mu.Unlock()
	in := reconcile.Input{
		PR: pr, State: st, Threads: threads, Policy: repo.Policy,
		BotUser: d.W.BotUser, Perm: perm, Running: running,
	}
	dec := reconcile.Decide(in)
	if dec.Action != reconcile.ActWait && dec.Action != reconcile.ActDone && dec.Action != reconcile.ActSkip {
		d.Log.Debug("decision", "pr", k, "action", dec.Action, "reason", dec.Reason)
	}
	if !dec.Action.IsTask() {
		return d.W.Act(ctx, repo, perm, in, dec, worker.ActOptions{})
	}

	if last, err := d.Store.LastFailure(repo.FullName(), pr.Number, string(dec.Action)); err != nil {
		return err
	} else if !last.IsZero() && time.Since(last) < repo.Policy.Limits.RetryBackoff.D() {
		// Failed recently: back off before retrying.
		return d.W.Act(ctx, repo, perm, in, dec, worker.ActOptions{NoTasks: true})
	}
	select {
	case d.sem <- struct{}{}:
	default:
		// No free slot: keep labels current (shows as queued); start later.
		return d.W.Act(ctx, repo, perm, in, dec, worker.ActOptions{NoTasks: true})
	}
	d.mu.Lock()
	d.busy[k] = string(dec.Action)
	d.mu.Unlock()
	d.Log.Info("starting task", "pr", k, "task", dec.Action, "reason", dec.Reason)
	d.wg.Add(1)
	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.busy, k)
			d.mu.Unlock()
			<-d.sem
			d.wg.Done()
			select { // re-poll soon to pick up the result
			case d.kick <- struct{}{}:
			default:
			}
		}()
		if err := d.W.Act(ctx, repo, perm, in, dec, worker.ActOptions{}); err != nil {
			d.Log.Error("task ended with error", "pr", k, "task", dec.Action, "err", err)
		}
	}()
	return nil
}
