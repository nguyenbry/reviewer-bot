package main

import (
	"fmt"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
)

type killPane struct {
	cursor   int
	scroll   int
	selected map[uint64]struct{}
}

func newKillPane() killPane {
	return killPane{
		cursor:   0,
		scroll:   0,
		selected: make(map[uint64]struct{}),
	}
}

func (k *killPane) open() {
	k.cursor = 0
	k.scroll = 0
	clear(k.selected)
}

func (k *killPane) reset() {
	clear(k.selected)
}

func (k *killPane) clamp(n int) {
	if n <= 0 {
		k.cursor = 0
		k.scroll = 0
		return
	}
	k.cursor = min(max(0, k.cursor), n-1)
}

func (k *killPane) moveUp(n int) {
	k.clamp(n)
	if n == 0 {
		return
	}
	k.cursor = max(0, k.cursor-1)
}

func (k *killPane) moveDown(n int) {
	k.clamp(n)
	if n == 0 {
		return
	}
	k.cursor = min(n-1, k.cursor+1)
}

func (k *killPane) toggleCurrent(items []loop.Task) {
	if len(items) == 0 {
		return
	}
	k.clamp(len(items))
	id := items[k.cursor].ID()
	if _, ok := k.selected[id]; ok {
		delete(k.selected, id)
		return
	}
	k.selected[id] = struct{}{}
}

func (k *killPane) toggleAll(items []loop.Task) {
	if len(items) == 0 {
		return
	}
	if k.selectedCount(items) == len(items) {
		clear(k.selected)
		return
	}
	for _, t := range items {
		k.selected[t.ID()] = struct{}{}
	}
}

func (k *killPane) selectedCount(items []loop.Task) int {
	count := 0
	for _, t := range items {
		if _, ok := k.selected[t.ID()]; ok {
			count++
		}
	}
	return count
}

// chosenTasks returns all checked running tasks in displayed order, falling
// back to the currently highlighted task when none are checked.
func (k *killPane) chosenTasks(items []loop.Task) []loop.Task {
	if len(items) == 0 {
		return nil
	}
	k.clamp(len(items))
	var chosen []loop.Task
	for _, t := range items {
		if _, ok := k.selected[t.ID()]; ok {
			chosen = append(chosen, t)
		}
	}
	if len(chosen) > 0 {
		return chosen
	}
	return []loop.Task{items[k.cursor]}
}

func (k *killPane) syncScroll(items []loop.Task, visibleRows int) {
	k.clamp(len(items))
	if visibleRows <= 0 || len(items) == 0 {
		k.scroll = 0
		return
	}
	if k.cursor < k.scroll {
		k.scroll = k.cursor
	}
	cardHeight := func(t loop.Task) int { return 1 + len(t.Runs()) }
	used := 0
	for i := k.scroll; i <= k.cursor; i++ {
		used += cardHeight(items[i])
	}
	for used > visibleRows && k.scroll < k.cursor {
		used -= cardHeight(items[k.scroll])
		k.scroll++
	}
}

func (m model) killPanel(l layout, g taskGroups) []string {
	rows := l.taskRows
	if l.lowerRows > 0 {
		rows += l.lowerRows + panelFrameRows
	}
	if m.lastPollErr != nil {
		rows++
	}
	if len(m.questions) > 0 {
		rows++
	}

	items := g.running
	hint := "no running tasks"
	if len(items) > 0 {
		hint = fmt.Sprintf("%d selected · %d running", m.killer.selectedCount(items), len(items))
	}

	pane := m.killer
	pane.syncScroll(items, rows)

	width := l.width - panelFrameCols
	body := m.underScene(m.killLines(pane, items, rows, width), rows, width)
	energy := 0.35
	if len(items) > 0 {
		energy = 1
	}
	return m.panel("Kill Running Tasks", tint(slate500, hint), body, l.width, rows, borderLook{energy: energy, pulse: 0, pulseColor: rose})
}

func (m model) killLines(k killPane, items []loop.Task, rows, width int) []string {
	if len(items) == 0 {
		lines := []string{
			"",
			fit(tint(slate500, "No tasks are currently running."), width),
			fit(tint(slate600, "Press esc to go back."), width),
		}
		return lines[:min(len(lines), rows)]
	}

	var cols pickerColumns
	for _, t := range items {
		cols.ref = max(cols.ref, visibleWidth(m.prRef(t.PR(), white)))
		cols.author = max(cols.author, visibleWidth(author(t.PR().Author(), 0)))
	}

	lines := make([]string, 0, rows)
	for i := k.scroll; i < len(items) && len(lines) < rows; i++ {
		t := items[i]
		_, checked := k.selected[t.ID()]
		lines = append(lines, m.killTaskRows(t, i == k.cursor, checked, cols, width)...)
	}
	return lines[:min(len(lines), rows)]
}

func (m model) killTaskRows(t loop.Task, focused, checked bool, cols pickerColumns, width int) []string {
	const (
		barDrift  = 0.25
		lift      = 0.35
		authorMin = 84
	)
	bar, mark := " ", tint(slate600, "○")
	refColor, titleColor := slate400, slate400
	if checked {
		mark = tint(rose, "◉")
		refColor, titleColor = rose, slate200
	}
	if focused {
		bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
		refColor, titleColor = refColor.mix(white, lift*2), white
	}

	title := oneLine(t.PR().Title())
	if title == "" {
		title = "(untitled)"
	}
	left := bar + " " + mark + "  " + tint(sky, m.spinner(t.ID())) + " " +
		pad(m.prRef(t.PR(), refColor), cols.ref) + "  " + tint(titleColor, title)

	var tags []string
	if width >= authorMin && cols.author > 0 {
		tags = append(tags, pad(author(t.PR().Author(), 0), cols.author))
	}
	took := formatTook(t.Duration(m.now))
	tags = append(tags, tint(slate200, strings.Repeat(" ", max(0, tookWidth-visibleWidth(took)))+took))

	head := spread(left, strings.Join(tags, "  "), width)
	if focused {
		head = onBackground(slate800, head)
	}
	lines := []string{head}

	runs := t.Runs()
	modelWidth, promptWidth := 0, 0
	for _, run := range runs {
		modelWidth = max(modelWidth, visibleWidth(run.Model())+2)
		promptWidth = max(promptWidth, visibleWidth(run.Prompt().Name()))
	}
	for i, run := range runs {
		branch := "├─ "
		if i == len(runs)-1 {
			branch = "╰─ "
		}
		look := lookOf(run.Model())
		row := "     " + tint(look.color, branch) + m.runMark(t, run) + " " +
			pad(bold(tint(look.color, look.glyph+" "+run.Model())), modelWidth)
		if len(runs) > 1 {
			row += strings.Repeat(" ", promptGap) + pad(tint(slate400, run.Prompt().Name()), promptWidth)
		}
		if err := run.Err(); err != nil {
			row += "  " + tint(rose, errorText(err))
		}
		right := ""
		if run.Status() != loop.StatusRunning {
			right = tint(statusColor(run.Status()), formatTook(run.Duration(m.now)))
		} else if width >= timeoutBarMin {
			right = m.pulseLine(t, i)
		}
		lines = append(lines, spread(row, right, width))
	}
	return lines
}

func (m model) killFooter(width int, g taskGroups) string {
	items := g.running
	actionLabel := "kill this one"
	if n := m.killer.selectedCount(items); n > 0 {
		actionLabel = fmt.Sprintf("kill %d", n)
	}
	keys := []string{
		keyHelp("enter", "") + tint(rose, actionLabel),
		keyHelp("space", "select"),
		keyHelp("a", "all"),
		keyHelp("↑↓", "move"),
		keyHelp("esc", "back"),
	}

	position := ""
	if n := len(items); n > 0 {
		cursor := min(max(0, m.killer.cursor), n-1)
		position = tint(slate500, fmt.Sprintf("%d/%d", cursor+1, n))
	}
	room := width
	if position != "" {
		room = max(0, width-visibleWidth(position)-1)
	}
	return spread(m.fitKeys(keys, room), position, width)
}
