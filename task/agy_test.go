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
)

// TestHelperFakeACP acts as a mock `agy acp --stdio` server when invoked with
// REVIEW_BOT_FAKE_ACP_MODE set.
func TestHelperFakeACP(t *testing.T) {
	mode := os.Getenv("REVIEW_BOT_FAKE_ACP_MODE")
	if mode == "" {
		return
	}
	if slices.Contains(os.Args, "--version") {
		fmt.Println("agy 1.6.0-fake")
		os.Exit(0)
	}

	if argsFile := os.Getenv("REVIEW_BOT_FAKE_ACP_ARGS"); argsFile != "" {
		// Record CLI flags passed after `--`.
		var passed []string
		afterSep := false
		for _, a := range os.Args[1:] {
			if !afterSep {
				if a == "--" {
					afterSep = true
				}
				continue
			}
			passed = append(passed, a)
		}
		_ = os.WriteFile(argsFile, []byte(strings.Join(passed, "\n")+"\n"), 0o600)
	}

	if mode == "sleep" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}

	sc := bufio.NewScanner(os.Stdin)
	write := func(v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			os.Exit(2)
		}
		fmt.Println(string(raw))
	}

	var prompts []string
	var permChoice string

	for sc.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}

		switch req.Method {
		case "initialize":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": 1}})
		case "session/new":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"sessionId": "sess-1"}})
		case "session/set_model":
			write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case "session/prompt":
			var p acpPromptParams
			_ = json.Unmarshal(req.Params, &p)
			if len(p.Prompt) > 0 {
				prompts = append(prompts, p.Prompt[0].Text)
			}

			switch mode {
			case "basic":
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "agent_thought_chunk", "messageId": "m1", "content": map[string]any{"type": "text", "text": "thinking"}},
				}})
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc1", "name": "run_command", "args": map[string]any{"CommandLine": "gh pr diff 7"}},
				}})
				// Oversized line should be discarded safely.
				fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"huge":"%s"}}`+"\n", strings.Repeat("x", maxParsedLineBytes+1024))
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Posted 2 findings."}},
				}})
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})

			case "permission":
				write(map[string]any{
					"jsonrpc": "2.0",
					"id":      "perm-1",
					"method":  "session/request_permission",
					"params": map[string]any{
						"sessionId": "sess-1",
						"toolCall": map[string]any{
							"toolCallId": "tc-post",
							"name":       "run_command",
							"title":      "gh api repos/acme/app/pulls/7/reviews --method POST",
							"args": map[string]any{
								"CommandLine": "gh api repos/acme/app/pulls/7/reviews --method POST",
								"toolSummary": "Post formal GitHub review",
							},
						},
						"options": []map[string]any{
							{"optionId": "allow", "name": "Allow", "kind": "allow_once"},
							{"optionId": "deny", "name": "Deny", "kind": "reject_once"},
						},
					},
				})
				// Wait for the client's permission response.
				if sc.Scan() {
					var resp struct {
						Result struct {
							Outcome struct {
								OptionID string `json:"optionId"`
							} `json:"outcome"`
						} `json:"result"`
					}
					_ = json.Unmarshal(sc.Bytes(), &resp)
					permChoice = resp.Result.Outcome.OptionID
				}
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Choice=" + permChoice}},
				}})
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})

			case "ask_question":
				if len(prompts) == 1 {
					write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
						"sessionId": "sess-1",
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "tc-ask",
							"name":          "ask_question",
							"status":        "pending",
							"args": map[string]any{
								"questions": []map[string]any{
									{"question": "Post review as draft or comment?", "options": []string{"Comment", "Draft"}},
								},
							},
						},
					}})
					write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
				} else {
					write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
						"sessionId": "sess-1",
						"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Answered=" + prompts[1]}},
					}})
					write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
				}

			case "rpc_error":
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": "quota exceeded"}})

			case "error_prefix":
				write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
					"sessionId": "sess-1",
					"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ERROR: cannot post review"}},
				}})
				write(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})

			case "abrupt_eof":
				os.Exit(0)
			}
		}
	}

	if recFile := os.Getenv("REVIEW_BOT_FAKE_ACP_RECORD"); recFile != "" {
		rec := map[string]any{"prompts": prompts, "permChoice": permChoice}
		raw, _ := json.Marshal(rec)
		_ = os.WriteFile(recFile, raw, 0o600)
	}
	os.Exit(0)
}

func makeFakeAgyWrapper(t *testing.T, mode, argsFile, recFile string) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "fake-agy.sh")
	script := fmt.Sprintf("#!/bin/sh\nREVIEW_BOT_FAKE_ACP_MODE=%q REVIEW_BOT_FAKE_ACP_ARGS=%q REVIEW_BOT_FAKE_ACP_RECORD=%q exec %q -test.run='^TestHelperFakeACP$' -- \"$@\"\n",
		mode, argsFile, recFile, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake agy wrapper: %v", err)
	}
	return wrapper
}

func TestAgyRunnerInvokesACPAndStreamsUpdates(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	recFile := filepath.Join(dir, "rec.json")
	file := testPrompt(t, "Review carefully\n")

	runner := NewAgyRunner()
	if runner.Model() != "gemini-4-neon-xhigh" {
		t.Fatalf("Model() = %q, want gemini-4-neon-xhigh", runner.Model())
	}
	if got := runner.RunningInString(); got != "agy acp" {
		t.Fatalf("RunningInString() = %q, want %q", got, "agy acp")
	}
	runner.binary = makeFakeAgyWrapper(t, "basic", argsFile, recFile)

	var emitted []string
	if err := runner.RunInteractive(t.Context(), testPR(t), file, func(line string) {
		emitted = append(emitted, line)
	}, nil); err != nil {
		t.Fatalf("RunInteractive() error = %v", err)
	}

	gotArgsRaw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(gotArgsRaw)), "\n")
	wantArgs := []string{"acp", "--stdio", "--dangerously-skip-permissions"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("argv = %q, want %q", gotArgs, wantArgs)
	}

	wantEmitted := []string{
		"session started (gemini-4-neon-xhigh)",
		"thinking...",
		"run_command: gh pr diff 7",
		"done: Posted 2 findings.",
	}
	if !slices.Equal(emitted, wantEmitted) {
		t.Fatalf("emitted = %q, want %q", emitted, wantEmitted)
	}
}

func TestAgyRunnerHandlesInteractivePermissionsAndQuestions(t *testing.T) {
	t.Parallel()

	t.Run("interactive permission request forwards user choice", func(t *testing.T) {
		t.Parallel()

		recFile := filepath.Join(t.TempDir(), "rec.json")
		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "permission", "", recFile)

		var gotReq loop.PromptRequest
		err := runner.RunInteractive(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil,
			func(_ context.Context, req loop.PromptRequest) (loop.Answer, error) {
				gotReq = req
				return loop.Answer{OptionID: "allow", Text: ""}, nil
			})
		if err != nil {
			t.Fatalf("RunInteractive() error = %v", err)
		}
		if gotReq.Kind != loop.InteractionPermission || gotReq.Title != "Post formal GitHub review" ||
			!strings.Contains(gotReq.Body, "--method POST") || len(gotReq.Options) != 2 {
			t.Fatalf("unexpected permission request: %+v", gotReq)
		}

		raw, err := os.ReadFile(recFile)
		if err != nil {
			t.Fatalf("read record: %v", err)
		}
		if !strings.Contains(string(raw), `"permChoice":"allow"`) {
			t.Fatalf("recorded permission choice = %s, want allow", string(raw))
		}
	})

	t.Run("non-interactive permission request fails loudly instead of reporting success", func(t *testing.T) {
		t.Parallel()

		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "permission", "", "")
		runErr := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil)
		if !errors.Is(runErr, ErrAgyResult) || !strings.Contains(runErr.Error(), "permission required") {
			t.Fatalf("Run() error = %v, want ErrAgyResult naming permission required", runErr)
		}
	})

	t.Run("interactive ask_question sends answer as follow-up session/prompt", func(t *testing.T) {
		t.Parallel()

		recFile := filepath.Join(t.TempDir(), "rec.json")
		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "ask_question", "", recFile)

		var gotReq loop.PromptRequest
		err := runner.RunInteractive(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil,
			func(_ context.Context, req loop.PromptRequest) (loop.Answer, error) {
				gotReq = req
				return loop.Answer{OptionID: "1", Text: ""}, nil
			})
		if err != nil {
			t.Fatalf("RunInteractive() error = %v", err)
		}
		if gotReq.Kind != loop.InteractionQuestion || !gotReq.AllowFreeText || len(gotReq.Options) != 2 {
			t.Fatalf("unexpected ask_question request: %+v", gotReq)
		}

		raw, err := os.ReadFile(recFile)
		if err != nil {
			t.Fatalf("read record: %v", err)
		}
		if !strings.Contains(string(raw), `"Comment"`) {
			t.Fatalf("follow-up prompt record = %s, want selected option label Comment", string(raw))
		}
	})
}

func TestAgyRunnerSurfacesErrorsAndTimeout(t *testing.T) {
	t.Parallel()

	t.Run("JSON-RPC error fails even on exit 0", func(t *testing.T) {
		t.Parallel()
		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "rpc_error", "", "")
		runErr := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil)
		if !errors.Is(runErr, ErrAgyResult) || !strings.Contains(runErr.Error(), "quota exceeded") {
			t.Fatalf("Run() error = %v, want ErrAgyResult with quota exceeded", runErr)
		}
	})

	t.Run("ERROR: prefix response fails even on exit 0", func(t *testing.T) {
		t.Parallel()
		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "error_prefix", "", "")
		runErr := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil)
		if !errors.Is(runErr, ErrAgyResult) || !strings.Contains(runErr.Error(), "cannot post review") {
			t.Fatalf("Run() error = %v, want ErrAgyResult with cannot post review", runErr)
		}
	})

	t.Run("abrupt EOF without turn completion fails instead of false success", func(t *testing.T) {
		t.Parallel()
		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "abrupt_eof", "", "")
		runErr := runner.Run(t.Context(), testPR(t), testPrompt(t, "Review PR"), nil)
		if !errors.Is(runErr, ErrAgyResult) {
			t.Fatalf("Run() error = %v, want ErrAgyResult on abrupt EOF", runErr)
		}
	})

	t.Run("timeout kills agy process", func(t *testing.T) {
		t.Parallel()
		runner := NewAgyRunner()
		runner.binary = makeFakeAgyWrapper(t, "sleep", "", "")
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		runErr := runner.Run(ctx, testPR(t), testPrompt(t, "Review PR"), nil)
		if !errors.Is(runErr, ErrTimedOut) || !errors.Is(runErr, context.DeadlineExceeded) {
			t.Fatalf("Run() error = %v, want ErrTimedOut + context.DeadlineExceeded", runErr)
		}
	})
}
