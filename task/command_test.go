package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

func testPR(t *testing.T) trigger.PullRequest {
	t.Helper()
	repo, err := trigger.NewRepo(99, "acme", "app", "https://github.com/acme/app")
	if err != nil {
		t.Fatalf("NewRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 7)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	return pr
}

// testPrompt writes text to a prompt file and opens it.
func testPrompt(t *testing.T, text string) prompt.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude.md")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}
	file, err := prompt.Open(path)
	if err != nil {
		t.Fatalf("prompt.Open: %v", err)
	}
	return file
}

func TestEchoRunnerSucceeds(t *testing.T) {
	t.Parallel()

	runner := NewEchoRunner()
	if got := runner.Command(); got != "echo 1" {
		t.Fatalf("Command() = %q, want %q", got, "echo 1")
	}
	if got := runner.RunningInString(); got != "echo 1" {
		t.Fatalf("RunningInString() = %q, want %q", got, "echo 1")
	}
	if err := runner.Available(t.Context()); err != nil {
		t.Fatalf("Available() error = %v", err)
	}
	var lines []string
	if err := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), func(line string) {
		lines = append(lines, line)
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if len(lines) != 1 || lines[0] != "1" {
		t.Fatalf("emitted lines = %q, want [\"1\"]", lines)
	}
}

func TestCommandRunnerNonZeroExitCapturesStderr(t *testing.T) {
	t.Parallel()

	runner, err := NewCommandRunner("sh", "-c", "echo boom >&2; exit 7")
	if err != nil {
		t.Fatalf("NewCommandRunner: %v", err)
	}

	runErr := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil)
	if !errors.Is(runErr, ErrNonZeroExit) {
		t.Fatalf("Run() error = %v, want ErrNonZeroExit", runErr)
	}

	var exitErr *ExitError
	if !errors.As(runErr, &exitErr) {
		t.Fatalf("expected *ExitError, got %T", runErr)
	}
	if exitErr.Code != 7 || exitErr.Stderr != "boom" {
		t.Fatalf("ExitError = %+v, want code=7 stderr=boom", exitErr)
	}
}

func TestCommandRunnerTimeoutKillsProcessGroup(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	script := "sleep 30 & echo $! > " + pidFile + "; wait"
	runner, err := NewCommandRunner("sh", "-c", script)
	if err != nil {
		t.Fatalf("NewCommandRunner: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	runErr := runner.Run(ctx, testPR(t), testPrompt(t, "Review PR"), nil)
	elapsed := time.Since(start)

	if !errors.Is(runErr, ErrTimedOut) || !errors.Is(runErr, context.DeadlineExceeded) {
		t.Fatalf("Run() error = %v, want ErrTimedOut + context.DeadlineExceeded", runErr)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Run() took %v after 150ms timeout; process group may not have been killed", elapsed)
	}

	// Verify the spawned background sleep process was also killed.
	if raw, err := os.ReadFile(pidFile); err == nil {
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(raw)))
		if parseErr == nil && pid > 0 {
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("background child pid %d still alive after timeout kill (err=%v)", pid, err)
			}
		}
	}
}

func TestCommandRunnerMissingBinary(t *testing.T) {
	t.Parallel()

	runner, err := NewCommandRunner("definitely-not-a-real-binary-xyz")
	if err != nil {
		t.Fatalf("NewCommandRunner: %v", err)
	}

	if err := runner.Available(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Available() error = %v, want ErrUnavailable", err)
	}

	runErr := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil)
	if runErr == nil {
		t.Fatal("expected error for missing binary")
	}
	if errors.Is(runErr, ErrNonZeroExit) || errors.Is(runErr, ErrTimedOut) {
		t.Fatalf("expected start error, got %v", runErr)
	}
}
