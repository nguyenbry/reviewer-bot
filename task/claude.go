package task

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	claudeBinary = "claude"
	claudeModel  = "claude-opus-5-5"
	claudeEffort = "xhigh"
)

var (
	// ErrEmptyPromptFile reports a missing prompt file path.
	ErrEmptyPromptFile = errors.New("prompt file path is required")
	// ErrEmptyPrompt reports a prompt file containing only whitespace.
	ErrEmptyPrompt = errors.New("prompt file is empty")
	// ErrClaudeResult reports a Claude stream-json result event with is_error=true.
	ErrClaudeResult = errors.New("claude reported error")
)

// ClaudeRunner runs `claude -p --dangerously-skip-permissions --model
// claude-opus-5-5 --effort xhigh --output-format stream-json --verbose
// "The PR number is <pr-number>. <message>"` for each triggered pull request,
// reading the prompt message from a text file in the repo. Stdin attaches
// directly to os.DevNull; stdout is streamed as NDJSON into ephemeral
// single-line progress updates, and stderr is captured into a bounded 4 KiB
// buffer so non-zero exits surface the actual failure reason.
type ClaudeRunner struct {
	promptFile string
	binary     string
}

// NewClaudeRunner validates that promptFile exists and contains a non-empty
// prompt message, returning a ClaudeRunner ready to run against `claude`.
func NewClaudeRunner(promptFile string) (*ClaudeRunner, error) {
	path := strings.TrimSpace(promptFile)
	if path == "" {
		return nil, ErrEmptyPromptFile
	}
	if _, err := readPromptMessage(path); err != nil {
		return nil, err
	}
	return &ClaudeRunner{
		promptFile: path,
		binary:     claudeBinary,
	}, nil
}

// Command returns a short label identifying this runner for the TUI and logs.
func (r *ClaudeRunner) Command() string {
	return fmt.Sprintf("%s -p (%s)", r.binary, r.promptFile)
}

// Model returns the pinned Claude model identifier.
func (r *ClaudeRunner) Model() string { return claudeModel }

// RunningInString returns the headless invocation mode injected into review prompts.
func (r *ClaudeRunner) RunningInString() string { return claudeBinary + " -p" }

// Available verifies that the claude CLI is installed and responds to --version.
func (r *ClaudeRunner) Available(ctx context.Context) error {
	return checkCLIAvailable(ctx, r.binary)
}

// Run reads the current prompt message from disk and executes:
//
//	claude -p --dangerously-skip-permissions --model claude-opus-5-5 --effort xhigh \
//	  --output-format stream-json --verbose "The PR number is <pr-number>. <message>"
//
// Stdin connects to os.DevNull. Stdout NDJSON events are parsed into concise
// status lines for emit (when non-nil) and inspected for result errors; a
// bounded stderr snippet is captured to explain non-zero exits.
func (r *ClaudeRunner) Run(ctx context.Context, pr trigger.PullRequest, emit func(line string)) error {
	prompt, err := r.buildPrompt(pr)
	if err != nil {
		return err
	}
	args := []string{
		"-p",
		"--dangerously-skip-permissions",
		"--model", claudeModel,
		"--effort", claudeEffort,
		"--output-format", "stream-json",
		"--verbose",
		prompt,
	}

	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}

	var resultErrMsg string
	var sawResultErr bool
	onStdout := func(line string, truncated bool) {
		parsed := parseClaudeStreamLine(line, truncated)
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
		if exitErr, ok := errors.AsType[*ExitError](runErr); ok && exitErr.Stderr == "" && resultErrMsg != "" {
			return &ExitError{
				Code:   exitErr.Code,
				Stderr: resultErrMsg,
				Err:    exitErr.Err,
			}
		}
		return runErr
	}

	if sawResultErr {
		if resultErrMsg != "" {
			return fmt.Errorf("%w: %s", ErrClaudeResult, resultErrMsg)
		}
		return ErrClaudeResult
	}
	return nil
}

func (r *ClaudeRunner) buildPrompt(pr trigger.PullRequest) (string, error) {
	return buildReviewPrompt(r.promptFile, r.RunningInString(), pr)
}

func buildReviewPrompt(promptFile, runningIn string, pr trigger.PullRequest) (string, error) {
	msg, err := readPromptMessage(promptFile)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("The PR number is %d. You're running in the `%s` mode. %s", pr.Number(), runningIn, msg), nil
}

func readPromptMessage(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read prompt file %q: %w", path, err)
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		return "", fmt.Errorf("%q: %w", path, ErrEmptyPrompt)
	}
	return msg, nil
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
// terminal result errors. Oversized or unparseable JSON lines (e.g. huge tool
// results) are dropped cleanly so raw JSON never leaks into the TUI.
func parseClaudeStreamLine(raw string, truncated bool) parsedStreamLine {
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

	var env claudeStreamEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return parsedStreamLine{}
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
			}
		}
		if env.Subtype != "" {
			return parsedStreamLine{
				lines:       []string{"system: " + env.Subtype},
				isResultErr: false,
				resultErr:   "",
			}
		}
		return parsedStreamLine{}

	case "assistant":
		if env.Message == nil {
			return parsedStreamLine{}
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
		}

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
			}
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
			}
		}
		line := "done"
		if summary != "" {
			line = "done: " + summary
		}
		return parsedStreamLine{
			lines:       []string{line},
			isResultErr: false,
			resultErr:   "",
		}

	default:
		// Skip raw tool results ("user") and unknown control events.
		return parsedStreamLine{}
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
