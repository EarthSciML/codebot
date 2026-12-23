# codebot — design

A polling daemon that shepherds GitHub pull requests to a mergeable state using `codex`:
adversarial review → fix review findings → fix failing CI → fix merge conflicts → label
`bot approved`. It never merges.

**Principle:** every policy knob below (labels, caps, timeouts, scope rules, models,
prompts, which comment authors count, whether threads get resolved, …) lives in
`codebot.yaml` with a global default and an optional per-repo override. Nothing in
this table is hardcoded; the table lists the *default* values.

## Decisions (defaults)

| Topic | Decision |
|---|---|
| Repos | EarthSciML/{EarthSciAST, EarthSciIntegrator, EarthSciASTDiff, EarthSciIO} |
| Fork allowlist | Forks owned by `ctessum-claude` |
| Drafts | Processed like any other PR |
| Model | codex `gpt-6.3-astra`, reasoning effort `low` (codex's own defaults), for all tasks |
| Thread resolution | Bot resolves every thread it fixed, human-authored included |
| Trigger | Polling daemon (no public endpoint needed) |
| Host | This cluster: a Slurm job inside tmux; any node. Manual restart after walltime |
| Language | Go, single static binary |
| Identity | `ctessum-claude` (gh-authenticated); needs write access to each repo |
| PR scope | All non-fork PRs + PRs from an allowlist of forks |
| Fix scope | The bot's own findings + review comments from humans with write access |
| Re-review | Incremental (commits since last reviewed SHA), full PR as context; capped rounds |
| Blocking | **Every** finding must be fixed/resolved before approval |
| Conflicts | Proactively detected; resolved by merging base in; never force-push; abort on race |
| PR selection | Only PRs with no open antecedent in an agent-maintained dependency graph across all repos |
| Concurrency | Configurable, default 4 codex tasks; at most 1 per PR |
| Give-up | per-track stuck label (`bot review stuck`, `bot CI stuck`, `bot conflicts stuck`) + explanatory PR comment |

## Architecture

```
                 ┌────────────── codebot (one process) ──────────────┐
 GitHub API ◄──► │ poller ─► reconciler ─► task queue ─► workers (N) │
 (REST+GraphQL)  │              ▲                          │        │
                 │              └──────── SQLite state ◄───┘        │
                 └───────────────────────────────┬───────────────────┘
                                                 ▼
                          per-repo bare mirror + git worktree per task
                                                 ▼
                                  codex exec (sandboxed, no GH token)
```

* **Poller** (every `poll_interval`, default 90 s): for each repo, one GraphQL query lists
  open PRs with `updatedAt`, head SHA, base SHA, `mergeable`, labels and the check
  rollup for the head commit (1 point a page of 20). Review threads (`isResolved`, the
  opening comment and the last 20, with author and association) come from a second query
  per PR (2 points), made only when the PR's `updatedAt` changed, when its cached threads
  are older than `thread_refresh` (default 10 m; resolving a thread may not bump
  `updatedAt`), or after codebot ran a task on it.
* **GraphQL budget.** The account has 5,000 points an hour, shared with anything else using
  `github_user`. After each pass the daemon spreads the points left, minus
  `graphql_reserve` (default 500), over the time until the window resets, stretching the
  wait beyond `poll_interval` when needed. When GitHub refuses a query for rate limiting,
  polling pauses until the reset (read from the free `/rate_limit` endpoint), even when a
  finished task would normally trigger an immediate pass.
* **Reconciler**: a pure function `(PR snapshot, stored state) → next action`. It is
  level-triggered, not event-triggered, so a restart or a missed poll is harmless; it just
  recomputes. Labels are also *derived* from state every loop, so they self-heal.
* **Workers**: run one task each in a fresh worktree; the daemon, not codex, does every
  GitHub write and every `git push`.

### PR dependency graph

`internal/depgraph` + the `graph` codex task decide which PRs are worked on. When the open PRs changed
since the last graph (opened, closed, title/description/base/draft edited, a push without codebot's
trailer) or it is older than `graph_refresh`, the daemon runs the agent in the background, outside the
task slots. It gets an index of all open PRs with shared files, every description and diff, the
mirrors, and its previous graph, and returns each PR's direct antecedents (`explicit` or `implicit`,
with a reason). PRs from non-allowlisted forks and ignored authors are left out. The daemon drops edges to
unknown PRs and edges that would close a cycle, and saves the graph (`dep_graph` table).

A PR with an open antecedent, or not in the graph yet, is *held*: the reconciler turns any task, `run-ci`
or mark-stuck into a wait, but labels, bookkeeping and approval continue. Whether antecedents are open is
checked every pass, so a merge frees dependents without waiting for the agent; antecedents of a closed
PR carry over until the next graph. If the agent fails, the old graph stays in use and it is retried after
`limits.retry_backoff`; PRs not in it stay held.

### Per-PR action priority

Evaluated top to bottom each poll; first match wins. Nothing is scheduled for a PR that
already has a task running.

1. **Ineligible** (closed, fork not allowlisted, or draft when
   `process_drafts: false`) → skip.
2. **Head changed since `bot approved` was added** → remove `bot approved`.
3. **Merge conflict** (`mergeable == CONFLICTING`) → `resolve-conflicts` task.
   `mergeable == UNKNOWN` is GitHub still computing; re-check next poll.
4. **Unreviewed commits** (`head_sha != last_reviewed_sha`) → `review` task
   (label `bot reviewing` while it runs).
5. **Unresolved actionable threads** (bot's own, or human with write access) → `fix-review` task.
5b. **CI held back during review** (`ci.skip_during_review`: the head is a codebot commit marked
   `[skip ci]`, and the review is done or stuck) → `run-ci`: push an empty commit via the API
   (fast-forward only), recorded as reviewed.
6. **Failed checks on head** (completed with failure/timed_out/cancelled) → `fix-ci` task.
7. **Checks pending** → wait.
8. **Everything green, all threads resolved, head reviewed** → add `bot approved`.

**Labels.** `codebot waiting for dependency` is on while the PR has an open antecedent in the
dependency graph and no task is running on it. `bot reviewing` / `bot fixing` are on while that task runs *or* is the PR's
next step (queued behind the concurrency limit, or waiting for the next poll), so a PR
the bot is about to work on always shows it. `bot waiting for CI` is on when pending
checks are all that stand between the PR and approval.
`bot changes requested` is on whenever the PR has known outstanding work (unresolved
actionable threads, failing checks, or a conflict), whatever step is running, so a PR
waiting between tasks still shows its status. `bot approved` and the stuck labels are the
terminal states; both clear `bot changes requested`. The two status labels
(`changes_requested`, `waiting_for_ci`) and `waiting_for_dependency` are optional: an empty name disables them.

The order means each fix commit is itself reviewed (step 4) before more fixing, and CI is
only chased once review is settled (avoids fixing CI on code that's about to change).

### Proactive merge-conflict handling

* Every poll reads `mergeable` for every open eligible PR, not only ones with activity.
* The poller also tracks each base branch's head SHA; when it moves, all PRs on that base
  are flagged for a re-check (GitHub recomputes `mergeable` lazily after base changes).
* `resolve-conflicts` task: the daemon runs `git merge origin/<base>` in the worktree. If it
  is clean (GitHub was stale), push it. Otherwise codex resolves the conflict markers, builds and runs the
  affected tests, and the daemon commits the merge. The merge commit then goes through
  incremental review like any other commit; the review prompt is told it is a merge, so
  it focuses on the conflict resolution rather than re-reviewing the base branch's changes.
* Also used when a fix task's push is rejected because base moved and the PR conflicts.

## Tasks

All tasks run `codex exec` non-interactively in a worktree checked out at the PR head, with
`--output-schema` so results come back as validated JSON. Prompts live in `prompts/*.md`
(embedded in the binary, overridable per repo; a repo's own `AGENTS.md` is picked up by codex). `codex.instructions`
(per repo or per task) adds standing instructions to every session, passed as codex's
`developer_instructions`.

| Task | Sandbox | Codex output | Daemon then… |
|---|---|---|---|
| `review` | read-only | `findings[]`: path, line, severity, title, body | Posts one PR review (inline comments on diff lines, others in the body); event `REQUEST_CHANGES` if any findings, else `COMMENT`; sets `last_reviewed_sha` |
| `fix-review` | workspace-write + network | per thread: `fixed` / `declined` (+reason) / `needs_human`, reply text | Commits, pushes, replies to each thread, resolves threads it `fixed` (bot- and human-authored; governed by `resolve_fixed_threads`) |
| `fix-ci` | workspace-write + network | summary, `fixed` bool, reproduced-locally bool | Commits, pushes |
| `resolve-conflicts` | workspace-write + network | summary of resolution | Commits merge, pushes |
| `ci-speed` | workspace-write + network | `changed`/`no_change`, PR title, body, commit message | Commits, pushes a new `codebot/ci-speed/<workflow>-<time>` branch, opens a PR |

* **Review prompt:** "Conduct a static, adversarial review…": hunt for correctness bugs,
  security issues, race conditions, broken edge cases, and missing tests. Codex is told the
  incremental range `last_reviewed_sha..head` and is given the full PR diff for context.
* **CI input:** for GitHub Actions, each failing job's log via the REST API (last
  `ci.log_tail_lines` lines, written to `<task>/ci/*.log`); for other providers, the
  check run's title/summary/text and details URL.
* **CI outcomes:** codex fixes every failing check, including failures the PR didn't cause
  (e.g. a base branch broken by a new dependency release). It reports `fixed` (codebot commits and pushes), `infrastructure`
  (transient: runner, network, unexplained flakiness; codebot re-runs the failed jobs and comments), or `needs_human`
  (PR marked stuck with codex's explanation). Any code change is pushed regardless.
* **Conflicts:** codebot runs `git merge --no-ff` of the base; a clean merge is pushed
  directly, otherwise codex resolves the listed files (codebot verifies no conflict
  markers or unmerged paths remain, then commits the merge). If codex says the conflict
  needs a human decision, the PR is marked stuck.
* **Pushing:** a plain `git push origin HEAD:<branch>` (never `--force`). A non-fast-forward
  rejection means someone pushed meanwhile → discard work, mark task `aborted`, the next
  poll recomputes. The daemon also checks the head SHA right before pushing.
* **Commit metadata:** author `ctessum-claude`; trailer `Codebot-Task: <task-id>` so bot
  commits are identifiable.
* **Timeouts:** per-task wall clock (`limits.task_timeout`, default 2 h); codex is killed on timeout.
* **Build environment:** codex's `TMPDIR` is `<task>/tmp` on project storage (never the
  RAM-backed `/tmp`). Fix tasks may also write `codex.tasks.<kind>.writable_dirs`
  (package caches such as `~/.cargo`, `~/.julia`), which widens what codex can modify.
* **Commits:** codebot, not codex, runs `git add -A && git commit` (refusing files
  > 10 MB) as `github_user` with its GitHub noreply email unless `commit.author_*` is set.

### Daily CI speed check (`ci_speed`)

Every `ci_speed.interval` (24 h) per repo, codebot lists the Actions jobs that completed since its
last check and groups them by workflow. For each workflow with a job longer than
`max_job_duration` (30 min) and no open codebot CI-speed PR, it runs a `ci-speed` task on a checkout
of the default branch. Codex gets the job list with step timings, the full logs of the slowest
jobs, and the repo's PR history (descriptions and discussion of CI-related PRs, so it can learn
from earlier attempts). At most `max_workflows_per_check` (2) workflows get a task per check, slowest
first; the rest are picked up on later days. Workflows without a file in the repo (`dynamic/…`,
such as default CodeQL) are skipped. It is told to shorten slow tests to minimal reproducers, delete
low-information tests, or make code and caches faster, and never to split jobs. If it changed
anything, codebot pushes a branch and opens a PR, which it then reviews like any other. The scan
uses no task slot; each `ci-speed` task takes one. The window counts as checked once all its tasks
have run, so a restart mid-way rescans it. Task records use PR number 0.

## Loop guards → stuck labels

Being stuck is tracked separately for three kinds of work, each with its own label. A stuck
track stops only its own work; codebot keeps fixing the others (but never approves while any
track is stuck).

| Track | Label | Covers | Unstuck by |
|---|---|---|---|
| review | `bot review stuck` | reviews, review-thread fixes | human push, label removed, a maintainer answering the thread codebot asked about |
| CI | `bot CI stuck` | fix-ci | human push, label removed, all checks green |
| conflicts | `bot conflicts stuck` | resolve-conflicts | human push, label removed, PR mergeable again |

On stuck: add the track's label, post a comment saying why and how to restart, save the reason
(`prs.stuck_reason` / `stuck_ci_reason` / `stuck_conflicts_reason`). A human can also add a
stuck label to stop that kind of work.

**Review track.**
* Improvement: every review after the first since the last human push (round ≥ 2) returns an
  `improving` verdict. The reviewer gets codebot's earlier findings on the PR (round,
  severity, title, outcome) and the PR-wide lines added by codebot vs humans, and judges
  whether the review process has improved the PR overall. `not_improving` marks the review
  stuck, with the explanation. This replaces fixed round and line limits.
* `limits.max_rounds` (default 0 = off) and the growth cap `limits.max_bot_line_ratio`
  (default 0 = off) remain as optional backstops.
* `review.later_round_blocking_severities`: findings from rounds after the first (stored in
  each finding as `<!-- codebot:round=N -->`) block only if their severity is listed; the rest
  are advisory.
* Prompts push fixes to be minimal: decline findings that need implausible inputs, mark
  `needs_human` when the smallest fix is substantial, and self-review the diff for regressions.
* Threads codebot declined or flagged `needs_human` stay unresolved and mark the review stuck.
  Maintainer answers: when such a thread gets a reply from someone in
  `comments.act_on_author_associations`, or is resolved, codebot unsticks the review and runs
  fix-review with the reply in context. Codex can then fix it, mark it `accepted` (keep as is:
  codebot resolves the thread) or `deferred` (codebot opens a follow-up issue and resolves the
  thread). Both require a maintainer in the thread.

**CI during review.** With `ci.skip_during_review`, all codebot commits on PRs carry `[skip ci]`, so
Actions doesn't start a run that the next review round would cancel. GitHub then reports no
Actions checks for that head, so required checks show as expected, never as passed. Once the
review track has no work left or is stuck, step 5b starts CI with one empty commit, and CI
fixing proceeds as usual. Pushes by others still start CI. Caveat: a squash
merge with the default commit-list message would carry `[skip ci]` onto the base branch; a merge
commit (titled with the PR) or rebase merge doesn't.

With `ci.approval_environment`, a head with a check in state `WAITING` also counts as held, whoever
pushed it, and step 5b approves its waiting runs through the API. Repos whose PR workflows all wait for
that environment set `skip_during_review: false`: no `[skip ci]`, no empty commits, no squash-merge
caveat. The two work together, so a repo can switch at any time; a `[skip ci]` head left over from
before still gets its empty commit.

**CI track.** `max_ci_attempts` (default 3) per PR; also stuck if the same checks fail again
after a fix attempt (`stuck_on_repeated_ci_signature`), or codex says `needs_human`.

**Conflicts track.** `max_conflict_attempts` (default 2), or codex says the conflict needs a human.

**All tracks.** `max_task_failures` (default 2) consecutive errors of a task kind at the same
head stick that task's track. Unsticking resets the track's budget; a human push resets all of
them, forgets thread decisions, and makes earlier task failures stop counting.

## Safety

* **Prompt injection:** PR content from forks is attacker-controlled, so only allowlisted
  forks are processed, and human comments count only from authors with write access
  (`OWNER`/`MEMBER`/`COLLABORATOR`).
* **Codex is not handed a GitHub token:** `GH_TOKEN`/`GITHUB_TOKEN`/`SSH_AUTH_SOCK` are
  scrubbed from its env, `GH_CONFIG_DIR` points at an empty dir, `GIT_SSH_COMMAND=false`,
  and the worktree has no stored credentials (the daemon passes its token to git only via
  `GIT_CONFIG_*` env vars). Only the daemon pushes.
  **Residual risk:** codex runs as the same Unix user, and codex's sandbox allows reading
  the whole filesystem, so a deliberately malicious agent (e.g. via prompt
  injection in an allowlisted PR) could read `~/.config/gh/hosts.yml` or `~/.ssh` and, in
  network-enabled tasks, use them. Full isolation would need a separate Unix user or a
  container for codex; the fork allowlist is the main mitigation for now.
* Never merges, never force-pushes, never touches branches other than the PR head.

## State & restart (Slurm)

* Data dir on project storage (**not `/tmp`**, which is RAM-backed): `state.db`
  (SQLite via pure-Go `modernc.org/sqlite`), `mirrors/<owner>/<repo>.git`, `worktrees/`, `logs/`
  (one log + full codex transcript per task).
* SQLite tables: `prs` (repo, number, head/last_reviewed SHA, round, ci_attempts, stuck reason),
  `tasks` (id, pr, kind, status, started/finished, head SHA, result JSON).
* A file lock in the data dir prevents two daemons (e.g. two Slurm jobs) running at once.
* On SIGTERM (Slurm walltime): stop scheduling, kill codex children, mark running tasks
  `aborted`, exit. On startup: any `running` task → `aborted`, worktrees pruned. The
  level-triggered reconciler resumes everything from GitHub state on the first poll.

## Config (`codebot.yaml`)

Structure: top-level daemon settings, a `defaults:` policy block, and `repos:` entries whose
optional `overrides:` deep-merge over `defaults` (so e.g. one repo can use a different
model or round cap). Config is validated at startup (unknown keys are an error) and
re-read on SIGHUP. `codebot config show owner/repo` prints the effective merged policy.

```yaml
# ---- daemon (global only) ----
data_dir: /projects/illinois/eng/cee/ctessum/ctessum/codebot-data   # never /tmp
github_user: ctessum-claude          # token taken from `gh auth token --user <this>`
poll_interval: 90s                   # stretched automatically to fit the GraphQL budget
thread_refresh: 10m                  # refetch an unchanged PR's review threads this often
graphql_reserve: 500                 # GraphQL points/hour left for other users of github_user
max_concurrent_tasks: 4
graph_refresh: 6h                    # redo the PR dependency graph at least this often
shutdown_grace: 60s                  # time for codex children to exit on SIGTERM
log_level: info

# ---- policy (overridable per repo) ----
defaults:
  scope:
    process_drafts: true
    fork_owner_allowlist: [ctessum-claude]   # non-fork PRs always eligible
    base_branches: []                         # empty = any base branch
    skip_labels: ["bot skip"]                 # humans can opt a PR out
    ignore_authors: []                        # e.g. dependabot[bot]
  comments:
    act_on_author_associations: [OWNER, MEMBER, COLLABORATOR]
    act_on_bot_findings: true
    resolve_fixed_threads: true               # incl. human-authored threads
    reply_to_threads: true
  review:
    mode: incremental                         # incremental | full
    blocking_severities: [blocking, important, nit]   # = every finding blocks approval
    later_round_blocking_severities: [blocking, important, nit]  # rounds 2+ (default: same)
    post_event_with_findings: REQUEST_CHANGES  # or COMMENT
    max_inline_comments: 50
  ci:
    fix_failures: true
    skip_during_review: true                  # [skip ci] on codebot's commits; one CI run after review
    ignore_checks: []                         # check names never chased (regex)
    required_checks: []                       # empty = all reported checks must pass
    log_tail_lines: 400
  conflicts:
    proactive: true
    strategy: merge                           # merge only; no rebase/force-push
  limits:
    max_rounds: 0                             # optional backstop on review→fix cycles
    max_ci_attempts: 3
    stuck_on_repeated_ci_signature: true
    task_timeout: 45m
  codex:
    binary: codex
    model: gpt-6.3-astra                      # or "latest:sol" → newest *-sol in codex's model list
    reasoning_effort: low
    extra_args: []
    instructions: "do not store …"            # standing instructions, like an AGENTS.md; "" = none
    tasks:                                    # per-task overrides of the codex block
      review:            {sandbox: read-only}
      graph:             {sandbox: read-only}   # from defaults only
      fix-review:        {sandbox: workspace-write, network: true}
      fix-ci:            {sandbox: workspace-write, network: true}
      resolve-conflicts: {sandbox: workspace-write, network: true}
  prompts_dir: ""                             # empty = built-in prompts; else override files
  labels:
    reviewing: "bot reviewing"
    fixing:    "bot fixing"
    approved:  "bot approved"
    stuck_review:    "bot review stuck"
    stuck_ci:        "bot CI stuck"
    stuck_conflicts: "bot conflicts stuck"
    create_missing: true                      # create labels in the repo if absent
  commit:
    author_name: ctessum-claude
    author_email: ""                          # empty = GitHub noreply address of github_user
    trailer: "Codebot-Task"

repos:
  - name: EarthSciML/EarthSciAST
  - name: EarthSciML/EarthSciIntegrator
  - name: EarthSciML/EarthSciASTDiff
  - name: EarthSciML/EarthSciIO
  # - name: owner/other
  #   overrides:
  #     limits: {max_rounds: 5}
```

## CLI & code layout

```
codebot run    --config codebot.yaml        # daemon
codebot once   --config … --pr owner/repo#12 # one reconcile pass, for testing
codebot status                               # table of PRs, states, running tasks
codebot unstick owner/repo#12

cmd/codebot/          main, CLI
internal/config/      YAML + defaults
internal/gh/          GraphQL snapshot + cached thread queries, REST writes (reviews, labels, replies, resolve)
internal/store/       SQLite
internal/reconcile/   snapshot+state → action (pure, table-tested)
internal/worker/      task runners, concurrency semaphore, per-PR lock
internal/gitws/       mirrors, worktrees, merge, push
internal/codex/       `codex exec` wrapper, schemas, env scrubbing, timeouts
prompts/              review.md, fix-review.md, fix-ci.md, resolve-conflicts.md
```

## Build order

1. ✅ Config, store, GitHub snapshot + `codebot status` (read-only, verifies auth and the query).
2. ✅ Reconciler with table tests; `once -dry-run` prints the chosen action.
3. ✅ `review` task end-to-end (`once -no-post` runs codex without posting).
4. ✅ `fix-review`, `resolve-conflicts`, `fix-ci`.
5. ✅ Labels, stuck handling, graceful shutdown, `run` loop (`scripts/start-tmux.sh`).

## Running

```
scripts/start-tmux.sh                 # build + start `codebot run` in tmux window "codebot"
bin/codebot status                    # what every PR is waiting on; recent tasks
tail -f <data_dir>/logs/codebot.log   # daemon log; per-task prompts/transcripts in <data_dir>/tasks/<id>/
kill -HUP <pid>                       # reload codebot.yaml (policies, repo list)
kill -USR1 <pid>                      # drain: start no new tasks, exit when running ones finish
```
**Scheduling.** Each pass collects every PR that isn't held and whose next step is a task, across all repos,
and fills free slots oldest-waiting first (ties: the PR that has gone longest without a
task). A PR that just finished a task re-joins the back of the queue, so one busy repo
or PR can't starve the others.
Ctrl-C (or Slurm's SIGTERM) stops it: running codex tasks are killed and recorded as
aborted; they are redone on the next start. A failed task is retried after
`limits.retry_backoff`, and after `limits.max_task_failures` failures the PR is stuck.

## Prerequisites / open items

* PRs from `ctessum-claude`'s own forks are pushable even where the bot lacks write
  access to the base repo, so conflicts/fixes on those still work; only labels are
  unavailable there.
* `ctessum-claude` currently has push access **only to EarthSciAST**. It needs write
  (or Triage + push) access to EarthSciIntegrator, EarthSciASTDiff and EarthSciIO to label,
  push fixes, and resolve threads. Until then the daemon runs those repos in review-only
  mode: it detects missing permissions at startup and logs a warning.
* `latest:sol` model resolution reads codex's cached model list; pinning a model is
  the default so behaviour doesn't change silently when a new model ships.
