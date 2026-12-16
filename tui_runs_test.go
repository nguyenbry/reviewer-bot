package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var ansiStyle = regexp.MustCompile("\x1b\\[[0-9;]*m")

// turnRouter hands out its runners in order, starting over after the last.
type turnRouter struct {
	runners []loop.Runner
	next    int
}

func (r *turnRouter) Select(_ trigger.PullRequest) loop.Runner {
	chosen := r.runners[r.next%len(r.runners)]
	r.next++
	return chosen
}

type batchSource struct {
	prs []trigger.PullRequest
}

func (s *batchSource) Poll(_ context.Context) ([]trigger.PullRequest, error) {
	prs := s.prs
	s.prs = nil
	return prs, nil
}

// twoPromptView runs prCount pull requests through a real loop with two prompt
// files and feeds its events to a model until ready says the tasks look right.
// It returns the visible task panel lines and every log line.
func twoPromptView(
	t *testing.T,
	height, prCount int,
	runners []loop.Runner,
	ready func(tasks []loop.Task) bool,
) (panel, logs []string) {
	t.Helper()

	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "claude.md"), filepath.Join(dir, "claude-2.md")}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("Review PR"), 0o600); err != nil {
			t.Fatalf("write prompt file: %v", err)
		}
	}
	prompts, err := openPrompts(paths)
	if err != nil {
		t.Fatalf("openPrompts: %v", err)
	}
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	prs := make([]trigger.PullRequest, 0, prCount)
	for i := range prCount {
		pr, err := trigger.NewPullRequest(repo, 100+i)
		if err != nil {
			t.Fatalf("NewPullRequest: %v", err)
		}
		prs = append(prs, pr)
	}

	sink := newLogSink()
	m := newModel(modelConfig{
		logger:      newLogger(sink, colorprofile.NoTTY),
		waitLog:     waitForLog(t.Context(), sink.lines),
		loadPRs:     nil,
		enqueuePRs:  nil,
		modelLabel:  "test",
		repoCount:   1,
		maxConcur:   prCount,
		taskTimeout: 30 * time.Second,
	})
	update := func(msg tea.Msg) {
		updated, _ := m.Update(msg)
		next, ok := updated.(model)
		if !ok {
			t.Fatalf("expected model, got %T", updated)
		}
		m = next
	}
	update(tea.WindowSizeMsg{Width: 110, Height: height})

	events := make(chan loop.Event, 256)
	l, err := loop.NewWithRouter(&batchSource{prs: prs}, &turnRouter{runners: runners, next: 0}, loop.Config{
		Prompts:        prompts,
		PollInterval:   time.Hour,
		MaxConcurrency: prCount,
		TaskTimeout:    5 * time.Second,
		OnEvent:        func(ev loop.Event) { events <- ev },
	})
	if err != nil {
		t.Fatalf("NewWithRouter: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = l.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.After(2 * time.Second)
	for len(m.tasks) < prCount || !ready(m.tasks) {
		select {
		case ev := <-events:
			update(ev)
		case <-deadline:
			t.Fatalf("timed out waiting for the tasks:\n%s", m.View().Content)
		}
	}

	for line := range strings.SplitSeq(ansiStyle.ReplaceAllString(m.View().Content, ""), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "╭─ Logs") {
			break
		}
		if body, ok := strings.CutPrefix(line, "│ "); ok {
			panel = append(panel, strings.TrimRight(strings.TrimSuffix(body, "│"), " "))
		}
	}
	for len(sink.lines) > 0 {
		logs = append(logs, <-sink.lines)
	}
	return panel, logs
}

func TestModelNestsBothRunsUnderTheirTask(t *testing.T) {
	t.Parallel()

	runners := []loop.Runner{
		staticErrRunner{model: "claude-opus-5-5", err: errSampleCommand},
		streamingRunner{model: "gpt-6.3-astra", lines: []string{"reading diff", "thinking"}, release: nil},
	}
	panel, logs := twoPromptView(t, 40, 1, runners, func(tasks []loop.Task) bool {
		runs := tasks[0].Runs()
		return runs[0].Status() == loop.StatusError && len(runs[1].Output()) == 2
	})

	wantRows := []struct {
		prefix string
		has    []string
	}{
		{prefix: " ⠋ RUNNING", has: []string{"acme/app#100"}},
		{prefix: "    ├─  ✗ ERROR", has: []string{"claude.md  ", "claude-opus-5-5", "exit status 2: boom"}},
		{prefix: "    └─  ⠋ RUNNING", has: []string{"claude-2.md", "gpt-6.3-astra"}},
		{prefix: "           ├─ reading diff", has: nil},
		{prefix: "           └─ thinking", has: nil},
	}
	for i, want := range wantRows {
		if !strings.HasPrefix(panel[i], want.prefix) {
			t.Errorf("row %d = %q, want prefix %q", i, panel[i], want.prefix)
		}
		for _, part := range want.has {
			if !strings.Contains(panel[i], part) {
				t.Errorf("row %d = %q, want %q in it", i, panel[i], part)
			}
		}
	}
	// The outer row belongs to both runs, so it names no model and no error.
	if strings.Contains(panel[0], "claude-opus-5-5") || strings.Contains(panel[0], "boom") {
		t.Errorf("outer row = %q, want only the task", panel[0])
	}

	all := strings.Join(logs, "\n")
	for _, want := range []string{
		"task started id=1 pr=acme/app#100 prompt=claude.md model=claude-opus-5-5",
		"task started id=1 pr=acme/app#100 prompt=claude-2.md model=gpt-6.3-astra",
		"task failed id=1 pr=acme/app#100 prompt=claude.md model=claude-opus-5-5",
	} {
		if strings.Count(all, want) != 1 {
			t.Errorf("want one log line with %q:\n%s", want, all)
		}
	}
}

func TestModelKeepsEveryRunningTaskVisibleWhenSpaceIsTight(t *testing.T) {
	t.Parallel()

	const prCount = 3
	lines := []string{"line 1", "line 2", "line 3", "line 4", "line 5"}
	runners := []loop.Runner{streamingRunner{model: "gpt-6.3-astra", lines: lines, release: nil}}
	// Three tasks with two runs of five lines need 39 rows. The panel gets 20.
	panel, _ := twoPromptView(t, 39, prCount, runners, func(tasks []loop.Task) bool {
		for _, task := range tasks {
			for _, run := range task.Runs() {
				if len(run.Output()) != len(lines) {
					return false
				}
			}
		}
		return true
	})

	all := strings.Join(panel, "\n")
	for i := range prCount {
		if ref := fmt.Sprintf("acme/app#%d", 100+i); !strings.Contains(all, ref) {
			t.Errorf("running task %s is not visible:\n%s", ref, all)
		}
	}
	if got := strings.Count(all, "gpt-6.3-astra"); got != prCount*2 {
		t.Errorf("visible runs = %d, want %d:\n%s", got, prCount*2, all)
	}
	if got := strings.Count(all, "line 5"); got != prCount*2 {
		t.Errorf("runs showing their latest line = %d, want %d:\n%s", got, prCount*2, all)
	}
}
