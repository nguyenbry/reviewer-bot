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

func TestNewCodexRunnerValidatesPromptFile(t *testing.T) {
	t.Parallel()

	if _, err := NewCodexRunner("   "); !errors.Is(err, ErrEmptyPromptFile) {
		t.Fatalf("NewCodexRunner(blank) err = %v, want ErrEmptyPromptFile", err)
	}

	missing := filepath.Join(t.TempDir(), "does-not-exist.md")
	if _, err := NewCodexRunner(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NewCodexRunner(missing) err = %v, want os.ErrNotExist", err)
	}

	emptyFile := filepath.Join(t.TempDir(), "empty.md")
	if err := os.WriteFile(emptyFile, []byte(" \n\t "), 0o600); err != nil {
		t.Fatalf("write empty prompt: %v", err)
	}
	if _, err := NewCodexRunner(emptyFile); !errors.Is(err, ErrEmptyPrompt) {
		t.Fatalf("NewCodexRunner(empty) err = %v, want ErrEmptyPrompt", err)
	}
}

func TestCodexRunnerInvokesExecWithExpectedFlags(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review this PR thoroughly.\n"), 0o600); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	argsFile := filepath.Join(dir, "args.txt")
	fakeCodex := filepath.Join(dir, "fake-codex.sh")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"" + argsFile + "\"\n" +
		"printf '{\"type\":\"thread.started\",\"thread_id\":\"t-1\"}\\n'\n" +
		"printf '{\"type\":\"turn.completed\"}\\n'\n"
	if err := os.WriteFile(fakeCodex, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	runner, err := NewCodexRunner(promptFile)
	if err != nil {
		t.Fatalf("NewCodexRunner: %v", err)
	}
	if got := runner.Model(); got != codexModel {
		t.Fatalf("Model() = %q, want %q", got, codexModel)
	}
	if got := runner.RunningInString(); got != "codex exec" {
		t.Fatalf("RunningInString() = %q, want %q", got, "codex exec")
	}
	runner.binary = fakeCodex
	if err := runner.Available(t.Context()); err != nil {
		t.Fatalf("Available() error = %v", err)
	}

	if err := runner.Run(t.Context(), testPR(t), nil); err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	wantArgs := []string{
		"exec",
		"--dangerously-bypass-approvals-and-sandbox",
		"--ephemeral",
		"--skip-git-repo-check",
		"--model", "gpt-6.3-astra",
		"-c", `model_reasoning_effort="xhigh"`,
		"--json",
		"The PR number is 7. You're running in the `codex exec` mode. Review this PR thoroughly.",
	}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("argv = %#v, want %#v", gotArgs, wantArgs)
	}
}

func TestCodexRunnerStreamsJSONLAndSkipsOversizedLines(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review"), 0o600); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	hugePayload := strings.Repeat("x", maxParsedLineBytes+1024)
	streamFile := filepath.Join(dir, "stream.jsonl")
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th_1"}`,
		`{"type":"item.started","item":{"id":"i1","type":"command_execution","command":"gh pr view 88"}}`,
		`{"type":"item.completed","item":{"id":"i1","type":"command_execution","command":"gh pr view 88","aggregated_output":"` + hugePayload + `","exit_code":0,"status":"completed"}}`,
		`{"type":"item.started","item":{"id":"i2","type":"mcp_tool_call","server":"linear","tool":"get_issue"}}`,
		`{"type":"item.completed","item":{"id":"i2","type":"mcp_tool_call","server":"linear","tool":"get_issue"}}`,
		`{"type":"item.completed","item":{"id":"i3","type":"file_change","changes":[{"path":"api/handler.go","kind":"update"}]}}`,
		`{"type":"item.completed","item":{"id":"i4","type":"reasoning","text":"Checking edge cases\nmore detail"}}`,
		`{"type":"item.completed","item":{"id":"i5","type":"agent_message","text":"Posted review with 2 comments."}}`,
		`{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":20}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(streamFile, []byte(stream), 0o600); err != nil {
		t.Fatalf("write stream: %v", err)
	}

	fakeCodex := filepath.Join(dir, "fake-codex.sh")
	script := "#!/bin/sh\ncat \"" + streamFile + "\"\n"
	if err := os.WriteFile(fakeCodex, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	runner, err := NewCodexRunner(promptFile)
	if err != nil {
		t.Fatalf("NewCodexRunner: %v", err)
	}
	runner.binary = fakeCodex

	var emitted []string
	err = runner.Run(t.Context(), testPR(t), func(line string) {
		emitted = append(emitted, line)
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	want := []string{
		"session started (gpt-6.3-astra)",
		"cmd: gh pr view 88",
		"linear/get_issue",
		"edit: api/handler.go",
		"Checking edge cases",
		"Posted review with 2 comments.",
		"done",
	}
	if !slices.Equal(emitted, want) {
		t.Fatalf("emitted = %#v, want %#v", emitted, want)
	}
}

func TestCodexRunnerReportsTurnFailedAndErrorPrefixedMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		lines     []string
		exitCode  int
		wantErr   error
		wantMatch string
	}{
		{
			name: "turn failed on zero exit",
			lines: []string{
				`{"type":"thread.started","thread_id":"th_1"}`,
				`{"type":"turn.failed","error":{"message":"rate limit exceeded"}}`,
			},
			exitCode:  0,
			wantErr:   ErrCodexResult,
			wantMatch: "rate limit exceeded",
		},
		{
			name: "turn failed populates exit error when stderr is empty",
			lines: []string{
				`{"type":"turn.failed","error":{"message":"authentication expired"}}`,
			},
			exitCode:  1,
			wantErr:   nil,
			wantMatch: "authentication expired",
		},
		{
			name: "final ERROR prefixed agent message fails run",
			lines: []string{
				`{"type":"thread.started","thread_id":"th_1"}`,
				`{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"ERROR: gh auth missing"}}`,
				`{"type":"turn.completed"}`,
			},
			exitCode:  0,
			wantErr:   ErrCodexResult,
			wantMatch: "gh auth missing",
		},
		{
			name: "earlier ERROR message overwritten by successful final message",
			lines: []string{
				`{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"ERROR: retrying once"}}`,
				`{"type":"item.completed","item":{"id":"m2","type":"agent_message","text":"Review submitted cleanly."}}`,
				`{"type":"turn.completed"}`,
			},
			exitCode:  0,
			wantErr:   nil,
			wantMatch: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			promptFile := filepath.Join(dir, "claude.md")
			if err := os.WriteFile(promptFile, []byte("Review"), 0o600); err != nil {
				t.Fatalf("write prompt: %v", err)
			}

			streamFile := filepath.Join(dir, "stream.jsonl")
			if err := os.WriteFile(streamFile, []byte(strings.Join(tc.lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatalf("write stream: %v", err)
			}

			fakeCodex := filepath.Join(dir, "fake-codex.sh")
			exitLine := "exit 0\n"
			if tc.exitCode != 0 {
				exitLine = "exit 1\n"
			}
			script := "#!/bin/sh\ncat \"" + streamFile + "\"\n" + exitLine
			if err := os.WriteFile(fakeCodex, []byte(script), 0o700); err != nil {
				t.Fatalf("write fake codex: %v", err)
			}

			runner, err := NewCodexRunner(promptFile)
			if err != nil {
				t.Fatalf("NewCodexRunner: %v", err)
			}
			runner.binary = fakeCodex

			runErr := runner.Run(t.Context(), testPR(t), nil)
			if tc.wantMatch == "" {
				if runErr != nil {
					t.Fatalf("Run() error = %v, want nil", runErr)
				}
				return
			}
			if runErr == nil {
				t.Fatalf("Run() error = nil, want error containing %q", tc.wantMatch)
			}
			if tc.wantErr != nil && !errors.Is(runErr, tc.wantErr) {
				t.Fatalf("Run() error = %v, want %v", runErr, tc.wantErr)
			}
			if !strings.Contains(runErr.Error(), tc.wantMatch) {
				t.Fatalf("Run() error = %q, want substring %q", runErr.Error(), tc.wantMatch)
			}
		})
	}
}

func TestCodexRunnerTimeoutKillsProcessGroup(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review"), 0o600); err != nil {
		t.Fatalf("write prompt: %v", err)
	}

	fakeCodex := filepath.Join(dir, "fake-codex.sh")
	script := "#!/bin/sh\nsleep 30\n"
	if err := os.WriteFile(fakeCodex, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}

	runner, err := NewCodexRunner(promptFile)
	if err != nil {
		t.Fatalf("NewCodexRunner: %v", err)
	}
	runner.binary = fakeCodex

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	runErr := runner.Run(ctx, testPR(t), nil)
	if !errors.Is(runErr, ErrTimedOut) {
		t.Fatalf("Run() error = %v, want ErrTimedOut", runErr)
	}
}
