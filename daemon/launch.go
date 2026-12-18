package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nguyenbry/reviewer-bot/store"
)

const (
	daemonReadyTimeout = 40 * time.Second
	daemonPollInterval = 50 * time.Millisecond
	statusProbeTimeout = 1 * time.Second
	lockFilePerm       = 0o600
	logTailBytes       = 1024
)

// ErrDaemonStartFailed reports a detached daemon that exited before opening
// its socket or failed to become ready within the startup timeout.
var ErrDaemonStartFailed = errors.New("daemon failed to start")

// ActiveDaemonLookup reads the most recent active daemon record from Postgres
// so a TUI can discover a running daemon even if its state directory differs.
type ActiveDaemonLookup interface {
	GetActiveDaemon(ctx context.Context) (store.DaemonInstance, bool, error)
}

// FindRunningSocket locates a live daemon matching paths or the active row in
// Postgres. It returns the verified socket path, its StatusInfo, and true when
// a live daemon answers.
func FindRunningSocket(ctx context.Context, paths Paths, lookup ActiveDaemonLookup) (string, StatusInfo, bool) {
	if st, ok := probeSocket(ctx, paths.SocketPath); ok {
		return paths.SocketPath, st, true
	}
	if lookup == nil {
		return "", StatusInfo{}, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	inst, found, err := lookup.GetActiveDaemon(probeCtx)
	cancel()
	if err != nil || !found || inst.SocketPath == "" || inst.SocketPath == paths.SocketPath {
		return "", StatusInfo{}, false
	}
	if st, ok := probeSocket(ctx, inst.SocketPath); ok && st.DaemonID == inst.DaemonID {
		return inst.SocketPath, st, true
	}
	return "", StatusInfo{}, false
}

func probeSocket(ctx context.Context, socketPath string) (StatusInfo, bool) {
	if socketPath == "" {
		return StatusInfo{}, false
	}
	probeCtx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	defer cancel()
	st, err := NewClient(socketPath).Status(probeCtx)
	if err != nil {
		return StatusInfo{}, false
	}
	return st, true
}

// EnsureRunning returns the socket path of an already-running daemon or spawns
// a new detached daemon process under an exclusive local flock so concurrent
// TUI startups never race. started reports whether this call spawned a new
// daemon.
func EnsureRunning(
	ctx context.Context,
	paths Paths,
	lookup ActiveDaemonLookup,
	spawn func(ctx context.Context, paths Paths) (<-chan error, error),
) (string, bool, error) {
	if sock, _, ok := FindRunningSocket(ctx, paths, lookup); ok {
		return sock, false, nil
	}

	if err := os.MkdirAll(paths.StateDir, stateDirPerm); err != nil {
		return "", false, fmt.Errorf("create daemon state dir: %w", err)
	}
	lockFile, err := os.OpenFile(paths.LockPath, os.O_CREATE|os.O_RDWR, lockFilePerm)
	if err != nil {
		return "", false, fmt.Errorf("open daemon lock %s: %w", paths.LockPath, err)
	}
	defer func() { _ = lockFile.Close() }()

	lockFD := int(lockFile.Fd())
	if err := syscall.Flock(lockFD, syscall.LOCK_EX); err != nil {
		return "", false, fmt.Errorf("lock daemon file %s: %w", paths.LockPath, err)
	}
	defer func() { _ = syscall.Flock(lockFD, syscall.LOCK_UN) }()

	// Re-check under the lock in case another TUI just won the race.
	if sock, _, ok := FindRunningSocket(ctx, paths, lookup); ok {
		return sock, false, nil
	}

	// Safe to remove any dead/stale socket while holding the exclusive flock.
	if err := os.Remove(paths.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, fmt.Errorf("remove stale socket %s: %w", paths.SocketPath, err)
	}

	exited, err := spawn(ctx, paths)
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrDaemonStartFailed, err)
	}

	deadline := time.NewTimer(daemonReadyTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(daemonPollInterval)
	defer ticker.Stop()

	for {
		if _, ok := probeSocket(ctx, paths.SocketPath); ok {
			return paths.SocketPath, true, nil
		}
		select {
		case <-ctx.Done():
			return "", false, fmt.Errorf("%w: %w", ErrDaemonStartFailed, ctx.Err())
		case exitErr := <-exited:
			detail := readLogTail(paths.LogPath)
			if detail != "" {
				return "", false, fmt.Errorf("%w: %s", ErrDaemonStartFailed, detail)
			}
			if exitErr != nil {
				return "", false, fmt.Errorf("%w: %w", ErrDaemonStartFailed, exitErr)
			}
			return "", false, fmt.Errorf("%w: process exited before opening socket", ErrDaemonStartFailed)
		case <-deadline.C:
			detail := readLogTail(paths.LogPath)
			if detail != "" {
				return "", false, fmt.Errorf("%w (timed out waiting for socket): %s", ErrDaemonStartFailed, detail)
			}
			return "", false, fmt.Errorf("%w: timed out waiting for socket %s", ErrDaemonStartFailed, paths.SocketPath)
		case <-ticker.C:
		}
	}
}

// SpawnDetached launches exe with args as a detached background session
// (Setsid: true) writing stdout/stderr to paths.LogPath. The returned channel
// delivers the process wait result if the daemon exits while the caller is
// still waiting for readiness.
func SpawnDetached(exe string, args []string, workDir string, paths Paths) (<-chan error, error) {
	if err := os.MkdirAll(filepath.Dir(paths.LogPath), stateDirPerm); err != nil {
		return nil, fmt.Errorf("create daemon log dir: %w", err)
	}
	logFile, err := os.OpenFile(paths.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, lockFilePerm)
	if err != nil {
		return nil, fmt.Errorf("open daemon log %s: %w", paths.LogPath, err)
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		_ = logFile.Close()
		return nil, fmt.Errorf("open %s: %w", os.DevNull, err)
	}

	cmd := exec.Command(exe, args...)
	cmd.Dir = workDir
	cmd.Env = os.Environ()
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		_ = devNull.Close()
		_ = logFile.Close()
		return nil, fmt.Errorf("start detached daemon: %w", err)
	}
	_ = devNull.Close()
	_ = logFile.Close()

	exited := make(chan error, 1)
	go func() {
		exited <- cmd.Wait()
	}()
	return exited, nil
}

func readLogTail(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return ""
	}
	if len(raw) > logTailBytes {
		raw = raw[len(raw)-logTailBytes:]
	}
	return strings.TrimSpace(string(raw))
}
