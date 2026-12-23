// Package gitws manages per-repo bare mirrors and per-task worktrees.
//
// The GitHub token is passed to git only through environment variables
// (GIT_CONFIG_*), never written to a config file or put on a command line,
// so it is not visible in the worktree codex works in or in `ps` output.
package gitws

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Workspace owns <data_dir>/mirrors and <data_dir>/tasks.
type Workspace struct {
	dataDir string
	token   string
	// RemoteBase is prepended to owner/name to form clone/push URLs.
	RemoteBase string

	mu    sync.Mutex
	locks map[string]*sync.Mutex // per-mirror lock
}

// New returns a workspace rooted at dataDir.
func New(dataDir, token string) *Workspace {
	return &Workspace{dataDir: dataDir, token: token, RemoteBase: "https://github.com/", locks: map[string]*sync.Mutex{}}
}

// MirrorPath is where a repo's bare mirror lives.
func (w *Workspace) MirrorPath(fullName string) string {
	return filepath.Join(w.dataDir, "mirrors", fullName+".git")
}

func (w *Workspace) lock(fullName string) func() {
	w.mu.Lock()
	l, ok := w.locks[fullName]
	if !ok {
		l = &sync.Mutex{}
		w.locks[fullName] = l
	}
	w.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// authEnv returns environment entries that give git an auth header for github.com.
func (w *Workspace) authEnv() []string {
	if w.token == "" {
		return nil
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + w.token))
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://github.com/.extraheader",
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + basic,
	}
}

// Git runs git in dir with auth and returns trimmed stdout.
func (w *Workspace) Git(ctx context.Context, dir string, args ...string) (string, error) {
	return w.git(ctx, dir, nil, args...)
}

func (w *Workspace) git(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	// Ignore the user's global/system git config (e.g. url.insteadOf rewrites
	// to ssh, credential helpers, hooks) so codebot's git is reproducible.
	cmd.Env = append(cleanEnv(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "GIT_SSH_COMMAND=false")
	cmd.Env = append(cmd.Env, w.authEnv()...)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// cleanEnv is the process environment minus GitHub credentials and any
// inherited git config overrides.
func cleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "GH_TOKEN" || k == "GITHUB_TOKEN" || strings.HasPrefix(k, "GIT_CONFIG") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Sync makes sure the mirror exists and fetches the PR head and base branch
// into refs/codebot/pr/<n> and refs/codebot/base/<branch>. It returns the
// fetched head and base SHAs.
func (w *Workspace) Sync(ctx context.Context, fullName string, number int, baseRef string) (head, base string, err error) {
	unlock := w.lock(fullName)
	defer unlock()

	mirror, err := w.ensureMirror(ctx, fullName)
	if err != nil {
		return "", "", err
	}
	prRef := "refs/codebot/pr/" + strconv.Itoa(number)
	baseLocal := "refs/codebot/base/" + baseRef
	if _, err := w.git(ctx, mirror, nil, "fetch", "--quiet", "--no-tags", "origin",
		"+refs/pull/"+strconv.Itoa(number)+"/head:"+prRef,
		"+refs/heads/"+baseRef+":"+baseLocal); err != nil {
		return "", "", err
	}
	if head, err = w.git(ctx, mirror, nil, "rev-parse", prRef); err != nil {
		return "", "", err
	}
	if base, err = w.git(ctx, mirror, nil, "rev-parse", baseLocal); err != nil {
		return "", "", err
	}
	return head, base, nil
}

// PRInfo is what a PR changes relative to its merge base.
type PRInfo struct {
	Diff  string
	Files []string
	Log   string // one line per commit
}

// PRInfo fetches a PR and describes its changes, without a checkout.
func (w *Workspace) PRInfo(ctx context.Context, fullName string, number int, baseRef string) (PRInfo, error) {
	var info PRInfo
	head, base, err := w.Sync(ctx, fullName, number, baseRef)
	if err != nil {
		return info, err
	}
	mirror := w.MirrorPath(fullName)
	mb, err := w.git(ctx, mirror, nil, "merge-base", base, head)
	if err != nil {
		return info, err
	}
	files, err := w.git(ctx, mirror, nil, "diff", "--name-only", "--no-renames", "-z", mb, head)
	if err != nil {
		return info, err
	}
	if files = strings.Trim(files, "\x00"); files != "" {
		info.Files = strings.Split(files, "\x00")
	}
	if info.Log, err = w.git(ctx, mirror, nil, "log", "--oneline", "--no-merges", mb+".."+head); err != nil {
		return info, err
	}
	info.Diff, err = w.git(ctx, mirror, nil, "diff", "--no-color", "--no-ext-diff", mb, head)
	return info, err
}

// ensureMirror clones the bare mirror if it doesn't exist yet. Hold the lock.
func (w *Workspace) ensureMirror(ctx context.Context, fullName string) (string, error) {
	mirror := w.MirrorPath(fullName)
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err != nil {
		if err := os.MkdirAll(filepath.Dir(mirror), 0o755); err != nil {
			return "", err
		}
		url := w.RemoteBase + fullName + ".git"
		if _, err := w.git(ctx, "", nil, "clone", "--bare", "--quiet", url, mirror); err != nil {
			os.RemoveAll(mirror)
			return "", err
		}
	}
	return mirror, nil
}

// FetchBranch fetches a branch into refs/codebot/base/<branch> and returns its tip.
func (w *Workspace) FetchBranch(ctx context.Context, fullName, branch string) (string, error) {
	unlock := w.lock(fullName)
	defer unlock()
	mirror, err := w.ensureMirror(ctx, fullName)
	if err != nil {
		return "", err
	}
	local := "refs/codebot/base/" + branch
	if _, err := w.git(ctx, mirror, nil, "fetch", "--quiet", "--no-tags", "origin", "+refs/heads/"+branch+":"+local); err != nil {
		return "", err
	}
	return w.git(ctx, mirror, nil, "rev-parse", local)
}

// Worktree is a checkout for one task.
type Worktree struct {
	ws      *Workspace
	repo    string
	mirror  string
	Dir     string // the checkout
	TaskDir string // parent directory for task files (prompt, schema, logs)
}

// AddWorktree checks out sha (detached) in <data_dir>/tasks/<taskID>/wt.
func (w *Workspace) AddWorktree(ctx context.Context, fullName string, taskID int64, sha string) (*Worktree, error) {
	unlock := w.lock(fullName)
	defer unlock()
	mirror := w.MirrorPath(fullName)
	taskDir := filepath.Join(w.dataDir, "tasks", strconv.FormatInt(taskID, 10))
	dir := filepath.Join(taskDir, "wt")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		return nil, err
	}
	os.RemoveAll(dir)
	w.git(ctx, mirror, nil, "worktree", "prune")
	if _, err := w.git(ctx, mirror, nil, "worktree", "add", "--detach", "--quiet", dir, sha); err != nil {
		return nil, err
	}
	return &Worktree{ws: w, repo: fullName, mirror: mirror, Dir: dir, TaskDir: taskDir}, nil
}

// Git runs git inside the worktree.
func (wt *Worktree) Git(ctx context.Context, args ...string) (string, error) {
	return wt.ws.git(ctx, wt.Dir, nil, args...)
}

// Remove deletes the checkout but keeps the task directory (logs).
func (wt *Worktree) Remove(ctx context.Context) error {
	unlock := wt.ws.lock(wt.repo)
	defer unlock()
	_, err := wt.ws.git(ctx, wt.mirror, nil, "worktree", "remove", "--force", wt.Dir)
	if err != nil {
		os.RemoveAll(wt.Dir)
		wt.ws.git(ctx, wt.mirror, nil, "worktree", "prune")
	}
	return err
}

// PruneAll removes every task checkout (used at startup; logs are kept).
func (w *Workspace) PruneAll(ctx context.Context) {
	dirs, _ := filepath.Glob(filepath.Join(w.dataDir, "tasks", "*", "wt"))
	for _, d := range dirs {
		os.RemoveAll(d)
	}
	mirrors, _ := filepath.Glob(filepath.Join(w.dataDir, "mirrors", "*", "*.git"))
	for _, m := range mirrors {
		w.git(ctx, m, nil, "worktree", "prune")
	}
}

// IsAncestor reports whether a is an ancestor of b.
func (wt *Worktree) IsAncestor(ctx context.Context, a, b string) bool {
	_, err := wt.Git(ctx, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// ErrRejected means a push was refused (usually non-fast-forward: someone
// else pushed first).
var ErrRejected = errors.New("push rejected")

// MaxCommitFileBytes caps the size of any single file codebot will commit, as
// a guard against committing build outputs.
const MaxCommitFileBytes = 10 << 20

// Identity is a commit author/committer.
type Identity struct{ Name, Email string }

// CommitAll stages every change in the worktree and commits it. It returns
// the new commit SHA and the changed paths, or "" if there was nothing to commit.
func (wt *Worktree) CommitAll(ctx context.Context, who Identity, message string) (string, []string, error) {
	if _, err := wt.Git(ctx, "add", "-A"); err != nil {
		return "", nil, err
	}
	names, err := wt.Git(ctx, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return "", nil, err
	}
	var files []string
	for _, f := range strings.Split(names, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return "", nil, nil
	}
	for _, f := range files {
		if fi, err := os.Lstat(filepath.Join(wt.Dir, f)); err == nil && fi.Size() > MaxCommitFileBytes {
			return "", nil, fmt.Errorf("refusing to commit %s (%d MB); add it to .gitignore or remove it", f, fi.Size()>>20)
		}
	}
	if _, err := wt.ws.git(ctx, wt.Dir, identityEnv(who), "commit", "--quiet", "--no-verify", "-m", message); err != nil {
		return "", nil, err
	}
	sha, err := wt.Git(ctx, "rev-parse", "HEAD")
	return sha, files, err
}

// Push pushes sha to branch in the head repository (owner/name), never forcing.
func (wt *Worktree) Push(ctx context.Context, headRepo, branch, sha string) error {
	url := wt.ws.RemoteBase + headRepo + ".git"
	_, err := wt.Git(ctx, "push", "--quiet", "--no-verify", url, sha+":refs/heads/"+branch)
	if err != nil && (strings.Contains(err.Error(), "[rejected]") || strings.Contains(err.Error(), "non-fast-forward") ||
		strings.Contains(err.Error(), "fetch first")) {
		return fmt.Errorf("%w: %v", ErrRejected, err)
	}
	return err
}

// Merge merges ref into the worktree's HEAD with a merge commit. It returns
// the merge commit SHA if the merge was clean, or the conflicted paths (and
// leaves the merge in progress) if not.
func (wt *Worktree) Merge(ctx context.Context, who Identity, ref, message string) (sha string, conflicts []string, err error) {
	env := identityEnv(who)
	_, mergeErr := wt.ws.git(ctx, wt.Dir, env, "merge", "--no-ff", "--no-edit", "-m", message, ref)
	if mergeErr == nil {
		sha, err = wt.Git(ctx, "rev-parse", "HEAD")
		return sha, nil, err
	}
	out, err := wt.Git(ctx, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return "", nil, err
	}
	for _, f := range strings.Split(out, "\x00") {
		if f != "" {
			conflicts = append(conflicts, f)
		}
	}
	if len(conflicts) == 0 {
		return "", nil, mergeErr // failed for another reason
	}
	return "", conflicts, nil
}

var markerRE = regexp.MustCompile(`(?m)^(<{7}|>{7})( |$)|^={7}$`)

// FinishMerge stages the resolved worktree and commits the in-progress merge.
// It fails if any path still has conflict markers or unmerged entries.
func (wt *Worktree) FinishMerge(ctx context.Context, who Identity, paths []string, message string) (string, error) {
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join(wt.Dir, p))
		if err != nil {
			if os.IsNotExist(err) {
				continue // resolved by deletion
			}
			return "", err
		}
		if markerRE.Match(b) {
			return "", fmt.Errorf("conflict markers remain in %s", p)
		}
	}
	if _, err := wt.Git(ctx, "add", "-A"); err != nil {
		return "", err
	}
	if u, err := wt.Git(ctx, "ls-files", "--unmerged"); err != nil || u != "" {
		return "", fmt.Errorf("unmerged paths remain: %s %v", u, err)
	}
	if _, err := wt.ws.git(ctx, wt.Dir, identityEnv(who), "commit", "--quiet", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	return wt.Git(ctx, "rev-parse", "HEAD")
}

func identityEnv(who Identity) []string {
	return []string{
		"GIT_AUTHOR_NAME=" + who.Name, "GIT_AUTHOR_EMAIL=" + who.Email,
		"GIT_COMMITTER_NAME=" + who.Name, "GIT_COMMITTER_EMAIL=" + who.Email,
	}
}

// CommitLines summarizes non-merge commits in from..to.
type CommitLines struct {
	HumanAdded, BotAdded int
	BotCommits           []string // "<short sha> <subject>", oldest first
}

// LinesByAuthor counts lines added in from..to (merges excluded), split by
// whether the commit carries the bot's trailer.
func (wt *Worktree) LinesByAuthor(ctx context.Context, from, to, trailer string) (CommitLines, error) {
	var cl CommitLines
	out, err := wt.Git(ctx, "log", "--reverse", "--no-merges", "--numstat",
		"--format=%x00%h %s%x01%(trailers:key="+trailer+",valueonly,separator=%x2C)", from+".."+to)
	if err != nil {
		return cl, err
	}
	for _, rec := range strings.Split(out, "\x00") {
		if strings.TrimSpace(rec) == "" {
			continue
		}
		header, stats, _ := strings.Cut(rec, "\n")
		subject, tr, _ := strings.Cut(header, "\x01")
		bot := strings.TrimSpace(tr) != ""
		added := 0
		for _, l := range strings.Split(stats, "\n") {
			f := strings.Fields(l)
			if len(f) >= 3 {
				if n, err := strconv.Atoi(f[0]); err == nil { // "-" for binary files
					added += n
				}
			}
		}
		if bot {
			cl.BotAdded += added
			cl.BotCommits = append(cl.BotCommits, subject)
		} else {
			cl.HumanAdded += added
		}
	}
	return cl, nil
}
