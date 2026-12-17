package loop

import (
	"context"
	"slices"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

// InteractionKind classifies why a running CLI is pausing to ask the user.
type InteractionKind uint8

const (
	// InteractionPermission means the CLI needs approval to run a tool or command.
	InteractionPermission InteractionKind = iota
	// InteractionQuestion means the CLI is asking the user a question.
	InteractionQuestion
)

// Option is one selectable choice on an interactive Question.
type Option struct {
	ID          string
	Label       string
	Description string
}

// PromptRequest is submitted by an InteractiveRunner when it needs input from
// the user mid-run.
type PromptRequest struct {
	Kind          InteractionKind
	Title         string
	Body          string
	Options       []Option
	AllowFreeText bool
}

// Answer is the user's reply to a Question. Either OptionID (when selecting one
// of the offered options) or Text (when entering a custom reply) is set.
type Answer struct {
	OptionID string
	Text     string
}

// AskFunc pauses the calling run until the user answers req or ctx is canceled.
type AskFunc func(ctx context.Context, req PromptRequest) (Answer, error)

// InteractiveRunner is an optional extension of Runner for CLIs that can pause
// mid-run to ask the user for permission or answer a question over stdio.
type InteractiveRunner interface {
	Runner
	RunInteractive(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(line string), ask AskFunc) error
}

// Question is an immutable snapshot of a pending interactive prompt from one
// running CLI, ready for display in the TUI.
type Question struct {
	id            uint64
	taskID        uint64
	runIndex      int
	pr            trigger.PullRequest
	model         string
	promptName    string
	kind          InteractionKind
	title         string
	body          string
	options       []Option
	allowFreeText bool
	askedAt       time.Time
}

// NewQuestion builds an immutable Question snapshot.
func NewQuestion(
	id, taskID uint64,
	runIndex int,
	pr trigger.PullRequest,
	model, promptName string,
	req PromptRequest,
	askedAt time.Time,
) Question {
	return Question{
		id:            id,
		taskID:        taskID,
		runIndex:      runIndex,
		pr:            pr,
		model:         model,
		promptName:    promptName,
		kind:          req.Kind,
		title:         req.Title,
		body:          req.Body,
		options:       slices.Clone(req.Options),
		allowFreeText: req.AllowFreeText,
		askedAt:       askedAt,
	}
}

// ID returns the unique monotonic identifier of this pending question.
func (q Question) ID() uint64 { return q.id }

// TaskID returns the ID of the running task that asked this question.
func (q Question) TaskID() uint64 { return q.taskID }

// RunIndex returns the 0-based prompt run index within the task.
func (q Question) RunIndex() int { return q.runIndex }

// PR returns the pull request being reviewed by the asking run.
func (q Question) PR() trigger.PullRequest { return q.pr }

// Model returns the model identifier of the asking run.
func (q Question) Model() string { return q.model }

// PromptName returns the display filename of the prompt being run.
func (q Question) PromptName() string { return q.promptName }

// Kind reports whether this is a tool permission request or a general question.
func (q Question) Kind() InteractionKind { return q.kind }

// Title returns a short heading describing the prompt.
func (q Question) Title() string { return q.title }

// Body returns the detailed command or question text.
func (q Question) Body() string { return q.body }

// Options returns a copy of the selectable options.
func (q Question) Options() []Option { return slices.Clone(q.options) }

// AllowFreeText reports whether the user may type a custom text reply.
func (q Question) AllowFreeText() bool { return q.allowFreeText }

// AskedAt returns when the bot raised this question.
func (q Question) AskedAt() time.Time { return q.askedAt }

// QuestionAskedEvent signals that a running CLI paused for user input.
type QuestionAskedEvent struct {
	Question Question
}

func (QuestionAskedEvent) isLoopEvent() {}

// QuestionResolvedEvent signals that a previously pending Question was answered
// or canceled (for example because its task was killed or timed out).
type QuestionResolvedEvent struct {
	ID uint64
}

func (QuestionResolvedEvent) isLoopEvent() {}
