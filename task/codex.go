package task

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	codexBinary          = "codex"
	codexModel           = "gpt-6.3-astra"
	codexReasoningEffort = "xhigh"
)

// ErrCodexResult reports a Codex exec JSONL stream ending with a turn.failed
// event or an ERROR: prefixed final agent message.
var ErrCodexResult = errors.New("codex reported error")

// CodexRunner runs `codex exec --dangerously-bypass-approvals-and-sandbox
// --ephemeral --skip-git-repo-check --model gpt-6.3-astra -c
// model_reasoning_effort="xhigh" --json "The PR number is <pr-number>.
// <message>"` for each triggered pull request. Stdin attaches to os.DevNull;
// stdout JSONL events are condensed into ephemeral progress lines, and stderr
// is captured into a bounded 4 KiB buffer for failure detail.
type CodexRunner struct {
	promptFile string
	binary     string
}

// NewCodexRunner validates that promptFile exists and contains a non-empty
// prompt message, returning a CodexRunner targeting gpt-6.3-astra (xhigh).
func NewCodexRunner(promptFile string) (*CodexRunner, error) {
	path := strings.TrimSpace(promptFile)
	if path == "" {
		return nil, ErrEmptyPromptFile
	}
	if _, err := readPromptMessage(path); err != nil {
		return nil, err
	}
	return &CodexRunner{
		promptFile: path,
		binary:     codexBinary,
	}, nil
}

// Command returns a short label identifying this runner.
func (r *CodexRunner) Command() string {
	return fmt.Sprintf("%s exec (%s)", r.binary, r.promptFile)
}

// Model returns the pinned OpenAI Codex model identifier.
func (r *CodexRunner) Model() string { return codexModel }

// RunningInString returns the headless invocation mode injected into review prompts.
func (r *CodexRunner) RunningInString() string { return codexBinary + " exec" }

// Available verifies that the codex CLI is installed and responds to --version.
func (r *CodexRunner) Available(ctx context.Context) error {
	return checkCLIAvailable(ctx, r.binary)
}

// Run reads the current prompt message from disk and executes codex exec in
// headless JSONL mode. Stdin connects to os.DevNull.
func (r *CodexRunner) Run(ctx context.Context, pr trigger.PullRequest, emit func(line string)) error {
	prompt, err := buildReviewPrompt(r.promptFile, r.RunningInString(), pr)
	if err != nil {
		return err
	}
	args := []string{
		"exec",
		"--dangerously-bypass-approvals-and-sandbox",
		"--ephemeral",
		"--skip-git-repo-check",
		"--model", codexModel,
		"-c", `model_reasoning_effort="` + codexReasoningEffort + `"`,
		"--json",
		prompt,
	}

	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}

	parser := codexStreamParser{
		seenItems:        make(map[string]struct{}),
		lastAgentMessage: "",
		lastStreamErr:    "",
	}

	var resultErrMsg string
	var sawResultErr bool
	onStdout := func(line string, truncated bool) {
		parsed := parser.parseLine(line, truncated)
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
	}

	runErr := runProcess(ctx, r.binary, args, r.Command(), prEnv(pr), onStdout, &stderr)
	if runErr != nil {
		detail := resultErrMsg
		if detail == "" {
			detail = parser.lastStreamErr
		}
		if exitErr, ok := errors.AsType[*ExitError](runErr); ok && exitErr.Stderr == "" && detail != "" {
			return &ExitError{
				Code:   exitErr.Code,
				Stderr: detail,
				Err:    exitErr.Err,
			}
		}
		return runErr
	}

	if !sawResultErr {
		if reason, isErrPrefix := strings.CutPrefix(parser.lastAgentMessage, "ERROR:"); isErrPrefix {
			sawResultErr = true
			resultErrMsg = strings.TrimSpace(reason)
		}
	}

	if sawResultErr {
		if resultErrMsg != "" {
			return fmt.Errorf("%w: %s", ErrCodexResult, resultErrMsg)
		}
		return ErrCodexResult
	}
	return nil
}

type codexStreamEnvelope struct {
	Type    string           `json:"type"`
	Message string           `json:"message"`
	Error   *codexErrorInfo  `json:"error"`
	Item    *codexStreamItem `json:"item"`
}

type codexErrorInfo struct {
	Message string `json:"message"`
}

type codexStreamItem struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Text     string            `json:"text"`
	Command  string            `json:"command"`
	Status   string            `json:"status"`
	Server   string            `json:"server"`
	Tool     string            `json:"tool"`
	Query    string            `json:"query"`
	FilePath string            `json:"file_path"`
	Path     string            `json:"path"`
	Changes  []codexFileChange `json:"changes"`
	Error    *codexErrorInfo   `json:"error"`
}

type codexFileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type codexStreamParser struct {
	seenItems        map[string]struct{}
	lastAgentMessage string
	lastStreamErr    string
}

func (p *codexStreamParser) parseLine(raw string, truncated bool) parsedStreamLine {
	if truncated {
		return parsedStreamLine{}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedStreamLine{}
	}
	if !strings.HasPrefix(trimmed, "{") {
		return parsedStreamLine{
			lines:       []string{trimmed},
			isResultErr: false,
			resultErr:   "",
		}
	}

	var env codexStreamEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return parsedStreamLine{}
	}

	switch env.Type {
	case "thread.started":
		return parsedStreamLine{
			lines:       []string{"session started (" + codexModel + ")"},
			isResultErr: false,
			resultErr:   "",
		}

	case "item.started":
		if env.Item == nil {
			return parsedStreamLine{}
		}
		return p.parseItemStarted(env.Item)

	case "item.completed":
		if env.Item == nil {
			return parsedStreamLine{}
		}
		return p.parseItemCompleted(env.Item)

	case "turn.completed":
		if reason, isErrPrefix := strings.CutPrefix(p.lastAgentMessage, "ERROR:"); isErrPrefix {
			trimmedReason := strings.TrimSpace(reason)
			line := "error"
			if trimmedReason != "" {
				line = "error: " + trimmedReason
			}
			return parsedStreamLine{
				lines:       []string{line},
				isResultErr: true,
				resultErr:   trimmedReason,
			}
		}
		return parsedStreamLine{
			lines:       []string{"done"},
			isResultErr: false,
			resultErr:   "",
		}

	case "turn.failed":
		reason := codexEnvelopeError(env)
		line := "error"
		if reason != "" {
			line = "error: " + reason
		}
		return parsedStreamLine{
			lines:       []string{line},
			isResultErr: true,
			resultErr:   reason,
		}

	case "error":
		msg := codexEnvelopeError(env)
		if msg == "" {
			return parsedStreamLine{}
		}
		p.lastStreamErr = msg
		return parsedStreamLine{
			lines:       []string{"error: " + msg},
			isResultErr: false,
			resultErr:   "",
		}

	default:
		return parsedStreamLine{}
	}
}

func (p *codexStreamParser) parseItemStarted(item *codexStreamItem) parsedStreamLine {
	line := formatCodexItemStart(item)
	if line == "" {
		return parsedStreamLine{}
	}
	if item.ID != "" {
		p.seenItems[item.ID] = struct{}{}
	}
	return parsedStreamLine{
		lines:       []string{line},
		isResultErr: false,
		resultErr:   "",
	}
}

func (p *codexStreamParser) parseItemCompleted(item *codexStreamItem) parsedStreamLine {
	_, alreadySeen := p.seenItems[item.ID]

	switch item.Type {
	case "agent_message":
		summary := firstNonEmptyLine(item.Text)
		if summary == "" {
			return parsedStreamLine{}
		}
		p.lastAgentMessage = summary
		return parsedStreamLine{
			lines:       []string{summary},
			isResultErr: false,
			resultErr:   "",
		}

	case "reasoning":
		if summary := firstNonEmptyLine(item.Text); summary != "" {
			return parsedStreamLine{
				lines:       []string{summary},
				isResultErr: false,
				resultErr:   "",
			}
		}
		if alreadySeen {
			return parsedStreamLine{}
		}
		return parsedStreamLine{
			lines:       []string{"thinking..."},
			isResultErr: false,
			resultErr:   "",
		}

	case "command_execution":
		var out []string
		if !alreadySeen {
			if cmd := firstNonEmptyLine(item.Command); cmd != "" {
				out = append(out, "cmd: "+cmd)
			}
		}
		if item.Error != nil {
			if msg := firstNonEmptyLine(item.Error.Message); msg != "" {
				out = append(out, "cmd error: "+msg)
			}
		}
		return parsedStreamLine{lines: out, isResultErr: false, resultErr: ""}

	case "mcp_tool_call":
		var out []string
		if !alreadySeen {
			if label := formatCodexMCPCall(item); label != "" {
				out = append(out, label)
			}
		}
		if item.Error != nil {
			if msg := firstNonEmptyLine(item.Error.Message); msg != "" {
				prefix := formatCodexMCPCall(item)
				if prefix == "" {
					prefix = "mcp"
				}
				out = append(out, prefix+" error: "+msg)
			}
		}
		return parsedStreamLine{lines: out, isResultErr: false, resultErr: ""}

	case "file_change":
		if alreadySeen {
			return parsedStreamLine{}
		}
		if path := codexItemFilePath(item); path != "" {
			return parsedStreamLine{
				lines:       []string{"edit: " + path},
				isResultErr: false,
				resultErr:   "",
			}
		}
		return parsedStreamLine{}

	case "web_search":
		if alreadySeen {
			return parsedStreamLine{}
		}
		if q := firstNonEmptyLine(item.Query); q != "" {
			return parsedStreamLine{
				lines:       []string{"search: " + q},
				isResultErr: false,
				resultErr:   "",
			}
		}
		return parsedStreamLine{}

	case "error":
		msg := firstNonEmptyLine(item.Text)
		if msg == "" && item.Error != nil {
			msg = firstNonEmptyLine(item.Error.Message)
		}
		if msg == "" {
			return parsedStreamLine{}
		}
		return parsedStreamLine{
			lines:       []string{"error: " + msg},
			isResultErr: false,
			resultErr:   "",
		}

	default:
		return parsedStreamLine{}
	}
}

func formatCodexItemStart(item *codexStreamItem) string {
	switch item.Type {
	case "command_execution":
		if cmd := firstNonEmptyLine(item.Command); cmd != "" {
			return "cmd: " + cmd
		}
	case "mcp_tool_call":
		return formatCodexMCPCall(item)
	case "web_search":
		if q := firstNonEmptyLine(item.Query); q != "" {
			return "search: " + q
		}
	case "file_change":
		if path := codexItemFilePath(item); path != "" {
			return "edit: " + path
		}
	case "reasoning":
		return "thinking..."
	}
	return ""
}

func formatCodexMCPCall(item *codexStreamItem) string {
	server := strings.TrimSpace(item.Server)
	tool := strings.TrimSpace(item.Tool)
	switch {
	case server != "" && tool != "":
		return server + "/" + tool
	case tool != "":
		return tool
	default:
		return server
	}
}

func codexItemFilePath(item *codexStreamItem) string {
	for _, change := range item.Changes {
		if path := firstNonEmptyLine(change.Path); path != "" {
			return path
		}
	}
	for _, candidate := range []string{item.FilePath, item.Path} {
		if path := firstNonEmptyLine(candidate); path != "" {
			return path
		}
	}
	return ""
}

func codexEnvelopeError(env codexStreamEnvelope) string {
	if env.Error != nil {
		if msg := firstNonEmptyLine(env.Error.Message); msg != "" {
			return msg
		}
	}
	return firstNonEmptyLine(env.Message)
}
