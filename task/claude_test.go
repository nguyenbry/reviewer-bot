package task

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
)

func TestClaudeRunnerInvokesBinaryAndStreamsNDJSON(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	promptFile := filepath.Join(dir, "claude.md")
	if err := os.WriteFile(promptFile, []byte("Review this PR carefully:\n"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	argsFile := filepath.Join(dir, "args.txt")
	stdinFile := filepath.Join(dir, "stdin.jsonl")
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
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\nhead -n 1 > " + stdinFile + "\ncat " + ndjsonFile + "\necho noisy-stderr >&2\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	file, err := prompt.Open(promptFile)
	if err != nil {
		t.Fatalf("prompt.Open: %v", err)
	}
	runner := NewClaudeRunner()
	if got := runner.RunningInString(); got != "claude -p" {
		t.Fatalf("RunningInString() = %q, want %q", got, "claude -p")
	}
	runner.binary = fakeClaude
	if err := runner.Available(t.Context()); err != nil {
		t.Fatalf("Available() error = %v", err)
	}

	var emitted []string
	if err := runner.Run(t.Context(), testPR(t), file, func(line string) {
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
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--permission-prompts", "host",
	}
	if !slices.Equal(gotLines, wantLines) {
		t.Fatalf("argv = %q, want %q", gotLines, wantLines)
	}

	stdinRaw, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatalf("read stdin prompt: %v", err)
	}
	var gotUser claudeUserInput
	if err := json.Unmarshal(stdinRaw, &gotUser); err != nil {
		t.Fatalf("unmarshal stdin prompt %q: %v", string(stdinRaw), err)
	}
	wantPrompt := "The PR number is 7. You're running in the `claude -p` mode. Review this PR carefully:"
	if gotUser.Type != "user" || gotUser.Message.Content != wantPrompt {
		t.Fatalf("stdin user message = %+v, want %q", gotUser, wantPrompt)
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
	if err := runner.Run(t.Context(), testPR(t), file, nil); err != nil {
		t.Fatalf("second Run() error = %v", err)
	}
	stdinRaw, err = os.ReadFile(stdinFile)
	if err != nil {
		t.Fatalf("read second stdin prompt: %v", err)
	}
	var gotSecond claudeUserInput
	if err := json.Unmarshal(stdinRaw, &gotSecond); err != nil {
		t.Fatalf("unmarshal second stdin prompt: %v", err)
	}
	wantSecond := "The PR number is 7. You're running in the `claude -p` mode. Updated prompt"
	if gotSecond.Message.Content != wantSecond {
		t.Fatalf("second prompt = %q, want %q", gotSecond.Message.Content, wantSecond)
	}
}

func TestClaudeRunnerCapturesStderrOnNonZeroExit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := testPrompt(t, "Review PR")

	fakeClaude := filepath.Join(dir, "fail-claude.sh")
	script := "#!/bin/sh\necho 'invalid model' >&2\nexit 3\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner := NewClaudeRunner()
	runner.binary = fakeClaude

	runErr := runner.Run(t.Context(), testPR(t), file, func(string) {})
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
		file := testPrompt(t, "Review PR")
		fakeClaude := filepath.Join(dir, "result-err-exit1.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":true,\"result\":\"Credit balance is too low\"}'\nexit 1\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}

		runner := NewClaudeRunner()
		runner.binary = fakeClaude

		runErr := runner.Run(t.Context(), testPR(t), file, nil)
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
		file := testPrompt(t, "Review PR")
		fakeClaude := filepath.Join(dir, "result-err-exit0.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":true,\"result\":\"Rate limited\"}'\nexit 0\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}

		runner := NewClaudeRunner()
		runner.binary = fakeClaude

		runErr := runner.Run(t.Context(), testPR(t), file, nil)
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
		file := testPrompt(t, "Review PR")
		fakeClaude := filepath.Join(dir, "result-prefix-err.sh")
		script := "#!/bin/sh\nprintf '%s\\n' '{\"type\":\"result\",\"is_error\":false,\"result\":\"ERROR: gh account cannot comment on PR\"}'\nexit 0\n"
		if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}

		runner := NewClaudeRunner()
		runner.binary = fakeClaude

		runErr := runner.Run(t.Context(), testPR(t), file, nil)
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
	file := testPrompt(t, "Review PR")

	fakeClaude := filepath.Join(dir, "slow-claude.sh")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner := NewClaudeRunner()
	runner.binary = fakeClaude

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()

	runErr := runner.Run(ctx, testPR(t), file, func(string) {})
	if !errors.Is(runErr, ErrTimedOut) || !errors.Is(runErr, context.DeadlineExceeded) {
		t.Fatalf("Run() error = %v, want ErrTimedOut + context.DeadlineExceeded", runErr)
	}
}

func TestClaudeRunnerAvailableDetectsMissingAndFailingBinary(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	runner := NewClaudeRunner()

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

func TestHelperFakeClaudeControl(t *testing.T) {
	recFile := os.Getenv("REVIEW_BOT_FAKE_CLAUDE_RECORD")
	if recFile == "" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	if !sc.Scan() {
		os.Exit(2)
	}
	// Send a permission control_request, then an AskUserQuestion control_request.
	fmt.Println(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"gh api --method POST"}}}`)
	var responses []string
	if sc.Scan() {
		responses = append(responses, sc.Text())
	}
	fmt.Println(`{"type":"control_request","request_id":"req-2","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"header":"Review style","question":"Post inline comments?","options":[{"label":"Yes","description":"One per finding"},{"label":"No","description":"Summary only"}]}]}}}`)
	if sc.Scan() {
		responses = append(responses, sc.Text())
	}
	_ = os.WriteFile(recFile, []byte(strings.Join(responses, "\n")+"\n"), 0o600)
	fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"Posted review"}`)
	os.Exit(0)
}

func TestClaudeRunnerHandlesBidirectionalControlRequests(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	recFile := filepath.Join(dir, "responses.jsonl")
	wrapper := filepath.Join(dir, "fake-claude-ctrl.sh")
	script := fmt.Sprintf("#!/bin/sh\nREVIEW_BOT_FAKE_CLAUDE_RECORD=%q exec %q -test.run='^TestHelperFakeClaudeControl$' -- \"$@\"\n", recFile, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	runner := NewClaudeRunner()
	runner.binary = wrapper

	var seen []loop.PromptRequest
	err := runner.RunInteractive(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil,
		func(_ context.Context, req loop.PromptRequest) (loop.Answer, error) {
			seen = append(seen, req)
			if req.Kind == loop.InteractionPermission {
				return loop.Answer{OptionID: "allow", Text: ""}, nil
			}
			return loop.Answer{OptionID: "1", Text: ""}, nil
		})
	if err != nil {
		t.Fatalf("RunInteractive() error = %v", err)
	}
	if len(seen) != 2 || seen[0].Kind != loop.InteractionPermission || seen[1].Kind != loop.InteractionQuestion {
		t.Fatalf("seen requests = %+v, want [permission, question]", seen)
	}

	raw, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read recorded control responses: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, `"request_id":"req-1"`) || !strings.Contains(text, `"behavior":"allow"`) ||
		!strings.Contains(text, `"request_id":"req-2"`) || !strings.Contains(text, `"Post inline comments?":"Yes"`) {
		t.Fatalf("recorded control responses = %s", text)
	}
}

func TestClaudeRunnerDisableMCPPassesStrictMCPConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	fakeClaude := filepath.Join(dir, "fake-claude.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\nhead -n 1 > /dev/null\nprintf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"ok\"}'\n"
	if err := os.WriteFile(fakeClaude, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}

	runner := NewClaudeRunnerWithOptions(ClaudeOptions{DisableMCP: true})
	runner.binary = fakeClaude
	if err := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review"), nil); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	if !slices.Contains(strings.Split(strings.TrimSpace(string(raw)), "\n"), "--strict-mcp-config") {
		t.Fatalf("argv = %q, want --strict-mcp-config", string(raw))
	}
}
