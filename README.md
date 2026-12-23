# codebot

A daemon that watches GitHub repositories and uses [codex](https://github.com/openai/codex) to shepherd
pull requests. It reviews each new commit adversarially, pushes fixes for review comments, failing CI
and merge conflicts, and labels the PR `bot approved` once everything is reviewed, resolved and green.
It never merges. Once a day it also looks for CI jobs that took over 30 minutes and opens a PR that
tries to speed them up. See [DESIGN.md](DESIGN.md) for how it works.

## Install

Requirements: Go ≥ 1.26, git, [`gh`](https://cli.github.com/) and `codex`, both logged in.

```sh
gh auth login                  # as the bot account (needs write access to the repos)
codex login
git clone https://github.com/EarthSciML/codebot && cd codebot
go build -o bin/codebot ./cmd/codebot
```

## Configure

Edit `codebot.yaml`: set `data_dir` (not under `/tmp`), `github_user` (the `gh` account) and `repos`.
All policy (labels, loop limits, codex model and effort, timeouts, …) lives under `defaults:` and can be
overridden per repo. Check it with:

```sh
bin/codebot config check
bin/codebot config show owner/repo     # effective settings for one repo
```

To give every agent session standing instructions, like an `AGENTS.md`, set `codex.instructions` under
`defaults:`, a repo's `overrides:`, or a single task (`codex.tasks.<kind>.instructions`). The most specific
one is used, along with the repo's own `AGENTS.md` if it has one.

## Run

```sh
scripts/start-tmux.sh          # build and start the daemon in tmux window "codebot"
# or: bin/codebot run
```

Stop it with Ctrl-C in its window; interrupted tasks are redone on the next start. To stop without
losing work in progress (e.g. to upgrade), `kill -USR1 <pid>`: it starts no new tasks and exits once
the running ones finish. `kill -HUP <pid>` reloads `codebot.yaml`.

Useful commands:

```sh
bin/codebot status                               # every PR and what it is waiting on
bin/codebot once -dry-run -pr owner/repo#123     # show the next action without doing it
bin/codebot once -no-post -pr owner/repo#123     # run codex for that PR but change nothing on GitHub
```

Logs go to `<data_dir>/logs/codebot.log`; each task's prompt, codex transcript and diff are in
`<data_dir>/tasks/<id>/`.

## Which PRs it works on

Codebot works only on PRs that don't depend on another open PR. An agent (codex task `graph`) keeps a
graph of the dependencies between the open PRs of all repos: explicit ones (stacked branches, "depends
on #12") and implicit ones (using an API another PR changes, or reworking the same code). It redoes the graph
when a PR is opened, edited, closed or merged, when someone other than codebot pushes, and every
`graph_refresh`. A PR that depends on an open PR gets no reviews, fixes or CI runs from codebot until
that PR is merged or closed, even if that PR is stuck or waiting for you to merge it. `bot approved`
is still added to a waiting PR that is already reviewed and green. `codebot status` shows what each PR
waits for. If the agent gets it wrong, say so in the PR's description ("Doesn't depend on #12"), which
also triggers an update.

## CI during reviews

The commits codebot pushes to a PR (review fixes, CI fixes, merges of the base branch) are marked
`[skip ci]`, so CI doesn't start and get cancelled on every review round. Other people's pushes still
start CI right away. When the reviews are done or stuck, codebot pushes an empty commit,
"Run CI after codebot's review", and then fixes CI failures as usual. Turn this off with
`ci.skip_during_review: false`. Merge such PRs with a merge commit or rebase: a squash merge's
default message lists every commit message, so it would skip CI on the base branch too.

### Holding CI on every push

`[skip ci]` can't hold CI on commits other people push. An approval gate can: each PR workflow starts with a
job that waits for a GitHub environment, every other job needs that job, and codebot approves it once
its reviews are done.

1. A repo admin creates the environment `pr-ci` (Settings → Environments) with `ctessum-claude`, and
   anyone else who may start CI, as required reviewers. Leave "Prevent self-review" off and allow all branches.
2. Add the gate job to the PR workflows, with a different name in each, and `needs: approve` to the jobs
   that need nothing else:

   ```yaml
   approve:
     name: CI approval (Lint)
     runs-on: ubuntu-latest
     permissions: {}
     environment:
       name: ${{ github.event_name == 'pull_request' && 'pr-ci' || '' }}   # only PRs wait
       deployment: false
     steps:
       - run: echo "CI approved"
   ```

3. Set `ci.approval_environment: pr-ci`. Once the workflow change is merged, also set
   `ci: {skip_during_review: false}` in the repo's `overrides:`, so codebot stops using `[skip ci]` and
   empty commits there.

To start CI by hand, open the run and choose "Review deployments".

## Labels

| Label | Meaning |
|---|---|
| `bot reviewing` / `bot fixing` | Codebot is working on the PR or will next |
| `bot changes requested` | Unresolved findings, failing CI or a merge conflict |
| `bot waiting for CI` | Only pending checks are left |
| `codebot waiting for dependency` | The PR depends on another open PR, which has to be merged or closed first |
| `bot approved` | Reviewed, all findings resolved, CI green |
| `bot review stuck` | Codebot stopped reviewing and fixing review threads (see its comment) |
| `bot CI stuck` | Codebot stopped fixing CI; clears itself once checks pass |
| `bot conflicts stuck` | Codebot stopped resolving merge conflicts; clears itself once the conflict is gone |

Each stuck label stops only its own kind of work; codebot keeps working on the rest. Push a commit
or remove the label to retry. Every review after the first judges whether the review process has
improved the PR overall; if not, the review is stuck.

Add `bot skip` to a PR to make codebot ignore it.

When codebot needs a maintainer's decision it asks in the review thread and marks the review stuck.
Reply in the thread (with write access) and codebot picks the answer up by itself: it makes the
change you choose, or opens a follow-up issue if you ask for one. Replying "leave as is" (or
resolving the thread) accepts the code as is. Replies from people without write access are ignored.
