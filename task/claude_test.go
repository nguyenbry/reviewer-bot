package task

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestNewClaudeRunnerValidatesPromptFile(t *testing.T) {
	t.Parallel()

	if _, err := NewClaudeRunner(""); !errors.Is(err, ErrEmptyPromptFile) {
		t.Fatalf("empty path error = %v, want ErrEmptyPromptFile", err)
	}

	missing := filepath.Join(t.TempDir(), "missing.txt")
	if _, err := NewClaudeRunner(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file error = %v, want os.ErrNotExist", err)
	}

	blank := filepath.Join(t.TempDir(), "blank.txt")
	if err := os.WriteFile(blank, []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatalf("write blank file: %v", err)
	}
	if _, err := NewClaudeRunner(blank); !errors.Is(err, ErrEmptyPrompt) {
		t.Fatalf("blank file error = %v, want ErrEmptyPrompt", err)
	}
}

func TestClaudeRunnerInvokesBinaryAndStreamsNDJSON(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review this PR carefully:\n"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	argsFile := filepath.Join(dir, "args.txt")
	ndjsonFile := filepath.Join(dir, "stream.ndjson")
	hugePayload := strings.Repeat("x", maxParsedLineBytes+1024)
	ndjson := strings.Join([]string{
		`{"type":"system","subtype":"init","model":"claude-opus-5-5"}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking"},{"type":"tool_use","name":"Bash","input":{"command":"gh pr diff 7"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","content":"` + hugePayload + `"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"api/main.go"}},{"type":"text","text":"Looks clean overall.\nSecond line."}]}}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"Approved with 0 findings"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(ndjsonFile, []byte(ndjson), 0o600); err != nil {
		t.Fatalf("write ndjson fixture: %v", err)
	}

	fakeClaude := filepath.Join(dir, "fake-claude.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\ncat " + ndjsonFile + "\necho noisy-stderr >&2\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner, err := NewClaudeRunner(promptFile)
	if err != nil {
		t.Fatalf("NewClaudeRunner: %v", err)
	}
	if got := runner.RunningInString(); got != "claude -p" {
		t.Fatalf("RunningInString() = %q, want %q", got, "claude -p")
	}
	runner.binary = fakeClaude
	if err := runner.Available(t.Context()); err != nil {
		t.Fatalf("Available() error = %v", err)
	}

	var emitted []string
	if err := runner.Run(t.Context(), testPR(t), func(line string) {
		emitted = append(emitted, line)
	}); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	gotRaw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read recorded args: %v", err)
	}
	gotLines := strings.Split(strings.TrimSuffix(string(gotRaw), "\n"), "\n")
	wantLines := []string{
		"-p",
		"--dangerously-skip-permissions",
		"--model", claudeModel,
		"--effort", claudeEffort,
		"--output-format", "stream-json",
		"--verbose",
		"The PR number is 7. You're running in the `claude -p` mode. Review this PR carefully:",
	}
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("argv = %q, want %q", gotLines, wantLines)
	}

	wantEmitted := []string{
		"session started (claude-opus-5-5)",
		"thinking...",
		"Bash: gh pr diff 7",
		"Read: api/main.go",
		"Looks clean overall.",
		"done: Approved with 0 findings",
	}
	if !slices.Equal(emitted, wantEmitted) {
		t.Fatalf("emitted = %q, want %q", emitted, wantEmitted)
	}

	// Editing the prompt file takes effect on the next run without restart.
	if err := os.WriteFile(promptFile, []byte("Updated prompt"), 0o600); err != nil {
		t.Fatalf("update prompt file: %v", err)
	}
	if err := runner.Run(t.Context(), testPR(t), nil); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	gotRaw, err = os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read second recorded args: %v", err)
	}
	gotLines = strings.Split(strings.TrimSuffix(string(gotRaw), "\n"), "\n")
	wantLines[len(wantLines)-1] = "The PR number is 7. You're running in the `claude -p` mode. Updated prompt"
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("second argv = %q, want %q", gotLines, wantLines)
	}
}

func TestClaudeRunnerCapturesStderrOnNonZeroExit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	fakeClaude := filepath.Join(dir, "fail-claude.sh")
	script := "#!/bin/sh\necho 'invalid model' >&2\nexit 3\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner, err := NewClaudeRunner(promptFile)
	if err != nil {
		t.Fatalf("NewClaudeRunner: %v", err)
	}
	runner.binary = fakeClaude

	runErr := runner.Run(t.Context(), testPR(t), func(string) {})
	if !errors.Is(runErr, ErrNonZeroExit) {
		t.Fatalf("Run() error = %v, want ErrNonZeroExit", runErr)
	}
	var exitErr *ExitError
	if !errors.As(runErr, &exitErr) {
		t.Fatalf("expected *ExitError, got %T", runErr)
	}
	if exitErr.Code != 3 {
		t.Fatalf("exit code = %d, want 3", exitErr.Code)
	}
	if exitErr.Stderr != "invalid model" {
		t.Fatalf("stderr = %q, want %q", exitErr.Stderr, "invalid model")
	}
}

func TestClaudeRunnerSurfacesStreamResultError(t *testing.T) {
	t.Parallel()

	t.Run("non-zero exit with empty stderr falls back to result error", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		promptFile := filepath.Join(dir, "claude.md")
		if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		fakeClaude := filepath.Join(dir, "result-err-exit1.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":true,\"result\":\"Credit balance is too low\"}'\nexit 1\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}

		runner, err := NewClaudeRunner(promptFile)
		if err != nil {
			t.Fatalf("NewClaudeRunner: %v", err)
		}
		runner.binary = fakeClaude

		runErr := runner.Run(t.Context(), testPR(t), nil)
		var exitErr *ExitError
		if !errors.As(runErr, &exitErr) {
			t.Fatalf("expected *ExitError, got %v", runErr)
		}
		if exitErr.Code != 1 || exitErr.Stderr != "Credit balance is too low" {
			t.Fatalf("ExitError = %+v, want code=1 stderr=%q", exitErr, "Credit balance is too low")
		}
	})

	t.Run("zero exit with is_error result still returns error", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		promptFile := filepath.Join(dir, "claude.md")
		if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		fakeClaude := filepath.Join(dir, "result-err-exit0.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":true,\"result\":\"Rate limited\"}'\nexit 0\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}

		runner, err := NewClaudeRunner(promptFile)
		if err != nil {
			t.Fatalf("NewClaudeRunner: %v", err)
		}
		runner.binary = fakeClaude

		runErr := runner.Run(t.Context(), testPR(t), nil)
		if !errors.Is(runErr, ErrClaudeResult) {
			t.Fatalf("Run() error = %v, want ErrClaudeResult", runErr)
		}
		if !strings.Contains(runErr.Error(), "Rate limited") {
			t.Fatalf("error %q missing result message", runErr.Error())
		}
	})

	t.Run("zero exit with ERROR: prefix result returns error", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		promptFile := filepath.Join(dir, "claude.md")
		if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		fakeClaude := filepath.Join(dir, "result-prefix-err.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":false,\"result\":\"ERROR: gh account cannot comment on PR\"}'\nexit 0\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}

		runner, err := NewClaudeRunner(promptFile)
		if err != nil {
			t.Fatalf("NewClaudeRunner: %v", err)
		}
		runner.binary = fakeClaude

		runErr := runner.Run(t.Context(), testPR(t), nil)
		if !errors.Is(runErr, ErrClaudeResult) {
			t.Fatalf("Run() error = %v, want ErrClaudeResult", runErr)
		}
		if !strings.Contains(runErr.Error(), "gh account cannot comment on PR") {
			t.Fatalf("error %q missing reason", runErr.Error())
		}
	})
}

func TestClaudeRunnerTimeoutKillsProcess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	fakeClaude := filepath.Join(dir, "slow-claude.sh")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner, err := NewClaudeRunner(promptFile)
	if err != nil {
		t.Fatalf("NewClaudeRunner: %v", err)
	}
	runner.binary = fakeClaude

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()

	runErr := runner.Run(ctx, testPR(t), func(string) {})
	if !errors.Is(runErr, ErrTimedOut) || !errors.Is(runErr, context.DeadlineExceeded) {
		t.Fatalf("Run() error = %v, want ErrTimedOut + context.DeadlineExceeded", runErr)
	}
}

func TestClaudeRunnerAvailableDetectsMissingAndFailingBinary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	runner, err := NewClaudeRunner(promptFile)
	if err != nil {
		t.Fatalf("NewClaudeRunner: %v", err)
	}

	runner.binary = filepath.Join(dir, "no-such-binary")
	if err := runner.Available(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing binary err = %v, want ErrUnavailable", err)
	}

	broken := filepath.Join(dir, "broken-claude.sh")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho broken >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatalf("write broken binary: %v", err)
	}
	runner.binary = broken
	if err := runner.Available(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failing binary err = %v, want ErrUnavailable", err)
	}
}
