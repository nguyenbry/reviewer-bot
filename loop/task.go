// Package loop coordinates polling a trigger source, deduplicating active PRs
// by idempotency key, queuing excess work in memory, and dispatching tasks
// within a bounded concurrency limit. Each task runs every prompt file at once,
// each on a Runner picked for it and with its own timeout.
package loop

import (
	"context"
	"slices"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

// MaxTrailingOutputLines is the maximum number of ephemeral trailing output
// lines kept for each run in progress.
const MaxTrailingOutputLines = 5

// Status describes the current lifecycle phase of a task or one of its runs.
type Status uint8

const (
	// StatusPending means waiting in the in-memory queue for a worker slot.
	StatusPending Status = iota
	// StatusRunning means currently executing.
	StatusRunning
	// StatusSuccess means finished with a nil error (exit code 0).
	StatusSuccess
	// StatusError means failed to start, timed out, or exited non-zero.
	StatusError
)

// String returns a lowercase label for s.
func (s Status) String() string {
	switch s {
	case StatusPending:
		return "pending"
	case StatusRunning:
		return "running"
	case StatusSuccess:
		return "success"
	case StatusError:
		return "error"
	}
	return "unknown"
}

// span is when some work started and finished. Either time is zero until it
// happens.
type span struct {
	startedAt  time.Time
	finishedAt time.Time
}

// Duration returns how long the work has taken (using now while it runs), or
// zero before it starts.
func (s span) Duration(now time.Time) time.Duration {
	if s.startedAt.IsZero() {
		return 0
	}
	if !s.finishedAt.IsZero() {
		return s.finishedAt.Sub(s.startedAt)
	}
	return max(0, now.Sub(s.startedAt))
}

// StartedAt returns when the work began, or the zero time before that.
func (s span) StartedAt() time.Time { return s.startedAt }

// FinishedAt returns when the work ended, or the zero time before that.
func (s span) FinishedAt() time.Time { return s.finishedAt }

func (s span) started() bool  { return !s.startedAt.IsZero() }
func (s span) finished() bool { return !s.finishedAt.IsZero() }

// Run is an immutable snapshot of one prompt file running on one model as part
// of a Task. Status is derived from its span and error so impossible
// combinations cannot be represented.
type Run struct {
	span

	prompt  prompt.File
	model   string
	output  []string
	printed int
	err     error
}

// Prompt returns the prompt file this run sends to its model.
func (r Run) Prompt() prompt.File { return r.prompt }

// Model returns the model/runner identifier picked for this run.
func (r Run) Model() string { return r.model }

// Status derives the run's status from its span and error.
func (r Run) Status() Status {
	switch {
	case r.finished() && r.err != nil:
		return StatusError
	case r.finished():
		return StatusSuccess
	case r.started():
		return StatusRunning
	default:
		return StatusPending
	}
}

// Output returns a copy of the ephemeral trailing output lines while running (up
// to MaxTrailingOutputLines). It is empty once the run finishes.
func (r Run) Output() []string { return slices.Clone(r.output) }

// Printed returns how many lines the run has printed so far, including the ones
// Output no longer holds.
func (r Run) Printed() int { return r.printed }

// Err returns the execution error for a failed run, or nil otherwise.
func (r Run) Err() error { return r.err }

// RestoreRun rebuilds a persisted Run snapshot from storage. Negative printed
// counts are clamped to zero and trailing ephemeral output is omitted.
func RestoreRun(file prompt.File, model string, startedAt, finishedAt time.Time, printed int, err error) Run {
	return RestoreRunWithOutput(file, model, startedAt, finishedAt, nil, printed, err)
}

// RestoreRunWithOutput rebuilds a Run snapshot including live ephemeral
// trailing output lines (used when attaching a TUI to an active daemon).
func RestoreRunWithOutput(
	file prompt.File,
	model string,
	startedAt, finishedAt time.Time,
	output []string,
	printed int,
	err error,
) Run {
	out := slices.Clone(output)
	if len(out) > MaxTrailingOutputLines {
		out = slices.Clone(out[len(out)-MaxTrailingOutputLines:])
	}
	return Run{
		startedAt:  startedAt,
		finishedAt: finishedAt,
		prompt:     file,
		model:      model,
		output:     out,
		printed:    max(0, printed),
		err:        err,
	}
}

// Task is an immutable snapshot of one triggered pull request and its runs, one
// per prompt file. The runs start together and the task ends with the last of
// them, so its status and duration are derived from them.
type Task struct {
	id         uint64
	pr         trigger.PullRequest
	enqueuedAt time.Time
	runs       []Run
}

// RestoreTask rebuilds a persisted Task snapshot from storage.
func RestoreTask(id uint64, pr trigger.PullRequest, enqueuedAt time.Time, runs []Run) Task {
	return Task{
		id:         id,
		pr:         pr,
		enqueuedAt: enqueuedAt,
		runs:       slices.Clone(runs),
	}
}

// ID returns the monotonic identifier for this task attempt.
func (t Task) ID() uint64 { return t.id }

// PR returns the pull request that triggered this task.
func (t Task) PR() trigger.PullRequest { return t.pr }

// EnqueuedAt returns when the task entered the in-memory queue.
func (t Task) EnqueuedAt() time.Time { return t.enqueuedAt }

// Runs returns the task's runs in prompt order.
func (t Task) Runs() []Run { return slices.Clone(t.runs) }

// Status derives the task's status from its runs: running until the last one
// finishes, then an error if any of them failed.
func (t Task) Status() Status {
	span := t.span()
	switch {
	case span.finished() && slices.ContainsFunc(t.runs, func(r Run) bool { return r.err != nil }):
		return StatusError
	case span.finished():
		return StatusSuccess
	case span.started():
		return StatusRunning
	default:
		return StatusPending
	}
}

// Duration returns the time from the first run starting to the last one
// finishing (using now while any run is going), or zero while still pending.
func (t Task) Duration(now time.Time) time.Duration { return t.span().Duration(now) }

// StartedAt returns when the first run began, or the zero time before that.
func (t Task) StartedAt() time.Time { return t.span().StartedAt() }

// FinishedAt returns when the last run ended, or the zero time before that.
func (t Task) FinishedAt() time.Time { return t.span().FinishedAt() }

// span covers every run. It is finished only when all of them are.
func (t Task) span() span {
	var whole span
	for i, r := range t.runs {
		if r.started() && (!whole.started() || r.startedAt.Before(whole.startedAt)) {
			whole.startedAt = r.startedAt
		}
		if i == 0 || (whole.finished() && (!r.finished() || r.finishedAt.After(whole.finishedAt))) {
			whole.finishedAt = r.finishedAt
		}
	}
	return whole
}

// snapshot returns a copy that stays the same while the loop keeps updating t.
func (t Task) snapshot() Task {
	t.runs = slices.Clone(t.runs)
	return t
}

// KillTarget identifies either every running run of a task (RunIndex < 0) or
// one specific prompt run within that task (RunIndex >= 0).
type KillTarget struct {
	TaskID   uint64
	RunIndex int
}

// KillTask returns a KillTarget targeting every running run of taskID.
func KillTask(taskID uint64) KillTarget {
	return KillTarget{TaskID: taskID, RunIndex: -1}
}

// KillRun returns a KillTarget targeting only runIndex of taskID.
func KillRun(taskID uint64, runIndex int) KillTarget {
	return KillTarget{TaskID: taskID, RunIndex: runIndex}
}

// IsWholeTask reports whether k targets the entire task rather than one run.
func (k KillTarget) IsWholeTask() bool { return k.RunIndex < 0 }

// Event is emitted by Loop to observers (such as the TUI and logger).
type Event interface {
	isLoopEvent()
}

// TaskUpdatedEvent signals that a task was enqueued or started, or that one of
// its runs emitted new trailing output or finished.
type TaskUpdatedEvent struct {
	Task Task
}

func (TaskUpdatedEvent) isLoopEvent() {}

// TaskSkippedEvent signals that a triggered PR was skipped because an active
// task with the same idempotency key is already pending or running.
type TaskSkippedEvent struct {
	PR trigger.PullRequest
}

func (TaskSkippedEvent) isLoopEvent() {}

// PollFailedEvent signals a transient error from Source.Poll; the loop keeps listening.
type PollFailedEvent struct {
	Err error
}

func (PollFailedEvent) isLoopEvent() {}

// PollSucceededEvent signals a healthy poll cycle (allowing observers to log
// poll activity and clear any previous poll error state).
type PollSucceededEvent struct {
	Eligible int
}

func (PollSucceededEvent) isLoopEvent() {}

// ProcessInfo identifies an OS subprocess spawned for a single review run so
// crash recovery can verify or safely reap orphaned processes without PID reuse
// mistakes.
type ProcessInfo struct {
	PID       int
	PGID      int
	StartTime string
}

// ProcessStartedEvent signals that a running task's CLI subprocess has started.
type ProcessStartedEvent struct {
	TaskID   uint64
	RunIndex int
	Process  ProcessInfo
}

func (ProcessStartedEvent) isLoopEvent() {}

type processObserverKey struct{}

// WithProcessObserver attaches fn to ctx so a Runner implementation can report
// the OS process identity of the subprocess it starts.
func WithProcessObserver(ctx context.Context, fn func(ProcessInfo)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, processObserverKey{}, fn)
}

// HasProcessObserver reports whether ctx carries a process observer.
func HasProcessObserver(ctx context.Context) bool {
	fn, ok := ctx.Value(processObserverKey{}).(func(ProcessInfo))
	return ok && fn != nil
}

// NotifyProcessStarted delivers info to any process observer attached to ctx.
func NotifyProcessStarted(ctx context.Context, info ProcessInfo) {
	if info.PID <= 0 {
		return
	}
	if fn, ok := ctx.Value(processObserverKey{}).(func(ProcessInfo)); ok && fn != nil {
		fn(info)
	}
}

// RunEnvironment specifies an optional isolated working directory and extra
// per-run environment variables (such as loopback proxy credentials) attached
// to a single review execution context.
type RunEnvironment struct {
	Dir      string
	ExtraEnv []string
}

type runEnvKey struct{}

// WithRunEnvironment attaches env to ctx so task runners execute their child
// process inside env.Dir with env.ExtraEnv appended to the sanitized base env.
func WithRunEnvironment(ctx context.Context, env RunEnvironment) context.Context {
	cloned := RunEnvironment{
		Dir:      env.Dir,
		ExtraEnv: slices.Clone(env.ExtraEnv),
	}
	return context.WithValue(ctx, runEnvKey{}, cloned)
}

// RunEnvironmentFromContext returns the RunEnvironment attached to ctx, if any.
func RunEnvironmentFromContext(ctx context.Context) (RunEnvironment, bool) {
	env, ok := ctx.Value(runEnvKey{}).(RunEnvironment)
	if !ok {
		return RunEnvironment{}, false
	}
	env.ExtraEnv = slices.Clone(env.ExtraEnv)
	return env, true
}
