package main

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	quitOptionDetach = 0
	quitOptionStop   = 1
)

type daemonBannerInfo struct {
	pid            int
	startedAt      time.Time
	configMismatch bool
}

type daemonStoppedMsg struct {
	err error
}

type daemonDisconnectedMsg struct {
	reason string
	err    error
}

type remoteTasksDeletedMsg struct {
	ids []uint64
}

type daemonActionFailedMsg struct {
	action string
	err    error
}

type quitPane struct {
	cursor   int
	stopping bool
	err      error
}

func newQuitPane() quitPane {
	return quitPane{
		cursor:   quitOptionDetach,
		stopping: false,
		err:      nil,
	}
}

func (q *quitPane) open() {
	q.cursor = quitOptionDetach
	q.stopping = false
	q.err = nil
}

func (m model) daemonDisconnectedBanner(width int) string {
	const bg = 0.82
	text := " ▲ daemon disconnected: " + errorText(m.daemonErr) + "  (press q to exit, then re-run to restart)"
	return onBackground(rose.mix(m.night, bg), pad(bold(tint(rose, fit(text, width))), width))
}

func (m model) daemonConfigMismatchBanner(width int) string {
	const bg = 0.84
	text := " ▲ attached daemon uses an older .env config — press q → stop daemon to restart with current config"
	return onBackground(amber.mix(m.night, bg), pad(bold(tint(amber, fit(text, width))), width))
}

func (m model) quitPanel(l layout, g taskGroups) []string {
	rows := m.fullPanelRows(l)
	width := l.width - panelFrameCols

	hint := "daemon running"
	if m.daemonInfo != nil && m.daemonInfo.pid > 0 {
		hint = fmt.Sprintf("pid %d", m.daemonInfo.pid)
	}
	if n := len(g.running); n > 0 {
		hint += fmt.Sprintf(" · %d running", n)
	}
	if n := len(g.queued); n > 0 {
		hint += fmt.Sprintf(" · %d queued", n)
	}

	body := m.underScene(m.quitLines(rows, width, g), rows, width)
	pulseColor := sky
	if len(g.running) > 0 {
		pulseColor = amber
	}
	return m.panel("Leave reviewer-bot", tint(slate500, hint), body, l.width, rows, borderLook{
		energy:     1,
		pulse:      0,
		pulseColor: pulseColor,
	})
}

func (m model) quitLines(rows, width int, g taskGroups) []string {
	const (
		barDrift  = 0.25
		focusLift = 0.4
	)

	if m.quit.stopping {
		lines := []string{
			"",
			fit(tint(rose, m.spinner(0))+" "+bold(tint(white, "Stopping daemon and killing running subprocesses…")), width),
			fit(tint(slate500, "Waiting for active tasks to terminate and flush to Postgres."), width),
		}
		return lines[:min(len(lines), rows)]
	}

	const maxStatusParts = 3
	statusParts := make([]string, 0, maxStatusParts)
	if len(g.running) > 0 {
		statusParts = append(statusParts, bold(tint(sky, fmt.Sprintf("%d running", len(g.running)))))
	}
	if len(g.queued) > 0 {
		statusParts = append(statusParts, bold(tint(amber, fmt.Sprintf("%d queued", len(g.queued)))))
	}
	if len(m.questions) > 0 {
		statusParts = append(statusParts, bold(tint(amber, fmt.Sprintf("%d waiting for input", len(m.questions)))))
	}
	summary := tint(slate400, "Daemon is idle and watching for pull requests.")
	if len(statusParts) > 0 {
		summary = tint(slate200, "Active on daemon: ") + strings.Join(statusParts, tint(slate600, "  ·  "))
	}

	stopLabel := "Stop daemon"
	stopDesc := "shut down background polling and exit"
	if len(g.running) > 0 || len(g.queued) > 0 {
		stopLabel = "Stop daemon & kill active tasks"
		stopDesc = "terminate running subprocess trees, flush Postgres, and stop polling"
	}

	type choice struct {
		num   string
		key   string
		label string
		desc  string
		color rgb
	}
	choices := []choice{
		{
			num:   "[1]",
			key:   "d",
			label: "Detach TUI (keep daemon running)",
			desc:  "reviews and GitHub polling continue in the background; re-run anytime to reattach",
			color: emerald,
		},
		{
			num:   "[2]",
			key:   "x",
			label: stopLabel,
			desc:  stopDesc,
			color: rose,
		},
	}

	lines := make([]string, 0, rows)
	lines = append(lines, fit(summary, width))
	if m.quit.err != nil && len(lines) < rows {
		lines = append(lines, fit(tint(rose, "▲ "+errorText(m.quit.err)), width))
	}
	if len(lines) < rows {
		lines = append(lines, "")
	}

	for i, ch := range choices {
		if len(lines) >= rows {
			break
		}
		focused := i == m.quit.cursor
		bar := " "
		labelColor := ch.color
		if focused {
			bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
			labelColor = labelColor.mix(white, focusLift)
		}
		row := bar + " " + tint(slate500, ch.num) + " " + bold(tint(labelColor, ch.label))
		row = fit(row, width)
		if focused {
			row = onBackground(slate800, pad(row, width))
		}
		lines = append(lines, row)
		if len(lines) < rows {
			desc := fit("      "+tint(slate500, ch.desc), width)
			lines = append(lines, desc)
		}
	}

	return lines[:min(len(lines), rows)]
}

func (m model) quitFooter(width int) string {
	if m.quit.stopping {
		return spread(tint(slate500, "shutting down daemon…"), "", width)
	}
	keys := []string{
		keyHelp("d", "") + tint(emerald, "detach"),
		keyHelp("x", "") + tint(rose, "stop & kill"),
		keyHelp("enter", "choose"),
		keyHelp("↑↓", "move"),
		keyHelp("esc", "cancel"),
	}
	return spread(m.fitKeys(keys, width), "", width)
}

func (m model) openQuit() (tea.Model, tea.Cmd) {
	if m.stopDaemon == nil || m.daemonErr != nil {
		return m, tea.Quit
	}
	m.quit.open()
	m.show(quitScreen)
	return m, nil
}

func (m model) handleQuitKey(key string) (tea.Model, tea.Cmd) {
	if m.quit.stopping {
		return m, nil
	}
	switch key {
	case "esc", "q":
		m.show(dashboardScreen)
		return m, nil
	case "up", "k":
		m.quit.cursor = quitOptionDetach
		return m, nil
	case "down", "j":
		m.quit.cursor = quitOptionStop
		return m, nil
	case "1", "d":
		return m, tea.Quit
	case "2", "x":
		return m.triggerStopDaemon()
	case "enter":
		if m.quit.cursor == quitOptionStop {
			return m.triggerStopDaemon()
		}
		return m, tea.Quit
	}
	return m, nil
}

func (m model) triggerStopDaemon() (tea.Model, tea.Cmd) {
	if m.stopDaemon == nil {
		return m, tea.Quit
	}
	m.quit.stopping = true
	m.quit.err = nil
	return m, m.stopDaemon(true)
}
