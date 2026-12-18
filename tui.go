package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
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

var errDaemonDisconnected = errors.New("daemon disconnected")

type tickMsg struct{}

// screen is what fills the terminal.
type screen int

const (
	dashboardScreen screen = iota
	pickerScreen
	killScreen
	questionScreen
	historyScreen
	quitScreen
	skyScreen
)

type notificationsChangedMsg struct {
	mode notify.Mode
}

type modelConfig struct {
	loadPRPage           func(gen uint64, page int, prefetch bool) tea.Cmd
	enqueuePRs           func(prs []trigger.PullRequest, promptIndices []int) tea.Cmd
	killTasks            func(targets []loop.KillTarget) tea.Cmd
	answerQuestion       func(id uint64, ans loop.Answer) tea.Cmd
	deleteTasks          func(ids []uint64) tea.Cmd
	setNotifications     func(mode notify.Mode) tea.Cmd
	stopDaemon           func(killRunning bool) tea.Cmd
	initialTasks         []loop.Task
	initialQuestions     []loop.Question
	initialLastPollAt    time.Time
	initialLastPollErr   error
	initialNotifications notify.Mode
	daemonInfo           *daemonBannerInfo
	prompts              []string
	shares               []loop.Share
	repos                []trigger.Repo
	maxConcur            int
	taskTimeout          time.Duration
	pollInterval         time.Duration
	palette              palette
	clock                func() time.Time
}

type model struct {
	modelConfig

	tasks         []loop.Task
	taskIndex     map[uint64]int
	questions     []loop.Question
	beats         map[runRef][]beat
	notes         []note
	lastPollAt    time.Time
	lastPollErr   error
	daemonErr     error
	notifications notify.Mode
	screen        screen
	screenAt      time.Time // when it came up
	picker        prPicker
	killer        killPane
	inbox         questionPane
	history       historyPane
	quit          quitPane
	lastPalette   palette // the one palette is fading in from
	paletteAt     time.Time
	night         rgb
	startedAt     time.Time
	now           time.Time
	width         int
	height        int
}

func newModel(cfg modelConfig) model {
	now := cfg.clock()
	tasks := slices.Clone(cfg.initialTasks)
	index := make(map[uint64]int, len(tasks))
	for i, t := range tasks {
		index[t.ID()] = i
	}
	return model{
		modelConfig:   cfg,
		tasks:         tasks,
		taskIndex:     index,
		questions:     slices.Clone(cfg.initialQuestions),
		beats:         make(map[runRef][]beat),
		notes:         nil,
		lastPollAt:    cfg.initialLastPollAt,
		lastPollErr:   cfg.initialLastPollErr,
		daemonErr:     nil,
		notifications: cfg.initialNotifications,
		screen:        dashboardScreen,
		screenAt:      now,
		picker:        newPRPicker(),
		killer:        newKillPane(),
		inbox:         newQuestionPane(),
		history:       newHistoryPane(),
		quit:          newQuitPane(),
		lastPalette:   cfg.palette,
		paletteAt:     time.Time{},
		night:         ink,
		startedAt:     now,
		now:           now,
		width:         0,
		height:        0,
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
		m.progress(m.paletteAt, themeFade) < 1 ||
		len(m.questions) > 0 ||
		(m.screen == pickerScreen && m.picker.isBusy()) ||
		(m.screen == historyScreen && m.history.deleting) ||
		(m.screen == quitScreen && m.quit.stopping) {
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

	case prPageLoadedMsg:
		wasExplicit := !msg.prefetch || m.picker.loadingMore
		m.picker.finishPage(msg)
		if msg.err != nil && wasExplicit && msg.gen == m.picker.gen {
			m.warn("could not list pull requests", msg.err)
		}
		return m, nil

	case tasksDeletedMsg:
		m.finishDeleteTasks(msg)
		return m, nil

	case remoteTasksDeletedMsg:
		m.applyDeletedTaskIDs(msg.ids, false)
		return m, nil

	case historySaveFailedMsg:
		m.warn(fmt.Sprintf("could not save review #%d", msg.taskID), msg.err)
		return m, nil

	case daemonActionFailedMsg:
		m.warn("daemon "+msg.action+" failed", msg.err)
		return m, nil

	case notificationsChangedMsg:
		m.notifications = msg.mode
		return m, nil

	case daemonStoppedMsg:
		if msg.err == nil {
			return m, tea.Quit
		}
		m.quit.stopping = false
		m.quit.err = msg.err
		m.warn("could not stop daemon", msg.err)
		return m, nil

	case daemonDisconnectedMsg:
		if m.quit.stopping {
			return m, tea.Quit
		}
		err := msg.err
		if err == nil {
			reason := msg.reason
			if reason == "" {
				reason = "connection closed"
			}
			err = fmt.Errorf("%w: %s", errDaemonDisconnected, reason)
		}
		m.daemonErr = err
		m.warn("disconnected from daemon", err)
		return m, nil

	case loop.TaskUpdatedEvent:
		m.recordTask(msg.Task)
		return m, nil

	case loop.QuestionAskedEvent:
		m.questions = append(m.questions, msg.Question)
		m.note("?", amber, m.prRef(msg.Question.PR(), amber)+tint(slate200, " needs input  ")+tint(slate400, oneLine(msg.Question.Title())))
		return m, nil

	case loop.QuestionResolvedEvent:
		m.removeQuestion(msg.ID)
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
	case killScreen:
		return m.handleKillKey(key)
	case questionScreen:
		return m.handleQuestionKey(msg)
	case historyScreen:
		return m.handleHistoryKey(key)
	case quitScreen:
		return m.handleQuitKey(key)
	case skyScreen:
		return m.handleSkyKey(key)
	case dashboardScreen:
	}

	switch key {
	case "q":
		return m.openQuit()
	case "p":
		return m.openPicker()
	case "i":
		return m.openQuestions()
	case "x":
		return m.openKill()
	case "d":
		return m.openHistory()
	case "t":
		m.nextPalette()
	case "m":
		return m.cycleNotifications()
	case "z":
		m.show(skyScreen)
	}
	return m, nil
}

func (m model) handleSkyKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "q":
		return m.openQuit()
	case "t":
		m.nextPalette()
	case "m":
		return m.cycleNotifications()
	case "z", "esc":
		m.show(dashboardScreen)
	}
	return m, nil
}

func (m model) cycleNotifications() (tea.Model, tea.Cmd) {
	if m.setNotifications == nil {
		return m, nil
	}
	next := m.notifications.Next()
	m.notifications = next
	const mark = "♪"
	if last := len(m.notes) - 1; last >= 0 && m.notes[last].mark == mark {
		m.notes = m.notes[:last]
	}
	c := emerald
	desc := "banners + sound"
	switch next {
	case notify.ModeOn:
	case notify.ModeSilent:
		c = amber
		desc = "banners only (silent)"
	case notify.ModeOff:
		c = slate500
		desc = "muted"
	}
	m.note(mark, c, tint(slate200, "macOS notifications: "+next.String())+tint(slate500, "  "+desc+" · set NOTIFICATIONS="+next.String()))
	return m, m.setNotifications(next)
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
	if m.loadPRPage == nil {
		return m, nil
	}
	if m.screen != pickerScreen {
		m.show(pickerScreen)
	}
	gen := m.picker.startLoading(len(m.prompts))
	return m, m.loadPRPage(gen, 1, false)
}

func (m model) handlePickerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc", "q":
		m.picker.reset()
		m.show(dashboardScreen)
		return m, nil
	case "up", "k":
		m.picker.moveUp()
		return m, nil
	case "down", "j":
		needPage, needPrefetch := m.picker.moveDown()
		if m.loadPRPage == nil {
			return m, nil
		}
		if needPage > 0 {
			return m, m.loadPRPage(m.picker.gen, needPage, false)
		}
		if needPrefetch > 0 {
			return m, m.loadPRPage(m.picker.gen, needPrefetch, true)
		}
		return m, nil
	case " ", "space":
		m.picker.toggleCurrent()
		return m, nil
	case "a":
		m.picker.toggleAll()
		return m, nil
	case "tab":
		if len(m.prompts) > 1 && !m.picker.loading {
			m.picker.cyclePromptPreset(len(m.prompts))
		}
		return m, nil
	case "r":
		if m.picker.loading || m.loadPRPage == nil {
			return m, nil
		}
		return m.openPicker()
	case "enter":
		if m.picker.loading {
			return m, nil
		}
		chosen := m.picker.chosenPRs()
		promptIndices := m.picker.chosenPromptIndices(len(m.prompts))
		m.picker.reset()
		m.show(dashboardScreen)
		if len(chosen) == 0 || m.enqueuePRs == nil {
			return m, nil
		}
		return m, m.enqueuePRs(chosen, promptIndices)
	}
	if len(m.prompts) > 1 && !m.picker.loading && len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		idx := int(key[0] - '1')
		if idx < len(m.prompts) {
			m.picker.togglePrompt(idx, len(m.prompts))
		}
	}
	return m, nil
}

func (m model) openQuestions() (tea.Model, tea.Cmd) {
	if m.answerQuestion == nil {
		return m, nil
	}
	m.inbox.open(len(m.questions))
	m.show(questionScreen)
	return m, nil
}

func (m model) openKill() (tea.Model, tea.Cmd) {
	if m.killTasks == nil {
		return m, nil
	}
	m.killer.open()
	m.show(killScreen)
	return m, nil
}

func (m model) handleKillKey(key string) (tea.Model, tea.Cmd) {
	items := m.groups().running
	switch key {
	case "esc", "q":
		m.killer.reset()
		m.show(dashboardScreen)
		return m, nil
	case "up", "k":
		m.killer.moveUp(items)
		return m, nil
	case "down", "j":
		m.killer.moveDown(items)
		return m, nil
	case " ", "space":
		m.killer.toggleCurrent(items)
		return m, nil
	case "a":
		m.killer.toggleAll(items)
		return m, nil
	case "enter", "x", "backspace", "delete":
		targets := m.killer.chosenTargets(items)
		m.killer.reset()
		m.show(dashboardScreen)
		if len(targets) == 0 || m.killTasks == nil {
			return m, nil
		}
		m.noteKillTargets(items, targets)
		return m, m.killTasks(targets)
	}
	return m, nil
}

func (m *model) noteKillTargets(items []loop.Task, targets []loop.KillTarget) {
	if len(targets) == 1 {
		target := targets[0]
		for _, t := range items {
			if t.ID() != target.TaskID {
				continue
			}
			if !target.IsWholeTask() && target.RunIndex >= 0 && target.RunIndex < len(t.Runs()) {
				promptName := t.Runs()[target.RunIndex].Prompt().Name()
				m.note("●", rose, tint(slate200, "killing ")+m.prRef(t.PR(), slate200)+tint(slate400, " ("+promptName+")"))
				return
			}
			m.note("●", rose, tint(slate200, "killing ")+m.prRef(t.PR(), slate200))
			return
		}
	}
	allWhole := true
	for _, target := range targets {
		if !target.IsWholeTask() {
			allWhole = false
			break
		}
	}
	noun := "runs"
	if allWhole {
		noun = "tasks"
	}
	m.note("●", rose, tint(slate200, fmt.Sprintf("killing %d running %s", len(targets), noun)))
}

func (m model) openHistory() (tea.Model, tea.Cmd) {
	if m.deleteTasks == nil {
		return m, nil
	}
	m.history.open()
	m.show(historyScreen)
	return m, nil
}

func (m model) handleHistoryKey(key string) (tea.Model, tea.Cmd) {
	items := m.groups().finished
	switch key {
	case "esc", "q":
		if m.history.deleting {
			return m, nil
		}
		m.history.reset()
		m.show(dashboardScreen)
		return m, nil
	case "up", "k":
		m.history.moveUp(len(items))
		return m, nil
	case "down", "j":
		m.history.moveDown(len(items))
		return m, nil
	case " ", "space":
		if m.history.deleting {
			return m, nil
		}
		m.history.toggleCurrent(items)
		return m, nil
	case "a":
		if m.history.deleting {
			return m, nil
		}
		m.history.toggleAll(items)
		return m, nil
	case "enter", "x", "backspace", "delete":
		if m.history.deleting || len(items) == 0 || m.deleteTasks == nil {
			return m, nil
		}
		ids := m.history.chosenIDs(items)
		if len(ids) == 0 {
			return m, nil
		}
		m.history.deleting = true
		m.history.err = nil
		return m, m.deleteTasks(ids)
	}
	return m, nil
}

func (m *model) finishDeleteTasks(msg tasksDeletedMsg) {
	m.history.deleting = false
	if msg.err != nil {
		m.history.err = msg.err
		m.warn("could not delete reviews", msg.err)
		return
	}
	m.history.err = nil
	m.applyDeletedTaskIDs(msg.ids, true)
}

func (m *model) applyDeletedTaskIDs(ids []uint64, logNote bool) {
	drop := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		drop[id] = struct{}{}
	}
	kept := make([]loop.Task, 0, len(m.tasks))
	index := make(map[uint64]int, len(m.tasks))
	removed := 0
	for _, t := range m.tasks {
		if _, ok := drop[t.ID()]; ok {
			removed++
			continue
		}
		index[t.ID()] = len(kept)
		kept = append(kept, t)
	}
	m.tasks = kept
	m.taskIndex = index
	for ref := range m.beats {
		if _, ok := drop[ref.task]; ok {
			delete(m.beats, ref)
		}
	}
	m.history.prune(m.groups().finished)
	if logNote && removed > 0 {
		noun := "reviews"
		if removed == 1 {
			noun = "review"
		}
		m.note("●", rose, tint(slate200, fmt.Sprintf("deleted %d %s", removed, noun)))
	}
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
