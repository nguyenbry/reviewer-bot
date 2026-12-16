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
