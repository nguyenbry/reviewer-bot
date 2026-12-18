package loop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var errTestPoll = errors.New("network blip")

type fakeSource struct {
	mu    sync.Mutex
	polls []pollResult
	idx   int
}

func (s *fakeSource) Poll(_ context.Context) ([]trigger.PullRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idx >= len(s.polls) {
		return nil, nil
	}
	res := s.polls[s.idx]
	s.idx++
	return res.prs, res.err
}

type runnerFunc func(ctx context.Context, pr trigger.PullRequest, emit func(line string)) error

func (runnerFunc) Model() string { return "test-model" }

func (f runnerFunc) Run(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(line string)) error {
	return f(ctx, pr, emit)
}

// testPrompt writes a prompt file and opens it.
func testPrompt(t *testing.T) prompt.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude.md")
	if err := os.WriteFile(path, []byte("Review PR"), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}
	file, err := prompt.Open(path)
	if err != nil {
		t.Fatalf("prompt.Open: %v", err)
	}
	return file
}

func mustPR(t *testing.T, number int) trigger.PullRequest {
	t.Helper()
	repo, err := trigger.NewRepo(1, "acme", "app", "https://github.com/acme/app")
	if err != nil {
		t.Fatalf("NewRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, number)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	return pr
}

func TestLoopRespectsConcurrencyLimitAndFIFOQueue(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 1), mustPR(t, 2), mustPR(t, 3), mustPR(t, 4)}, err: nil},
		},
		idx: 0,
	}

	started := make(chan int, 4)
	release := make(chan struct{})
	var running atomic.Int32
	var maxRunning atomic.Int32

	runner := runnerFunc(func(ctx context.Context, pr trigger.PullRequest, _ func(string)) error {
		cur := running.Add(1)
		for {
			prev := maxRunning.Load()
			if cur <= prev || maxRunning.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer running.Add(-1)

		started <- pr.Number()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	var mu sync.Mutex
	completed := 0
	allDone := make(chan struct{})
	var startOrder []int

	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 2,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			u, ok := ev.(TaskUpdatedEvent)
			if !ok {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if u.Task.Status() == StatusRunning {
				startOrder = append(startOrder, u.Task.PR().Number())
			}
			if u.Task.Status() == StatusSuccess {
				completed++
				if completed == 4 {
					close(allDone)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	// Exactly two tasks should start while release is closed.
	<-started
	<-started
	select {
	case extra := <-started:
		t.Fatalf("task #%d started while concurrency limit of 2 was full", extra)
	case <-time.After(40 * time.Millisecond):
	}

	close(release)
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for all 4 tasks to complete")
	}

	cancel()
	if err := <-runDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", err)
	}

	if got := maxRunning.Load(); got != 2 {
		t.Fatalf("max concurrent tasks = %d, want 2", got)
	}
	mu.Lock()
	defer mu.Unlock()
	wantOrder := []int{1, 2, 3, 4}
	if len(startOrder) != len(wantOrder) {
		t.Fatalf("startOrder = %v, want %v", startOrder, wantOrder)
	}
	for i := range wantOrder {
		if startOrder[i] != wantOrder[i] {
			t.Fatalf("startOrder = %v, want FIFO %v", startOrder, wantOrder)
		}
	}
}

func TestLoopDeduplicatesActiveIdempotencyKey(t *testing.T) {
	t.Parallel()

	pr := mustPR(t, 5)
	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{pr}, err: nil},
			{prs: []trigger.PullRequest{pr}, err: nil}, // duplicate while running -> skipped
			{prs: nil, err: nil},
		},
		idx: 0,
	}

	release := make(chan struct{})
	var runs atomic.Int32
	skipped := make(chan trigger.PullRequest, 1)
	finished := make(chan Task, 1)

	runner := runnerFunc(func(ctx context.Context, _ trigger.PullRequest, _ func(string)) error {
		runs.Add(1)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   15 * time.Millisecond,
		MaxConcurrency: 2,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			switch e := ev.(type) {
			case TaskSkippedEvent:
				select {
				case skipped <- e.PR:
				default:
				}
			case TaskUpdatedEvent:
				if e.Task.Status() == StatusSuccess {
					finished <- e.Task
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	select {
	case dup := <-skipped:
		if dup.IdempotencyKey() != pr.IdempotencyKey() {
			t.Fatalf("skipped %q, want %q", dup.IdempotencyKey(), pr.IdempotencyKey())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected duplicate PR to be skipped")
	}

	close(release)
	<-finished
	cancel()
	<-runDone

	if got := runs.Load(); got != 1 {
		t.Fatalf("runner invoked %d times, want 1", got)
	}
}

func TestLoopEnforcesPerTaskTimeout(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 12)}, err: nil},
		},
		idx: 0,
	}

	runner := runnerFunc(func(ctx context.Context, _ trigger.PullRequest, _ func(string)) error {
		<-ctx.Done()
		return ctx.Err()
	})

	errored := make(chan Task, 1)
	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    60 * time.Millisecond,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			if u, ok := ev.(TaskUpdatedEvent); ok && u.Task.Status() == StatusError {
				errored <- u.Task
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	select {
	case task := <-errored:
		if !errors.Is(task.Runs()[0].Err(), context.DeadlineExceeded) {
			t.Fatalf("task err = %v, want context.DeadlineExceeded", task.Runs()[0].Err())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for timed-out task")
	}

	cancel()
	<-runDone
}

func TestLoopSurfacesPollErrorsAndKeepsListening(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: nil, err: errTestPoll},
			{prs: []trigger.PullRequest{mustPR(t, 9)}, err: nil},
		},
		idx: 0,
	}

	runner := runnerFunc(func(_ context.Context, _ trigger.PullRequest, _ func(string)) error {
		return nil
	})

	pollErrCh := make(chan error, 1)
	succeededCh := make(chan Task, 1)

	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   15 * time.Millisecond,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			switch e := ev.(type) {
			case PollFailedEvent:
				pollErrCh <- e.Err
			case TaskUpdatedEvent:
				if e.Task.Status() == StatusSuccess {
					succeededCh <- e.Task
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	select {
	case gotErr := <-pollErrCh:
		if !errors.Is(gotErr, errTestPoll) {
			t.Fatalf("poll err = %v, want %v", gotErr, errTestPoll)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for poll error event")
	}

	select {
	case task := <-succeededCh:
		if task.PR().Number() != 9 {
			t.Fatalf("task PR = #%d, want #9", task.PR().Number())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subsequent PR to succeed")
	}

	cancel()
	<-runDone
}

func TestLoopStreamsBoundedTrailingOutputAndClearsOnFinish(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 21)}, err: nil},
		},
		idx: 0,
	}

	release := make(chan struct{})
	sawTail := make(chan []string, 1)
	finished := make(chan Task, 1)

	runner := runnerFunc(func(ctx context.Context, _ trigger.PullRequest, emit func(string)) error {
		emit("")
		emit("   \t  ")
		for i := 1; i <= 8; i++ {
			emit(fmt.Sprintf("\x1b[32mline %d\x1b[0m", i))
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	wantTail := []string{"line 4", "line 5", "line 6", "line 7", "line 8"}
	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			u, ok := ev.(TaskUpdatedEvent)
			if !ok {
				return
			}
			if u.Task.Status() == StatusRunning && slices.Equal(u.Task.Runs()[0].Output(), wantTail) {
				select {
				case sawTail <- u.Task.Runs()[0].Output():
				default:
				}
			}
			if u.Task.Status() == StatusSuccess {
				finished <- u.Task
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	select {
	case got := <-sawTail:
		if !slices.Equal(got, wantTail) {
			t.Fatalf("trailing output = %q, want %q", got, wantTail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for trailing 5-line output snapshot")
	}

	close(release)
	select {
	case task := <-finished:
		if len(task.Runs()[0].Output()) != 0 {
			t.Fatalf("finished task retained output %q, want empty", task.Runs()[0].Output())
		}
		if got := task.Runs()[0].Printed(); got != 8 {
			t.Fatalf("Printed() = %d, want all 8 lines counted and the blank ones left out", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task completion")
	}

	cancel()
	<-runDone
}

func TestLoopManualEnqueueRespectsQueueLimitAndDedup(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu:    sync.Mutex{},
		polls: nil,
		idx:   0,
	}

	started := make(chan int, 3)
	release := make(chan struct{})
	var running atomic.Int32
	var maxRunning atomic.Int32

	runner := runnerFunc(func(ctx context.Context, pr trigger.PullRequest, _ func(string)) error {
		cur := running.Add(1)
		for {
			prev := maxRunning.Load()
			if cur <= prev || maxRunning.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer running.Add(-1)

		started <- pr.Number()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	skipped := make(chan trigger.PullRequest, 1)
	allDone := make(chan struct{})
	var mu sync.Mutex
	completed := 0

	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 2,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			switch e := ev.(type) {
			case TaskSkippedEvent:
				skipped <- e.PR
			case TaskUpdatedEvent:
				if e.Task.Status() == StatusSuccess {
					mu.Lock()
					completed++
					if completed == 3 {
						close(allDone)
					}
					mu.Unlock()
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	// Enqueue 3 distinct PRs plus a duplicate of #1; limit is 2.
	if !l.Enqueue(ctx, mustPR(t, 1), mustPR(t, 2), mustPR(t, 3), mustPR(t, 1)) {
		t.Fatal("Enqueue returned false")
	}

	<-started
	<-started
	select {
	case extra := <-started:
		t.Fatalf("PR #%d started while concurrency limit of 2 was full", extra)
	case <-time.After(40 * time.Millisecond):
	}

	select {
	case dup := <-skipped:
		if dup.Number() != 1 {
			t.Fatalf("skipped PR #%d, want #1", dup.Number())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected duplicate manual PR #1 to be skipped")
	}

	close(release)
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queued PR #3 to finish")
	}

	cancel()
	<-runDone

	if got := maxRunning.Load(); got != 2 {
		t.Fatalf("max concurrent tasks = %d, want 2", got)
	}
}

func TestLoopInitialNextIDContinuesAbovePersistedIDs(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 77)}, err: nil},
		},
		idx: 0,
	}
	done := make(chan Task, 1)
	l, err := New(src, runnerFunc(func(_ context.Context, _ trigger.PullRequest, _ func(string)) error {
		return nil
	}), Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  42,
		OnEvent: func(ev Event) {
			if u, ok := ev.(TaskUpdatedEvent); ok && u.Task.Status() == StatusSuccess {
				done <- u.Task
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- l.Run(ctx) }()

	select {
	case task := <-done:
		if task.ID() != 43 {
			t.Fatalf("task.ID() = %d, want 43", task.ID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task")
	}
	cancel()
	<-runDone
}

func TestRestoreTaskDerivesStatusAndDuration(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, time.May, 1, 10, 0, 0, 0, time.UTC)
	end1 := start.Add(12 * time.Second)
	end2 := start.Add(25 * time.Second)

	r1 := RestoreRun(prompt.Saved("prompts/a.md"), "claude-opus-5-5", start, end1, 14, nil)
	r2 := RestoreRun(prompt.Saved("prompts/b.md"), "gpt-6.3-astra", start, end2, -3, errTestPoll)
	task := RestoreTask(99, mustPR(t, 15), start.Add(-time.Second), []Run{r1, r2})

	if task.ID() != 99 || task.Status() != StatusError {
		t.Fatalf("restored task id=%d status=%s, want 99 error", task.ID(), task.Status())
	}
	if task.Duration(end2.Add(time.Hour)) != 25*time.Second {
		t.Fatalf("duration = %v, want 25s", task.Duration(end2.Add(time.Hour)))
	}
	runs := task.Runs()
	if runs[0].Printed() != 14 || runs[1].Printed() != 0 || !errors.Is(runs[1].Err(), errTestPoll) {
		t.Fatalf("unexpected restored runs: %+v", runs)
	}
}

func TestLoopKillCancelsOnlySelectedRunningTaskAndFreesSlot(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 1), mustPR(t, 2), mustPR(t, 3)}, err: nil},
		},
		idx: 0,
	}

	started := make(chan int, 3)
	release := make(chan struct{})
	runner := runnerFunc(func(ctx context.Context, pr trigger.PullRequest, _ func(string)) error {
		started <- pr.Number()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	})

	var mu sync.Mutex
	runningIDs := make(map[int]uint64)
	finished := make(map[int]Task)
	task1Killed := make(chan Task, 1)
	allDone := make(chan struct{})

	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 2,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			u, ok := ev.(TaskUpdatedEvent)
			if !ok {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if u.Task.Status() == StatusRunning {
				runningIDs[u.Task.PR().Number()] = u.Task.ID()
			}
			if u.Task.Status() == StatusSuccess || u.Task.Status() == StatusError {
				finished[u.Task.PR().Number()] = u.Task
				if u.Task.PR().Number() == 1 {
					select {
					case task1Killed <- u.Task:
					default:
					}
				}
				if len(finished) == 3 {
					close(allDone)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- l.Run(ctx) }()

	// Wait for PR #1 and #2 to occupy both slots while #3 waits in the queue.
	<-started
	<-started

	var task1ID uint64
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		task1ID = runningIDs[1]
		mu.Unlock()
		if task1ID != 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if task1ID == 0 {
		t.Fatal("did not observe running task ID for PR #1")
	}

	// Kill only PR #1 (plus a non-existent ID to verify unknown IDs are ignored).
	if !l.Kill(ctx, task1ID, 99999) {
		t.Fatal("Kill returned false")
	}

	select {
	case killed := <-task1Killed:
		if killed.Status() != StatusError || !errors.Is(killed.Runs()[0].Err(), ErrKilled) {
			t.Fatalf("killed task = (status=%s err=%v), want error with ErrKilled", killed.Status(), killed.Runs()[0].Err())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for killed task #1 to finish")
	}

	// PR #3 should immediately take PR #1's freed slot while PR #2 keeps running.
	select {
	case num := <-started:
		if num != 3 {
			t.Fatalf("started PR #%d after killing #1, want queued PR #3", num)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for queued PR #3 to start in freed slot")
	}

	// Release #2 and #3 and verify both complete cleanly with StatusSuccess.
	close(release)
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for #2 and #3 to succeed")
	}

	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	if finished[2].Status() != StatusSuccess || finished[3].Status() != StatusSuccess {
		t.Fatalf("sibling/queued tasks = (#2:%s #3:%s), want both success", finished[2].Status(), finished[3].Status())
	}
}

type interactiveFunc func(ctx context.Context, pr trigger.PullRequest, emit func(string), ask AskFunc) error

func (interactiveFunc) Model() string { return "interactive-model" }

func (f interactiveFunc) Run(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(string)) error {
	return f(ctx, pr, emit, nil)
}

func (f interactiveFunc) RunInteractive(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(string), ask AskFunc) error {
	return f(ctx, pr, emit, ask)
}

func TestLoopInteractiveQuestionAnswerAndKillCleanup(t *testing.T) {
	t.Parallel()

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 10), mustPR(t, 11)}, err: nil},
		},
		idx: 0,
	}

	var gotAnswer Answer
	runner := interactiveFunc(func(ctx context.Context, pr trigger.PullRequest, _ func(string), ask AskFunc) error {
		ans, err := ask(ctx, PromptRequest{
			Kind:  InteractionPermission,
			Title: fmt.Sprintf("Allow PR #%d", pr.Number()),
			Body:  "gh api --method POST",
			Options: []Option{
				{ID: "allow", Label: "Allow", Description: ""},
				{ID: "deny", Label: "Deny", Description: ""},
			},
			AllowFreeText: false,
		})
		if err != nil {
			return err
		}
		if pr.Number() == 10 {
			gotAnswer = ans
		}
		return nil
	})

	asked := make(chan Question, 4)
	resolved := make(chan uint64, 4)
	finished := make(chan Task, 4)

	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 2,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			switch e := ev.(type) {
			case QuestionAskedEvent:
				asked <- e.Question
			case QuestionResolvedEvent:
				resolved <- e.ID
			case TaskUpdatedEvent:
				if e.Task.Status() == StatusSuccess || e.Task.Status() == StatusError {
					finished <- e.Task
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- l.Run(ctx) }()

	qByPR := make(map[int]Question, 2)
	for range 2 {
		select {
		case q := <-asked:
			qByPR[q.PR().Number()] = q
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for interactive questions")
		}
	}

	// Answer PR #10 -> should resolve and succeed.
	if !l.Answer(ctx, qByPR[10].ID(), Answer{OptionID: "allow", Text: ""}) {
		t.Fatal("Answer returned false")
	}
	// Kill PR #11 while paused on its question -> should resolve and fail with ErrKilled.
	if !l.Kill(ctx, qByPR[11].TaskID()) {
		t.Fatal("Kill returned false")
	}

	resolvedSet := make(map[uint64]bool)
	for len(resolvedSet) < 2 {
		select {
		case id := <-resolved:
			resolvedSet[id] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for resolved questions; got %v", resolvedSet)
		}
	}

	doneByPR := make(map[int]Task, 2)
	for len(doneByPR) < 2 {
		select {
		case task := <-finished:
			doneByPR[task.PR().Number()] = task
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for interactive tasks to finish")
		}
	}

	cancel()
	<-runDone

	if gotAnswer.OptionID != "allow" {
		t.Fatalf("delivered answer = %+v, want option allow", gotAnswer)
	}
	if doneByPR[10].Status() != StatusSuccess {
		t.Fatalf("PR #10 status = %s, want success", doneByPR[10].Status())
	}
	if doneByPR[11].Status() != StatusError || !errors.Is(doneByPR[11].Runs()[0].Err(), ErrKilled) {
		t.Fatalf("PR #11 = (status=%s err=%v), want error with ErrKilled", doneByPR[11].Status(), doneByPR[11].Runs()[0].Err())
	}
}

var errUnexpectedAnswer = errors.New("unexpected answer")

func TestLoopKillSingleRunLeavesSiblingRunRunningAndResolvesOnlyItsQuestion(t *testing.T) {
	t.Parallel()

	p1 := testPromptAt(t, "review.md")
	p2 := testPromptAt(t, "docs.md")

	asked := make(chan Question, 4)
	resolved := make(chan uint64, 4)
	finished := make(chan Task, 2)

	runner := interactiveFunc(func(ctx context.Context, _ trigger.PullRequest, _ func(string), ask AskFunc) error {
		ans, err := ask(ctx, PromptRequest{
			Kind:  InteractionPermission,
			Title: "Approve run",
			Body:  "gh api",
			Options: []Option{
				{ID: "allow", Label: "Allow", Description: ""},
			},
			AllowFreeText: false,
		})
		if err != nil {
			return err
		}
		if ans.OptionID != "allow" {
			return errUnexpectedAnswer
		}
		return nil
	})

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 55)}, err: nil},
		},
		idx: 0,
	}
	l, err := New(src, runner, Config{
		Prompts:        []prompt.File{p1, p2},
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			switch e := ev.(type) {
			case QuestionAskedEvent:
				asked <- e.Question
			case QuestionResolvedEvent:
				resolved <- e.ID
			case TaskUpdatedEvent:
				if e.Task.Status() == StatusSuccess || e.Task.Status() == StatusError {
					finished <- e.Task
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- l.Run(ctx) }()

	qByRun := make(map[int]Question, 2)
	for range 2 {
		select {
		case q := <-asked:
			qByRun[q.RunIndex()] = q
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for both runs to ask questions")
		}
	}

	// Kill ONLY run 0 while run 1 stays paused on its question.
	if !l.KillTargets(ctx, KillRun(qByRun[0].TaskID(), 0)) {
		t.Fatal("KillTargets returned false")
	}

	// Run 0's question must resolve immediately without resolving run 1's question.
	select {
	case rid := <-resolved:
		if rid != qByRun[0].ID() {
			t.Fatalf("resolved question id = %d, want run 0 question %d", rid, qByRun[0].ID())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for killed run's question to resolve")
	}

	select {
	case rid := <-resolved:
		t.Fatalf("sibling run 1 question %d resolved unexpectedly", rid)
	case <-time.After(60 * time.Millisecond):
	}

	// Answer run 1's question -> run 1 finishes cleanly with nil error.
	if !l.Answer(ctx, qByRun[1].ID(), Answer{OptionID: "allow", Text: ""}) {
		t.Fatal("Answer(run 1) returned false")
	}

	var done Task
	select {
	case done = <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task completion")
	}

	cancel()
	<-runDone

	runs := done.Runs()
	if len(runs) != 2 {
		t.Fatalf("len(runs) = %d, want 2", len(runs))
	}
	if !errors.Is(runs[0].Err(), ErrKilled) {
		t.Fatalf("run[0].Err() = %v, want ErrKilled", runs[0].Err())
	}
	if runs[1].Status() != StatusSuccess || runs[1].Err() != nil {
		t.Fatalf("run[1] = (status=%s err=%v), want success", runs[1].Status(), runs[1].Err())
	}
}

func TestLoopEnqueueWithPromptsSelectsConfiguredSubset(t *testing.T) {
	t.Parallel()

	p1 := testPromptAt(t, "review.md")
	p2 := testPromptAt(t, "docs.md")

	var (
		mu       sync.Mutex
		seenByPR = make(map[int][]string)
	)
	doneCh := make(chan Task, 3)

	runner := promptRecordingRunner{
		model: "claude-opus-5-5",
		fn: func(pr trigger.PullRequest, file prompt.File) error {
			mu.Lock()
			seenByPR[pr.Number()] = append(seenByPR[pr.Number()], file.Name())
			mu.Unlock()
			return nil
		},
	}

	l, err := New(&fakeSource{mu: sync.Mutex{}, polls: nil, idx: 0}, runner, Config{
		Prompts:        []prompt.File{p1, p2},
		PollInterval:   time.Hour,
		MaxConcurrency: 3,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			if u, ok := ev.(TaskUpdatedEvent); ok && (u.Task.Status() == StatusSuccess || u.Task.Status() == StatusError) {
				doneCh <- u.Task
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- l.Run(ctx) }()

	l.EnqueueWithPrompts(ctx, []trigger.PullRequest{mustPR(t, 1)}, nil)
	l.EnqueueWithPrompts(ctx, []trigger.PullRequest{mustPR(t, 2)}, []int{0})
	l.EnqueueWithPrompts(ctx, []trigger.PullRequest{mustPR(t, 3)}, []int{1})

	for range 3 {
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for prompt-subset tasks")
		}
	}

	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	slices.Sort(seenByPR[1])
	if !slices.Equal(seenByPR[1], []string{"docs.md", "review.md"}) {
		t.Errorf("PR #1 prompts = %v, want both prompts", seenByPR[1])
	}
	if !slices.Equal(seenByPR[2], []string{"review.md"}) {
		t.Errorf("PR #2 prompts = %v, want [review.md]", seenByPR[2])
	}
	if !slices.Equal(seenByPR[3], []string{"docs.md"}) {
		t.Errorf("PR #3 prompts = %v, want [docs.md]", seenByPR[3])
	}
}

type promptRecordingRunner struct {
	model string
	fn    func(pr trigger.PullRequest, file prompt.File) error
}

func (r promptRecordingRunner) Model() string { return r.model }

func (r promptRecordingRunner) Run(_ context.Context, pr trigger.PullRequest, file prompt.File, _ func(string)) error {
	return r.fn(pr, file)
}

func testPromptAt(t *testing.T, name string) prompt.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("Review PR."), 0o600); err != nil {
		t.Fatalf("write prompt %s: %v", name, err)
	}
	pf, err := prompt.Open(path)
	if err != nil {
		t.Fatalf("prompt.Open(%s): %v", name, err)
	}
	return pf
}
