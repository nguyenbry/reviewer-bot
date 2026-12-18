// Package workspace manages daemon-owned bare git mirrors and isolated per-run
// detached worktrees for pull request reviews. Git credentials are passed only
// via ephemeral GIT_CONFIG_* environment variables during clone/fetch and are
// never written to .git/config or passed in command-line arguments.
package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	dirPerm           = 0o700
	runIDBytes        = 6
	cleanupTimeout    = 20 * time.Second
	gitWaitDelay      = 2 * time.Second
	maxGitErrorBytes  = 4096
	reviewRunRefSpace = "refs/review-runs/"
)

var (
	// ErrEmptyBaseDir reports a missing REPOS_DIR base path.
	ErrEmptyBaseDir = errors.New("workspace base directory is required")
	// ErrGitCommand reports a failing git mirror/worktree operation.
	ErrGitCommand = errors.New("git command failed")
)

// Config configures a workspace Manager.
type Config struct {
	BaseDir       string
	TokenProvider func(context.Context) (string, error)
	RemoteURL     func(trigger.Repo) string
}

// Manager maintains bare git mirrors and creates/removes isolated per-run
// worktrees under BaseDir.
type Manager struct {
	baseDir       string
	tokenProvider func(context.Context) (string, error)
	remoteURL     func(trigger.Repo) string

	mu      sync.Mutex
	repoMus map[string]*sync.Mutex
}

// New validates cfg and creates a Manager.
func New(cfg Config) (*Manager, error) {
	base := strings.TrimSpace(cfg.BaseDir)
	if base == "" {
		return nil, ErrEmptyBaseDir
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace dir %q: %w", base, err)
	}
	remoteFn := cfg.RemoteURL
	if remoteFn == nil {
		remoteFn = defaultRemoteURL
	}
	return &Manager{
		baseDir:       absBase,
		tokenProvider: cfg.TokenProvider,
		remoteURL:     remoteFn,
		mu:            sync.Mutex{},
		repoMus:       make(map[string]*sync.Mutex),
	}, nil
}

func defaultRemoteURL(repo trigger.Repo) string {
	return fmt.Sprintf("https://github.com/%s/%s.git", repo.Owner(), repo.Name())
}

// Prepare ensures the bare mirror for pr.Repo() is up to date, fetches the pull
// request's head ref (`refs/pull/<number>/head`) plus base branches into
// `refs/remotes/origin/*`, and checks out a fresh detached worktree for this
// single review run. Callers must invoke the returned cleanup function when the
// run completes or is canceled.
func (m *Manager) Prepare(ctx context.Context, pr trigger.PullRequest) (string, func(), error) {
	repo := pr.Repo()
	repoMu := m.lockFor(repo)
	repoMu.Lock()
	defer repoMu.Unlock()

	mirrorDir := m.mirrorPath(repo)
	remote := m.remoteURL(repo)
	gitEnv, err := m.gitAuthEnv(ctx, remote)
	if err != nil {
		return "", nil, fmt.Errorf("obtain git token for %s: %w", repo.FullName(), err)
	}

	if err := m.ensureMirror(ctx, mirrorDir, remote, gitEnv); err != nil {
		return "", nil, err
	}

	runToken, err := randomHex(runIDBytes)
	if err != nil {
		return "", nil, fmt.Errorf("generate run worktree id: %w", err)
	}
	runRef := fmt.Sprintf("%spr-%d-%s", reviewRunRefSpace, pr.Number(), runToken)
	prRefSpec := fmt.Sprintf("+refs/pull/%d/head:%s", pr.Number(), runRef)
	headsRefSpec := "+refs/heads/*:refs/remotes/origin/*"

	if err := runGit(ctx, gitEnv, "-C", mirrorDir, "fetch", "--prune", "--no-tags", "origin", headsRefSpec, prRefSpec); err != nil {
		return "", nil, fmt.Errorf("fetch PR #%d for %s: %w", pr.Number(), repo.FullName(), err)
	}

	worktreeDir := filepath.Join(
		m.worktreesRoot(),
		sanitizeSegment(repo.Owner()),
		sanitizeSegment(repo.Name()),
		fmt.Sprintf("pr-%d-%s", pr.Number(), runToken),
	)
	if err := os.MkdirAll(filepath.Dir(worktreeDir), dirPerm); err != nil {
		_ = runGit(context.Background(), nil, "-C", mirrorDir, "update-ref", "-d", runRef)
		return "", nil, fmt.Errorf("create worktree parent dir: %w", err)
	}

	if err := runGit(ctx, nil, "-C", mirrorDir, "worktree", "add", "--detach", worktreeDir, runRef); err != nil {
		_ = runGit(context.Background(), nil, "-C", mirrorDir, "update-ref", "-d", runRef)
		return "", nil, fmt.Errorf("create worktree for %s: %w", pr.String(), err)
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			repoMu.Lock()
			defer repoMu.Unlock()

			cleanCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			defer cancel()

			if rmErr := runGit(cleanCtx, nil, "-C", mirrorDir, "worktree", "remove", "--force", worktreeDir); rmErr != nil {
				_ = os.RemoveAll(worktreeDir)
				_ = runGit(cleanCtx, nil, "-C", mirrorDir, "worktree", "prune")
			}
			_ = runGit(cleanCtx, nil, "-C", mirrorDir, "update-ref", "-d", runRef)
		})
	}
	return worktreeDir, cleanup, nil
}

// CleanupOrphanedWorktrees removes any leftover per-run worktrees and prunes
// stale worktree metadata and temporary review-run refs across all mirrors.
// Call this once at daemon startup after acquiring the daemon singleton lock.
func (m *Manager) CleanupOrphanedWorktrees(ctx context.Context) (int, error) {
	removed := 0
	var errs []error

	wtRoot := m.worktreesRoot()
	if owners, err := os.ReadDir(wtRoot); err == nil {
		for _, ownerEntry := range owners {
			if !ownerEntry.IsDir() {
				continue
			}
			ownerDir := filepath.Join(wtRoot, ownerEntry.Name())
			repos, repoErr := os.ReadDir(ownerDir)
			if repoErr != nil {
				errs = append(errs, repoErr)
				continue
			}
			for _, repoEntry := range repos {
				if !repoEntry.IsDir() {
					continue
				}
				repoDir := filepath.Join(ownerDir, repoEntry.Name())
				runs, runErr := os.ReadDir(repoDir)
				if runErr != nil {
					errs = append(errs, runErr)
					continue
				}
				for _, runEntry := range runs {
					target := filepath.Join(repoDir, runEntry.Name())
					if rmErr := os.RemoveAll(target); rmErr != nil {
						errs = append(errs, rmErr)
						continue
					}
					removed++
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}

	mirrorsRoot := m.mirrorsRoot()
	if owners, err := os.ReadDir(mirrorsRoot); err == nil {
		for _, ownerEntry := range owners {
			if !ownerEntry.IsDir() {
				continue
			}
			ownerDir := filepath.Join(mirrorsRoot, ownerEntry.Name())
			repos, repoErr := os.ReadDir(ownerDir)
			if repoErr != nil {
				errs = append(errs, repoErr)
				continue
			}
			for _, repoEntry := range repos {
				if !repoEntry.IsDir() || !strings.HasSuffix(repoEntry.Name(), ".git") {
					continue
				}
				mirrorDir := filepath.Join(ownerDir, repoEntry.Name())
				if pruneErr := runGit(ctx, nil, "-C", mirrorDir, "worktree", "prune"); pruneErr != nil {
					errs = append(errs, pruneErr)
				}
				m.deleteStaleReviewRefs(ctx, mirrorDir)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}

	return removed, errors.Join(errs...)
}

func (m *Manager) deleteStaleReviewRefs(ctx context.Context, mirrorDir string) {
	out, err := runGitOutput(ctx, nil, "-C", mirrorDir, "for-each-ref", "--format=%(refname)", reviewRunRefSpace)
	if err != nil {
		return
	}
	for ref := range strings.SplitSeq(out, "\n") {
		ref = strings.TrimSpace(ref)
		if strings.HasPrefix(ref, reviewRunRefSpace) {
			_ = runGit(ctx, nil, "-C", mirrorDir, "update-ref", "-d", ref)
		}
	}
}

func (m *Manager) ensureMirror(ctx context.Context, mirrorDir, remote string, gitEnv []string) error {
	if _, err := os.Stat(filepath.Join(mirrorDir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(mirrorDir), dirPerm); err != nil {
		return fmt.Errorf("create mirror parent dir: %w", err)
	}
	if err := runGit(ctx, gitEnv, "clone", "--bare", "--no-tags", "--", remote, mirrorDir); err != nil {
		_ = os.RemoveAll(mirrorDir)
		return fmt.Errorf("clone bare mirror %s: %w", remote, err)
	}
	return nil
}

func (m *Manager) gitAuthEnv(ctx context.Context, remote string) ([]string, error) {
	if m.tokenProvider == nil {
		return nil, nil
	}
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, nil
	}
	tok, err := m.tokenProvider(ctx)
	if err != nil {
		return nil, err
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return nil, nil
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	key := fmt.Sprintf("http.%s://%s/.extraheader", u.Scheme, u.Host)
	return []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=" + key,
		"GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + basic,
	}, nil
}

func (m *Manager) lockFor(repo trigger.Repo) *sync.Mutex {
	key := strings.ToLower(repo.FullName())
	m.mu.Lock()
	defer m.mu.Unlock()
	if mu, ok := m.repoMus[key]; ok {
		return mu
	}
	mu := &sync.Mutex{}
	m.repoMus[key] = mu
	return mu
}

func (m *Manager) mirrorsRoot() string   { return filepath.Join(m.baseDir, "mirrors") }
func (m *Manager) worktreesRoot() string { return filepath.Join(m.baseDir, "worktrees") }

func (m *Manager) mirrorPath(repo trigger.Repo) string {
	return filepath.Join(
		m.mirrorsRoot(),
		sanitizeSegment(repo.Owner()),
		sanitizeSegment(repo.Name())+".git",
	)
}

func sanitizeSegment(raw string) string {
	clean := strings.TrimSpace(raw)
	clean = strings.ReplaceAll(clean, "/", "_")
	clean = strings.ReplaceAll(clean, "\\", "_")
	clean = strings.ReplaceAll(clean, "..", "_")
	if clean == "" {
		return "repo"
	}
	return clean
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func runGit(ctx context.Context, extraEnv []string, args ...string) error {
	_, err := runGitOutput(ctx, extraEnv, args...)
	return err
}

func runGitOutput(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = gitWaitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	cmd.Env = buildGitEnv(extraEnv)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > maxGitErrorBytes {
			msg = msg[:maxGitErrorBytes]
		}
		if msg != "" {
			return "", fmt.Errorf("%w: %s (%w)", ErrGitCommand, msg, err)
		}
		return "", fmt.Errorf("%w: %w", ErrGitCommand, err)
	}
	return stdout.String(), nil
}

func buildGitEnv(extra []string) []string {
	base := []string{"GIT_TERMINAL_PROMPT=0"}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"} {
		if val, ok := os.LookupEnv(key); ok {
			base = append(base, key+"="+val)
		}
	}
	// Preserve caller-supplied GIT_CONFIG_* overrides cleanly without duplicating GIT_TERMINAL_PROMPT.
	for _, entry := range extra {
		if strings.HasPrefix(entry, "GIT_TERMINAL_PROMPT=") {
			continue
		}
		base = append(base, entry)
	}
	// Explicitly count config entries if none were supplied so ambient git credential helpers don't block.
	hasConfigCount := false
	for _, entry := range extra {
		if strings.HasPrefix(entry, "GIT_CONFIG_COUNT=") {
			hasConfigCount = true
			break
		}
	}
	if !hasConfigCount {
		base = append(base, "GIT_CONFIG_COUNT="+strconv.Itoa(0))
	}
	return base
}
