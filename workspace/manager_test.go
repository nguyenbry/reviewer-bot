package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

func initTestRemoteRepo(t *testing.T) (string, string) {
	t.Helper()

	src := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")

	run("checkout", "-b", "feature-pr")
	if err := os.WriteFile(filepath.Join(src, "feature.txt"), []byte("pr change\n"), 0o600); err != nil {
		t.Fatalf("write feature.txt: %v", err)
	}
	run("add", "feature.txt")
	run("commit", "-m", "add feature")
	prSHA := run("rev-parse", "HEAD")

	// Simulate GitHub's refs/pull/42/head ref on the remote.
	run("update-ref", "refs/pull/42/head", prSHA)
	run("checkout", "main")
	return src, prSHA
}

func TestManagerPrepareConcurrentWorktreesAndCleanup(t *testing.T) {
	t.Parallel()

	remoteDir, wantSHA := initTestRemoteRepo(t)
	baseDir := t.TempDir()

	mgr, err := New(Config{
		BaseDir:       baseDir,
		TokenProvider: nil,
		RemoteURL:     func(trigger.Repo) string { return remoteDir },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	repo, err := trigger.ParseRepo("acme/service")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 42)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}

	// Prepare two concurrent worktrees for the same PR (e.g. dual-prompt task).
	var wg sync.WaitGroup
	dirs := make([]string, 2)
	cleanups := make([]func(), 2)
	errs := make([]error, 2)

	for i := range 2 {
		wg.Go(func() {
			dirs[i], cleanups[i], errs[i] = mgr.Prepare(t.Context(), pr)
		})
	}
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("Prepare[%d] error = %v", i, errs[i])
		}
		if dirs[i] == "" {
			t.Fatalf("Prepare[%d] returned empty dir", i)
		}
		t.Cleanup(cleanups[i])
	}
	if dirs[0] == dirs[1] {
		t.Fatalf("concurrent Prepare calls collided on dir %q", dirs[0])
	}

	for i, dir := range dirs {
		gotSHA, err := runGitOutput(t.Context(), nil, "-C", dir, "rev-parse", "HEAD")
		if err != nil {
			t.Fatalf("rev-parse HEAD in worktree[%d]: %v", i, err)
		}
		if strings.TrimSpace(gotSHA) != wantSHA {
			t.Fatalf("worktree[%d] HEAD = %q, want %q", i, strings.TrimSpace(gotSHA), wantSHA)
		}
		// Verify origin/main exists so git diff origin/main...HEAD works inside the worktree.
		diffOut, err := runGitOutput(t.Context(), nil, "-C", dir, "diff", "--name-only", "origin/main...HEAD")
		if err != nil {
			t.Fatalf("git diff origin/main...HEAD in worktree[%d]: %v", i, err)
		}
		if strings.TrimSpace(diffOut) != "feature.txt" {
			t.Fatalf("diff --name-only = %q, want feature.txt", strings.TrimSpace(diffOut))
		}
	}

	// Clean up both worktrees and verify directories are removed.
	cleanups[0]()
	cleanups[1]()
	for i, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("worktree[%d] %q still exists after cleanup (err=%v)", i, dir, err)
		}
	}
}

func TestManagerCleanupOrphanedWorktrees(t *testing.T) {
	t.Parallel()

	remoteDir, _ := initTestRemoteRepo(t)
	baseDir := t.TempDir()

	mgr, err := New(Config{
		BaseDir:       baseDir,
		TokenProvider: nil,
		RemoteURL:     func(trigger.Repo) string { return remoteDir },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	repo, _ := trigger.ParseRepo("acme/service")
	pr, _ := trigger.NewPullRequest(repo, 42)

	// Prepare a worktree and intentionally DO NOT call cleanup (simulating crash).
	dir, _, err := mgr.Prepare(t.Context(), pr)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("expected worktree %q to exist: %v", dir, err)
	}

	removed, err := mgr.CleanupOrphanedWorktrees(t.Context())
	if err != nil {
		t.Fatalf("CleanupOrphanedWorktrees: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("orphaned worktree %q still exists after sweep", dir)
	}
}

func TestGitAuthEnvScopesHeaderToRemoteHost(t *testing.T) {
	t.Parallel()

	mgr, err := New(Config{
		BaseDir: t.TempDir(),
		TokenProvider: func(context.Context) (string, error) {
			return "ghs_secret", nil
		},
		RemoteURL: nil,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env, err := mgr.gitAuthEnv(t.Context(), "https://github.com/acme/app.git")
	if err != nil {
		t.Fatalf("gitAuthEnv: %v", err)
	}
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "GIT_CONFIG_KEY_0=http.https://github.com/.extraheader") {
		t.Fatalf("missing host-scoped extraheader key in %q", joined)
	}
	if strings.Contains(joined, "ghs_secret") {
		t.Fatalf("raw token should be base64-encoded in basic header, not plaintext: %q", joined)
	}
}
