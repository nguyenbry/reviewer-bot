package task

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	claudeBinary = "claude"
	claudeModel  = "claude-opus-5-5"
	claudeEffort = "xhigh"
)

// ErrClaudeResult reports a Claude stream-json result event with is_error=true,
// an ERROR: prefixed final response, or an unhandled permission prompt.
var ErrClaudeResult = errors.New("claude reported error")

// ClaudeOptions configures optional ClaudeRunner flags.
type ClaudeOptions struct {
	DisableMCP bool
}

// ClaudeRunner runs `claude -p --dangerously-skip-permissions --model
// claude-opus-5-5 --effort xhigh --input-format stream-json --output-format
// stream-json --verbose --permission-prompts host` over bidirectional NDJSON so
// progress lines stream into the TUI and any host permission prompt or
// AskUserQuestion control_request can be answered interactively.
type ClaudeRunner struct {
	binary     string
	disableMCP bool
}

// NewClaudeRunner returns a ClaudeRunner that runs claude from PATH.
func NewClaudeRunner() *ClaudeRunner {
	return NewClaudeRunnerWithOptions(ClaudeOptions{DisableMCP: false})
}

// NewClaudeRunnerWithOptions returns a ClaudeRunner configured with opts.
// Setting DisableMCP adds --strict-mcp-config so Claude ignores ambient MCP servers.
func NewClaudeRunnerWithOptions(opts ClaudeOptions) *ClaudeRunner {
	return &ClaudeRunner{
		binary:     claudeBinary,
		disableMCP: opts.DisableMCP,
	}
}

func (r *ClaudeRunner) label(file prompt.File) string {
	return fmt.Sprintf("%s -p (%s)", r.binary, file)
}

// Model returns the pinned Claude model identifier.
func (r *ClaudeRunner) Model() string { return claudeModel }

// RunningInString returns the invocation mode injected into review prompts.
func (r *ClaudeRunner) RunningInString() string { return claudeBinary + " -p" }

// Available verifies that the claude CLI is installed and responds to --version.
func (r *ClaudeRunner) Available(ctx context.Context) error {
	return checkCLIAvailable(ctx, r.binary)
}

// Run executes a Claude review non-interactively.
func (r *ClaudeRunner) Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(line string)) error {
	return r.RunInteractive(ctx, pr, file, emit, nil)
}

// RunInteractive executes a Claude review over bidirectional stream-json,
// routing any incoming control_request prompts to ask.
func (r *ClaudeRunner) RunInteractive(
	ctx context.Context,
	pr trigger.PullRequest,
	file prompt.File,
	emit func(line string),
	ask loop.AskFunc,
) error {
	text, err := file.Render(pr, r.RunningInString())
	if err != nil {
		return err
	}
	args := []string{
		"-p",
		"--dangerously-skip-permissions",
		"--model", claudeModel,
		"--effort", claudeEffort,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--permission-prompts", "host",
	}
	if r.disableMCP {
		args = append(args, "--strict-mcp-config")
	}

	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}

	var resultErrMsg string
	var sawResultErr bool
	var deniedNonInteractive string

	runErr := runInteractiveProcess(ctx, r.binary, args, r.label(file), prEnv(ctx, pr), &stderr,
		func(ctx context.Context, stdin io.WriteCloser, stdout io.Reader) error {
			initMsg := claudeUserInput{
				Type: "user",
				Message: claudeUserMessage{
					Role:    "user",
					Content: text,
				},
			}
			if err := writeNDJSONLine(stdin, initMsg); err != nil {
				return fmt.Errorf("write claude prompt: %w", err)
			}

			br := bufio.NewReader(stdout)
			for {
				line, truncated, readErr := readBoundedLine(br, maxParsedLineBytes)
				if readErr != nil {
					if errors.Is(readErr, io.EOF) {
						return nil
					}
					return fmt.Errorf("read claude stdout: %w", readErr)
				}

				if !truncated && isClaudeControlRequest(line) {
					denied, ctrlErr := handleClaudeControlRequest(ctx, stdin, line, emit, ask)
					if ctrlErr != nil {
						return ctrlErr
					}
					if denied != "" && deniedNonInteractive == "" {
						deniedNonInteractive = denied
					}
					continue
				}

				parsed, terminal := parseClaudeStreamLine(line, truncated)
				if parsed.isResultErr {
					sawResultErr = true
					if parsed.resultErr != "" {
						resultErrMsg = parsed.resultErr
					}
				}
				if emit != nil {
					for _, summary := range parsed.lines {
						emit(summary)
					}
				}
				if terminal {
					return nil
				}
			}
		})

	if runErr != nil {
		if exitErr, ok := errors.AsType[*ExitError](runErr); ok && exitErr.Stderr == "" && resultErrMsg != "" {
			return &ExitError{
				Code:   exitErr.Code,
				Stderr: resultErrMsg,
				Err:    exitErr.Err,
			}
		}
		return runErr
	}

	if deniedNonInteractive != "" {
		return fmt.Errorf("%w: permission required (%s)", ErrClaudeResult, deniedNonInteractive)
	}
	if sawResultErr {
		if resultErrMsg != "" {
			return fmt.Errorf("%w: %s", ErrClaudeResult, resultErrMsg)
		}
		return ErrClaudeResult
	}
	return nil
}

func writeNDJSONLine(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = w.Write(raw)
	return err
}

func isClaudeControlRequest(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var head struct {
		Type string `json:"type"`
	}
	return json.Unmarshal([]byte(trimmed), &head) == nil && head.Type == "control_request"
}

func handleClaudeControlRequest(
	ctx context.Context,
	stdin io.Writer,
	raw string,
	emit func(string),
	ask loop.AskFunc,
) (string, error) {
	var env claudeControlRequest
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &env); err != nil {
		return "", fmt.Errorf("%w: decode control_request: %w", ErrClaudeResult, err)
	}

	if env.Request.Subtype != "can_use_tool" {
		_ = writeNDJSONLine(stdin, claudeControlResponse{
			Type: "control_response",
			Response: claudeControlResponseBody{
				Subtype:   "error",
				RequestID: env.RequestID,
				Error:     "unsupported control request subtype: " + env.Request.Subtype,
				Response:  nil,
			},
		})
		return "", nil
	}

	if env.Request.ToolName == "AskUserQuestion" {
		return handleClaudeAskUserQuestion(ctx, stdin, env, emit, ask)
	}

	title := "Allow " + env.Request.ToolName
	if env.Request.ToolName == "" {
		title = "Permission requested"
	}
	body := formatClaudeControlBody(env.Request.Input)
	if ask == nil {
		_ = writeNDJSONLine(stdin, claudeControlDeny(env.RequestID, "interactive input unavailable"))
		return title, nil
	}

	if emit != nil {
		emit("waiting for approval: " + title)
	}
	ans, err := ask(ctx, loop.PromptRequest{
		Kind:  loop.InteractionPermission,
		Title: title,
		Body:  body,
		Options: []loop.Option{
			{ID: "allow", Label: "Allow", Description: "allow_once"},
			{ID: "deny", Label: "Deny", Description: "reject_once"},
		},
		AllowFreeText: false,
	})
	if err != nil {
		_ = writeNDJSONLine(stdin, claudeControlDeny(env.RequestID, err.Error()))
		return "", err
	}

	if ans.OptionID == "allow" {
		if err := writeNDJSONLine(stdin, claudeControlAllow(env.RequestID, env.Request.Input)); err != nil {
			return "", fmt.Errorf("write claude allow response: %w", err)
		}
		if emit != nil {
			emit("approved: " + title)
		}
		return "", nil
	}

	if err := writeNDJSONLine(stdin, claudeControlDeny(env.RequestID, "Denied by user")); err != nil {
		return "", fmt.Errorf("write claude deny response: %w", err)
	}
	if emit != nil {
		emit("denied: " + title)
	}
	return "", nil
}

func handleClaudeAskUserQuestion(
	ctx context.Context,
	stdin io.Writer,
	env claudeControlRequest,
	emit func(string),
	ask loop.AskFunc,
) (string, error) {
	if ask == nil {
		_ = writeNDJSONLine(stdin, claudeControlDeny(env.RequestID, "interactive input unavailable"))
		return "AskUserQuestion", nil
	}
	var payload claudeAskUserInput
	if err := json.Unmarshal(env.Request.Input, &payload); err != nil {
		_ = writeNDJSONLine(stdin, claudeControlDeny(env.RequestID, "invalid AskUserQuestion payload"))
		return "", fmt.Errorf("%w: decode AskUserQuestion: %w", ErrClaudeResult, err)
	}

	answers := make(map[string]string, len(payload.Questions))
	for i, q := range payload.Questions {
		opts := make([]loop.Option, 0, len(q.Options))
		for idx, opt := range q.Options {
			opts = append(opts, loop.Option{
				ID:          strconv.Itoa(idx + 1),
				Label:       opt.Label,
				Description: opt.Description,
			})
		}
		title := "Question from " + claudeModel
		if q.Header != "" {
			title = q.Header
		} else if len(payload.Questions) > 1 {
			title = fmt.Sprintf("Question %d/%d from %s", i+1, len(payload.Questions), claudeModel)
		}
		if emit != nil {
			emit("waiting for answer: " + firstNonEmptyLine(q.Question))
		}
		ans, err := ask(ctx, loop.PromptRequest{
			Kind:          loop.InteractionQuestion,
			Title:         title,
			Body:          strings.TrimSpace(q.Question),
			Options:       opts,
			AllowFreeText: true,
		})
		if err != nil {
			_ = writeNDJSONLine(stdin, claudeControlDeny(env.RequestID, err.Error()))
			return "", err
		}
		reply := strings.TrimSpace(ans.Text)
		if reply == "" && ans.OptionID != "" {
			for _, opt := range opts {
				if opt.ID == ans.OptionID {
					reply = opt.Label
					break
				}
			}
			if reply == "" {
				reply = ans.OptionID
			}
		}
		answers[q.Question] = reply
	}

	updated := map[string]any{
		"questions": payload.Questions,
		"answers":   answers,
	}
	rawUpdated, err := json.Marshal(updated)
	if err != nil {
		return "", fmt.Errorf("marshal AskUserQuestion answer: %w", err)
	}
	if err := writeNDJSONLine(stdin, claudeControlAllow(env.RequestID, rawUpdated)); err != nil {
		return "", fmt.Errorf("write claude question response: %w", err)
	}
	return "", nil
}

func formatClaudeControlBody(rawInput json.RawMessage) string {
	if len(rawInput) == 0 {
		return ""
	}
	var summary claudeToolInputSummary
	if err := json.Unmarshal(rawInput, &summary); err == nil {
		for _, candidate := range []string{
			summary.Command,
			summary.FilePath,
			summary.Path,
			summary.URL,
			summary.Query,
			summary.Description,
			summary.Prompt,
		} {
			if trimmed := strings.TrimSpace(candidate); trimmed != "" {
				return trimmed
			}
		}
	}
	return strings.TrimSpace(string(rawInput))
}

func claudeControlAllow(requestID string, updatedInput json.RawMessage) claudeControlResponse {
	var in any
	if len(updatedInput) > 0 {
		in = updatedInput
	} else {
		in = map[string]any{}
	}
	return claudeControlResponse{
		Type: "control_response",
		Response: claudeControlResponseBody{
			Subtype:   "success",
			RequestID: requestID,
			Error:     "",
			Response: map[string]any{
				"behavior":     "allow",
				"updatedInput": in,
			},
		},
	}
}

func claudeControlDeny(requestID, message string) claudeControlResponse {
	return claudeControlResponse{
		Type: "control_response",
		Response: claudeControlResponseBody{
			Subtype:   "success",
			RequestID: requestID,
			Error:     "",
			Response: map[string]any{
				"behavior": "deny",
				"message":  message,
			},
		},
	}
}

type claudeUserInput struct {
	Type    string            `json:"type"`
	Message claudeUserMessage `json:"message"`
}

type claudeUserMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type claudeControlRequest struct {
	Type      string `json:"type"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
	} `json:"request"`
}

type claudeAskUserInput struct {
	Questions []struct {
		Question string `json:"question"`
		Header   string `json:"header"`
		Options  []struct {
			Label       string `json:"label"`
			Description string `json:"description"`
		} `json:"options"`
	} `json:"questions"`
}

type claudeControlResponse struct {
	Type     string                    `json:"type"`
	Response claudeControlResponseBody `json:"response"`
}

type claudeControlResponseBody struct {
	Subtype   string         `json:"subtype"`
	RequestID string         `json:"request_id"`
	Error     string         `json:"error,omitempty"`
	Response  map[string]any `json:"response,omitempty"`
}

type claudeStreamEnvelope struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Model   string `json:"model"`
	IsError bool   `json:"is_error"`
	Result  string `json:"result"`
	Message *struct {
		Content []claudeContentBlock `json:"content"`
	} `json:"message"`
}

type claudeContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type claudeToolInputSummary struct {
	Command     string `json:"command"`
	FilePath    string `json:"file_path"`
	Path        string `json:"path"`
	Pattern     string `json:"pattern"`
	Query       string `json:"query"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
}

type parsedStreamLine struct {
	lines       []string
	isResultErr bool
	resultErr   string
}

// parseClaudeStreamLine turns one NDJSON line from Claude Code's stream-json
// output into zero or more short human-readable progress lines and flags
// terminal result events. Oversized or unparseable JSON lines are dropped
// cleanly so raw JSON never leaks into the TUI.
func parseClaudeStreamLine(raw string, truncated bool) (parsedStreamLine, bool) {
	if truncated {
		return parsedStreamLine{}, false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedStreamLine{}, false
	}
	if !strings.HasPrefix(trimmed, "{") {
		return parsedStreamLine{
			lines:       []string{trimmed},
			isResultErr: false,
			resultErr:   "",
		}, false
	}

	var env claudeStreamEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return parsedStreamLine{}, false
	}

	switch env.Type {
	case "system":
		if env.Subtype == "init" {
			line := "session started"
			if env.Model != "" {
				line = "session started (" + env.Model + ")"
			}
			return parsedStreamLine{
				lines:       []string{line},
				isResultErr: false,
				resultErr:   "",
			}, false
		}
		if env.Subtype != "" {
			return parsedStreamLine{
				lines:       []string{"system: " + env.Subtype},
				isResultErr: false,
				resultErr:   "",
			}, false
		}
		return parsedStreamLine{}, false

	case "assistant":
		if env.Message == nil {
			return parsedStreamLine{}, false
		}
		var out []string
		for _, block := range env.Message.Content {
			switch block.Type {
			case "thinking":
				out = append(out, "thinking...")
			case "tool_use":
				if line := formatClaudeToolUse(block.Name, block.Input); line != "" {
					out = append(out, line)
				}
			case "text":
				if line := firstNonEmptyLine(block.Text); line != "" {
					out = append(out, line)
				}
			}
		}
		return parsedStreamLine{
			lines:       out,
			isResultErr: false,
			resultErr:   "",
		}, false

	case "result":
		summary := firstNonEmptyLine(env.Result)
		if env.IsError {
			line := "error"
			if summary != "" {
				line = "error: " + summary
			}
			return parsedStreamLine{
				lines:       []string{line},
				isResultErr: true,
				resultErr:   summary,
			}, true
		}
		if reason, isErrPrefix := strings.CutPrefix(summary, "ERROR:"); isErrPrefix {
			trimmedReason := strings.TrimSpace(reason)
			line := "error"
			if trimmedReason != "" {
				line = "error: " + trimmedReason
			}
			return parsedStreamLine{
				lines:       []string{line},
				isResultErr: true,
				resultErr:   trimmedReason,
			}, true
		}
		line := "done"
		if summary != "" {
			line = "done: " + summary
		}
		return parsedStreamLine{
			lines:       []string{line},
			isResultErr: false,
			resultErr:   "",
		}, true

	default:
		// Skip raw tool results ("user") and unknown control events.
		return parsedStreamLine{}, false
	}
}

func formatClaudeToolUse(name string, rawInput json.RawMessage) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if len(rawInput) == 0 {
		return name
	}

	var in claudeToolInputSummary
	if err := json.Unmarshal(rawInput, &in); err != nil {
		return name
	}

	for _, candidate := range []string{
		in.Command,
		in.FilePath,
		in.Path,
		in.Pattern,
		in.Query,
		in.URL,
		in.Description,
		in.Prompt,
	} {
		if line := firstNonEmptyLine(candidate); line != "" {
			return name + ": " + line
		}
	}
	return name
}

func firstNonEmptyLine(s string) string {
	for line := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
