package main

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	// liveFrame is the redraw interval while something is moving on purpose:
	// a running review, a firework, or a screen drawing itself in. idleFrame is
	// enough for the background sky and the countdown.
	liveFrame = 80 * time.Millisecond
	idleFrame = 200 * time.Millisecond

	// glowTime is how long a finished run or task stays lit.
	glowTime = 2 * time.Second
	// revealTime is how long the logo takes to appear at startup, and
	// drawInTime how long a screen takes to draw its frames.
	revealTime = 1100 * time.Millisecond
	drawInTime = 600 * time.Millisecond
	// themeFade is how long one theme takes to turn into the next.
	themeFade = 900 * time.Millisecond
)

type tickMsg struct{}

// screen is what fills the terminal.
type screen int

const (
	dashboardScreen screen = iota
	pickerScreen
	skyScreen
)

type modelConfig struct {
	loadPRs      func() tea.Cmd
	enqueuePRs   func(prs []trigger.PullRequest) tea.Cmd
	shares       []loop.Share
	repos        []trigger.Repo
	maxConcur    int
	taskTimeout  time.Duration
	pollInterval time.Duration
	palette      palette
	clock        func() time.Time
}

type model struct {
	modelConfig

	tasks       []loop.Task
	taskIndex   map[uint64]int
	beats       map[runRef][]beat
	notes       []note
	lastPollAt  time.Time
	lastPollErr error
	screen      screen
	screenAt    time.Time // when it came up
	picker      prPicker
	lastPalette palette // the one palette is fading in from
	paletteAt   time.Time
	night       rgb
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
		beats:       make(map[runRef][]beat),
		notes:       nil,
		lastPollAt:  time.Time{},
		lastPollErr: nil,
		screen:      dashboardScreen,
		screenAt:    now,
		picker:      newPRPicker(),
		lastPalette: cfg.palette,
		paletteAt:   time.Time{},
		night:       ink,
		startedAt:   now,
		now:         now,
		width:       0,
		height:      0,
	}
}

func (m model) Init() tea.Cmd { return tea.Batch(m.tick(), tea.RequestBackgroundColor) }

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
	if m.progress(m.startedAt, revealTime) < 1 || m.progress(m.screenAt, drawInTime) < 1 ||
		m.progress(m.paletteAt, themeFade) < 1 || (m.screen == pickerScreen && m.picker.loading) {
		return true
	}
	for _, t := range m.tasks {
		// Lanterns drift slowly enough for idle frames.
		if t.Status() == loop.StatusRunning && m.screen != skyScreen {
			return true
		}
		if slices.ContainsFunc(t.Runs(), func(r loop.Run) bool { return m.glow(r.FinishedAt()) > 0 }) {
			return true
		}
	}
	// Every screen has the sky in it when nothing is running.
	_, _, falling := shootingStar(m.seconds())
	return falling
}

// progress goes from 0 to 1 over the time after at, and stays 1. It is 1 for a
// zero time.
func (m model) progress(at time.Time, over time.Duration) float64 {
	age := m.now.Sub(at)
	if at.IsZero() || age < 0 || age >= over {
		return 1
	}
	return float64(age) / float64(over)
}

// glow fades from 1 to 0 over the glowTime after at. It is 0 for a zero time.
func (m model) glow(at time.Time) float64 { return 1 - m.progress(at, glowTime) }

// colors returns what to draw this frame with. A new theme fades in.
func (m model) colors() colors {
	c := colors{ring: m.palette.ring, night: m.night}
	in := m.progress(m.paletteAt, themeFade)
	for i := range c.ring {
		c.ring[i] = m.lastPalette.ring[i].mix(c.ring[i], in)
	}
	return c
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

	case tea.BackgroundColorMsg:
		// The theme is made for dark terminals, so a light one keeps ink.
		if msg.Color != nil && msg.IsDark() {
			m.night = rgbOf(msg.Color)
		}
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
	switch m.screen {
	case pickerScreen:
		return m.handlePickerKey(key)
	case skyScreen:
		return m.handleSkyKey(key)
	case dashboardScreen:
	}

	switch key {
	case "q":
		return m, tea.Quit
	case "p":
		return m.openPicker()
	case "t":
		m.nextPalette()
	case "z":
		m.show(skyScreen)
	}
	return m, nil
}

func (m model) handleSkyKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "q":
		return m, tea.Quit
	case "t":
		m.nextPalette()
	case "z", "esc":
		m.show(dashboardScreen)
	}
	return m, nil
}

func (m *model) show(s screen) {
	m.screen = s
	m.screenAt = m.now
}

func (m *model) nextPalette() {
	m.lastPalette = palette{name: m.palette.name, ring: m.colors().ring}
	m.palette = m.palette.next()
	m.paletteAt = m.now
	// Going through the themes leaves one note, not one for each.
	const mark = "◐"
	if last := len(m.notes) - 1; last >= 0 && m.notes[last].mark == mark {
		m.notes = m.notes[:last]
	}
	m.note(mark, m.palette.ring[0], tint(slate200, m.palette.name)+tint(slate500, "  set THEME="+m.palette.name+" to keep it"))
}

func (m model) openPicker() (tea.Model, tea.Cmd) {
	if m.loadPRs == nil {
		return m, nil
	}
	if m.screen != pickerScreen {
		m.show(pickerScreen)
	}
	m.picker.startLoading()
	return m, m.loadPRs()
}

func (m model) handlePickerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc", "q":
		m.picker.reset()
		m.show(dashboardScreen)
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
		m.show(dashboardScreen)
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
	m.recordBeats(before, t)
	m.noteChanges(before, t)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
