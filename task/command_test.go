package task

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var errTestKilledByUser = errors.New("killed by user")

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

// TestHelperDetachedTree is invoked as a subprocess by
// TestCommandRunnerCancelKillsDetachedProcessTreeAndPropagatesCause to simulate
// a CLI that ignores SIGTERM/SIGHUP/SIGINT and spawns detached children in a
// new session/process group (setsid).
func TestHelperDetachedTree(t *testing.T) {
	role := os.Getenv("REVIEW_BOT_TEST_HELPER")
	switch role {
	case "":
		return
	case "detached-child":
		signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
		grandchild := exec.Command("sleep", "60")
		if err := grandchild.Start(); err != nil {
			os.Exit(2)
		}
		grandPIDFile := os.Getenv("REVIEW_BOT_GRANDCHILD_PID_FILE")
		_ = os.WriteFile(grandPIDFile, []byte(strconv.Itoa(grandchild.Process.Pid)), 0o600)
		_ = grandchild.Wait()
		os.Exit(0)
	case "detached-parent":
		signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
		pidFile := os.Getenv("REVIEW_BOT_PIDS_FILE")
		grandPIDFile := pidFile + ".grand"

		child := exec.Command(os.Args[0], "-test.run=^TestHelperDetachedTree$")
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		child.Env = append(
			os.Environ(),
			"REVIEW_BOT_TEST_HELPER=detached-child",
			"REVIEW_BOT_GRANDCHILD_PID_FILE="+grandPIDFile,
		)
		if err := child.Start(); err != nil {
			os.Exit(3)
		}

		// Wait until the detached child writes its grandchild's PID.
		var grandPID string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(grandPIDFile); err == nil && strings.TrimSpace(string(raw)) != "" {
				grandPID = strings.TrimSpace(string(raw))
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if grandPID == "" {
			os.Exit(4)
		}

		payload := fmt.Sprintf("%d %d %s\n", os.Getpid(), child.Process.Pid, grandPID)
		if err := os.WriteFile(pidFile, []byte(payload), 0o600); err != nil {
			os.Exit(5)
		}
		fmt.Println("READY")
		_ = child.Wait()
		os.Exit(0)
	}
}

func TestCommandRunnerCancelKillsDetachedProcessTreeAndPropagatesCause(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "pids.txt")
	runner, err := NewCommandRunner(os.Args[0], "-test.run=^TestHelperDetachedTree$")
	if err != nil {
		t.Fatalf("NewCommandRunner: %v", err)
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	ready := make(chan struct{}, 1)
	done := make(chan error, 1)
	env := append(
		prEnv(ctx, testPR(t)),
		"REVIEW_BOT_TEST_HELPER=detached-parent",
		"REVIEW_BOT_PIDS_FILE="+pidFile,
	)

	go func() {
		stderr := limitedBuffer{buf: bytes.Buffer{}, limit: maxStderrBytes}
		done <- runProcess(ctx, runner.name, runner.args, "detached-tree", env, func(line string, _ bool) {
			if line == "READY" {
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		}, &stderr)
	}()

	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("helper exited prematurely: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for detached process tree to start")
	}

	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pids file: %v", err)
	}
	parts := strings.Fields(string(raw))
	if len(parts) != 3 {
		t.Fatalf("pids file = %q, want 3 PIDs", string(raw))
	}
	pids := make([]int, 3)
	for i, part := range parts {
		pid, convErr := strconv.Atoi(part)
		if convErr != nil || pid <= 1 {
			t.Fatalf("invalid pid %q: %v", part, convErr)
		}
		pids[i] = pid
	}

	// Prove the child truly escaped into a distinct process group (setsid) before kill.
	parentPGID, err := syscall.Getpgid(pids[0])
	if err != nil {
		t.Fatalf("Getpgid(parent %d): %v", pids[0], err)
	}
	detachedPGID, err := syscall.Getpgid(pids[1])
	if err != nil {
		t.Fatalf("Getpgid(detached %d): %v", pids[1], err)
	}
	if parentPGID == detachedPGID {
		t.Fatalf("detached child pgid %d equals parent pgid %d; test fixture did not detach", detachedPGID, parentPGID)
	}

	// Cancel with explicit cause and verify process termination + cause error.
	start := time.Now()
	cancel(errTestKilledByUser)
	runErr := <-done
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("kill took %v, want fast process-tree termination", elapsed)
	}
	if !errors.Is(runErr, errTestKilledByUser) {
		t.Fatalf("runProcess() error = %v, want %v", runErr, errTestKilledByUser)
	}

	// Verify parent, detached setsid child, and grandchild are ALL dead.
	deadline := time.Now().Add(2 * time.Second)
	for _, pid := range pids {
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("process pid %d still alive after killProcessTree (err=%v)", pid, err)
		}
	}
}

func TestDescendantSetFindsDetachedBranchesAndExcludesSelf(t *testing.T) {
	t.Parallel()

	entries := []procEntry{
		{pid: 10, ppid: 1, pgid: 10},    // self
		{pid: 100, ppid: 10, pgid: 100}, // root task
		{pid: 101, ppid: 100, pgid: 100},
		{pid: 200, ppid: 100, pgid: 200}, // detached child (new pgid)
		{pid: 201, ppid: 200, pgid: 200}, // grandchild in detached pgid
		{pid: 202, ppid: 1, pgid: 200},   // reparented sibling still in detached pgid
		{pid: 999, ppid: 1, pgid: 999},   // unrelated process
	}

	pids, pgids := descendantSet(entries, 100, 10, 10)
	for _, want := range []int{100, 101, 200, 201, 202} {
		if _, ok := pids[want]; !ok {
			t.Errorf("missing expected descendant pid %d from %v", want, pids)
		}
	}
	for _, forbid := range []int{10, 999} {
		if _, ok := pids[forbid]; ok {
			t.Errorf("unexpected pid %d included in %v", forbid, pids)
		}
	}
	for _, wantPG := range []int{100, 200} {
		if _, ok := pgids[wantPG]; !ok {
			t.Errorf("missing expected pgid %d from %v", wantPG, pgids)
		}
	}
	if _, ok := pgids[10]; ok {
		t.Errorf("self pgid 10 must never be targeted: %v", pgids)
	}
}

func TestKillVerifiedProcessTreeRefusesMismatchedStartTimeAndKillsMatchingProcess(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = killProcessTree(pid)
		_ = cmd.Wait()
	})

	startTime := ProcessStartTime(pid)
	if startTime == "" {
		t.Fatalf("ProcessStartTime(%d) = empty, want timestamp", pid)
	}
	if !ProcessMatches(pid, startTime) {
		t.Fatalf("ProcessMatches(%d, %q) = false, want true", pid, startTime)
	}
	if ProcessMatches(pid, "Mon Jan  1 00:00:00 1999") {
		t.Fatalf("ProcessMatches matched bogus start time")
	}

	killed, err := KillVerifiedProcessTree(pid, "Mon Jan  1 00:00:00 1999")
	if err != nil || killed {
		t.Fatalf("KillVerifiedProcessTree(mismatched) = (%v, %v), want (false, nil)", killed, err)
	}
	if !ProcessMatches(pid, startTime) {
		t.Fatalf("process %d should still be alive after mismatched start time check", pid)
	}

	killed, err = KillVerifiedProcessTree(pid, startTime)
	if err != nil || !killed {
		t.Fatalf("KillVerifiedProcessTree(matched) = (%v, %v), want (true, nil)", killed, err)
	}
	_ = cmd.Wait()
	if ProcessMatches(pid, startTime) {
		t.Fatalf("process %d still matched after KillVerifiedProcessTree", pid)
	}
}

func TestSanitizedEnvIsolatesDaemonSecretsAndAppliesRunEnvironment(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://secret@db/prod")
	t.Setenv("GITHUB_TOKEN", "ghp_super_secret")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "-----BEGIN RSA PRIVATE KEY-----")
	t.Setenv("LINEAR_API_KEY", "lin_api_secret")
	t.Setenv("SLACK_USER_TOKEN", "xoxp_secret")
	t.Setenv("SLACK_BOT_TOKEN", "xoxb_secret")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-allowed")

	workDir := t.TempDir()
	ctx := loop.WithRunEnvironment(t.Context(), loop.RunEnvironment{
		Dir: workDir,
		ExtraEnv: []string{
			"REVIEW_BOT_PROXY_URL=http://127.0.0.1:43210",
			"REVIEW_BOT_PROXY_TOKEN=ephemeral.tok",
		},
	})

	runner, err := NewCommandRunner("sh", "-c", "pwd; env")
	if err != nil {
		t.Fatalf("NewCommandRunner: %v", err)
	}
	var lines []string
	if err := runner.Run(ctx, testPR(t), testPrompt(t, "Review"), func(line string) {
		lines = append(lines, line)
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	gotDir, _ := filepath.EvalSymlinks(lines[0])
	wantDir, _ := filepath.EvalSymlinks(workDir)
	if gotDir != wantDir {
		t.Fatalf("subprocess pwd = %q, want %q", gotDir, wantDir)
	}
	joined := strings.Join(lines[1:], "\n")
	for _, secret := range []string{
		"DATABASE_URL=",
		"GITHUB_TOKEN=",
		"GITHUB_APP_PRIVATE_KEY=",
		"LINEAR_API_KEY=",
		"SLACK_USER_TOKEN=",
		"SLACK_BOT_TOKEN=",
	} {
		if strings.Contains(joined, secret) {
			t.Errorf("secret %q leaked into subprocess env!", secret)
		}
	}
	for _, want := range []string{
		"ANTHROPIC_API_KEY=sk-ant-allowed",
		"REVIEW_BOT_REPO=acme/app",
		"REVIEW_BOT_PR_NUMBER=7",
		"REVIEW_BOT_PROXY_URL=http://127.0.0.1:43210",
		"REVIEW_BOT_PROXY_TOKEN=ephemeral.tok",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected %q in subprocess env", want)
		}
	}
}
