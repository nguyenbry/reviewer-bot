package main

import (
	"context"
	"errors"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var (
	errSampleCommand = errors.New("exit status 2: boom")
	errSamplePoll    = errors.New("github api 503: unavailable")
	errLongFailure   = errors.New(strings.Repeat("a long failure ", 30))
)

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

// testAuthors open the test pull requests in turn.
var testAuthors = []string{"maya", "theo"}

func testPRs(t *testing.T, titles ...string) []trigger.PullRequest {
	t.Helper()
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	prs := make([]trigger.PullRequest, 0, len(titles))
	for i, title := range titles {
		pr, err := trigger.NewPullRequest(repo, 101+i)
		if err != nil {
			t.Fatalf("NewPullRequest: %v", err)
		}
		prs = append(prs, pr.WithTitle(title).WithAuthor(testAuthors[i%len(testAuthors)]))
	}
	return prs
}

// rig is a TUI model with a clock tests can move forward.
type rig struct {
	t     *testing.T
	m     model
	ahead *time.Duration
}

func newRig(t *testing.T, width, height int) *rig {
	t.Helper()
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	ahead := new(time.Duration)
	r := &rig{t: t, ahead: ahead, m: newModel(modelConfig{
		loadPRPage:     func(uint64, int, bool) tea.Cmd { return func() tea.Msg { return nil } },
		enqueuePRs:     nil,
		killTasks:      func([]loop.KillTarget) tea.Cmd { return func() tea.Msg { return nil } },
		answerQuestion: func(uint64, loop.Answer) tea.Cmd { return func() tea.Msg { return nil } },
		deleteTasks: func(ids []uint64) tea.Cmd {
			return func() tea.Msg { return tasksDeletedMsg{ids: ids, removed: int64(len(ids)), err: nil} }
		},
		setNotifications:     nil,
		stopDaemon:           nil,
		initialTasks:         nil,
		initialQuestions:     nil,
		initialLastPollAt:    time.Time{},
		initialLastPollErr:   nil,
		initialNotifications: notify.ModeOn,
		daemonInfo:           nil,
		prompts:              []string{"claude.md"},
		shares: []loop.Share{
			{Model: "gemini-4-neon-xhigh", Weight: 2, Total: 4},
			{Model: "claude-opus-5-5", Weight: 1, Total: 4},
			{Model: "gpt-6.3-astra", Weight: 1, Total: 4},
		},
		repos:        []trigger.Repo{repo},
		maxConcur:    3,
		taskTimeout:  30 * time.Second,
		pollInterval: 30 * time.Second,
		palette:      palettes[0],
		clock:        func() time.Time { return time.Now().Add(*ahead) },
	})}
	r.send(tea.WindowSizeMsg{Width: width, Height: height})
	// Start after the opening animation.
	r.m.startedAt = r.m.startedAt.Add(-revealTime)
	r.m.screenAt = r.m.startedAt
	return r
}

func (r *rig) send(msg tea.Msg) tea.Cmd {
	r.t.Helper()
	updated, cmd := r.m.Update(msg)
	next, ok := updated.(model)
	if !ok {
		r.t.Fatalf("expected model, got %T", updated)
	}
	r.m = next
	return cmd
}

// press types a letter key.
func (r *rig) press(key string) tea.Cmd {
	r.t.Helper()
	return r.send(tea.KeyPressMsg{Code: []rune(key)[0], Text: key})
}

func (r *rig) skip(d time.Duration) {
	*r.ahead += d
	r.send(tickMsg{})
}

// lines returns the screen without its styling.
func (r *rig) lines() []string {
	return strings.Split(ansi.Strip(r.m.View().Content), "\n")
}

// panel returns the body rows of the named panel, without its frame.
func (r *rig) panel(title string) []string {
	r.t.Helper()
	var rows []string
	inside := false
	for _, line := range r.lines() {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "╭─ "+title):
			inside = true
		case inside && strings.HasPrefix(line, "╰"):
			return rows
		case inside:
			rows = append(rows, strings.TrimRight(strings.TrimSuffix(strings.TrimPrefix(line, "│ "), "│"), " "))
		}
	}
	r.t.Fatalf("no %q panel:\n%s", title, strings.Join(r.lines(), "\n"))
	return nil
}

// play runs prs through a real loop with two prompt files and feeds its events
// to the model until ready says the tasks look right. The loop then stops, but
// the model keeps showing that moment.
func (r *rig) play(prs []trigger.PullRequest, concurrency int, runners []loop.Runner, ready func(tasks []loop.Task) bool) {
	r.t.Helper()
	dir := r.t.TempDir()
	paths := []string{filepath.Join(dir, "claude.md"), filepath.Join(dir, "claude-2.md")}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("Review PR"), 0o600); err != nil {
			r.t.Fatalf("write prompt file: %v", err)
		}
	}
	prompts, err := openPrompts(paths)
	if err != nil {
		r.t.Fatalf("openPrompts: %v", err)
	}

	events := make(chan loop.Event, 1024)
	l, err := loop.NewWithRouter(&batchSource{prs: slices.Clone(prs)}, &turnRouter{runners: runners, next: 0}, loop.Config{
		Prompts:        prompts,
		PollInterval:   time.Hour,
		MaxConcurrency: concurrency,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent:        func(ev loop.Event) { events <- ev },
	})
	if err != nil {
		r.t.Fatalf("NewWithRouter: %v", err)
	}
	ctx, cancel := context.WithCancel(r.t.Context())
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
	for len(r.m.tasks) < len(prs) || !ready(r.m.tasks) {
		select {
		case ev := <-events:
			r.send(ev)
		case <-deadline:
			r.t.Fatalf("timed out waiting for the tasks:\n%s", strings.Join(r.lines(), "\n"))
		}
	}
}

func wantRow(t *testing.T, rows []string, i int, prefix string, has ...string) {
	t.Helper()
	if i >= len(rows) {
		t.Fatalf("no row %d in:\n%s", i, strings.Join(rows, "\n"))
	}
	if !strings.HasPrefix(rows[i], prefix) {
		t.Errorf("row %d = %q, want prefix %q", i, rows[i], prefix)
	}
	for _, part := range has {
		if !strings.Contains(rows[i], part) {
			t.Errorf("row %d = %q, want %q in it", i, rows[i], part)
		}
	}
}

func TestRunningTaskNestsItsRuns(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 40)
	r.play(testPRs(t, "Retry the sync"), 1, []loop.Runner{
		staticErrRunner{model: "claude-opus-5-5", err: errSampleCommand},
		streamingRunner{model: "gpt-6.3-astra", lines: []string{"reading diff", "thinking"}, release: nil},
	}, func(tasks []loop.Task) bool {
		runs := tasks[0].Runs()
		return runs[0].Status() == loop.StatusError && len(runs[1].Output()) == 2
	})
	r.skip(glowTime) // the error settles out of static

	rows := r.panel("Reviews")
	wantRow(t, rows, 0, "", "#101  Retry the sync")
	wantRow(t, rows, 1, "  ├─ ✗ ◆ claude-opus-5-5", "claude.md", "exit status 2: boom")
	wantRow(t, rows, 2, "  ╰─ ", "◈ gpt-6.3-astra", "claude-2.md")
	wantRow(t, rows, 3, "        reading diff")
	wantRow(t, rows, 4, "        thinking")

	// Each step is noted once, however many output updates arrive.
	feed := strings.Join(r.panel("Activity"), "\n")
	for _, want := range []string{
		"#101 queued",
		"#101 started  ◆ claude.md  ·  ◈ claude-2.md",
		"✗ #101 ◆ claude-opus-5-5 claude.md  exit status 2: boom",
	} {
		if strings.Count(feed, want) != 1 {
			t.Errorf("want one %q in the activity feed:\n%s", want, feed)
		}
	}
	if title := r.m.View().WindowTitle; title != "● 1 running · reviewer-bot" {
		t.Errorf("window title = %q", title)
	}
}

func TestTasksAreGroupedByStatus(t *testing.T) {
	t.Parallel()

	// One slot: #101 passes, #102 fails one run, #103 runs and #104 waits.
	r := newRig(t, 120, 50)
	ok := staticErrRunner{model: "gemini-4-neon-xhigh", err: nil}
	r.play(testPRs(t, "First", "Second", "Third", "Fourth"), 1, []loop.Runner{
		// The router is asked for all eight runs while the PRs queue up.
		ok, ok,
		ok,
		staticErrRunner{model: "claude-opus-5-5", err: errSampleCommand},
		streamingRunner{model: "gpt-6.3-astra", lines: []string{"busy"}, release: nil},
		ok,
		ok, ok,
	}, func(tasks []loop.Task) bool {
		return len(tasks) == 4 && tasks[2].Status() == loop.StatusRunning && len(tasks[2].Runs()[0].Output()) == 1
	})
	r.skip(glowTime)

	var rows []string
	for _, row := range r.panel("Reviews") {
		if slices.ContainsFunc([]string{"First", "Second", "Third", "Fourth", "boom"}, func(s string) bool { return strings.Contains(row, s) }) {
			rows = append(rows, row)
		}
	}
	if len(rows) != 5 {
		t.Fatalf("rows = %q, want 4 tasks and 1 failure", rows)
	}
	wantRow(t, rows, 0, "", "#103  Third")
	wantRow(t, rows, 1, "◷ #104  Fourth", "queued")
	wantRow(t, rows, 2, "✗ #102  Second", "✦ ◆")
	wantRow(t, rows, 3, "  ╰─ ◆ claude-opus-5-5 claude-2.md  exit status 2: boom")
	wantRow(t, rows, 4, "✓ #101  First", "✦ ✦")
}

func TestEveryRunningTaskStaysVisibleWhenSpaceIsTight(t *testing.T) {
	t.Parallel()

	lines := []string{"line 1", "line 2", "line 3", "line 4", "line 5"}
	// Three tasks with two runs of five lines need 39 rows. The panel has 16.
	r := newRig(t, 120, 34)
	r.play(testPRs(t, "One", "Two", "Three"), 3, []loop.Runner{
		streamingRunner{model: "gpt-6.3-astra", lines: lines, release: nil},
	}, func(tasks []loop.Task) bool {
		for _, task := range tasks {
			for _, run := range task.Runs() {
				if len(run.Output()) != len(lines) {
					return false
				}
			}
		}
		return true
	})

	rows := r.panel("Reviews")
	all := strings.Join(rows, "\n")
	for want, count := range map[string]int{"#101": 1, "#102": 1, "#103": 1, "gpt-6.3-astra": 6, "line 5": 6} {
		if got := strings.Count(all, want); got != count {
			t.Errorf("%q appears %d times in %d rows, want %d:\n%s", want, got, len(rows), count, all)
		}
	}
}

func TestScreenFitsEveryTerminalSize(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("A very long title with 日本語 and 🚀 in it ", 8)
	tasks := newRig(t, 100, 30)
	tasks.play(testPRs(t, long, long, long, long), 2, []loop.Runner{
		staticErrRunner{model: "claude-opus-5-5", err: errLongFailure},
		staticErrRunner{model: "gemini-4-neon-xhigh", err: nil},
		streamingRunner{model: "gpt-6.3-astra", lines: []string{strings.Repeat("output ", 60), "short"}, release: nil},
	}, func(tasks []loop.Task) bool {
		return slices.ContainsFunc(tasks, func(t loop.Task) bool { return len(t.Runs()[0].Output()) == 2 })
	})

	summaries := make([]trigger.Summary, 0, pickerSkeletonRows)
	for _, pr := range testPRs(t, slices.Repeat([]string{long}, pickerSkeletonRows)...) {
		summaries = append(summaries, trigger.NewSummary(pr.WithTitle(long).WithAuthor("someone-with-a-long-name"), true, time.Now()))
	}
	states := map[string]func(r *rig){
		"empty":  func(*rig) {},
		"tasks":  func(r *rig) { r.m.tasks, r.m.notes = tasks.m.tasks, tasks.m.notes },
		"outage": func(r *rig) { r.send(loop.PollFailedEvent{Err: errSamplePoll}) },
		"sky":    func(r *rig) { r.press("z") },
		"sky with tasks in an outage": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.send(loop.PollFailedEvent{Err: errLongFailure})
			r.press("z")
		},
		"opening": func(r *rig) { r.m.startedAt, r.m.screenAt = r.m.now, r.m.now },
		"loading": func(r *rig) { r.press("p") },
		"picker": func(r *rig) {
			r.press("p")
			r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 2, true), err: nil})
		},
		"picker multi-prompt": func(r *rig) {
			r.m.prompts = []string{"claude.md", "claude_docs.md"}
			r.press("p")
			r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 2, true), err: nil})
			r.press("tab")
		},
		"picker loading more": func(r *rig) {
			r.press("p")
			r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 2, true), err: nil})
			r.m.picker.cursor = len(summaries) - 1
			r.send(tea.KeyPressMsg{Code: tea.KeyDown})
		},
		"picker in an outage": func(r *rig) {
			r.send(loop.PollFailedEvent{Err: errSamplePoll})
			r.press("p")
			r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.Page{}, err: errSamplePoll})
		},
		"history empty": func(r *rig) {
			r.press("d")
		},
		"history populated": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.press("d")
			r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
		},
		"history deleting": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.press("d")
			r.m.history.deleting = true
		},
		"history error": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.press("d")
			r.send(tasksDeletedMsg{ids: []uint64{1}, removed: 0, err: errLongFailure})
		},
		"kill empty": func(r *rig) {
			r.press("x")
		},
		"kill running": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.press("x")
			r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
		},
		"kill multi-run": func(r *rig) {
			r.m.prompts = []string{"claude.md", "claude_docs.md"}
			prs := testPRs(t, long)
			r.m.tasks = []loop.Task{
				loop.RestoreTask(1, prs[0], r.m.now.Add(-2*time.Minute), []loop.Run{
					loop.RestoreRun(prompt.Saved("prompts/claude.md"), "gemini-4-neon-xhigh", r.m.now.Add(-90*time.Second), time.Time{}, 10, nil),
					loop.RestoreRun(prompt.Saved("prompts/claude_docs.md"), "claude-opus-5-5", r.m.now.Add(-90*time.Second), time.Time{}, 7, nil),
				}),
			}
			r.press("x")
			r.send(tea.KeyPressMsg{Code: tea.KeyDown})
			r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
		},
		"questions empty": func(r *rig) {
			r.press("i")
		},
		"questions waiting on dashboard": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.send(loop.QuestionAskedEvent{
				Question: loop.NewQuestion(1, tasks.m.tasks[0].ID(), 0, tasks.m.tasks[0].PR(), "gemini-4-neon-xhigh", "claude.md", loop.PromptRequest{
					Kind:  loop.InteractionPermission,
					Title: "Post formal GitHub review",
					Body:  "gh api repos/acme/app/pulls/101/reviews --method POST --input /tmp/review-payload-with-a-very-long-path.json " + long,
					Options: []loop.Option{
						{ID: "allow", Label: "Allow", Description: "allow_once"},
						{ID: "deny", Label: "Deny", Description: "reject_once"},
					},
					AllowFreeText: false,
				}, r.m.now),
			})
		},
		"questions permission pane": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.send(loop.QuestionAskedEvent{
				Question: loop.NewQuestion(1, tasks.m.tasks[0].ID(), 0, tasks.m.tasks[0].PR(), "gemini-4-neon-xhigh", "claude.md", loop.PromptRequest{
					Kind:  loop.InteractionPermission,
					Title: "Post formal GitHub review",
					Body:  "gh api repos/acme/app/pulls/101/reviews --method POST --input /tmp/review-payload.json " + long,
					Options: []loop.Option{
						{ID: "allow", Label: "Allow", Description: "allow_once"},
						{ID: "deny", Label: "Deny", Description: "reject_once"},
					},
					AllowFreeText: false,
				}, r.m.now),
			})
			r.press("i")
		},
		"questions custom typing": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.send(loop.QuestionAskedEvent{
				Question: loop.NewQuestion(2, tasks.m.tasks[0].ID(), 0, tasks.m.tasks[0].PR(), "claude-opus-5-5", "claude.md", loop.PromptRequest{
					Kind:  loop.InteractionQuestion,
					Title: "Clarify review scope",
					Body:  "Should I include docs contradictions in this pass? " + long,
					Options: []loop.Option{
						{ID: "1", Label: "Yes", Description: "Check docs too"},
						{ID: "2", Label: "No", Description: "Code only"},
					},
					AllowFreeText: true,
				}, r.m.now),
			})
			r.press("i")
			r.press("c")
			r.m.inbox.input = "Only check migrations and API docs"
		},
		"quit modal": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.m.stopDaemon = func(bool) tea.Cmd { return func() tea.Msg { return daemonStoppedMsg{err: nil} } }
			r.m.daemonInfo = &daemonBannerInfo{pid: 4242, startedAt: r.m.now.Add(-5 * time.Minute), configMismatch: false}
			r.press("q")
		},
		"quit stopping": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.m.stopDaemon = func(bool) tea.Cmd { return func() tea.Msg { return daemonStoppedMsg{err: nil} } }
			r.m.daemonInfo = &daemonBannerInfo{pid: 4242, startedAt: r.m.now.Add(-5 * time.Minute), configMismatch: false}
			r.press("q")
			r.press("x")
		},
		"daemon disconnected": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.send(daemonDisconnectedMsg{reason: "stopped by another client", err: nil})
		},
		"daemon config mismatch": func(r *rig) {
			r.m.tasks = tasks.m.tasks
			r.m.daemonInfo = &daemonBannerInfo{pid: 4242, startedAt: r.m.now.Add(-5 * time.Minute), configMismatch: true}
		},
	}
	for name, enter := range states {
		for _, width := range []int{44, 60, 80, 100, 126, 160, 240} {
			for _, height := range []int{12, 16, 20, 24, 30, 44, 80} {
				r := newRig(t, width, height)
				enter(r)
				lines := r.lines()
				if len(lines) != height {
					t.Errorf("%s at %dx%d: %d lines", name, width, height, len(lines))
				}
				for i, line := range lines {
					if w := ansi.StringWidth(line); w > width {
						t.Errorf("%s at %dx%d: line %d is %d wide: %q", name, width, height, i, w, line)
					}
				}
			}
		}
	}
}

func TestFinishedTaskGlowsThenSettles(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 40)
	r.play(testPRs(t, "Done"), 1, []loop.Runner{staticErrRunner{model: "gpt-6.3-astra", err: nil}}, func(tasks []loop.Task) bool {
		return tasks[0].Status() == loop.StatusSuccess
	})

	if _, pulse := r.m.pulse(r.m.groups()); pulse < 0.5 || !r.m.isLively() {
		t.Errorf("pulse = %.2f, lively = %t right after finishing", pulse, r.m.isLively())
	}
	r.skip(glowTime)
	if _, pulse := r.m.pulse(r.m.groups()); pulse != 0 || r.m.isLively() {
		t.Errorf("pulse = %.2f, lively = %t after the glow, want it settled", pulse, r.m.isLively())
	}
	r.skip(5 * time.Minute)
	wantRow(t, r.panel("Reviews"), 0, "✓ #101  Done", "5m ago")
}

func TestTaskRowsShowWhoOpenedThem(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 40)
	long := strings.Repeat("Move the upload worker ", 8)
	r.play(testPRs(t, "Running", long, "Waiting"), 2, []loop.Runner{
		streamingRunner{model: "gpt-6.3-astra", lines: []string{"busy"}, release: nil},
	}, func(tasks []loop.Task) bool {
		return tasks[1].Status() == loop.StatusRunning && tasks[2].Status() == loop.StatusPending
	})
	r.skip(time.Second) // titles settle out of static

	panel := strings.Join(r.panel("Reviews"), "\n")
	for _, want := range []string{
		"#101  Running  ▐M▌ maya",
		"…  ▐T▌ theo", // a long title gives way to its author
		"#103  Waiting  ▐M▌ maya",
	} {
		if !strings.Contains(panel, want) {
			t.Errorf("Reviews panel has no %q:\n%s", want, panel)
		}
	}
}

func TestFinishedTaskShowsWhenItStarted(t *testing.T) {
	t.Parallel()

	done := func(tasks []loop.Task) bool { return tasks[0].Status() == loop.StatusSuccess }
	runners := []loop.Runner{staticErrRunner{model: "gpt-6.3-astra", err: nil}}

	r := newRig(t, 120, 40)
	r.play(testPRs(t, "Done"), 1, runners, done)
	r.skip(time.Hour)
	clock := r.m.tasks[0].StartedAt().Local().Format("3:04 PM")
	wantRow(t, r.panel("Reviews"), 0, "✓ #101  Done  ▐M▌ maya", clock+"  1h ago")

	// A narrow panel keeps the age and drops the clock.
	narrow := newRig(t, 70, 30)
	narrow.play(testPRs(t, "Done"), 1, runners, done)
	if row := narrow.panel("Reviews")[0]; strings.Contains(row, clock) || !strings.HasSuffix(row, "now") {
		t.Errorf("narrow row = %q, want the age without the clock", row)
	}
}

func TestGitHubChecksCountDownAndReportOutages(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 40)
	has := func(want string) bool { return strings.Contains(strings.Join(r.lines(), "\n"), want) }
	if !has("first check…") {
		t.Error("want \"first check…\" before any check")
	}

	r.send(loop.PollSucceededEvent{Eligible: 0})
	r.skip(10 * time.Second)
	if !has("next check 20s") {
		t.Errorf("want 20s left:\n%s", strings.Join(r.lines(), "\n"))
	}
	r.skip(25 * time.Second)
	if !has("checking…") {
		t.Error("want \"checking…\" once the check is due")
	}

	// A long outage shows a banner but notes the same error only once.
	for range 3 {
		r.send(loop.PollFailedEvent{Err: errSamplePoll})
	}
	if !has("poll error: github api 503: unavailable (still listening)") {
		t.Error("want the outage banner")
	}
	if got := strings.Count(strings.Join(r.panel("Activity"), "\n"), "github check failed"); got != 1 {
		t.Errorf("outage noted %d times, want 1", got)
	}
	r.send(loop.PollSucceededEvent{Eligible: 0})
	if has("poll error") || !has("github is back") {
		t.Error("want the banner gone and the recovery noted")
	}
}

func TestQuitKey(t *testing.T) {
	t.Parallel()

	for _, s := range []screen{dashboardScreen, skyScreen} {
		r := newRig(t, 100, 30)
		r.m.show(s)
		cmd := r.press("q")
		if cmd == nil {
			t.Fatalf("expected quit cmd on 'q' on screen %v", s)
		}
		if _, isQuit := cmd().(tea.QuitMsg); !isQuit {
			t.Fatalf("expected tea.QuitMsg, got %T", cmd())
		}
	}
}

func TestSkyShowsEachRunAsALanternThenAStar(t *testing.T) {
	t.Parallel()

	r := newRig(t, 130, 44)
	release := make(chan struct{})
	r.press("z")
	prs := testPRs(t, "Working")
	r.play(prs, 1, []loop.Runner{
		staticErrRunner{model: "gemini-4-neon-xhigh", err: nil},
		streamingRunner{model: "gpt-6.3-astra", lines: []string{"busy"}, release: release},
	}, func(tasks []loop.Task) bool {
		runs := tasks[0].Runs()
		return runs[0].Status() == loop.StatusSuccess && len(runs[1].Output()) == 1
	})
	r.skip(5 * time.Second)

	screen := strings.Join(r.lines(), "\n")
	if got := strings.Count(screen, "#101"); got != 1 {
		t.Errorf("%d lanterns for #101, want 1 for the run still going:\n%s", got, screen)
	}
	if !strings.Contains(screen, "1 running") || !strings.Contains(screen, "z  back") {
		t.Errorf("want the status and keys on the sky screen:\n%s", screen)
	}

	// The finished run left a star in its model's color.
	c := r.m.scene(130, 40, area{})
	stars := 0
	for _, g := range c.glyphs {
		if g.char == '✦' && g.color.r > g.color.g && g.color.b > g.color.r { // purple
			stars++
		}
	}
	before := newRig(t, 130, 44)
	before.m.startedAt = r.m.startedAt
	before.m.now = r.m.now
	for _, g := range before.m.scene(130, 40, area{}).glyphs {
		if g.char == '✦' && g.color.r > g.color.g && g.color.b > g.color.r {
			stars--
		}
	}
	if stars != 1 {
		t.Errorf("%d more purple stars than an empty sky, want 1", stars)
	}

	r.press("z")
	if r.m.screen != dashboardScreen {
		t.Error("z did not go back to the dashboard")
	}
}

func TestThemeKeyGoesThroughEveryTheme(t *testing.T) {
	t.Parallel()

	r := newRig(t, 130, 44)
	seen := map[ring]bool{r.m.colors().ring: true}
	for range len(palettes) - 1 {
		before := r.m.colors().ring
		r.press("t")
		if r.m.colors().ring != before {
			t.Fatalf("%s cut in instead of fading in", r.m.palette.name)
		}
		r.skip(themeFade)
		if got := r.m.colors().ring; got != r.m.palette.ring {
			t.Fatalf("colors = %v after the fade, want %s", got, r.m.palette.name)
		}
		seen[r.m.colors().ring] = true
	}
	if len(seen) != len(palettes) {
		t.Errorf("saw %d themes, want %d", len(seen), len(palettes))
	}
	if feed := strings.Join(r.panel("Activity"), "\n"); !strings.Contains(feed, "set THEME=moonlight to keep it") || strings.Count(feed, "THEME") != 1 {
		t.Errorf("want only how to keep the latest theme in the feed:\n%s", feed)
	}
	r.press("t")
	if r.m.palette != palettes[0] {
		t.Errorf("palette after the last = %s, want %s", r.m.palette.name, palettes[0].name)
	}
}

func TestFadesUseTheTerminalBackground(t *testing.T) {
	t.Parallel()

	r := newRig(t, 100, 30)
	r.send(tea.BackgroundColorMsg{Color: color.RGBA{R: 10, G: 12, B: 20, A: 255}})
	want := rgb{r: 10, g: 12, b: 20}
	if got := r.m.colors().night; got != want {
		t.Errorf("night = %v, want %v", got, want)
	}
	r.send(tea.BackgroundColorMsg{Color: color.White})
	if got := r.m.colors().night; got != want {
		t.Errorf("night = %v on a light terminal, want it left alone", got)
	}
}

func TestPulseShowsOutputThenHowLongItHasBeenQuiet(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 40)
	r.play(testPRs(t, "Busy"), 1, []loop.Runner{
		streamingRunner{model: "gpt-6.3-astra", lines: []string{"one", "two", "three", "four", "five"}, release: nil},
	}, func(tasks []loop.Task) bool {
		return tasks[0].Runs()[0].Printed() == 5 && tasks[0].Runs()[1].Printed() == 5
	})
	pulse := func() string { return ansi.Strip(r.m.pulseLine(r.m.tasks[0], 0)) }

	if got := pulse(); ansi.StringWidth(got) != pulseWidth || strings.Trim(got, "▁") == "" {
		t.Errorf("pulse = %q right after output, want bars %d wide", got, pulseWidth)
	}
	r.skip(quietAfter / 2)
	if got := pulse(); strings.HasSuffix(strings.TrimRight(got, "▁"), "quiet") || strings.Trim(got, "▁") == "" || !strings.HasSuffix(got, "▁▁▁") {
		t.Errorf("pulse = %q half way, want the bars moved left", got)
	}
	r.skip(quietAfter)
	if got := pulse(); ansi.StringWidth(got) != pulseWidth || !strings.HasSuffix(got, "quiet 40s") {
		t.Errorf("pulse = %q, want how long it has been quiet", got)
	}
}

func TestTerminalProgressBar(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 40)
	if bar := r.m.View().ProgressBar; bar != nil {
		t.Errorf("progress bar = %+v with nothing running", bar)
	}
	r.play(testPRs(t, "Busy"), 1, []loop.Runner{
		streamingRunner{model: "gpt-6.3-astra", lines: nil, release: nil},
	}, func(tasks []loop.Task) bool { return tasks[0].Status() == loop.StatusRunning })
	r.skip(15 * time.Second) // half of the timeout
	if bar := r.m.View().ProgressBar; bar == nil || bar.State != tea.ProgressBarDefault || bar.Value != 50 {
		t.Errorf("progress bar = %+v, want half", bar)
	}
	r.send(loop.PollFailedEvent{Err: errSamplePoll})
	if bar := r.m.View().ProgressBar; bar == nil || bar.State != tea.ProgressBarError {
		t.Errorf("progress bar = %+v in an outage, want an error", bar)
	}
}

func TestDecodeKeepsTheWidth(t *testing.T) {
	t.Parallel()

	for _, s := range []string{"", "Retry the upload", "日本語 and 🚀 in it", wordmark[0]} {
		for progress := 0.0; progress < 1; progress += 0.09 {
			if got, want := ansi.StringWidth(decode(s, progress, progress)), ansi.StringWidth(s); got != want {
				t.Errorf("decode(%q, %.2f) is %d wide, want %d", s, progress, got, want)
			}
		}
		if got := decode(s, 1, 3); got != s {
			t.Errorf("decode(%q, 1) = %q", s, got)
		}
	}
}

func TestMoonPhase(t *testing.T) {
	t.Parallel()

	// Eclipses happen only at a new or a full moon.
	for _, tc := range []struct {
		name string
		at   time.Time
		want float64
	}{
		{"solar eclipse", time.Date(2026, time.August, 12, 17, 46, 0, 0, time.UTC), 0},
		{"solar eclipse", time.Date(2024, time.April, 8, 18, 18, 0, 0, time.UTC), 0},
		{"lunar eclipse", time.Date(2025, time.March, 14, 6, 59, 0, 0, time.UTC), 0.5},
		{"lunar eclipse", time.Date(2026, time.March, 3, 11, 34, 0, 0, time.UTC), 0.5},
	} {
		off := math.Abs(moonPhase(tc.at) - tc.want)
		if off = min(off, 1-off); off > 0.03 {
			t.Errorf("%s on %s: phase %.3f, want about %.1f", tc.name, tc.at.Format(time.DateOnly), moonPhase(tc.at), tc.want)
		}
	}
}

func TestFormatTook(t *testing.T) {
	t.Parallel()

	for d, want := range map[time.Duration]string{
		-time.Second:                  "0s",
		900 * time.Millisecond:        "0s",
		42900 * time.Millisecond:      "42s",
		4*time.Minute + 2*time.Second: "4m02s",
		time.Hour + 5*time.Minute:     "1h05m",
	} {
		if got := formatTook(d); got != want {
			t.Errorf("formatTook(%v) = %q, want %q", d, got, want)
		}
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
		author := map[int]string{102: "bo"}[num]
		if author == "" {
			author = "alice"
		}
		return trigger.NewSummary(pr.WithTitle(title).WithAuthor(author), draft, now.Add(-15*time.Minute))
	}

	summaries := []trigger.Summary{
		makeSummary(103, "Add picker overlay", false),
		makeSummary(102, "WIP draft PR", true),
		makeSummary(101, "Fix timeout kill", false),
	}

	var queued []trigger.PullRequest
	r := newRig(t, 100, 28)
	r.m.enqueuePRs = func(prs []trigger.PullRequest, _ []int) tea.Cmd {
		return func() tea.Msg {
			queued = append(queued, prs...)
			return nil
		}
	}
	update := r.send

	// Press 'p' to open picker and receive loaded PRs.
	if cmd := update(tea.KeyPressMsg{Code: 'p', Text: "p"}); cmd == nil {
		t.Fatal("expected loadPRs cmd on 'p'")
	}
	if r.m.screen != pickerScreen || !r.m.picker.loading {
		t.Fatalf("expected a loading picker, got screen=%v loading=%v", r.m.screen, r.m.picker.loading)
	}

	update(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 0, false), err: nil})
	r.skip(drawInTime)

	// Select #103 (space), move down twice to #101, select #101 (space).
	update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	update(tea.KeyPressMsg{Code: tea.KeyDown})
	update(tea.KeyPressMsg{Code: tea.KeyDown})
	update(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})

	pickerView := strings.Join(r.lines(), "\n")
	badges := map[int]bool{}
	for _, row := range r.panel("Pick Pull Requests") {
		if before, _, ok := strings.Cut(row, "▐"); ok {
			badges[ansi.StringWidth(before)] = true
		}
	}
	if len(badges) != 1 {
		t.Errorf("author badges start in columns %v, want one column", badges)
	}
	for _, want := range []string{"Pick Pull Requests", "2 selected", "#103", "Add picker overlay", "#102", "DRAFT", "#101", "review 2", "▐A▌ alice", "15m"} {
		if !strings.Contains(pickerView, want) {
			t.Errorf("picker view missing %q:\n%s", want, pickerView)
		}
	}

	// Hit enter to enqueue the 2 selected PRs and close the picker.
	cmd := update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if r.m.screen != dashboardScreen {
		t.Fatal("expected picker to close after enter")
	}
	if cmd == nil {
		t.Fatal("expected enqueue cmd on enter")
	}
	cmd()

	if len(queued) != 2 || queued[0].Number() != 103 || queued[1].Number() != 101 {
		t.Fatalf("queued = %v, want [#103 #101]", queued)
	}
}

type pageFetchCall struct {
	gen      uint64
	page     int
	prefetch bool
}

func makeDescSummaries(t *testing.T, from, to int) []trigger.Summary {
	t.Helper()
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	now := time.Now()
	out := make([]trigger.Summary, 0, from-to+1)
	for num := from; num >= to; num-- {
		pr, err := trigger.NewPullRequest(repo, num)
		if err != nil {
			t.Fatalf("NewPullRequest(%d): %v", num, err)
		}
		state := trigger.PRStateOpen
		if num%3 == 0 {
			state = trigger.PRStateMerged
		}
		out = append(out, trigger.NewSummaryWithState(pr.WithTitle("PR title").WithAuthor("alice"), state, false, now.Add(-time.Hour)))
	}
	return out
}

func TestPickerOptimisticPrefetchCachesAndConsumesNextPageOnDown(t *testing.T) {
	t.Parallel()

	var calls []pageFetchCall
	r := newRig(t, 100, 28)
	r.m.loadPRPage = func(gen uint64, page int, prefetch bool) tea.Cmd {
		calls = append(calls, pageFetchCall{gen: gen, page: page, prefetch: prefetch})
		return func() tea.Msg { return nil }
	}

	r.press("p")
	if len(calls) != 1 || calls[0].page != 1 || calls[0].prefetch {
		t.Fatalf("initial fetch calls = %+v, want page 1 non-prefetch", calls)
	}
	gen := calls[0].gen

	// Load 100 PRs (#200..#101). Last 3% is indices 97, 98, 99.
	page1 := trigger.NewPage(makeDescSummaries(t, 200, 101), 2, true)
	r.send(prPageLoadedMsg{gen: gen, page: 1, prefetch: false, data: page1, err: nil})

	// Move down to index 96: not yet in the last 3% -> no prefetch.
	for range 96 {
		r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if len(calls) != 1 {
		t.Fatalf("prefetched too early at cursor %d: calls = %+v", r.m.picker.cursor, calls)
	}

	// Move up from 96 -> 95, then down -> 96 still no prefetch; down -> 97 enters last 3% -> prefetches page 2.
	r.send(tea.KeyPressMsg{Code: tea.KeyUp})
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	if len(calls) != 1 {
		t.Fatalf("unexpected prefetch at cursor %d: calls = %+v", r.m.picker.cursor, calls)
	}
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	if r.m.picker.cursor != 97 {
		t.Fatalf("cursor = %d, want 97", r.m.picker.cursor)
	}
	if len(calls) != 2 || calls[1].page != 2 || !calls[1].prefetch {
		t.Fatalf("calls = %+v, want optimistic prefetch of page 2", calls)
	}

	// Prefetch completes and is held in temporary cache until the user reaches the bottom.
	page2 := trigger.NewPage(makeDescSummaries(t, 100, 51), 0, false)
	r.send(prPageLoadedMsg{gen: gen, page: 2, prefetch: true, data: page2, err: nil})
	if len(r.m.picker.prs) != 100 || r.m.picker.cachedNext == nil {
		t.Fatalf("want page 2 cached before bottom (prs=%d, cached=%v)", len(r.m.picker.prs), r.m.picker.cachedNext != nil)
	}

	// Step down to 98, 99 (last row of page 1) — still no duplicate fetch.
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	if len(calls) != 2 {
		t.Fatalf("duplicate fetch while cached: calls = %+v", calls)
	}

	// Pressing down at the last row consumes the cached page immediately with no loading state and advances to #100.
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	if r.m.picker.loadingMore {
		t.Fatal("expected instant cache consumption without loadingMore")
	}
	if len(r.m.picker.prs) != 150 {
		t.Fatalf("len(prs) = %d, want 150", len(r.m.picker.prs))
	}
	if r.m.picker.cursor != 100 || r.m.picker.prs[r.m.picker.cursor].Number() != 100 {
		t.Fatalf("cursor = %d (PR #%d), want 100 (#100)", r.m.picker.cursor, r.m.picker.prs[r.m.picker.cursor].Number())
	}
	if r.m.picker.cachedNext != nil || r.m.picker.hasMore {
		t.Fatalf("expected cache drained and hasMore=false, got cached=%v hasMore=%v", r.m.picker.cachedNext != nil, r.m.picker.hasMore)
	}
}

func TestPickerUpwardMovementDoesNotTriggerPrefetch(t *testing.T) {
	t.Parallel()

	var calls []pageFetchCall
	r := newRig(t, 100, 28)
	r.m.loadPRPage = func(gen uint64, page int, prefetch bool) tea.Cmd {
		calls = append(calls, pageFetchCall{gen: gen, page: page, prefetch: prefetch})
		return func() tea.Msg { return nil }
	}

	r.press("p")
	gen := calls[0].gen
	page1 := trigger.NewPage(makeDescSummaries(t, 100, 1), 2, true)
	r.send(prPageLoadedMsg{gen: gen, page: 1, prefetch: false, data: page1, err: nil})

	// Place cursor at bottom row directly and move UP inside the last 3%: no prefetch should fire.
	r.m.picker.cursor = 99
	r.send(tea.KeyPressMsg{Code: tea.KeyUp})
	r.send(tea.KeyPressMsg{Code: tea.KeyUp})
	if len(calls) != 1 {
		t.Fatalf("upward movement inside tail triggered prefetch: calls = %+v", calls)
	}
}

func TestPickerAtBottomShowsLoadingUpgradesInflightPrefetchAndRetriesOnError(t *testing.T) {
	t.Parallel()

	var calls []pageFetchCall
	r := newRig(t, 100, 28)
	r.m.loadPRPage = func(gen uint64, page int, prefetch bool) tea.Cmd {
		calls = append(calls, pageFetchCall{gen: gen, page: page, prefetch: prefetch})
		return func() tea.Msg { return nil }
	}

	r.press("p")
	gen := calls[0].gen
	// Small 5-item page: prefetchMinTailRows = 2 triggers prefetch at index 3.
	page1 := trigger.NewPage(makeDescSummaries(t, 10, 6), 2, true)
	r.send(prPageLoadedMsg{gen: gen, page: 1, prefetch: false, data: page1, err: nil})

	// Move down to index 3 (triggers prefetch of page 2), then 4 (last row), then down again while prefetch is still in flight.
	for range 5 {
		r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if len(calls) != 2 {
		t.Fatalf("expected in-flight prefetch upgrade without duplicate API call, got calls = %+v", calls)
	}
	if !r.m.picker.loadingMore || !r.m.isLively() {
		t.Fatalf("expected visible loadingMore state and lively spinner, got loadingMore=%v lively=%v", r.m.picker.loadingMore, r.m.isLively())
	}
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "Loading more pull requests…") {
		t.Errorf("expected inline loading indicator at bottom:\n%s", view)
	}

	// If that upgraded prefetch fails, show retry hint and retry explicitly on next down press.
	r.send(prPageLoadedMsg{gen: gen, page: 2, prefetch: true, data: trigger.Page{}, err: errSamplePoll})
	if r.m.picker.loadingMore || r.m.picker.moreErr == nil {
		t.Fatalf("expected moreErr after failure, got loadingMore=%v moreErr=%v", r.m.picker.loadingMore, r.m.picker.moreErr)
	}
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "↓ to retry") {
		t.Errorf("expected retry hint after pagination failure:\n%s", view)
	}

	// Press down again -> fires explicit page 2 request.
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	if len(calls) != 3 || calls[2].page != 2 || calls[2].prefetch {
		t.Fatalf("retry calls = %+v, want explicit page 2", calls)
	}

	// Deliver page 2 and verify cursor advances onto the first new row (#5) and MERGED badge renders.
	page2 := trigger.NewPage(makeDescSummaries(t, 5, 1), 0, false)
	r.send(prPageLoadedMsg{gen: gen, page: 2, prefetch: false, data: page2, err: nil})
	if r.m.picker.loadingMore || r.m.picker.moreErr != nil {
		t.Fatalf("expected clean state after retry, got loadingMore=%v moreErr=%v", r.m.picker.loadingMore, r.m.picker.moreErr)
	}
	if len(r.m.picker.prs) != 10 || r.m.picker.cursor != 5 || r.m.picker.prs[5].Number() != 5 {
		t.Fatalf("after page 2: len=%d cursor=%d num=%d", len(r.m.picker.prs), r.m.picker.cursor, r.m.picker.prs[r.m.picker.cursor].Number())
	}
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "MERGED") {
		t.Errorf("expected MERGED badge in picker view:\n%s", view)
	}

	// Pressing r invalidates the old generation so stale responses are dropped.
	r.press("r")
	staleGen := gen
	r.send(prPageLoadedMsg{gen: staleGen, page: 1, prefetch: false, data: page1, err: nil})
	if !r.m.picker.loading {
		t.Fatal("stale response from previous generation should be ignored")
	}
}

func TestInitialTasksPopulateReviewsAndModelsOnStartup(t *testing.T) {
	t.Parallel()

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	prs := testPRs(t, "Persisted passing PR", "Persisted failing PR")
	now := time.Date(2026, time.May, 20, 16, 0, 0, 0, time.UTC)
	initial := []loop.Task{
		loop.RestoreTask(10, prs[0], now.Add(-20*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/review.md"), "gemini-4-neon-xhigh", now.Add(-19*time.Minute), now.Add(-18*time.Minute), 12, nil),
		}),
		loop.RestoreTask(11, prs[1], now.Add(-10*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/review.md"), "claude-opus-5-5", now.Add(-9*time.Minute), now.Add(-8*time.Minute), 5, errSampleCommand),
		}),
	}

	m := newModel(modelConfig{
		loadPRPage:     nil,
		enqueuePRs:     nil,
		killTasks:      func([]loop.KillTarget) tea.Cmd { return func() tea.Msg { return nil } },
		answerQuestion: func(uint64, loop.Answer) tea.Cmd { return func() tea.Msg { return nil } },
		deleteTasks: func(ids []uint64) tea.Cmd {
			return func() tea.Msg { return tasksDeletedMsg{ids: ids, removed: int64(len(ids)), err: nil} }
		},
		setNotifications:     nil,
		stopDaemon:           nil,
		initialTasks:         initial,
		initialQuestions:     nil,
		initialLastPollAt:    time.Time{},
		initialLastPollErr:   nil,
		initialNotifications: notify.ModeOn,
		daemonInfo:           nil,
		prompts:              []string{"review.md"},
		shares: []loop.Share{
			{Model: "gemini-4-neon-xhigh", Weight: 2, Total: 4},
			{Model: "claude-opus-5-5", Weight: 1, Total: 4},
			{Model: "gpt-6.3-astra", Weight: 1, Total: 4},
		},
		repos:        []trigger.Repo{repo},
		maxConcur:    3,
		taskTimeout:  30 * time.Second,
		pollInterval: 30 * time.Second,
		palette:      palettes[0],
		clock:        func() time.Time { return now },
	})
	m.startedAt = now.Add(-revealTime)
	m.screenAt = m.startedAt
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	m, ok := updated.(model)
	if !ok {
		t.Fatalf("expected model, got %T", updated)
	}

	view := ansi.Strip(m.View().Content)
	for _, want := range []string{
		"1 ok",
		"1 failed",
		"2 total",
		"✗ #102  Persisted failing PR",
		"exit status 2: boom",
		"✓ #101  Persisted passing PR",
		"1m00s",
		"✓ 1  ~1m00s",
		"✓ 0  ✗ 1",
		"d  wipe",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("restored dashboard view missing %q:\n%s", want, view)
		}
	}
}

func TestHistoryPaneMultiSelectAndWipeRows(t *testing.T) {
	t.Parallel()

	prs := testPRs(t, "Oldest", "Middle", "Newest")
	now := time.Now()
	saved := []loop.Task{
		loop.RestoreTask(1, prs[0], now.Add(-30*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/a.md"), "gemini-4-neon-xhigh", now.Add(-30*time.Minute), now.Add(-29*time.Minute), 4, nil),
		}),
		loop.RestoreTask(2, prs[1], now.Add(-20*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/a.md"), "claude-opus-5-5", now.Add(-20*time.Minute), now.Add(-19*time.Minute), 6, errSampleCommand),
		}),
		loop.RestoreTask(3, prs[2], now.Add(-10*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/a.md"), "gpt-6.3-astra", now.Add(-10*time.Minute), now.Add(-9*time.Minute), 8, nil),
		}),
	}

	r := newRig(t, 120, 34)
	for _, task := range saved {
		r.m.taskIndex[task.ID()] = len(r.m.tasks)
		r.m.tasks = append(r.m.tasks, task)
	}
	var deletedBatches [][]uint64
	r.m.deleteTasks = func(ids []uint64) tea.Cmd {
		batch := slices.Clone(ids)
		deletedBatches = append(deletedBatches, batch)
		return func() tea.Msg {
			return tasksDeletedMsg{ids: batch, removed: int64(len(batch)), err: nil}
		}
	}

	// Open wipe pane ('d'): rows appear newest-first (#103, #102, #101).
	r.press("d")
	r.skip(drawInTime)
	if r.m.screen != historyScreen {
		t.Fatalf("screen = %v, want historyScreen", r.m.screen)
	}
	paneView := strings.Join(r.lines(), "\n")
	for _, want := range []string{"Wipe Review History", "0 selected · 3 saved", "#103", "Newest", "#102", "#101", "delete this one"} {
		if !strings.Contains(paneView, want) {
			t.Errorf("history pane missing %q:\n%s", want, paneView)
		}
	}

	// Select #103 (index 0), skip #102, move down to #101 (index 2) and select it.
	r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "2 selected · 3 saved") || !strings.Contains(view, "delete 2") {
		t.Errorf("expected 2 selected in wipe pane:\n%s", view)
	}

	// Press enter to delete the 2 selected rows (IDs 3 and 1).
	cmd := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected deleteTasks cmd on enter")
	}
	if !r.m.history.deleting || !r.m.isLively() {
		t.Fatalf("expected deleting spinner while in flight: deleting=%v lively=%v", r.m.history.deleting, r.m.isLively())
	}
	r.send(cmd())

	if len(deletedBatches) != 1 || !slices.Equal(deletedBatches[0], []uint64{3, 1}) {
		t.Fatalf("deleted batches = %v, want [[3 1]]", deletedBatches)
	}
	if len(r.m.tasks) != 1 || r.m.tasks[0].ID() != 2 {
		t.Fatalf("remaining tasks = %+v, want only ID 2", r.m.tasks)
	}

	// Deleting failure keeps the remaining row and shows the error cleanly.
	r.m.deleteTasks = func(ids []uint64) tea.Cmd {
		return func() tea.Msg { return tasksDeletedMsg{ids: ids, removed: 0, err: errSamplePoll} }
	}
	failCmd := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	r.send(failCmd())
	if len(r.m.tasks) != 1 || r.m.history.err == nil {
		t.Fatalf("expected row preserved and error recorded on failed delete (tasks=%d, err=%v)", len(r.m.tasks), r.m.history.err)
	}
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "Could not delete reviews") {
		t.Errorf("expected inline delete error:\n%s", view)
	}

	// Pressing esc returns to dashboard showing only the kept task and the delete note.
	r.send(tea.KeyPressMsg{Code: tea.KeyEscape})
	if r.m.screen != dashboardScreen {
		t.Fatalf("screen = %v, want dashboardScreen after esc", r.m.screen)
	}
	dashView := strings.Join(r.lines(), "\n")
	if !strings.Contains(dashView, "#102") || strings.Contains(dashView, "#103") || strings.Contains(dashView, "#101") {
		t.Errorf("dashboard should show only kept #102 after wipe:\n%s", dashView)
	}
	if !strings.Contains(dashView, "deleted 2 reviews") {
		t.Errorf("activity feed missing delete note:\n%s", dashView)
	}
}

func TestKillPaneMultiSelectKillsSelectedRunningTasks(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 36)
	r.play(testPRs(t, "First running", "Second running", "Third running"), 3, []loop.Runner{
		streamingRunner{model: "claude-opus-5-5", lines: []string{"working"}, release: nil},
	}, func(tasks []loop.Task) bool {
		if len(tasks) != 3 {
			return false
		}
		for _, task := range tasks {
			if task.Status() != loop.StatusRunning {
				return false
			}
		}
		return true
	})

	// Let them sit quiet so the kill pane shows the quiet indicator too.
	r.skip(quietAfter + 5*time.Second)

	var killedBatches [][]loop.KillTarget
	r.m.killTasks = func(targets []loop.KillTarget) tea.Cmd {
		batch := slices.Clone(targets)
		return func() tea.Msg {
			killedBatches = append(killedBatches, batch)
			return nil
		}
	}

	// Open kill pane ('x').
	r.press("x")
	r.skip(drawInTime)
	if r.m.screen != killScreen {
		t.Fatalf("screen = %v, want killScreen", r.m.screen)
	}
	paneView := strings.Join(r.lines(), "\n")
	for _, want := range []string{"Kill Running Tasks", "0 selected · 6 running", "#101", "First running", "#102", "#103", "claude-opus-5-5", "quiet", "kill PR #101 (2 runs)"} {
		if !strings.Contains(paneView, want) {
			t.Errorf("kill pane missing %q:\n%s", want, paneView)
		}
	}

	// Select #101 whole-task header (row 0), step past #101's 2 runs and #102's header + 2 runs
	// to #103's whole-task header (row 6), and select it.
	r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	for range 6 {
		r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "4 selected · 6 running") || !strings.Contains(view, "kill 4 runs") {
		t.Errorf("expected 4 selected runs across 2 tasks in kill pane:\n%s", view)
	}

	// Press enter to kill selected targets (tasks[0] and tasks[2]) and return to dashboard.
	cmd := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if r.m.screen != dashboardScreen {
		t.Fatalf("screen = %v, want dashboardScreen after enter", r.m.screen)
	}
	if cmd == nil {
		t.Fatal("expected killTasks cmd on enter")
	}
	cmd()

	wantTargets := []loop.KillTarget{loop.KillTask(r.m.tasks[0].ID()), loop.KillTask(r.m.tasks[2].ID())}
	if len(killedBatches) != 1 || !slices.Equal(killedBatches[0], wantTargets) {
		t.Fatalf("killed batches = %v, want [%v]", killedBatches, wantTargets)
	}
	r.skip(drawInTime)
	if feed := strings.Join(r.panel("Activity"), "\n"); !strings.Contains(feed, "killing 2 running tasks") {
		t.Errorf("activity feed missing kill note:\n%s", feed)
	}

	// Opening again and pressing enter with nothing checked kills just the highlighted task (#101).
	r.press("x")
	singleCmd := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if singleCmd == nil {
		t.Fatal("expected killTasks cmd for highlighted task")
	}
	singleCmd()
	if len(killedBatches) != 2 || !slices.Equal(killedBatches[1], []loop.KillTarget{loop.KillTask(r.m.tasks[0].ID())}) {
		t.Fatalf("single kill batch = %v, want [KillTask(%d)]", killedBatches[1], r.m.tasks[0].ID())
	}
}

func TestQuestionInboxShowsBannerAndSubmitsPermissionAndCustomAnswers(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 36)
	prs := testPRs(t, "Fix cache credentials", "Refactor auth")

	type delivered struct {
		id  uint64
		ans loop.Answer
	}
	var sent []delivered
	r.m.answerQuestion = func(id uint64, ans loop.Answer) tea.Cmd {
		return func() tea.Msg {
			sent = append(sent, delivered{id: id, ans: ans})
			return nil
		}
	}

	r.send(loop.QuestionAskedEvent{
		Question: loop.NewQuestion(10, 1, 0, prs[0], "gemini-4-neon-xhigh", "claude.md", loop.PromptRequest{
			Kind:  loop.InteractionPermission,
			Title: "Post formal GitHub review",
			Body:  "gh api repos/acme/app/pulls/101/reviews --method POST",
			Options: []loop.Option{
				{ID: "allow", Label: "Allow", Description: "allow_once"},
				{ID: "deny", Label: "Deny", Description: "reject_once"},
			},
			AllowFreeText: false,
		}, r.m.now),
	})
	r.send(loop.QuestionAskedEvent{
		Question: loop.NewQuestion(11, 2, 0, prs[1], "claude-opus-5-5", "claude.md", loop.PromptRequest{
			Kind:  loop.InteractionQuestion,
			Title: "Choose review mode",
			Body:  "Should I also check migration scripts?",
			Options: []loop.Option{
				{ID: "1", Label: "Yes", Description: ""},
				{ID: "2", Label: "No", Description: ""},
			},
			AllowFreeText: true,
		}, r.m.now),
	})

	// Dashboard surfaces waiting chip, banner, footer badge, and window title.
	dash := strings.Join(r.lines(), "\n")
	for _, want := range []string{"? 2 waiting", "2 bots waiting — #101 · Post formal GitHub review", "answer (2)"} {
		if !strings.Contains(dash, want) {
			t.Errorf("dashboard missing %q:\n%s", want, dash)
		}
	}
	if title := r.m.View().WindowTitle; title != "? 2 waiting · reviewer-bot" {
		t.Errorf("window title = %q, want waiting title", title)
	}

	// Press 'i' to open Bot Questions inbox.
	r.press("i")
	r.skip(drawInTime)
	if r.m.screen != questionScreen {
		t.Fatalf("screen = %v, want questionScreen", r.m.screen)
	}
	inbox := strings.Join(r.lines(), "\n")
	for _, want := range []string{"Bot Questions", "1 of 2 waiting", "PERMISSION", "gh api repos/acme/app/pulls/101/reviews --method POST", "[1] Allow", "[2] Deny"} {
		if !strings.Contains(inbox, want) {
			t.Errorf("question inbox missing %q:\n%s", want, inbox)
		}
	}

	// Press 'y' to quick-approve the permission request -> advances straight to question #11.
	cmd1 := r.press("y")
	if cmd1 == nil {
		t.Fatal("expected answerQuestion cmd on 'y'")
	}
	cmd1()
	if r.m.screen != questionScreen || len(r.m.questions) != 1 || r.m.questions[0].ID() != 11 {
		t.Fatalf("after first answer: screen=%v remaining=%d", r.m.screen, len(r.m.questions))
	}

	// Press 'c' to type a custom free-text reply, type "Only SQL", hit enter -> returns to dashboard.
	r.press("c")
	for _, ch := range "Only SQL" {
		r.send(tea.KeyPressMsg{Code: ch, Text: string(ch)})
	}
	cmd2 := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd2 == nil {
		t.Fatal("expected answerQuestion cmd on custom enter")
	}
	cmd2()
	if r.m.screen != dashboardScreen || len(r.m.questions) != 0 {
		t.Fatalf("after answering all questions: screen=%v remaining=%d", r.m.screen, len(r.m.questions))
	}

	if len(sent) != 2 || sent[0].id != 10 || sent[0].ans.OptionID != "allow" || sent[1].id != 11 || sent[1].ans.Text != "Only SQL" {
		t.Fatalf("delivered answers = %+v, want [10:allow, 11:Only SQL]", sent)
	}
}

func TestQuitModalDetachesOrStopsDaemonCleanly(t *testing.T) {
	t.Parallel()

	r := newRig(t, 100, 30)
	stopCalled := 0
	stopKillArg := false
	r.m.stopDaemon = func(killRunning bool) tea.Cmd {
		stopCalled++
		stopKillArg = killRunning
		return func() tea.Msg { return daemonStoppedMsg{err: nil} }
	}
	r.m.daemonInfo = &daemonBannerInfo{pid: 9876, startedAt: r.m.now.Add(-2 * time.Minute), configMismatch: false}

	// Pressing q opens quitScreen rather than immediately exiting.
	cmd := r.press("q")
	if cmd != nil || r.m.screen != quitScreen {
		t.Fatalf("after q: screen=%v cmd=%v, want quitScreen and nil cmd", r.m.screen, cmd)
	}
	r.skip(drawInTime)
	view := strings.Join(r.lines(), "\n")
	for _, want := range []string{"Leave reviewer-bot", "Detach TUI", "Stop daemon"} {
		if !strings.Contains(view, want) {
			t.Errorf("quit modal missing %q:\n%s", want, view)
		}
	}

	// Esc cancels back to dashboard.
	r.send(tea.KeyPressMsg{Code: tea.KeyEscape})
	if r.m.screen != dashboardScreen {
		t.Fatalf("after esc: screen=%v, want dashboardScreen", r.m.screen)
	}

	// Re-open and press 'd' -> detaches immediately without calling stopDaemon.
	r.press("q")
	detachCmd := r.press("d")
	if detachCmd == nil {
		t.Fatal("expected tea.Quit cmd on 'd'")
	}
	if _, ok := detachCmd().(tea.QuitMsg); !ok {
		t.Fatalf("detach cmd did not emit tea.QuitMsg")
	}
	if stopCalled != 0 {
		t.Fatalf("stopDaemon called %d times on detach, want 0", stopCalled)
	}

	// Re-open and press 'x' -> invokes stopDaemon(true), enters stopping state, quits on daemonStoppedMsg.
	r.m.screen = dashboardScreen
	r.press("q")
	stopCmd := r.press("x")
	if stopCmd == nil || !r.m.quit.stopping || stopCalled != 1 || !stopKillArg {
		t.Fatalf("after x: stopping=%v stopCalled=%d killArg=%v", r.m.quit.stopping, stopCalled, stopKillArg)
	}
	quitCmd := r.send(stopCmd())
	if quitCmd == nil {
		t.Fatal("expected tea.Quit after daemonStoppedMsg{err: nil}")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("daemonStoppedMsg did not emit tea.QuitMsg")
	}
}

func TestRemoteTasksDeletedAndDisconnectBanner(t *testing.T) {
	t.Parallel()

	r := newRig(t, 100, 30)
	prs := testPRs(t, "First PR", "Second PR")
	r.m.tasks = []loop.Task{
		loop.RestoreTask(1, prs[0], r.m.now.Add(-5*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("p.md"), "claude-opus-5-5", r.m.now.Add(-4*time.Minute), r.m.now.Add(-3*time.Minute), 4, nil),
		}),
		loop.RestoreTask(2, prs[1], r.m.now.Add(-2*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("p.md"), "gemini-4-neon-xhigh", r.m.now.Add(-2*time.Minute), r.m.now.Add(-time.Minute), 4, nil),
		}),
	}
	r.m.taskIndex = map[uint64]int{1: 0, 2: 1}

	r.send(remoteTasksDeletedMsg{ids: []uint64{1}})
	if len(r.m.tasks) != 1 || r.m.tasks[0].ID() != 2 {
		t.Fatalf("tasks after remote delete = %+v, want only task 2", r.m.tasks)
	}

	r.send(daemonDisconnectedMsg{reason: "stopped by another client", err: nil})
	if r.m.daemonErr == nil {
		t.Fatal("expected daemonErr to be set on disconnect")
	}
	view := strings.Join(r.lines(), "\n")
	if !strings.Contains(view, "daemon disconnected") || !strings.Contains(view, "stopped by another client") {
		t.Errorf("dashboard missing disconnect banner:\n%s", view)
	}
}

func TestKillPaneKillsSingleRunOrWholeTaskForMultiPromptPR(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 32)
	r.m.prompts = []string{"claude.md", "claude_docs.md"}
	prs := testPRs(t, "Dual prompt PR", "Partially finished PR")
	r.m.tasks = []loop.Task{
		loop.RestoreTask(10, prs[0], r.m.now.Add(-2*time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/claude.md"), "gemini-4-neon-xhigh", r.m.now.Add(-90*time.Second), time.Time{}, 12, nil),
			loop.RestoreRun(prompt.Saved("prompts/claude_docs.md"), "claude-opus-5-5", r.m.now.Add(-90*time.Second), time.Time{}, 8, nil),
		}),
		loop.RestoreTask(11, prs[1], r.m.now.Add(-time.Minute), []loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/claude.md"), "gpt-6.3-astra", r.m.now.Add(-50*time.Second), r.m.now.Add(-10*time.Second), 9, nil),
			loop.RestoreRun(prompt.Saved("prompts/claude_docs.md"), "claude-opus-5-5", r.m.now.Add(-50*time.Second), time.Time{}, 4, nil),
		}),
	}
	r.m.taskIndex = map[uint64]int{10: 0, 11: 1}

	var batches [][]loop.KillTarget
	r.m.killTasks = func(targets []loop.KillTarget) tea.Cmd {
		b := slices.Clone(targets)
		return func() tea.Msg {
			batches = append(batches, b)
			return nil
		}
	}

	// Open kill pane: cursor starts on PR #101 whole-task header.
	r.press("x")
	r.skip(drawInTime)
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "kill PR #101 (2 runs)") {
		t.Fatalf("expected whole-task kill hint on header:\n%s", view)
	}

	// Move down twice onto run 1 (claude_docs.md) of PR #101 and hit enter -> kills ONLY run 1.
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	r.send(tea.KeyPressMsg{Code: tea.KeyDown})
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "kill claude_docs.md") {
		t.Fatalf("expected single-run kill hint:\n%s", view)
	}
	cmd1 := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd1 == nil {
		t.Fatal("expected killTasks cmd for single run")
	}
	cmd1()
	if len(batches) != 1 || !slices.Equal(batches[0], []loop.KillTarget{loop.KillRun(10, 1)}) {
		t.Fatalf("single-run kill batch = %+v, want [KillRun(10, 1)]", batches)
	}
	r.skip(drawInTime)
	if feed := strings.Join(r.panel("Activity"), "\n"); !strings.Contains(feed, "(claude_docs.md)") {
		t.Errorf("activity feed missing prompt name for single-run kill:\n%s", feed)
	}

	// Re-open, select ONLY run 0 of PR #101 -> header shows partial selection '◐';
	// then also select run 1 of PR #102 (cursor must skip PR #102's finished run 0).
	r.press("x")
	r.send(tea.KeyPressMsg{Code: tea.KeyDown}) // PR #101 run 0
	r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "◐") {
		t.Errorf("expected partial selection glyph ◐ on PR #101 header:\n%s", view)
	}
	r.send(tea.KeyPressMsg{Code: tea.KeyDown}) // PR #101 run 1
	r.send(tea.KeyPressMsg{Code: tea.KeyDown}) // PR #102 header
	r.send(tea.KeyPressMsg{Code: tea.KeyDown}) // skips finished run 0 -> lands on PR #102 run 1
	r.send(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	cmd2 := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd2 == nil {
		t.Fatal("expected killTasks cmd for multi-run selection")
	}
	cmd2()
	wantSecond := []loop.KillTarget{loop.KillRun(10, 0), loop.KillTask(11)}
	if len(batches) != 2 || !slices.Equal(batches[1], wantSecond) {
		t.Fatalf("second kill batch = %+v, want %+v", batches[1], wantSecond)
	}
}

func TestPickerPromptSelectionCyclesAndTogglesBeforeEnqueue(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 28)
	r.m.prompts = []string{"claude.md", "claude_docs.md"}
	prs := testPRs(t, "First PR", "Second PR")
	summaries := []trigger.Summary{
		trigger.NewSummary(prs[0], false, r.m.now.Add(-5*time.Minute)),
		trigger.NewSummary(prs[1], false, r.m.now.Add(-10*time.Minute)),
	}

	type call struct {
		prs     []trigger.PullRequest
		prompts []int
	}
	var calls []call
	r.m.enqueuePRs = func(batch []trigger.PullRequest, promptIndices []int) tea.Cmd {
		c := call{prs: slices.Clone(batch), prompts: slices.Clone(promptIndices)}
		return func() tea.Msg {
			calls = append(calls, c)
			return nil
		}
	}

	// Open picker -> defaults to both prompts enabled (nil indices).
	r.press("p")
	r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 0, false), err: nil})
	r.skip(drawInTime)
	view := strings.Join(r.lines(), "\n")
	for _, want := range []string{"Prompts", "[1]", "claude.md", "[2]", "claude_docs.md", "prompts"} {
		if !strings.Contains(view, want) {
			t.Errorf("multi-prompt picker missing %q:\n%s", want, view)
		}
	}

	// Tab once -> prompt 0 only (claude.md); press enter -> enqueues with [0].
	r.press("tab")
	if v := strings.Join(r.lines(), "\n"); !strings.Contains(v, "review this one (claude.md)") {
		t.Errorf("expected footer to show (claude.md):\n%s", v)
	}
	cmd1 := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd1 == nil {
		t.Fatal("expected enqueuePRs cmd on first enter")
	}
	cmd1()
	if len(calls) != 1 || !slices.Equal(calls[0].prompts, []int{0}) {
		t.Fatalf("first enqueue = %+v, want prompts=[0]", calls)
	}

	// Re-open -> press '1' to toggle off prompt 0 (leaving only prompt 1);
	// pressing '2' must NOT uncheck the sole remaining prompt!
	r.press("p")
	r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 0, false), err: nil})
	r.press("1")
	r.press("2") // ignored so at least one prompt stays selected
	cmd2 := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd2 == nil {
		t.Fatal("expected enqueuePRs cmd on second enter")
	}
	cmd2()
	if len(calls) != 2 || !slices.Equal(calls[1].prompts, []int{1}) {
		t.Fatalf("second enqueue = %+v, want prompts=[1]", calls)
	}

	// Re-open -> leave default (both prompts) and hit enter -> nil promptIndices (all prompts).
	r.press("p")
	r.send(prPageLoadedMsg{gen: r.m.picker.gen, page: 1, prefetch: false, data: trigger.NewPage(summaries, 0, false), err: nil})
	cmd3 := r.send(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd3 == nil {
		t.Fatal("expected enqueuePRs cmd on third enter")
	}
	cmd3()
	if len(calls) != 3 || calls[2].prompts != nil {
		t.Fatalf("third enqueue = %+v, want nil (all prompts)", calls[2])
	}
}

func TestNotificationToggleCyclesModesAndSyncs(t *testing.T) {
	t.Parallel()

	r := newRig(t, 120, 30)
	var sent []notify.Mode
	r.m.setNotifications = func(mode notify.Mode) tea.Cmd {
		return func() tea.Msg {
			sent = append(sent, mode)
			return nil
		}
	}

	if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, "alerts") {
		t.Fatalf("footer missing alerts hint:\n%s", view)
	}

	// m -> silent -> off -> on
	for _, want := range []struct {
		mode  notify.Mode
		label string
	}{
		{notify.ModeSilent, "silent"},
		{notify.ModeOff, "muted"},
		{notify.ModeOn, "alerts"},
	} {
		cmd := r.press("m")
		if cmd == nil {
			t.Fatalf("expected setNotifications cmd for %v", want.mode)
		}
		cmd()
		if r.m.notifications != want.mode {
			t.Fatalf("notifications = %v, want %v", r.m.notifications, want.mode)
		}
		if view := strings.Join(r.lines(), "\n"); !strings.Contains(view, want.label) {
			t.Errorf("footer missing %q after toggling to %v:\n%s", want.label, want.mode, view)
		}
	}
	if !slices.Equal(sent, []notify.Mode{notify.ModeSilent, notify.ModeOff, notify.ModeOn}) {
		t.Fatalf("sent notification modes = %v, want [silent off on]", sent)
	}

	// Remote broadcast updates local state.
	r.send(notificationsChangedMsg{mode: notify.ModeOff})
	if r.m.notifications != notify.ModeOff {
		t.Fatalf("after broadcast: notifications = %v, want off", r.m.notifications)
	}
}
