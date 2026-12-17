package loop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var errTestRun = errors.New("first prompt failed")

// openPrompts writes one prompt file per name and opens them in order.
func openPrompts(t *testing.T, names ...string) []prompt.File {
	t.Helper()
	dir := t.TempDir()
	files := make([]prompt.File, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("Review with "+name), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
		file, err := prompt.Open(path)
		if err != nil {
			t.Fatalf("prompt.Open: %v", err)
		}
		files = append(files, file)
	}
	return files
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func TestLoopRunsEveryPromptInOneSlot(t *testing.T) {
	t.Parallel()

	type start struct {
		pr   int
		file prompt.File
	}
	prompts := openPrompts(t, "first.md", "second.md")
	started := make(chan start, 4)
	finish := map[prompt.File]chan error{
		prompts[0]: make(chan error),
		prompts[1]: make(chan error),
	}
	run := func(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(string)) error {
		emit("running " + filepath.Base(file.String()))
		started <- start{pr: pr.Number(), file: file}
		select {
		case err := <-finish[file]:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	router, err := NewWeightedRouter(
		WeightedOption{Runner: namedRunner{model: "model-a", fn: run}, Weight: 1},
		WeightedOption{Runner: namedRunner{model: "model-b", fn: run}, Weight: 1},
	)
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	// Roll model-a, model-b for PR 1, then model-b twice for PR 2.
	rolls := []int{0, 1, 1, 1}
	router.intN = func(int) int {
		roll := rolls[0]
		rolls = rolls[1:]
		return roll
	}

	src := &fakeSource{
		mu:    sync.Mutex{},
		polls: []pollResult{{prs: []trigger.PullRequest{mustPR(t, 1), mustPR(t, 2)}, err: nil}},
		idx:   0,
	}
	updates := make(chan Task, 64)
	l, err := NewWithRouter(src, router, Config{
		Prompts:        prompts,
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			if u, ok := ev.(TaskUpdatedEvent); ok {
				updates <- u.Task
			}
		},
	})
	if err != nil {
		t.Fatalf("NewWithRouter: %v", err)
	}
	waitFor := func(what string, match func(Task) bool) Task {
		t.Helper()
		for {
			if task := receive(t, updates, what); match(task) {
				return task
			}
		}
	}
	expectNoStart := func(why string) {
		t.Helper()
		select {
		case extra := <-started:
			t.Fatalf("PR #%d started %s", extra.pr, why)
		case <-time.After(40 * time.Millisecond):
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	// Both prompts of PR 1 run at once and share its single slot.
	first, second := receive(t, started, "first run"), receive(t, started, "second run")
	if first.pr != 1 || second.pr != 1 || first.file == second.file {
		t.Fatalf("started %+v and %+v, want both prompts of PR 1", first, second)
	}
	expectNoStart("while both runs of PR 1 were going")

	// Output stays with the run that produced it.
	waitFor("output from both runs", func(task Task) bool {
		runs := task.Runs()
		return slices.Equal(runs[0].Output(), []string{"running first.md"}) &&
			slices.Equal(runs[1].Output(), []string{"running second.md"})
	})

	// One failed run neither stops the other nor frees the slot.
	finish[prompts[0]] <- errTestRun
	task := waitFor("the first run to fail", func(task Task) bool {
		return task.Runs()[0].Status() == StatusError
	})
	if task.Status() != StatusRunning || task.Runs()[1].Status() != StatusRunning {
		t.Fatalf("task = %s, second run = %s, want both running", task.Status(), task.Runs()[1].Status())
	}
	expectNoStart("before both runs of PR 1 finished")

	// The task ends with its last run and reports the failure.
	finish[prompts[1]] <- nil
	task = waitFor("PR 1 to finish", func(task Task) bool {
		return task.PR().Number() == 1 && task.Status() != StatusRunning
	})
	runs := task.Runs()
	if task.Status() != StatusError || runs[1].Status() != StatusSuccess || !errors.Is(runs[0].Err(), errTestRun) {
		t.Fatalf("task = %s, runs = %s (%v) and %s", task.Status(), runs[0].Status(), runs[0].Err(), runs[1].Status())
	}
	if runs[0].Prompt() != prompts[0] || runs[1].Prompt() != prompts[1] {
		t.Fatalf("run prompts = %s, %s, want %v in order", runs[0].Prompt(), runs[1].Prompt(), prompts)
	}
	if runs[0].Model() != "model-a" || runs[1].Model() != "model-b" {
		t.Fatalf("models = %s, %s, want a separate pick per run", runs[0].Model(), runs[1].Model())
	}
	earliest := runs[0].StartedAt()
	if runs[1].StartedAt().Before(earliest) {
		earliest = runs[1].StartedAt()
	}
	if earliest.IsZero() || !task.StartedAt().Equal(earliest) || task.StartedAt().After(task.FinishedAt()) {
		t.Fatalf("task started %v and finished %v, want the earliest run start %v", task.StartedAt(), task.FinishedAt(), earliest)
	}

	// The freed slot goes to PR 2, whose picks landed on the same model.
	receive(t, started, "PR 2 first run")
	receive(t, started, "PR 2 second run")
	task = waitFor("PR 2 to run", func(task Task) bool {
		return task.PR().Number() == 2 && task.Status() == StatusRunning
	})
	if runs := task.Runs(); runs[0].Model() != "model-b" || runs[1].Model() != "model-b" {
		t.Fatalf("PR 2 models = %s, %s, want model-b twice", runs[0].Model(), runs[1].Model())
	}

	// Quitting waits for both runs.
	cancel()
	if err := receive(t, runDone, "Run to return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() = %v, want context.Canceled", err)
	}
}

func TestNewWithRouterRequiresAPrompt(t *testing.T) {
	t.Parallel()

	src := &fakeSource{mu: sync.Mutex{}, polls: nil, idx: 0}
	for name, prompts := range map[string][]prompt.File{
		"none":     nil,
		"unopened": {prompt.File{}},
	} {
		_, err := New(src, namedRunner{model: "m", fn: nil}, Config{
			Prompts:        prompts,
			PollInterval:   time.Hour,
			MaxConcurrency: 1,
			TaskTimeout:    time.Second,
			InitialNextID:  0,
			OnEvent:        nil,
		})
		if !errors.Is(err, ErrNoPrompt) {
			t.Errorf("%s: New() error = %v, want ErrNoPrompt", name, err)
		}
	}
}
