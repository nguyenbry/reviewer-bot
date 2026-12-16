package main

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	// liveFrame is the redraw interval while something is moving on purpose:
	// a running review, a fading glow, or the opening reveal. idleFrame is
	// enough for the background wave and the countdown.
	liveFrame = 80 * time.Millisecond
	idleFrame = 200 * time.Millisecond

	// glowTime is how long a finished run or task stays lit.
	glowTime = 2 * time.Second
	// revealTime is how long the header takes to light up at startup.
	revealTime = 900 * time.Millisecond
)

type tickMsg struct{}

// screen is what fills the terminal.
type screen int

const (
	dashboardScreen screen = iota
	pickerScreen
)

type modelConfig struct {
	loadPRs      func() tea.Cmd
	enqueuePRs   func(prs []trigger.PullRequest) tea.Cmd
	shares       []loop.Share
	repos        []trigger.Repo
	maxConcur    int
	taskTimeout  time.Duration
	pollInterval time.Duration
	clock        func() time.Time
}

type model struct {
	modelConfig

	tasks       []loop.Task
	taskIndex   map[uint64]int
	notes       []note
	lastPollAt  time.Time
	lastPollErr error
	screen      screen
	picker      prPicker
	startedAt   time.Time
	now         time.Time
	width       int
	height      int
}

func newModel(cfg modelConfig) model {
	now := cfg.clock()
	return model{
		modelConfig: cfg,
		tasks:       nil,
		taskIndex:   make(map[uint64]int),
		notes:       nil,
		lastPollAt:  time.Time{},
		lastPollErr: nil,
		screen:      dashboardScreen,
		picker:      newPRPicker(),
		startedAt:   now,
		now:         now,
		width:       0,
		height:      0,
	}
}

func (m model) Init() tea.Cmd { return m.tick() }

// tick schedules the next redraw. Every animation is drawn from the clock, so
// the interval sets only how smooth it looks, never how fast it moves.
func (m model) tick() tea.Cmd {
	interval := idleFrame
	if m.isLively() {
		interval = liveFrame
	}
	return tea.Tick(interval, func(time.Time) tea.Msg { return tickMsg{} })
}

func (m model) isLively() bool {
	if m.now.Sub(m.startedAt) < revealTime || (m.screen == pickerScreen && m.picker.loading) {
		return true
	}
	for _, t := range m.tasks {
		if t.Status() == loop.StatusRunning || m.glow(t.FinishedAt()) > 0 {
			return true
		}
	}
	return false
}

// glow fades from 1 to 0 over the glowTime after at. It is 0 for a zero time.
func (m model) glow(at time.Time) float64 {
	age := m.now.Sub(at)
	if at.IsZero() || age < 0 || age >= glowTime {
		return 0
	}
	return 1 - float64(age)/float64(glowTime)
}

// seconds is the clock every animation runs on.
func (m model) seconds() float64 { return m.now.Sub(m.startedAt).Seconds() }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m.now = m.clock()
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case tickMsg:
		return m, m.tick()

	case prsLoadedMsg:
		m.picker.finishLoading(msg.prs, msg.err)
		if msg.err != nil {
			m.warn("could not list pull requests", msg.err)
		}
		return m, nil

	case loop.TaskUpdatedEvent:
		m.recordTask(msg.Task)
		return m, nil

	case loop.TaskSkippedEvent:
		m.warn(m.prRef(msg.PR, slate200)+tint(slate400, " is already in line, skipped"), nil)
		return m, nil

	case loop.PollFailedEvent:
		// GitHub outages repeat the same error, so note it only when it changes.
		if m.lastPollErr == nil || m.lastPollErr.Error() != msg.Err.Error() {
			m.warn("github check failed", msg.Err)
		}
		m.lastPollAt = m.now
		m.lastPollErr = msg.Err
		return m, nil

	case loop.PollSucceededEvent:
		if m.lastPollErr != nil {
			m.note("●", emerald, tint(slate200, "github is back"))
		}
		m.lastPollAt = m.now
		m.lastPollErr = nil
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		return m, tea.Quit
	}
	if m.screen == pickerScreen {
		return m.handlePickerKey(key)
	}

	switch key {
	case "q":
		return m, tea.Quit
	case "p":
		return m.openPicker()
	}
	return m, nil
}

func (m model) openPicker() (tea.Model, tea.Cmd) {
	if m.loadPRs == nil {
		return m, nil
	}
	m.screen = pickerScreen
	m.picker.startLoading()
	return m, m.loadPRs()
}

func (m model) handlePickerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc", "q":
		m.picker.reset()
		m.screen = dashboardScreen
		return m, nil
	case "up", "k":
		m.picker.move(-1)
		return m, nil
	case "down", "j":
		m.picker.move(1)
		return m, nil
	case " ", "space":
		m.picker.toggleCurrent()
		return m, nil
	case "a":
		m.picker.toggleAll()
		return m, nil
	case "r":
		if m.picker.loading || m.loadPRs == nil {
			return m, nil
		}
		return m.openPicker()
	case "enter":
		if m.picker.loading {
			return m, nil
		}
		chosen := m.picker.chosenPRs()
		m.picker.reset()
		m.screen = dashboardScreen
		if len(chosen) == 0 || m.enqueuePRs == nil {
			return m, nil
		}
		return m, m.enqueuePRs(chosen)
	}
	return m, nil
}

func (m *model) recordTask(t loop.Task) {
	var before loop.Task
	if idx, ok := m.taskIndex[t.ID()]; ok {
		before = m.tasks[idx]
		m.tasks[idx] = t
	} else {
		m.taskIndex[t.ID()] = len(m.tasks)
		m.tasks = append(m.tasks, t)
	}
	m.noteChanges(before, t)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
