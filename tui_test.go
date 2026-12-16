package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var (
	errSampleCommand = errors.New("exit status 2: boom")
	errSamplePoll    = errors.New("github api 503: unavailable")
)

type singlePollSource struct {
	pr   trigger.PullRequest
	sent bool
}

func (s *singlePollSource) Poll(_ context.Context) ([]trigger.PullRequest, error) {
	if s.sent {
		return nil, nil
	}
	s.sent = true
	return []trigger.PullRequest{s.pr}, nil
}

type staticErrRunner struct {
	model string
	err   error
}

func (r staticErrRunner) Model() string { return r.model }

func (r staticErrRunner) Run(_ context.Context, _ trigger.PullRequest, _ prompt.File, _ func(string)) error {
	return r.err
}

type streamingRunner struct {
	model   string
	lines   []string
	release <-chan struct{}
}

func (r streamingRunner) Model() string { return r.model }

func (r streamingRunner) Run(ctx context.Context, _ trigger.PullRequest, _ prompt.File, emit func(string)) error {
	for _, line := range r.lines {
		emit(line)
	}
	select {
	case <-r.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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

func TestModelDisplaysTasksErrorsAndPrettyLogs(t *testing.T) {
	t.Parallel()

	sink := newLogSink()
	logger := newLogger(sink, colorprofile.NoTTY)
	m := newModel(modelConfig{
		logger:      logger,
		waitLog:     waitForLog(t.Context(), sink.lines),
		loadPRs:     nil,
		enqueuePRs:  nil,
		modelLabel:  "2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra",
		repoCount:   1,
		maxConcur:   2,
		taskTimeout: 30 * time.Second,
	})

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m, ok := updated.(model)
	if !ok {
		t.Fatalf("expected model, got %T", updated)
	}

	// Produce real loop events for a failing task.
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 17)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}

	events := make(chan loop.Event, 8)
	l, err := loop.New(&singlePollSource{pr: pr, sent: false}, staticErrRunner{model: "claude-opus-5-5", err: errSampleCommand}, loop.Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		OnEvent: func(ev loop.Event) {
			events <- ev
		},
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = l.Run(ctx)
	}()

	// Feed Pending, Running, and Error task events into the model.
	for range 4 {
		ev := <-events
		updated, _ = m.Update(ev)
		m, ok = updated.(model)
		if !ok {
			t.Fatalf("expected model, got %T", updated)
		}
	}
	cancel()
	<-done

	// Also deliver a transient poll error, then drain emitted log lines.
	updated, _ = m.Update(loop.PollFailedEvent{Err: errSamplePoll})
	m, ok = updated.(model)
	if !ok {
		t.Fatalf("expected model, got %T", updated)
	}

	for len(sink.lines) > 0 {
		msg := m.Init()()
		updated, _ = m.Update(msg)
		m, ok = updated.(model)
		if !ok {
			t.Fatalf("expected model, got %T", updated)
		}
	}

	view := m.View()
	if !view.AltScreen {
		t.Error("expected AltScreen to be enabled")
	}
	for _, want := range []string{
		"reviewer-bot",
		"2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra",
		"acme/app#17",
		"claude-opus-5-5",
		"ERROR",
		"exit status 2: boom",
		"poll error: github api 503: unavailable (still listening)",
		"task failed",
	} {
		if !strings.Contains(view.Content, want) {
			t.Errorf("view content missing %q:\n%s", want, view.Content)
		}
	}

	// Subsequent healthy poll clears the poll error banner and logs the poll.
	updated, _ = m.Update(loop.PollSucceededEvent{Eligible: 0})
	m, ok = updated.(model)
	if !ok {
		t.Fatalf("expected model, got %T", updated)
	}
	for len(sink.lines) > 0 {
		msg := m.Init()()
		updated, _ = m.Update(msg)
		m, ok = updated.(model)
		if !ok {
			t.Fatalf("expected model, got %T", updated)
		}
	}
	afterPollView := m.View().Content
	if strings.Contains(afterPollView, "poll error:") {
		t.Errorf("expected poll error banner to clear after PollSucceededEvent")
	}
	if !strings.Contains(afterPollView, "polled github") {
		t.Errorf("expected 'polled github' log line after PollSucceededEvent:\n%s", afterPollView)
	}

	_, quitCmd := m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	if quitCmd == nil {
		t.Fatal("expected quit cmd on 'q'")
	}
	if _, isQuit := quitCmd().(tea.QuitMsg); !isQuit {
		t.Fatalf("expected tea.QuitMsg, got %T", quitCmd())
	}
}

func TestLogSinkNeverBlocksWhenFull(t *testing.T) {
	t.Parallel()

	sink := newLogSink()
	for range logBufferSize + 10 {
		if _, err := sink.Write([]byte("line\n")); err != nil {
			t.Fatalf("sink.Write() error = %v", err)
		}
	}
	if got := len(sink.lines); got != logBufferSize {
		t.Fatalf("buffered lines = %d, want %d", got, logBufferSize)
	}
}

func TestModelRendersTrailingOutputWhileRunningAndClearsOnFinish(t *testing.T) {
	t.Parallel()

	sink := newLogSink()
	logger := newLogger(sink, colorprofile.NoTTY)
	m := newModel(modelConfig{
		logger:      logger,
		waitLog:     waitForLog(t.Context(), sink.lines),
		loadPRs:     nil,
		enqueuePRs:  nil,
		modelLabel:  "2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra",
		repoCount:   1,
		maxConcur:   4,
		taskTimeout: 30 * time.Second,
	})

	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m, ok := updated.(model)
	if !ok {
		t.Fatalf("expected model, got %T", updated)
	}

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 42)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}

	release := make(chan struct{})
	events := make(chan loop.Event, 16)
	runner := streamingRunner{
		model: "gemini-4-neon-xhigh",
		lines: []string{
			"line 1",
			"line 2",
			"line 3",
			"line 4",
			"line 5",
			"line 6",
		},
		release: release,
	}

	l, err := loop.New(&singlePollSource{pr: pr, sent: false}, runner, loop.Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 1,
		TaskTimeout:    5 * time.Second,
		OnEvent: func(ev loop.Event) {
			events <- ev
		},
	})
	if err != nil {
		t.Fatalf("loop.New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = l.Run(ctx)
	}()

	// Drain until we see the trailing lines rendered while running.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-events:
			updated, _ = m.Update(ev)
			m, ok = updated.(model)
			if !ok {
				t.Fatalf("expected model, got %T", updated)
			}
			if u, isTask := ev.(loop.TaskUpdatedEvent); isTask && u.Task.Status() == loop.StatusRunning {
				if out := u.Task.Runs()[0].Output(); len(out) == loop.MaxTrailingOutputLines && out[len(out)-1] == "line 6" {
					goto checkRunning
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for running task trailing output")
		}
	}

checkRunning:
	runningView := m.View().Content
	if strings.Contains(runningView, "line 1") {
		t.Errorf("expected oldest evicted line 1 not to appear:\n%s", runningView)
	}
	for _, want := range []string{"RUNNING", "acme/app#42", "gemini-4-neon-xhigh", "line 2", "line 3", "line 4", "line 5", "line 6"} {
		if !strings.Contains(runningView, want) {
			t.Errorf("running view missing %q:\n%s", want, runningView)
		}
	}

	// Ensure repeated output updates did not log "task started" more than once.
	startedLogs := 0
	for len(sink.lines) > 0 {
		line := <-sink.lines
		if strings.Contains(line, "task started") {
			startedLogs++
		}
	}
	if startedLogs != 1 {
		t.Fatalf("logged 'task started' %d times, want 1", startedLogs)
	}

	// Finish the task and verify trailing output clears cleanly.
	close(release)
	for {
		select {
		case ev := <-events:
			updated, _ = m.Update(ev)
			m, ok = updated.(model)
			if !ok {
				t.Fatalf("expected model, got %T", updated)
			}
			if u, isTask := ev.(loop.TaskUpdatedEvent); isTask && u.Task.Status() == loop.StatusSuccess {
				goto checkFinished
			}
		case <-deadline:
			t.Fatal("timed out waiting for finished task")
		}
	}

checkFinished:
	cancel()
	<-done

	finishedView := m.View().Content
	if !strings.Contains(finishedView, "SUCCESS") {
		t.Errorf("finished view missing SUCCESS:\n%s", finishedView)
	}
	if strings.Contains(finishedView, "line 6") {
		t.Errorf("finished view still shows ephemeral trailing output:\n%s", finishedView)
	}
}

func TestModelInteractivePRPickerMultiSelectEnqueues(t *testing.T) {
	t.Parallel()

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	now := time.Now()
	makeSummary := func(num int, title string, draft bool) trigger.Summary {
		pr, prErr := trigger.NewPullRequest(repo, num)
		if prErr != nil {
			t.Fatalf("NewPullRequest: %v", prErr)
		}
		return trigger.NewSummary(pr, title, "alice", draft, now.Add(-15*time.Minute))
	}

	summaries := []trigger.Summary{
		makeSummary(103, "Add picker overlay", false),
		makeSummary(102, "WIP draft PR", true),
		makeSummary(101, "Fix timeout kill", false),
	}

	var queued []trigger.PullRequest
	sink := newLogSink()
	logger := newLogger(sink, colorprofile.NoTTY)
	m := newModel(modelConfig{
		logger: logger,
		waitLog: func() tea.Msg {
			return nil
		},
		loadPRs: func() tea.Cmd {
			return func() tea.Msg {
				return prsLoadedMsg{prs: summaries, err: nil}
			}
		},
		enqueuePRs: func(prs []trigger.PullRequest) tea.Cmd {
			return func() tea.Msg {
				queued = append(queued, prs...)
				return nil
			}
		},
		modelLabel:  "2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra",
		repoCount:   1,
		maxConcur:   2,
		taskTimeout: 30 * time.Second,
	})

	update := func(msg tea.Msg) tea.Cmd {
		u, cmd := m.Update(msg)
		var ok bool
		m, ok = u.(model)
		if !ok {
			t.Fatalf("expected model, got %T", u)
		}
		return cmd
	}

	update(tea.WindowSizeMsg{Width: 100, Height: 28})

	// Press 'p' to open picker and receive loaded PRs.
	if cmd := update(tea.KeyPressMsg{Code: 'p', Text: "p"}); cmd == nil {
		t.Fatal("expected loadPRs cmd on 'p'")
	}
	if !m.picker.open || !m.picker.loading {
		t.Fatalf("expected open+loading picker, got open=%v loading=%v", m.picker.open, m.picker.loading)
	}

	update(prsLoadedMsg{prs: summaries, err: nil})

	// Select #103 (space), move down twice to #101, select #101 (space).
	update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	update(tea.KeyPressMsg{Code: tea.KeyDown})
	update(tea.KeyPressMsg{Code: tea.KeyDown})
	update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})

	pickerView := m.View().Content
	for _, want := range []string{"Pick Pull Requests", "2 selected", "#103", "Add picker overlay", "#102", "DRAFT", "#101", "queue 2"} {
		if !strings.Contains(pickerView, want) {
			t.Errorf("picker view missing %q:\n%s", want, pickerView)
		}
	}

	// Hit enter to enqueue the 2 selected PRs and close the picker.
	cmd := update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.picker.open {
		t.Fatal("expected picker to close after enter")
	}
	if cmd == nil {
		t.Fatal("expected enqueue cmd on enter")
	}
	cmd()

	if got := m.renderModelBadge("gpt-6.3-astra"); !strings.Contains(got, "◈ gpt-6.3-astra") {
		t.Errorf("renderModelBadge(gpt-6.3-astra) = %q, want ◈ gpt-6.3-astra", got)
	}

	if len(queued) != 2 || queued[0].Number() != 103 || queued[1].Number() != 101 {
		t.Fatalf("queued = %v, want [#103 #101]", queued)
	}
}
