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

func TestNewAgyRunnerValidatesPromptFile(t *testing.T) {
	t.Parallel()

	if _, err := NewAgyRunner(""); !errors.Is(err, ErrEmptyPromptFile) {
		t.Fatalf("empty path error = %v, want ErrEmptyPromptFile", err)
	}

	missing := filepath.Join(t.TempDir(), "missing.md")
	if _, err := NewAgyRunner(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file error = %v, want os.ErrNotExist", err)
	}
}

func TestAgyRunnerInvokesBinaryAndStreamsNDJSON(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review carefully\n"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	argsFile := filepath.Join(dir, "args.txt")
	ndjsonFile := filepath.Join(dir, "stream.ndjson")
	hugeLine := `{"event":"step_update","step_update":{"step_index":9,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"output":"` + strings.Repeat("a", maxParsedLineBytes+1024) + `"}}}`
	ndjson := strings.Join([]string{
		`{"event":"init","init":{"model":"gemini-4-neon-xhigh","permission_mode":"always-proceed"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","thinking_delta":"checking..."}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","step_type":"agent_response","thinking_delta":"more..."}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"gh pr diff 7"}}}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"gh pr diff 7"}}}}`,
		hugeLine,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"Posted 2 findings.\nDone."}}`,
		`{"event":"result","result":{"status":"SUCCESS","response":"Posted 2 findings."}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(ndjsonFile, []byte(ndjson), 0o600); err != nil {
		t.Fatalf("write ndjson: %v", err)
	}

	fakeAgy := filepath.Join(dir, "fake-agy.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\ncat " + ndjsonFile + "\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}

	runner, err := NewAgyRunner(promptFile)
	if err != nil {
		t.Fatalf("NewAgyRunner: %v", err)
	}
	if runner.Model() != "gemini-4-neon-xhigh" {
		t.Fatalf("Model() = %q, want gemini-4-neon-xhigh", runner.Model())
	}
	if got := runner.RunningInString(); got != "agy -p" {
		t.Fatalf("RunningInString() = %q, want %q", got, "agy -p")
	}
	runner.binary = fakeAgy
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
	gotArgs := strings.Split(strings.TrimSuffix(string(gotRaw), "\n"), "\n")
	wantArgs := []string{
		"-p", "The PR number is 7. You're running in the `agy -p` mode. Review carefully",
		"--dangerously-skip-permissions",
		"--model", "gemini-4-neon-xhigh",
		"--output-format", "stream-json",
	}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("argv = %q, want %q", gotArgs, wantArgs)
	}

	wantEmitted := []string{
		"session started (gemini-4-neon-xhigh)",
		"thinking...",
		"run_command: gh pr diff 7",
		"Posted 2 findings.",
		"done: Posted 2 findings.",
	}
	if !slices.Equal(emitted, wantEmitted) {
		t.Fatalf("emitted = %q, want %q", emitted, wantEmitted)
	}
}

func TestAgyRunnerSurfacesErrorsAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("status ERROR fails even on exit 0", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		promptFile := filepath.Join(dir, "claude.md")
		if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		fakeAgy := filepath.Join(dir, "err-agy.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"event\":\"result\",\"result\":{\"status\":\"ERROR\",\"error\":\"quota exceeded\"}}'\nexit 0\n"
		if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake agy: %v", err)
		}

		runner, err := NewAgyRunner(promptFile)
		if err != nil {
			t.Fatalf("NewAgyRunner: %v", err)
		}
		runner.binary = fakeAgy

		runErr := runner.Run(t.Context(), testPR(t), nil)
		if !errors.Is(runErr, ErrAgyResult) || !strings.Contains(runErr.Error(), "quota exceeded") {
			t.Fatalf("Run() error = %v, want ErrAgyResult with quota exceeded", runErr)
		}
	})

	t.Run("ERROR: prefix response fails even on exit 0", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		promptFile := filepath.Join(dir, "claude.md")
		if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		fakeAgy := filepath.Join(dir, "prefix-agy.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"ERROR: cannot post review\"}}'\nexit 0\n"
		if err := os.WriteFile(fakeAgy, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake agy: %v", err)
		}

		runner, err := NewAgyRunner(promptFile)
		if err != nil {
			t.Fatalf("NewAgyRunner: %v", err)
		}
		runner.binary = fakeAgy

		runErr := runner.Run(t.Context(), testPR(t), nil)
		if !errors.Is(runErr, ErrAgyResult) || !strings.Contains(runErr.Error(), "cannot post review") {
			t.Fatalf("Run() error = %v, want ErrAgyResult with cannot post review", runErr)
		}
	})

	t.Run("timeout kills agy process", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		promptFile := filepath.Join(dir, "claude.md")
		if err := os.WriteFile(promptFile, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		fakeAgy := filepath.Join(dir, "slow-agy.sh")
		if err := os.WriteFile(fakeAgy, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil {
			t.Fatalf("write fake agy: %v", err)
		}

		runner, err := NewAgyRunner(promptFile)
		if err != nil {
			t.Fatalf("NewAgyRunner: %v", err)
		}
		runner.binary = fakeAgy

		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()

		runErr := runner.Run(ctx, testPR(t), nil)
		if !errors.Is(runErr, ErrTimedOut) || !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want ErrTimedOut + context.DeadlineExceeded", runErr)
		}
	})
}
