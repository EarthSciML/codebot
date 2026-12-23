package gitws

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// origin builds remotes/o/r.git with main and a PR ref refs/pull/1/head.
func origin(t *testing.T) (base string, prHead string) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	os.MkdirAll(src, 0o755)
	run(t, src, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("a\n"), 0o644)
	run(t, src, "add", ".")
	run(t, src, "commit", "-q", "-m", "init")
	run(t, src, "checkout", "-q", "-b", "feat")
	os.WriteFile(filepath.Join(src, "b.txt"), []byte("b\n"), 0o644)
	run(t, src, "add", ".")
	run(t, src, "commit", "-q", "-m", "feat")
	prHead = run(t, src, "rev-parse", "HEAD")
	remote := filepath.Join(root, "remotes", "o", "r.git")
	run(t, root, "clone", "-q", "--bare", src, remote)
	run(t, remote, "update-ref", "refs/pull/1/head", prHead)
	return "file://" + filepath.Join(root, "remotes") + "/", prHead
}

func TestSyncCommitPush(t *testing.T) {
	ctx := context.Background()
	base, prHead := origin(t)
	ws := New(t.TempDir(), "")
	ws.RemoteBase = base

	head, baseSHA, err := ws.Sync(ctx, "o/r", 1, "main")
	if err != nil {
		t.Fatal(err)
	}
	if head != prHead || baseSHA == "" {
		t.Fatalf("head %s want %s", head, prHead)
	}
	wt, err := ws.AddWorktree(ctx, "o/r", 5, head)
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove(ctx)

	if sha, files, err := wt.CommitAll(ctx, Identity{"bot", "bot@x"}, "noop"); err != nil || sha != "" || files != nil {
		t.Fatalf("empty commit: %q %v %v", sha, files, err)
	}
	os.WriteFile(filepath.Join(wt.Dir, "b.txt"), []byte("fixed\n"), 0o644)
	sha, files, err := wt.CommitAll(ctx, Identity{"bot", "bot@x"}, "fix\n\nCodebot-Task: 5")
	if err != nil || sha == "" || len(files) != 1 || files[0] != "b.txt" {
		t.Fatalf("commit: %q %v %v", sha, files, err)
	}
	if who, _ := wt.Git(ctx, "log", "-1", "--format=%an <%ae>|%B"); !strings.HasPrefix(who, "bot <bot@x>|fix") {
		t.Errorf("author/message: %q", who)
	}
	if err := wt.Push(ctx, "o/r", "feat", sha); err != nil {
		t.Fatal(err)
	}
	remote := strings.TrimPrefix(base, "file://") + "o/r.git"
	if got := run(t, remote, "rev-parse", "feat"); got != sha {
		t.Errorf("remote feat = %s want %s", got, sha)
	}

	// A push from a stale base is rejected, not forced.
	wt2, err := ws.AddWorktree(ctx, "o/r", 6, head)
	if err != nil {
		t.Fatal(err)
	}
	defer wt2.Remove(ctx)
	os.WriteFile(filepath.Join(wt2.Dir, "c.txt"), []byte("c\n"), 0o644)
	sha2, _, err := wt2.CommitAll(ctx, Identity{"bot", "bot@x"}, "other")
	if err != nil {
		t.Fatal(err)
	}
	if err := wt2.Push(ctx, "o/r", "feat", sha2); !errors.Is(err, ErrRejected) {
		t.Fatalf("want ErrRejected, got %v", err)
	}
	if got := run(t, remote, "rev-parse", "feat"); got != sha {
		t.Error("stale push must not overwrite the branch")
	}

	// Big files are refused.
	os.WriteFile(filepath.Join(wt2.Dir, "big.bin"), make([]byte, MaxCommitFileBytes+1), 0o644)
	if _, _, err := wt2.CommitAll(ctx, Identity{"bot", "bot@x"}, "big"); err == nil {
		t.Error("want refusal for large file")
	}
}

func TestMergeConflict(t *testing.T) {
	ctx := context.Background()
	base, _ := origin(t)
	remote := strings.TrimPrefix(base, "file://") + "o/r.git"
	// Make main and the PR both change a.txt.
	tmp := t.TempDir()
	run(t, tmp, "clone", "-q", remote, "c")
	c := filepath.Join(tmp, "c")
	run(t, c, "checkout", "-q", "main")
	os.WriteFile(filepath.Join(c, "a.txt"), []byte("main\n"), 0o644)
	run(t, c, "commit", "-qam", "main change")
	run(t, c, "push", "-q", "origin", "main")
	run(t, c, "checkout", "-q", "feat")
	os.WriteFile(filepath.Join(c, "a.txt"), []byte("feat\n"), 0o644)
	run(t, c, "commit", "-qam", "feat change")
	run(t, c, "push", "-q", "origin", "feat")
	run(t, remote, "update-ref", "refs/pull/1/head", run(t, c, "rev-parse", "HEAD"))

	ws := New(t.TempDir(), "")
	ws.RemoteBase = base
	head, _, err := ws.Sync(ctx, "o/r", 1, "main")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := ws.AddWorktree(ctx, "o/r", 1, head)
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Remove(ctx)
	who := Identity{"bot", "bot@x"}
	sha, conflicts, err := wt.Merge(ctx, who, "refs/codebot/base/main", "Merge main")
	if err != nil || sha != "" || len(conflicts) != 1 || conflicts[0] != "a.txt" {
		t.Fatalf("merge: %q %v %v", sha, conflicts, err)
	}
	if _, err := wt.FinishMerge(ctx, who, conflicts, "Merge main"); err == nil {
		t.Fatal("markers still present; want error")
	}
	os.WriteFile(filepath.Join(wt.Dir, "a.txt"), []byte("main+feat\n"), 0o644)
	sha, err = wt.FinishMerge(ctx, who, conflicts, "Merge main\n\nCodebot-Task: 1")
	if err != nil {
		t.Fatal(err)
	}
	if parents, _ := wt.Git(ctx, "rev-list", "--parents", "-n1", sha); len(strings.Fields(parents)) != 3 {
		t.Errorf("not a merge commit: %s", parents)
	}
	if err := wt.Push(ctx, "o/r", "feat", sha); err != nil {
		t.Fatal(err)
	}
}

func TestLinesByAuthor(t *testing.T) {
	ctx := context.Background()
	base, prHead := origin(t)
	ws := New(t.TempDir(), "")
	ws.RemoteBase = base
	head, _, err := ws.Sync(ctx, "o/r", 1, "main")
	if err != nil {
		t.Fatal(err)
	}
	wt, err := ws.AddWorktree(ctx, "o/r", 7, head)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(wt.Dir, "c.txt"), []byte("1\n2\n3\n"), 0o644)
	if _, _, err := wt.CommitAll(ctx, Identity{"bot", "bot@x"}, "fix: c\n\nCodebot-Task: 9"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(wt.Dir, "d.txt"), []byte("1\n2\n"), 0o644)
	if _, _, err := wt.CommitAll(ctx, Identity{"human", "h@x"}, "human: d"); err != nil {
		t.Fatal(err)
	}
	mb, _ := wt.Git(ctx, "merge-base", "refs/codebot/base/main", prHead)
	cl, err := wt.LinesByAuthor(ctx, mb, "HEAD", "Codebot-Task")
	if err != nil {
		t.Fatal(err)
	}
	// feat commit (b.txt, 1 line) + human d.txt (2) vs bot c.txt (3)
	if cl.HumanAdded != 3 || cl.BotAdded != 3 || len(cl.BotCommits) != 1 || !strings.HasSuffix(cl.BotCommits[0], " fix: c") {
		t.Fatalf("got %+v", cl)
	}
}

func TestPRInfo(t *testing.T) {
	base, _ := origin(t)
	ws := New(t.TempDir(), "")
	ws.RemoteBase = base
	info, err := ws.PRInfo(context.Background(), "o/r", 1, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Files) != 1 || info.Files[0] != "b.txt" || !strings.Contains(info.Diff, "+b") || !strings.HasSuffix(info.Log, " feat") {
		t.Errorf("info = %+v", info)
	}
}
