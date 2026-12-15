// Package loop coordinates polling a trigger source, deduplicating active PRs
// by idempotency key, queuing excess work in memory, and dispatching tasks to a
// Runner within a bounded concurrency limit and per-task timeout.
package loop

import (
	"slices"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

// MaxTrailingOutputLines is the maximum number of ephemeral trailing output
// lines kept for a running task.
const MaxTrailingOutputLines = 5

// Status describes a task's current lifecycle phase.
type Status uint8

const (
	// StatusPending means the task is waiting in the in-memory queue for a worker slot.
	StatusPending Status = iota
	// StatusRunning means the task is currently executing in a worker.
	StatusRunning
	// StatusSuccess means the task finished with a nil error (exit code 0).
	StatusSuccess
	// StatusError means the task failed to start, timed out, or exited non-zero.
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

// Task is an immutable snapshot of a queued, running, or completed task.
// Status is derived from its lifecycle timestamps and error so impossible
// combinations cannot be represented.
type Task struct {
	id         uint64
	pr         trigger.PullRequest
	model      string
	enqueuedAt time.Time
	startedAt  time.Time
	finishedAt time.Time
	output     []string
	err        error
}

// ID returns the monotonic identifier for this task attempt.
func (t Task) ID() uint64 { return t.id }

// PR returns the pull request that triggered this task.
func (t Task) PR() trigger.PullRequest { return t.pr }

// Model returns the model/runner identifier assigned to this task.
func (t Task) Model() string { return t.model }

// Status derives the task's status from its lifecycle milestones.
func (t Task) Status() Status {
	if !t.finishedAt.IsZero() {
		if t.err != nil {
			return StatusError
		}
		return StatusSuccess
	}
	if !t.startedAt.IsZero() {
		return StatusRunning
	}
	return StatusPending
}

// EnqueuedAt returns when the task entered the in-memory queue.
func (t Task) EnqueuedAt() time.Time { return t.enqueuedAt }

// StartedAt returns when execution began, or the zero time while pending.
func (t Task) StartedAt() time.Time { return t.startedAt }

// FinishedAt returns when execution ended, or the zero time while active.
func (t Task) FinishedAt() time.Time { return t.finishedAt }

// Output returns a copy of the ephemeral trailing output lines for a running
// task (up to MaxTrailingOutputLines). It is empty once the task finishes.
func (t Task) Output() []string { return slices.Clone(t.output) }

// Duration returns the task's execution duration (using now while running),
// or zero while still pending.
func (t Task) Duration(now time.Time) time.Duration {
	if t.startedAt.IsZero() {
		return 0
	}
	if !t.finishedAt.IsZero() {
		return t.finishedAt.Sub(t.startedAt)
	}
	return max(0, now.Sub(t.startedAt))
}

// Err returns the execution error for a failed task, or nil otherwise.
func (t Task) Err() error { return t.err }

// Event is emitted by Loop to observers (such as the TUI and logger).
type Event interface {
	isLoopEvent()
}

// TaskUpdatedEvent signals that a task was enqueued, started, emitted new
// trailing output, or finished.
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
