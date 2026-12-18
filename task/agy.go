package task

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	agyBinary            = "agy"
	agyModel             = "gemini-4-neon-xhigh"
	acpProtocolVersion   = 1
	acpMethodNotFoundErr = -32601
)

// ErrAgyResult reports an Antigravity ACP error, aborted turn, unhandled
// permission prompt, or ERROR:-prefixed response.
var ErrAgyResult = errors.New("agy reported error")

// AgyRunner runs `agy acp --stdio --dangerously-skip-permissions` over JSON-RPC
// for each triggered pull request. Running over ACP lets the agent stream
// progress updates and pause cleanly on `session/request_permission` or
// `ask_question` prompts so the TUI user can approve commands or answer
// questions mid-run instead of silently soft-denying them.
type AgyRunner struct {
	binary string
}

// NewAgyRunner returns an AgyRunner that runs agy from PATH.
func NewAgyRunner() *AgyRunner {
	return &AgyRunner{binary: agyBinary}
}

func (r *AgyRunner) label(file prompt.File) string {
	return fmt.Sprintf("%s acp (%s)", r.binary, file)
}

// Model returns the pinned Antigravity model identifier.
func (r *AgyRunner) Model() string { return agyModel }

// RunningInString returns the invocation mode injected into review prompts.
func (r *AgyRunner) RunningInString() string { return agyBinary + " acp" }

// Available verifies that the agy CLI is installed and responds to --version.
func (r *AgyRunner) Available(ctx context.Context) error {
	return checkCLIAvailable(ctx, r.binary)
}

// Run executes an agy review non-interactively (any permission request or
// question fails explicitly instead of silently succeeding).
func (r *AgyRunner) Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(line string)) error {
	return r.RunInteractive(ctx, pr, file, emit, nil)
}

// RunInteractive executes an agy review over ACP stdio, forwarding any
// `session/request_permission` or `ask_question` prompts to ask.
func (r *AgyRunner) RunInteractive(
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
	cwd := ""
	if runEnv, ok := loop.RunEnvironmentFromContext(ctx); ok && runEnv.Dir != "" {
		cwd = runEnv.Dir
	}
	if cwd == "" {
		var wdErr error
		cwd, wdErr = os.Getwd()
		if wdErr != nil {
			cwd = "."
		}
	}

	args := []string{
		"acp",
		"--stdio",
		"--dangerously-skip-permissions",
	}
	stderr := limitedBuffer{
		buf:   bytes.Buffer{},
		limit: maxStderrBytes,
	}

	return runInteractiveProcess(ctx, r.binary, args, r.label(file), prEnv(ctx, pr), &stderr,
		func(ctx context.Context, stdin io.WriteCloser, stdout io.Reader) error {
			sess := newACPSession(stdin, stdout, emit, ask)
			return sess.run(ctx, cwd, text)
		})
}

type acpSession struct {
	stdin     io.WriteCloser
	reader    *bufio.Reader
	emit      func(string)
	ask       loop.AskFunc
	nextID    int
	seenTools map[string]struct{}
	seenThink map[string]struct{}
}

func newACPSession(stdin io.WriteCloser, stdout io.Reader, emit func(string), ask loop.AskFunc) *acpSession {
	return &acpSession{
		stdin:     stdin,
		reader:    bufio.NewReader(stdout),
		emit:      emit,
		ask:       ask,
		nextID:    0,
		seenTools: make(map[string]struct{}),
		seenThink: make(map[string]struct{}),
	}
}

func (s *acpSession) emitLine(line string) {
	if s.emit != nil && line != "" {
		s.emit(line)
	}
}

func (s *acpSession) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%w: marshal acp message: %w", ErrAgyResult, err)
	}
	raw = append(raw, '\n')
	if _, err := s.stdin.Write(raw); err != nil {
		return fmt.Errorf("%w: write acp message: %w", ErrAgyResult, err)
	}
	return nil
}

func (s *acpSession) call(method string, params any) (int, error) {
	s.nextID++
	id := s.nextID
	err := s.sendJSON(acpRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	})
	return id, err
}

func (s *acpSession) run(ctx context.Context, cwd, promptText string) error {
	initID, err := s.call("initialize", acpInitParams{
		ProtocolVersion:    acpProtocolVersion,
		ClientCapabilities: map[string]any{},
	})
	if err != nil {
		return err
	}
	if _, err := s.awaitSimpleResponse(initID); err != nil {
		return err
	}

	newID, err := s.call("session/new", acpSessionNewParams{
		CWD:        cwd,
		MCPServers: []any{},
	})
	if err != nil {
		return err
	}
	newRes, err := s.awaitSimpleResponse(newID)
	if err != nil {
		return err
	}
	var sessionRes acpSessionNewResult
	if err := json.Unmarshal(newRes, &sessionRes); err != nil || strings.TrimSpace(sessionRes.SessionID) == "" {
		return fmt.Errorf("%w: missing sessionId from session/new", ErrAgyResult)
	}

	modelID, err := s.call("session/set_model", acpSetModelParams{
		SessionID: sessionRes.SessionID,
		ModelID:   agyModel,
	})
	if err != nil {
		return err
	}
	if _, err := s.awaitSimpleResponse(modelID); err != nil {
		return err
	}
	s.emitLine("session started (" + agyModel + ")")

	nextPrompt := promptText
	for {
		promptID, err := s.call("session/prompt", acpPromptParams{
			SessionID: sessionRes.SessionID,
			Prompt:    []acpPromptBlock{{Type: "text", Text: nextPrompt}},
		})
		if err != nil {
			return err
		}

		turn, err := s.runTurn(ctx, promptID)
		if err != nil {
			return err
		}

		if len(turn.pendingQuestions) > 0 && turn.stopReason == "end_turn" {
			if s.ask == nil {
				return fmt.Errorf("%w: agent asked a question but interactive input is disabled", ErrAgyResult)
			}
			reply, err := s.answerAskQuestions(ctx, turn.pendingQuestions)
			if err != nil {
				return err
			}
			nextPrompt = reply
			continue
		}

		if turn.stopReason != "" && turn.stopReason != "end_turn" {
			return fmt.Errorf("%w: turn ended with stopReason %q", ErrAgyResult, turn.stopReason)
		}

		summary := firstNonEmptyLine(turn.messageText)
		if reason, isErrPrefix := strings.CutPrefix(summary, "ERROR:"); isErrPrefix {
			trimmed := strings.TrimSpace(reason)
			if trimmed != "" {
				s.emitLine("error: " + trimmed)
				return fmt.Errorf("%w: %s", ErrAgyResult, trimmed)
			}
			s.emitLine("error")
			return ErrAgyResult
		}

		if summary != "" {
			s.emitLine("done: " + summary)
		} else {
			s.emitLine("done")
		}
		return nil
	}
}

func (s *acpSession) awaitSimpleResponse(wantID int) (json.RawMessage, error) {
	for {
		msg, ok, err := s.readMessage()
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if msg.Method == "" && matchJSONID(msg.ID, wantID) {
			if msg.Error != nil {
				return nil, fmt.Errorf("%w: %s", ErrAgyResult, msg.Error.Message)
			}
			return msg.Result, nil
		}
	}
}

type acpTurnOutcome struct {
	stopReason       string
	messageText      string
	pendingQuestions []acpAskQuestionItem
}

func (s *acpSession) runTurn(ctx context.Context, promptID int) (acpTurnOutcome, error) {
	var text strings.Builder
	var pending []acpAskQuestionItem
	var deniedNonInteractive string

	for {
		msg, ok, err := s.readMessage()
		if err != nil {
			return acpTurnOutcome{}, err
		}
		if !ok {
			continue
		}

		// Final JSON-RPC response for the active session/prompt turn.
		if msg.Method == "" && matchJSONID(msg.ID, promptID) {
			if msg.Error != nil {
				return acpTurnOutcome{}, fmt.Errorf("%w: %s", ErrAgyResult, msg.Error.Message)
			}
			if deniedNonInteractive != "" {
				return acpTurnOutcome{}, fmt.Errorf("%w: permission required (%s)", ErrAgyResult, deniedNonInteractive)
			}
			var res acpPromptResult
			if len(msg.Result) > 0 {
				_ = json.Unmarshal(msg.Result, &res)
			}
			return acpTurnOutcome{
				stopReason:       res.StopReason,
				messageText:      text.String(),
				pendingQuestions: pending,
			}, nil
		}

		// Incoming JSON-RPC request from the agent requiring a response.
		if msg.Method != "" && len(msg.ID) > 0 {
			denied, err := s.handleAgentRequest(ctx, msg)
			if err != nil {
				return acpTurnOutcome{}, err
			}
			if denied != "" && deniedNonInteractive == "" {
				deniedNonInteractive = denied
			}
			continue
		}

		// Streaming session/update notification.
		if msg.Method == "session/update" {
			s.handleSessionUpdate(msg.Params, &text, &pending)
		}
	}
}

func (s *acpSession) readMessage() (acpIncoming, bool, error) {
	line, truncated, err := readBoundedLine(s.reader, maxParsedLineBytes)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return acpIncoming{}, false, fmt.Errorf("%w: acp stream ended before turn completed", ErrAgyResult)
		}
		return acpIncoming{}, false, fmt.Errorf("%w: read acp stdout: %w", ErrAgyResult, err)
	}
	if truncated {
		return acpIncoming{}, false, nil
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return acpIncoming{}, false, nil
	}
	var msg acpIncoming
	if err := json.Unmarshal([]byte(trimmed), &msg); err != nil {
		return acpIncoming{}, false, nil
	}
	return msg, true, nil
}

func (s *acpSession) handleAgentRequest(ctx context.Context, msg acpIncoming) (string, error) {
	if msg.Method != "session/request_permission" {
		_ = s.sendJSON(acpErrorResponse{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Error:   acpRPCError{Code: acpMethodNotFoundErr, Message: "unsupported client method: " + msg.Method},
		})
		return "", nil
	}

	var params acpPermissionParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return "", fmt.Errorf("%w: decode permission request: %w", ErrAgyResult, err)
	}

	title, body := formatACPPermission(params.ToolCall)
	options := make([]loop.Option, 0, len(params.Options))
	for _, opt := range params.Options {
		options = append(options, loop.Option{
			ID:          opt.OptionID,
			Label:       opt.Name,
			Description: opt.Kind,
		})
	}

	if s.ask == nil {
		rejectID := findRejectOption(params.Options)
		if err := s.replyPermissionSelected(msg.ID, rejectID); err != nil {
			return "", err
		}
		return title, nil
	}

	s.emitLine("waiting for approval: " + title)
	ans, err := s.ask(ctx, loop.PromptRequest{
		Kind:          loop.InteractionPermission,
		Title:         title,
		Body:          body,
		Options:       options,
		AllowFreeText: false,
	})
	if err != nil {
		_ = s.sendJSON(acpResultResponse{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
		})
		return "", err
	}

	chosenID := strings.TrimSpace(ans.OptionID)
	if chosenID == "" && len(params.Options) > 0 {
		chosenID = params.Options[0].OptionID
	}
	if err := s.replyPermissionSelected(msg.ID, chosenID); err != nil {
		return "", err
	}
	s.emitLine("permission response: " + chosenID)
	return "", nil
}

func (s *acpSession) replyPermissionSelected(id json.RawMessage, optionID string) error {
	return s.sendJSON(acpResultResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"outcome": map[string]any{
				"outcome":  "selected",
				"optionId": optionID,
			},
		},
	})
}

func (s *acpSession) handleSessionUpdate(rawParams json.RawMessage, text *strings.Builder, pending *[]acpAskQuestionItem) {
	var params acpUpdateParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return
	}
	u := params.Update
	switch u.SessionUpdate {
	case "agent_thought_chunk":
		key := u.MessageID
		if key == "" {
			key = "thought"
		}
		if _, seen := s.seenThink[key]; !seen {
			s.seenThink[key] = struct{}{}
			s.emitLine("thinking...")
		}

	case "tool_call", "tool_call_update":
		if u.Name == "ask_question" {
			if u.Status == "pending" {
				var qArgs acpAskQuestionArgs
				if err := json.Unmarshal(u.Args, &qArgs); err == nil && len(qArgs.Questions) > 0 {
					*pending = qArgs.Questions
					s.emitLine("waiting for answer: " + firstNonEmptyLine(qArgs.Questions[0].Question))
				}
			}
			return
		}
		if u.ToolCallID != "" {
			if _, seen := s.seenTools[u.ToolCallID]; !seen {
				if line := formatACPToolCall(u); line != "" {
					s.seenTools[u.ToolCallID] = struct{}{}
					s.emitLine(line)
				}
			}
		}

	case "agent_message_chunk":
		if u.Content != nil && u.Content.Text != "" {
			text.WriteString(u.Content.Text)
		}
	}
}

func (s *acpSession) answerAskQuestions(ctx context.Context, items []acpAskQuestionItem) (string, error) {
	answers := make([]string, 0, len(items))
	for i, item := range items {
		opts := make([]loop.Option, 0, len(item.Options))
		for idx, opt := range item.Options {
			opts = append(opts, loop.Option{
				ID:          strconv.Itoa(idx + 1),
				Label:       opt,
				Description: "",
			})
		}
		title := "Question from " + agyModel
		if len(items) > 1 {
			title = fmt.Sprintf("Question %d/%d from %s", i+1, len(items), agyModel)
		}
		ans, err := s.ask(ctx, loop.PromptRequest{
			Kind:          loop.InteractionQuestion,
			Title:         title,
			Body:          strings.TrimSpace(item.Question),
			Options:       opts,
			AllowFreeText: true,
		})
		if err != nil {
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
		answers = append(answers, reply)
	}
	if len(answers) == 1 {
		return answers[0], nil
	}
	var b strings.Builder
	for i, a := range answers {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d. %s", i+1, a)
	}
	return b.String(), nil
}

func formatACPPermission(tc acpToolCall) (string, string) {
	name := strings.TrimSpace(tc.Name)
	rawArgs := tc.Args
	if len(rawArgs) == 0 {
		rawArgs = tc.RawInput
	}
	var params agyToolParamsSummary
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &params)
	}

	title := "Allow " + name
	if name == "" {
		title = "Permission requested"
	}
	if summary := firstNonEmptyLine(params.ToolSummary); summary != "" {
		title = summary
	}

	for _, candidate := range []string{
		params.CommandLine,
		params.Command,
		tc.Title,
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return title, trimmed
		}
	}
	if len(rawArgs) > 0 {
		return title, strings.TrimSpace(string(rawArgs))
	}
	return title, title
}

func formatACPToolCall(u acpSessionUpdate) string {
	name := strings.TrimSpace(u.Name)
	if name == "" {
		return firstNonEmptyLine(u.Title)
	}
	if len(u.Args) > 0 {
		var params agyToolParamsSummary
		if err := json.Unmarshal(u.Args, &params); err == nil {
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
		}
	}
	if t := firstNonEmptyLine(u.Title); t != "" && !strings.EqualFold(t, "run "+name) {
		return name + ": " + t
	}
	return name
}

func findRejectOption(opts []acpPermissionOption) string {
	for _, opt := range opts {
		if strings.Contains(opt.Kind, "reject") || strings.Contains(strings.ToLower(opt.OptionID), "deny") {
			return opt.OptionID
		}
	}
	if len(opts) > 0 {
		return opts[len(opts)-1].OptionID
	}
	return "deny"
}

func matchJSONID(raw json.RawMessage, want int) bool {
	if len(raw) == 0 {
		return false
	}
	var num int
	if err := json.Unmarshal(raw, &num); err == nil {
		return num == want
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return str == strconv.Itoa(want)
	}
	return false
}

type acpRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type acpResultResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"`
}

type acpErrorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   acpRPCError     `json:"error"`
}

type acpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type acpIncoming struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *acpRPCError    `json:"error"`
}

type acpInitParams struct {
	ProtocolVersion    int            `json:"protocolVersion"`
	ClientCapabilities map[string]any `json:"clientCapabilities"`
}

type acpSessionNewParams struct {
	CWD        string `json:"cwd"`
	MCPServers []any  `json:"mcpServers"`
}

type acpSessionNewResult struct {
	SessionID string `json:"sessionId"`
}

type acpSetModelParams struct {
	SessionID string `json:"sessionId"`
	ModelID   string `json:"modelId"`
}

type acpPromptBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type acpPromptParams struct {
	SessionID string           `json:"sessionId"`
	Prompt    []acpPromptBlock `json:"prompt"`
}

type acpPromptResult struct {
	StopReason string `json:"stopReason"`
}

type acpPermissionParams struct {
	SessionID string                `json:"sessionId"`
	ToolCall  acpToolCall           `json:"toolCall"`
	Options   []acpPermissionOption `json:"options"`
}

type acpToolCall struct {
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"`
	Title      string          `json:"title"`
	Args       json.RawMessage `json:"args"`
	RawInput   json.RawMessage `json:"rawInput"`
}

type acpPermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type acpUpdateParams struct {
	SessionID string           `json:"sessionId"`
	Update    acpSessionUpdate `json:"update"`
}

type acpSessionUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	ToolCallID    string          `json:"toolCallId"`
	MessageID     string          `json:"messageId"`
	Name          string          `json:"name"`
	Status        string          `json:"status"`
	Title         string          `json:"title"`
	Args          json.RawMessage `json:"args"`
	Content       *struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type acpAskQuestionArgs struct {
	Questions []acpAskQuestionItem `json:"questions"`
}

type acpAskQuestionItem struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	IsMultiSelect bool     `json:"is_multi_select"`
}

type agyToolParamsSummary struct {
	CommandLine   string `json:"CommandLine"`
	Command       string `json:"command"`
	ToolSummary   string `json:"toolSummary"`
	Path          string `json:"Path"`
	FilePath      string `json:"file_path"`
	TargetFile    string `json:"TargetFile"`
	DirectoryPath string `json:"DirectoryPath"`
	SearchPath    string `json:"SearchPath"`
	Query         string `json:"Query"`
	Pattern       string `json:"Pattern"`
	URL           string `json:"Url"`
}
