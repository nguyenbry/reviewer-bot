// Package task executes local CLI commands for triggered pull requests,
// enforcing context timeouts by killing the full process group and mapping exit
// codes to typed Go errors.
package task

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	decimalBase        = 10
	maxStderrBytes     = 4096
	maxParsedLineBytes = 128 * 1024
	processWaitDelay   = 2 * time.Second
)

var (
	// ErrEmptyCommand reports a missing executable name.
	ErrEmptyCommand = errors.New("command name is required")
	// ErrTimedOut reports a task killed after exceeding its timeout.
	ErrTimedOut = errors.New("task timed out")
	// ErrNonZeroExit reports a command exiting with a non-zero status code.
	ErrNonZeroExit = errors.New("command exited non-zero")
	// ErrUnavailable reports a CLI binary that is missing or fails its startup check.
	ErrUnavailable = errors.New("cli unavailable")
)

// ExitError describes a command that ran and exited with a non-zero exit code.
type ExitError struct {
	Code   int
	Stderr string
	Err    error
}

func (e *ExitError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("exit status %d: %s", e.Code, e.Stderr)
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

// Unwrap lets callers match ErrNonZeroExit or inspect the underlying exec.ExitError.
func (e *ExitError) Unwrap() []error {
	return []error{ErrNonZeroExit, e.Err}
}

// CommandRunner runs a fixed local command for each triggered pull request.
// It satisfies loop.Runner.
type CommandRunner struct {
	name string
	args []string
}

// NewCommandRunner constructs a CommandRunner for name and args.
func NewCommandRunner(name string, args ...string) (*CommandRunner, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, ErrEmptyCommand
	}
	return &CommandRunner{
		name: trimmed,
		args: slices.Clone(args),
	}, nil
}

// NewEchoRunner constructs the initial MVP runner executing `echo 1`.
func NewEchoRunner() *CommandRunner {
	return &CommandRunner{
		name: "echo",
		args: []string{"1"},
	}
}

// Command returns the human-readable command line.
func (r *CommandRunner) Command() string {
	if len(r.args) == 0 {
		return r.name
	}
	return r.name + " " + strings.Join(r.args, " ")
}

// Model returns the command label so CommandRunner satisfies loop.Runner.
func (r *CommandRunner) Model() string { return r.Command() }

// RunningInString describes how this runner invokes its command.
func (r *CommandRunner) RunningInString() string { return r.Command() }

// Available reports whether the configured executable can be located on PATH.
func (r *CommandRunner) Available(_ context.Context) error {
	if _, err := exec.LookPath(r.name); err != nil {
		return fmt.Errorf("%s: %w: %w", r.name, ErrUnavailable, err)
	}
	return nil
}

// Run executes the command under ctx, passing PR metadata via REVIEW_BOT_*
// environment variables and streaming stdout lines to emit when non-nil. The
// command is fixed, so it ignores the prompt file. If ctx expires or is
// canceled, Run kills the command's entire process group.
func (r *CommandRunner) Run(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(line string)) error {
	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}
	var onStdout func(line string, truncated bool)
	if emit != nil {
		onStdout = func(line string, _ bool) {
			emit(line)
		}
	}
	return runProcess(ctx, r.name, r.args, r.Command(), prEnv(pr), onStdout, &stderr)
}

func checkCLIAvailable(ctx context.Context, binary string) error {
	if _, err := exec.LookPath(binary); err != nil {
		return fmt.Errorf("%s: %w: %w", binary, ErrUnavailable, err)
	}
	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}
	if err := runProcess(ctx, binary, []string{"--version"}, binary+" --version", os.Environ(), nil, &stderr); err != nil {
		return fmt.Errorf("%s: %w: %w", binary, ErrUnavailable, err)
	}
	return nil
}

func prEnv(pr trigger.PullRequest) []string {
	return append(
		os.Environ(),
		"REVIEW_BOT_REPO="+pr.Repo().FullName(),
		"REVIEW_BOT_REPO_URL="+pr.Repo().URL(),
		"REVIEW_BOT_REPO_ID="+strconv.FormatInt(pr.Repo().ID(), decimalBase),
		"REVIEW_BOT_PR_NUMBER="+strconv.Itoa(pr.Number()),
	)
}

// runProcess executes name with args inside its own process group. Stdin is
// left nil so os/exec connects it directly to os.DevNull. When onStdout or
// stderr is nil, the corresponding stream also connects directly to os.DevNull.
func runProcess(
	ctx context.Context,
	name string,
	args []string,
	label string,
	env []string,
	onStdout func(line string, truncated bool),
	stderr *limitedBuffer,
) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = processWaitDelay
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
	cmd.Env = env

	var stdoutWriter *lineWriter
	if onStdout != nil {
		stdoutWriter = &lineWriter{
			buf:        nil,
			limit:      maxParsedLineBytes,
			discarding: false,
			onLine:     onStdout,
		}
		cmd.Stdout = stdoutWriter
	}
	if stderr != nil {
		cmd.Stderr = stderr
	}

	err := cmd.Run()
	if stdoutWriter != nil {
		stdoutWriter.Flush()
	}
	if err == nil {
		return nil
	}

	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w (%w)", label, ErrTimedOut, context.DeadlineExceeded)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("%s: %w", label, ctx.Err())
	}

	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		var captured string
		if stderr != nil {
			captured = strings.TrimSpace(stderr.buf.String())
		}
		return &ExitError{
			Code:   exitErr.ExitCode(),
			Stderr: captured,
			Err:    exitErr,
		}
	}

	return fmt.Errorf("start %s: %w", label, err)
}

// lineWriter is a non-failing io.Writer that splits incoming bytes on '\n',
// caps buffered line memory at limit, and discards any oversized line tail
// straight to the next newline so a child process pipe can never stall.
type lineWriter struct {
	buf        []byte
	limit      int
	discarding bool
	onLine     func(line string, truncated bool)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	rest := p
	for len(rest) > 0 {
		idx := bytes.IndexByte(rest, '\n')
		if idx < 0 {
			w.appendChunk(rest)
			break
		}
		w.appendChunk(rest[:idx])
		w.emitBuffered()
		rest = rest[idx+1:]
	}
	return len(p), nil
}

func (w *lineWriter) Flush() {
	if len(w.buf) > 0 || w.discarding {
		w.emitBuffered()
	}
}

func (w *lineWriter) appendChunk(chunk []byte) {
	if w.discarding || len(chunk) == 0 {
		return
	}
	remaining := w.limit - len(w.buf)
	if remaining <= 0 {
		w.discarding = true
		return
	}
	if len(chunk) > remaining {
		w.buf = append(w.buf, chunk[:remaining]...)
		w.discarding = true
		return
	}
	w.buf = append(w.buf, chunk...)
}

func (w *lineWriter) emitBuffered() {
	line := strings.TrimRight(string(w.buf), "\r")
	truncated := w.discarding
	w.buf = w.buf[:0]
	w.discarding = false
	if line != "" {
		w.onLine(line, truncated)
	}
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}
