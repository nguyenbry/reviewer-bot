package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/log/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	logBufferSize       = 128
	maxLogLines         = 200
	defaultViewWidth    = 96
	defaultVisibleTasks = 14
	defaultVisibleLogs  = 6
	minVisiblePanelRows = 3
	outerPadVertical    = 1
	outerPadHorizontal  = 2
	tuiChromeHeight     = 9
	pollErrBannerHeight = 1
	minPanelWidth       = 40
	panelInnerChrome    = 4
	panelBorderExtra    = 2
	taskPanelShareNum   = 2
	taskPanelShareDen   = 3
	treeBranchMid       = "    ├─ "
	treeBranchEnd       = "    └─ "
	treeStemMid         = "    │  "
	treeStemEnd         = "       "
	treeBranchWidth     = 7
	minErrorSpaceCols   = 12
	spinnerTickInterval = 120 * time.Millisecond
)

var spinnerFrames = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type logLineMsg string

type tickMsg time.Time

// logSink is a non-blocking io.Writer that forwards formatted Charm log lines
// into the Bubble Tea event loop over a buffered channel.
type logSink struct {
	lines chan string
}

func newLogSink() *logSink {
	return &logSink{
		lines: make(chan string, logBufferSize),
	}
}

func (s *logSink) Write(p []byte) (int, error) {
	trimmed := strings.TrimSuffix(string(p), "\n")
	if trimmed == "" {
		return len(p), nil
	}
	for line := range strings.SplitSeq(trimmed, "\n") {
		select {
		case s.lines <- line:
		default:
			// Drop the oldest buffered line so logging never blocks the caller.
			select {
			case <-s.lines:
			default:
			}
			select {
			case s.lines <- line:
			default:
			}
		}
	}
	return len(p), nil
}

func waitForLog(ctx context.Context, lines <-chan string) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-ctx.Done():
			return nil
		case line := <-lines:
			return logLineMsg(line)
		}
	}
}

func scheduleTick() tea.Cmd {
	return tea.Tick(spinnerTickInterval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

type tuiStyles struct {
	app             lipgloss.Style
	brandBadge      lipgloss.Style
	meta            lipgloss.Style
	modelMeta       lipgloss.Style
	metaSep         lipgloss.Style
	chipMuted       lipgloss.Style
	chipPending     lipgloss.Style
	chipRunning     lipgloss.Style
	chipSuccess     lipgloss.Style
	chipError       lipgloss.Style
	borderIdle      lipgloss.Style
	borderActive    lipgloss.Style
	panelTitle      lipgloss.Style
	panelTitleLive  lipgloss.Style
	panelHint       lipgloss.Style
	errorBanner     lipgloss.Style
	pendingBadge    lipgloss.Style
	runningBadge    lipgloss.Style
	successBadge    lipgloss.Style
	failedBadge     lipgloss.Style
	modelAgy        lipgloss.Style
	modelClaude     lipgloss.Style
	modelCodex      lipgloss.Style
	modelOther      lipgloss.Style
	prRef           lipgloss.Style
	promptName      lipgloss.Style
	duration        lipgloss.Style
	errDetail       lipgloss.Style
	treeGutter      lipgloss.Style
	outputLine      lipgloss.Style
	outputLatest    lipgloss.Style
	emptyState      lipgloss.Style
	keycap          lipgloss.Style
	helpText        lipgloss.Style
	statusIdle      lipgloss.Style
	statusLive      lipgloss.Style
	statusErr       lipgloss.Style
	pickerPointer   lipgloss.Style
	pickerChecked   lipgloss.Style
	pickerUnchecked lipgloss.Style
	pickerReadyTag  lipgloss.Style
	pickerDraftTag  lipgloss.Style
	pickerActiveTag lipgloss.Style
	pickerCursorRow lipgloss.Style
}

func newTUIStyles() tuiStyles {
	return tuiStyles{
		app: lipgloss.NewStyle().
			Padding(outerPadVertical, outerPadHorizontal),
		brandBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#F8FAFC")).
			Background(lipgloss.Color("#7C3AED")).
			Padding(0, 1),
		meta: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8")),
		modelMeta: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#E2E8F0")),
		metaSep: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#475569")),
		chipMuted: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#64748B")),
		chipPending: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FBBF24")),
		chipRunning: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8")),
		chipSuccess: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#34D399")),
		chipError: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FB7185")),
		borderIdle: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#334155")),
		borderActive: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#818CF8")),
		panelTitle: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#CBD5E1")),
		panelTitleLive: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#A5B4FC")),
		panelHint: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#64748B")),
		errorBanner: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FDA4AF")).
			Background(lipgloss.Color("#3B0D16")).
			Padding(0, 1),
		pendingBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FBBF24")).
			Background(lipgloss.Color("#2D2106")).
			Padding(0, 1),
		runningBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8")).
			Background(lipgloss.Color("#0A2540")).
			Padding(0, 1),
		successBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#34D399")).
			Background(lipgloss.Color("#072B20")).
			Padding(0, 1),
		failedBadge: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FB7185")).
			Background(lipgloss.Color("#3B0D16")).
			Padding(0, 1),
		modelAgy: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#D8B4FE")).
			Background(lipgloss.Color("#2B1848")).
			Padding(0, 1),
		modelClaude: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FDBA74")).
			Background(lipgloss.Color("#361F0C")).
			Padding(0, 1),
		modelCodex: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#5EEAD4")).
			Background(lipgloss.Color("#0B2E33")).
			Padding(0, 1),
		modelOther: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#CBD5E1")).
			Background(lipgloss.Color("#1E293B")).
			Padding(0, 1),
		prRef: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#F1F5F9")),
		promptName: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#CBD5E1")),
		duration: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#64748B")),
		errDetail: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#FDA4AF")),
		treeGutter: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#475569")),
		outputLine: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#94A3B8")),
		outputLatest: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#CBD5E1")),
		emptyState: lipgloss.NewStyle().
			Italic(true).
			Foreground(lipgloss.Color("#64748B")),
		keycap: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#E2E8F0")).
			Background(lipgloss.Color("#1E293B")).
			Padding(0, 1),
		helpText: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#64748B")),
		statusIdle: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#34D399")),
		statusLive: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8")),
		statusErr: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FB7185")),
		pickerPointer: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#C084FC")),
		pickerChecked: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#34D399")),
		pickerUnchecked: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#64748B")),
		pickerReadyTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#34D399")),
		pickerDraftTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#FBBF24")),
		pickerActiveTag: lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#38BDF8")),
		pickerCursorRow: lipgloss.NewStyle().
			Background(lipgloss.Color("#1E293B")),
	}
}

type modelConfig struct {
	logger      *log.Logger
	waitLog     tea.Cmd
	loadPRs     func() tea.Cmd
	enqueuePRs  func(prs []trigger.PullRequest) tea.Cmd
	modelLabel  string
	repoCount   int
	maxConcur   int
	taskTimeout time.Duration
}

type model struct {
	logger       *log.Logger
	waitLog      tea.Cmd
	loadPRs      func() tea.Cmd
	enqueuePRs   func(prs []trigger.PullRequest) tea.Cmd
	modelLabel   string
	repoCount    int
	maxConcur    int
	taskTimeout  time.Duration
	styles       tuiStyles
	tasks        []loop.Task
	taskIndex    map[uint64]int
	logs         []string
	lastPollErr  error
	picker       prPicker
	ticking      bool
	spinnerFrame int
	now          time.Time
	width        int
	height       int
}

func newModel(cfg modelConfig) model {
	return model{
		logger:       cfg.logger,
		waitLog:      cfg.waitLog,
		loadPRs:      cfg.loadPRs,
		enqueuePRs:   cfg.enqueuePRs,
		modelLabel:   cfg.modelLabel,
		repoCount:    cfg.repoCount,
		maxConcur:    cfg.maxConcur,
		taskTimeout:  cfg.taskTimeout,
		styles:       newTUIStyles(),
		tasks:        nil,
		taskIndex:    make(map[uint64]int),
		logs:         nil,
		lastPollErr:  nil,
		picker:       newPRPicker(),
		ticking:      false,
		spinnerFrame: 0,
		now:          time.Now(),
		width:        0,
		height:       0,
	}
}

func (m model) Init() tea.Cmd {
	return m.waitLog
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case tea.ColorProfileMsg:
		m.logger.SetColorProfile(msg.Profile)
		return m, nil

	case logLineMsg:
		m.logs = appendLogLine(m.logs, string(msg))
		return m, m.waitLog

	case tickMsg:
		m.now = time.Time(msg)
		m.spinnerFrame = (m.spinnerFrame + 1) % len(spinnerFrames)
		if m.needsSpinner() {
			return m, scheduleTick()
		}
		m.ticking = false
		return m, nil

	case prsLoadedMsg:
		m.now = time.Now()
		m.picker.finishLoading(msg.prs, msg.err)
		if msg.err != nil {
			m.logger.Error("failed to load PR list", "err", msg.err)
		}
		return m, nil

	case loop.TaskUpdatedEvent:
		m.now = time.Now()
		m.recordTask(msg.Task)
		if m.needsSpinner() && !m.ticking {
			m.ticking = true
			return m, scheduleTick()
		}
		return m, nil

	case loop.TaskSkippedEvent:
		m.logger.Warn("duplicate trigger skipped", "pr", msg.PR.String(), "key", msg.PR.IdempotencyKey())
		return m, nil

	case loop.PollFailedEvent:
		m.lastPollErr = msg.Err
		m.logger.Error("github poll failed", "err", msg.Err)
		return m, nil

	case loop.PollSucceededEvent:
		m.lastPollErr = nil
		m.logger.Info("polled github", "eligible", msg.Eligible)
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
	if m.picker.open {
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
	m.picker.startLoading()
	cmds := []tea.Cmd{m.loadPRs()}
	if !m.ticking {
		m.ticking = true
		cmds = append(cmds, scheduleTick())
	}
	return m, tea.Batch(cmds...)
}

func (m model) handlePickerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc", "q":
		m.picker.close()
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
		m.picker.close()
		if len(chosen) == 0 || m.enqueuePRs == nil {
			return m, nil
		}
		m.logger.Info("manually queued pull requests", "count", len(chosen))
		return m, m.enqueuePRs(chosen)
	}
	return m, nil
}

func (m model) needsSpinner() bool {
	return m.hasRunningTasks() || (m.picker.open && m.picker.loading)
}

func (m *model) recordTask(t loop.Task) {
	var seen []loop.Run
	if idx, ok := m.taskIndex[t.ID()]; ok {
		seen = m.tasks[idx].Runs()
		m.tasks[idx] = t
	} else {
		m.taskIndex[t.ID()] = len(m.tasks)
		m.tasks = append(m.tasks, t)
	}

	for i, run := range t.Runs() {
		if i < len(seen) && seen[i].Status() == run.Status() {
			continue
		}
		m.logRun(t, run)
	}
}

// logRun logs the status that run just moved to.
func (m *model) logRun(t loop.Task, run loop.Run) {
	logger := m.logger.With("id", t.ID(), "pr", t.PR().String())
	if len(t.Runs()) > 1 {
		logger = logger.With("prompt", run.Prompt().Name())
	}
	logger = logger.With("model", run.Model())
	switch run.Status() {
	case loop.StatusPending:
		logger.Info("task queued")
	case loop.StatusRunning:
		logger.Info("task started")
	case loop.StatusSuccess:
		logger.Info("task succeeded", "duration", run.Duration(m.now).Round(time.Millisecond))
	case loop.StatusError:
		logger.Error("task failed", "err", run.Err())
	}
}

func (m model) hasRunningTasks() bool {
	for _, t := range m.tasks {
		if t.Status() == loop.StatusRunning {
			return true
		}
	}
	return false
}

func (m model) counts() (pending, running, succeeded, failed int) {
	for _, t := range m.tasks {
		switch t.Status() {
		case loop.StatusPending:
			pending++
		case loop.StatusRunning:
			running++
		case loop.StatusSuccess:
			succeeded++
		case loop.StatusError:
			failed++
		}
	}
	return pending, running, succeeded, failed
}

func (m model) View() tea.View {
	pending, running, succeeded, failed := m.counts()
	panelWidth := m.contentWidth()

	var content string
	if m.picker.open {
		content = m.renderPickerView(panelWidth, pending, running, succeeded, failed)
	} else {
		content = m.renderDashboardView(panelWidth, pending, running, succeeded, failed)
	}

	body := m.styles.app.Render(content)
	v := tea.NewView(body)
	v.AltScreen = true
	v.WindowTitle = "reviewer-bot"
	return v
}

func (m model) renderDashboardView(panelWidth, pending, running, succeeded, failed int) string {
	innerWidth := max(1, panelWidth-panelInnerChrome)
	taskRows, logRows := m.panelRowBudgets()

	header := m.renderHeader(panelWidth, pending, running, succeeded, failed)

	taskHint := fmt.Sprintf("%d total", len(m.tasks))
	if running > 0 {
		taskHint = fmt.Sprintf("%d running · %d total", running, len(m.tasks))
	}
	tasksPanel := m.renderPanel(
		"Tasks",
		taskHint,
		m.renderTasks(taskRows, innerWidth),
		panelWidth,
		taskRows,
		running > 0,
	)

	logHint := fmt.Sprintf("%d lines", len(m.logs))
	logsPanel := m.renderPanel(
		"Logs",
		logHint,
		m.renderLogs(logRows, innerWidth),
		panelWidth,
		logRows,
		false,
	)

	footer := m.renderFooter(panelWidth, running)

	sections := []string{header}
	if m.lastPollErr != nil {
		errMsg := "▲ poll error: " + oneLine(m.lastPollErr.Error()) + " (still listening)"
		sections = append(sections, m.styles.errorBanner.Width(panelWidth).Render(errMsg))
	}
	sections = append(sections, tasksPanel, logsPanel, footer)
	return lipgloss.JoinVertical(lipgloss.Left, sections...)
}

func (m model) contentWidth() int {
	if m.width <= 0 {
		return defaultViewWidth
	}
	return max(minPanelWidth, m.width-outerPadHorizontal*2)
}

func (m model) renderHeader(width, pending, running, succeeded, failed int) string {
	brand := m.styles.brandBadge.Render("✦ reviewer-bot")
	stats := m.renderStatChips(pending, running, succeeded, failed)
	top := spreadLine(brand, stats, width)

	sep := m.styles.metaSep.Render(" · ")
	repoLabel := "repos"
	if m.repoCount == 1 {
		repoLabel = "repo"
	}
	meta := m.styles.meta.Render(fmt.Sprintf("%d %s", m.repoCount, repoLabel)) +
		sep + m.styles.modelMeta.Render(m.modelLabel) +
		sep + m.styles.meta.Render(fmt.Sprintf("max %d", m.maxConcur)) +
		sep + m.styles.meta.Render(m.taskTimeout.String())
	meta = lipgloss.NewStyle().MaxWidth(width).Render(meta)

	return lipgloss.JoinVertical(lipgloss.Left, top, meta)
}

func (m model) renderStatChips(pending, running, succeeded, failed int) string {
	sep := m.styles.metaSep.Render("  ")
	chip := func(label string, count int, active lipgloss.Style) string {
		text := fmt.Sprintf("%d %s", count, label)
		if count == 0 {
			return m.styles.chipMuted.Render(text)
		}
		return active.Render(text)
	}
	return strings.Join([]string{
		chip("running", running, m.styles.chipRunning),
		chip("queued", pending, m.styles.chipPending),
		chip("ok", succeeded, m.styles.chipSuccess),
		chip("err", failed, m.styles.chipError),
	}, sep)
}

func (m model) renderFooter(width, running int) string {
	leftParts := make([]string, 0, 2)
	if m.loadPRs != nil {
		leftParts = append(leftParts, m.styles.keycap.Render("p")+" "+m.styles.helpText.Render("pick PRs"))
	}
	leftParts = append(leftParts, m.styles.keycap.Render("q")+" "+m.styles.helpText.Render("quit"))
	left := strings.Join(leftParts, "  ")

	var right string
	switch {
	case m.lastPollErr != nil:
		right = m.styles.statusErr.Render("▲ poll error")
	case running > 0:
		frame := spinnerFrames[m.spinnerFrame]
		right = m.styles.statusLive.Render(fmt.Sprintf("%s %d active", frame, running))
	default:
		right = m.styles.statusIdle.Render("● listening")
	}

	return spreadLine(left, right, width)
}

// renderPanel draws a fixed-height rounded box with an integrated title and
// right-aligned hint embedded directly in the top border.
func (m model) renderPanel(title, hint, content string, width, rows int, active bool) string {
	borderStyle := m.styles.borderIdle
	titleStyle := m.styles.panelTitle
	if active {
		borderStyle = m.styles.borderActive
		titleStyle = m.styles.panelTitleLive
	}

	leftTitle := borderStyle.Render("╭─ ") + titleStyle.Render(title) + borderStyle.Render(" ")
	rightHint := borderStyle.Render(" ") + m.styles.panelHint.Render(hint) + borderStyle.Render(" ─╮")
	fillWidth := max(1, width-lipgloss.Width(leftTitle)-lipgloss.Width(rightHint))
	topBorder := leftTitle + borderStyle.Render(strings.Repeat("─", fillWidth)) + rightHint

	bodyLines := strings.Split(content, "\n")
	if len(bodyLines) > rows {
		bodyLines = bodyLines[:rows]
	}
	for len(bodyLines) < rows {
		bodyLines = append(bodyLines, "")
	}

	innerWidth := max(1, width-panelInnerChrome)
	clamp := lipgloss.NewStyle().MaxWidth(innerWidth)
	leftEdge := borderStyle.Render("│") + " "
	rightEdge := " " + borderStyle.Render("│")

	rendered := make([]string, 0, rows+panelBorderExtra)
	rendered = append(rendered, topBorder)
	for _, line := range bodyLines {
		clamped := clamp.Render(line)
		pad := max(0, innerWidth-lipgloss.Width(clamped))
		rendered = append(rendered, leftEdge+clamped+strings.Repeat(" ", pad)+rightEdge)
	}

	bottomFill := max(0, width-panelBorderExtra)
	rendered = append(rendered, borderStyle.Render("╰"+strings.Repeat("─", bottomFill)+"╯"))
	return strings.Join(rendered, "\n")
}

func (m model) panelRowBudgets() (int, int) {
	if m.height <= 0 {
		return defaultVisibleTasks, defaultVisibleLogs
	}
	chrome := tuiChromeHeight
	if m.lastPollErr != nil {
		chrome += pollErrBannerHeight
	}
	avail := max(minVisiblePanelRows*2, m.height-chrome)
	taskRows := max(minVisiblePanelRows, (avail*taskPanelShareNum)/taskPanelShareDen)
	logRows := max(minVisiblePanelRows, avail-taskRows)
	return taskRows, logRows
}

func (m model) renderTasks(maxRows, innerWidth int) string {
	if len(m.tasks) == 0 {
		return m.styles.emptyState.Render("Listening for pull requests to become ready...")
	}

	budget := newOutputBudget(m.tasks, maxRows)
	lines := make([]string, 0, maxRows)
	for i := len(m.tasks) - 1; i >= 0 && len(lines) < maxRows; i-- {
		lines = append(lines, m.renderTask(m.tasks[i], innerWidth, &budget)...)
	}
	return strings.Join(lines[:min(len(lines), maxRows)], "\n")
}

// outputBudget shares the rows left for trailing output between the runs that
// have some, so one run's output can't push another running task off the panel.
type outputBudget struct {
	rows int
	runs int
}

func newOutputBudget(tasks []loop.Task, maxRows int) outputBudget {
	budget := outputBudget{rows: maxRows, runs: 0}
	for _, t := range tasks {
		if t.Status() != loop.StatusRunning {
			continue
		}
		runs := t.Runs()
		budget.rows--
		if len(runs) > 1 {
			budget.rows -= len(runs)
		}
		for _, run := range runs {
			if len(run.Output()) > 0 {
				budget.runs++
			}
		}
	}
	budget.rows = max(0, budget.rows)
	return budget
}

// take hands the next run an equal share of what is left, up to want rows.
func (b *outputBudget) take(want int) int {
	share := (b.rows + b.runs - 1) / max(1, b.runs)
	got := min(want, share)
	b.rows -= got
	b.runs--
	return got
}

// renderTask draws a task with one run as a single row. A task with several
// gets a row of its own, with each run and its output nested below.
func (m model) renderTask(t loop.Task, innerWidth int, budget *outputBudget) []string {
	runs := t.Runs()
	prRef := m.styles.prRef.Render(t.PR().String())
	if len(runs) == 1 {
		run := runs[0]
		row := m.renderStatusRow(run.Status(), prRef+m.renderModelBadge(run.Model()), run.Duration(m.now), run.Err(), innerWidth)
		return append([]string{row}, m.renderOutput(run, "", innerWidth, budget)...)
	}

	nameWidth := 0
	for _, run := range runs {
		nameWidth = max(nameWidth, lipgloss.Width(run.Prompt().Name()))
	}
	lines := []string{m.renderStatusRow(t.Status(), prRef, t.Duration(m.now), nil, innerWidth)}
	for i, run := range runs {
		branch, stem := treeBranchMid, treeStemMid
		if i == len(runs)-1 {
			branch, stem = treeBranchEnd, treeStemEnd
		}
		name := m.styles.promptName.Width(nameWidth).Render(run.Prompt().Name())
		row := m.renderStatusRow(run.Status(), name+m.renderModelBadge(run.Model()), run.Duration(m.now), run.Err(), innerWidth-treeBranchWidth)
		lines = append(lines, m.styles.treeGutter.Render(branch)+row)
		lines = append(lines, m.renderOutput(run, stem, innerWidth, budget)...)
	}
	return lines
}

// renderOutput draws the latest trailing output lines that fit in budget, each
// starting with stem.
func (m model) renderOutput(run loop.Run, stem string, innerWidth int, budget *outputBudget) []string {
	out := run.Output()
	if len(out) == 0 {
		return nil
	}
	out = out[len(out)-budget.take(len(out)):]
	maxCols := max(1, innerWidth-lipgloss.Width(stem)-treeBranchWidth)
	lines := make([]string, 0, len(out))
	for i, line := range out {
		branch, textStyle := treeBranchMid, m.styles.outputLine
		if i == len(out)-1 {
			branch, textStyle = treeBranchEnd, m.styles.outputLatest
		}
		lines = append(lines, m.styles.treeGutter.Render(stem+branch)+textStyle.Render(truncateRunes(line, maxCols)))
	}
	return lines
}

// renderStatusRow draws a status badge, the subject it describes, any error,
// and a right-aligned duration.
func (m model) renderStatusRow(status loop.Status, subject string, took time.Duration, err error, width int) string {
	left := m.renderStatusBadge(status) + "  " + subject
	var right string
	if d := took.Round(time.Millisecond); d > 0 {
		right = m.styles.duration.Render(d.String())
	}

	if err != nil {
		errSpace := width - lipgloss.Width(left) - lipgloss.Width(right) - panelInnerChrome
		if errSpace >= minErrorSpaceCols {
			left += "  " + m.styles.errDetail.Render(truncateRunes(oneLine(err.Error()), errSpace))
		} else {
			left += "  " + m.styles.errDetail.Render(oneLine(err.Error()))
		}
	}

	if right == "" {
		return left
	}
	return spreadLine(left, right, width)
}

func (m model) renderStatusBadge(status loop.Status) string {
	switch status {
	case loop.StatusPending:
		return m.styles.pendingBadge.Render("◷ PENDING")
	case loop.StatusRunning:
		return m.styles.runningBadge.Render(spinnerFrames[m.spinnerFrame] + " RUNNING")
	case loop.StatusSuccess:
		return m.styles.successBadge.Render("✓ SUCCESS")
	case loop.StatusError:
		return m.styles.failedBadge.Render("✗ ERROR  ")
	}
	return ""
}

// renderModelBadge draws a model badge with a gap before it, or nothing when
// the model has no name.
func (m model) renderModelBadge(modelName string) string {
	const gap = "  "
	switch {
	case modelName == "":
		return ""
	case strings.Contains(modelName, "gemini"):
		return gap + m.styles.modelAgy.Render("✦ "+modelName)
	case strings.Contains(modelName, "claude"):
		return gap + m.styles.modelClaude.Render("◆ "+modelName)
	case strings.Contains(modelName, "gpt") || strings.Contains(modelName, "codex"):
		return gap + m.styles.modelCodex.Render("◈ "+modelName)
	default:
		return gap + m.styles.modelOther.Render("• "+modelName)
	}
}

func (m model) renderLogs(limit, innerWidth int) string {
	if len(m.logs) == 0 {
		return m.styles.emptyState.Render("Waiting for log events...")
	}
	visible := m.logs
	if len(visible) > limit {
		visible = visible[len(visible)-limit:]
	}
	clamp := lipgloss.NewStyle().MaxWidth(innerWidth)
	out := make([]string, 0, len(visible))
	for _, line := range visible {
		out = append(out, clamp.Render(line))
	}
	return strings.Join(out, "\n")
}

func spreadLine(left, right string, width int) string {
	gap := width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return left + " " + right
	}
	return left + strings.Repeat(" ", gap) + right
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes == 1 {
		return "…"
	}
	return string(runes[:maxRunes-1]) + "…"
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func appendLogLine(logs []string, line string) []string {
	logs = append(logs, line)
	if len(logs) <= maxLogLines {
		return logs
	}
	trimmed := make([]string, maxLogLines)
	copy(trimmed, logs[len(logs)-maxLogLines:])
	return trimmed
}
