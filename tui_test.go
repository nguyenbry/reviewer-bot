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
		loadPRs:    func() tea.Cmd { return func() tea.Msg { return nil } },
		enqueuePRs: nil,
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

	summaries := make([]trigger.Summary, 0, pickerPRLimit)
	for _, pr := range testPRs(t, slices.Repeat([]string{long}, pickerPRLimit)...) {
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
			r.send(prsLoadedMsg{prs: summaries, err: nil})
		},
		"picker in an outage": func(r *rig) {
			r.send(loop.PollFailedEvent{Err: errSamplePoll})
			r.press("p")
			r.send(prsLoadedMsg{prs: nil, err: errSamplePoll})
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
	r.m.enqueuePRs = func(prs []trigger.PullRequest) tea.Cmd {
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

	update(prsLoadedMsg{prs: summaries, err: nil})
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
