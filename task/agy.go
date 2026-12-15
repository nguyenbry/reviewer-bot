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
	agyBinary = "agy"
	agyModel  = "gemini-4-neon-xhigh"
)

// ErrAgyResult reports an Antigravity stream-json result event with a failure
// status or an ERROR: prefixed response.
var ErrAgyResult = errors.New("agy reported error")

// AgyRunner runs `agy -p "The PR number is <pr-number>. <message>"
// --dangerously-skip-permissions --model gemini-4-neon-xhigh
// --output-format stream-json` for each triggered pull request. Stdin attaches
// to os.DevNull; stdout NDJSON events are condensed into ephemeral progress
// lines, and stderr is captured into a bounded 4 KiB buffer for failure detail.
type AgyRunner struct {
	promptFile string
	binary     string
}

// NewAgyRunner validates that promptFile exists and contains a non-empty prompt
// message, returning an AgyRunner targeting gemini-4-neon-xhigh.
func NewAgyRunner(promptFile string) (*AgyRunner, error) {
	path := strings.TrimSpace(promptFile)
	if path == "" {
		return nil, ErrEmptyPromptFile
	}
	if _, err := readPromptMessage(path); err != nil {
		return nil, err
	}
	return &AgyRunner{
		promptFile: path,
		binary:     agyBinary,
	}, nil
}

// Command returns a short label identifying this runner.
func (r *AgyRunner) Command() string {
	return fmt.Sprintf("%s -p (%s)", r.binary, r.promptFile)
}

// Model returns the pinned Antigravity model identifier.
func (r *AgyRunner) Model() string { return agyModel }

// RunningInString returns the headless invocation mode injected into review prompts.
func (r *AgyRunner) RunningInString() string { return agyBinary + " -p" }

// Available verifies that the agy CLI is installed and responds to --version.
func (r *AgyRunner) Available(ctx context.Context) error {
	return checkCLIAvailable(ctx, r.binary)
}

// Run reads the current prompt message from disk and executes agy in headless
// stream-json mode. Stdin connects to os.DevNull.
func (r *AgyRunner) Run(ctx context.Context, pr trigger.PullRequest, emit func(line string)) error {
	prompt, err := buildReviewPrompt(r.promptFile, r.RunningInString(), pr)
	if err != nil {
		return err
	}
	args := []string{
		"-p", prompt,
		"--dangerously-skip-permissions",
		"--model", agyModel,
		"--output-format", "stream-json",
	}

	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}

	parser := agyStreamParser{
		seenToolSteps:     make(map[int]struct{}),
		seenThinkingSteps: make(map[int]struct{}),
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
			return fmt.Errorf("%w: %s", ErrAgyResult, resultErrMsg)
		}
		return ErrAgyResult
	}
	return nil
}

type agyStreamEnvelope struct {
	Event      string          `json:"event"`
	Init       *agyInitPayload `json:"init"`
	StepUpdate *agyStepUpdate  `json:"step_update"`
	Result     *agyResult      `json:"result"`
}

type agyInitPayload struct {
	Model string `json:"model"`
}

type agyStepUpdate struct {
	StepIndex     int          `json:"step_index"`
	State         string       `json:"state"`
	StepType      string       `json:"step_type"`
	ToolName      string       `json:"tool_name"`
	TextDelta     string       `json:"text_delta"`
	ThinkingDelta string       `json:"thinking_delta"`
	ToolInfo      *agyToolInfo `json:"tool_info"`
}

type agyToolInfo struct {
	Name       string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
	Error      *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type agyToolParamsSummary struct {
	CommandLine   string `json:"CommandLine"`
	Command       string `json:"command"`
	Path          string `json:"Path"`
	FilePath      string `json:"file_path"`
	TargetFile    string `json:"TargetFile"`
	DirectoryPath string `json:"DirectoryPath"`
	SearchPath    string `json:"SearchPath"`
	Query         string `json:"Query"`
	Pattern       string `json:"Pattern"`
	URL           string `json:"Url"`
}

type agyResult struct {
	Status   string `json:"status"`
	Response string `json:"response"`
	Error    string `json:"error"`
}

type agyStreamParser struct {
	seenToolSteps     map[int]struct{}
	seenThinkingSteps map[int]struct{}
}

func (p *agyStreamParser) parseLine(raw string, truncated bool) parsedStreamLine {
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

	var env agyStreamEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return parsedStreamLine{}
	}

	switch env.Event {
	case "init":
		model := agyModel
		if env.Init != nil && env.Init.Model != "" {
			model = env.Init.Model
		}
		return parsedStreamLine{
			lines:       []string{"session started (" + model + ")"},
			isResultErr: false,
			resultErr:   "",
		}

	case "step_update":
		if env.StepUpdate == nil {
			return parsedStreamLine{}
		}
		return p.parseStep(env.StepUpdate)

	case "result":
		if env.Result == nil {
			return parsedStreamLine{}
		}
		return parseAgyResult(env.Result)

	default:
		return parsedStreamLine{}
	}
}

func (p *agyStreamParser) parseStep(step *agyStepUpdate) parsedStreamLine {
	switch step.StepType {
	case "tool":
		var out []string
		if _, seen := p.seenToolSteps[step.StepIndex]; !seen {
			if line := formatAgyToolCall(step); line != "" {
				p.seenToolSteps[step.StepIndex] = struct{}{}
				out = append(out, line)
			}
		}
		if step.ToolInfo != nil && step.ToolInfo.Error != nil {
			if msg := firstNonEmptyLine(step.ToolInfo.Error.Message); msg != "" {
				name := strings.TrimSpace(step.ToolName)
				if name == "" {
					name = strings.TrimSpace(step.ToolInfo.Name)
				}
				if name != "" {
					out = append(out, name+" error: "+msg)
				} else {
					out = append(out, "tool error: "+msg)
				}
			}
		}
		return parsedStreamLine{lines: out, isResultErr: false, resultErr: ""}

	case "agent_response":
		var out []string
		if step.ThinkingDelta != "" {
			if _, seen := p.seenThinkingSteps[step.StepIndex]; !seen {
				p.seenThinkingSteps[step.StepIndex] = struct{}{}
				out = append(out, "thinking...")
			}
		}
		if step.State == "DONE" {
			if line := firstNonEmptyLine(step.TextDelta); line != "" {
				out = append(out, line)
			}
		}
		return parsedStreamLine{lines: out, isResultErr: false, resultErr: ""}

	default:
		return parsedStreamLine{}
	}
}

func formatAgyToolCall(step *agyStepUpdate) string {
	name := strings.TrimSpace(step.ToolName)
	if name == "" && step.ToolInfo != nil {
		name = strings.TrimSpace(step.ToolInfo.Name)
	}
	if name == "" {
		return ""
	}
	if step.ToolInfo == nil || len(step.ToolInfo.Parameters) == 0 {
		return name
	}

	var params agyToolParamsSummary
	if err := json.Unmarshal(step.ToolInfo.Parameters, &params); err != nil {
		return name
	}
	for _, candidate := range []string{
		params.CommandLine,
		params.Command,
		params.Path,
		params.FilePath,
		params.TargetFile,
		params.Query,
		params.Pattern,
		params.SearchPath,
		params.DirectoryPath,
		params.URL,
	} {
		if line := firstNonEmptyLine(candidate); line != "" {
			return name + ": " + line
		}
	}
	return name
}

func parseAgyResult(res *agyResult) parsedStreamLine {
	if res.Status != "" && res.Status != "SUCCESS" {
		reason := firstNonEmptyLine(res.Error)
		if reason == "" {
			reason = res.Status
		}
		return parsedStreamLine{
			lines:       []string{"error: " + reason},
			isResultErr: true,
			resultErr:   reason,
		}
	}

	summary := firstNonEmptyLine(res.Response)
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
}
