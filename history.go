package main

import (
	"fmt"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
)

type tasksDeletedMsg struct {
	ids     []uint64
	removed int64
	err     error
}

type historySaveFailedMsg struct {
	taskID uint64
	err    error
}

type historyPane struct {
	cursor   int
	scroll   int
	selected map[uint64]struct{}
	deleting bool
	err      error
}

func newHistoryPane() historyPane {
	return historyPane{
		cursor:   0,
		scroll:   0,
		selected: make(map[uint64]struct{}),
		deleting: false,
		err:      nil,
	}
}

func (h *historyPane) open() {
	h.cursor = 0
	h.scroll = 0
	clear(h.selected)
	h.err = nil
}

func (h *historyPane) reset() {
	clear(h.selected)
	h.err = nil
}

func (h *historyPane) clamp(n int) {
	if n <= 0 {
		h.cursor = 0
		h.scroll = 0
		return
	}
	h.cursor = min(max(0, h.cursor), n-1)
}

func (h *historyPane) moveUp(n int) {
	h.clamp(n)
	if n == 0 {
		return
	}
	h.cursor = max(0, h.cursor-1)
}

func (h *historyPane) moveDown(n int) {
	h.clamp(n)
	if n == 0 {
		return
	}
	h.cursor = min(n-1, h.cursor+1)
}

func (h *historyPane) toggleCurrent(items []loop.Task) {
	if len(items) == 0 {
		return
	}
	h.clamp(len(items))
	id := items[h.cursor].ID()
	if _, ok := h.selected[id]; ok {
		delete(h.selected, id)
		return
	}
	h.selected[id] = struct{}{}
}

func (h *historyPane) toggleAll(items []loop.Task) {
	if len(items) == 0 {
		return
	}
	if h.selectedCount(items) == len(items) {
		clear(h.selected)
		return
	}
	for _, t := range items {
		h.selected[t.ID()] = struct{}{}
	}
}

func (h *historyPane) selectedCount(items []loop.Task) int {
	count := 0
	for _, t := range items {
		if _, ok := h.selected[t.ID()]; ok {
			count++
		}
	}
	return count
}

// chosenIDs returns all checked task IDs in displayed order. When none are
// checked, it falls back to the currently highlighted task.
func (h *historyPane) chosenIDs(items []loop.Task) []uint64 {
	if len(items) == 0 {
		return nil
	}
	h.clamp(len(items))
	var ids []uint64
	for _, t := range items {
		if _, ok := h.selected[t.ID()]; ok {
			ids = append(ids, t.ID())
		}
	}
	if len(ids) > 0 {
		return ids
	}
	return []uint64{items[h.cursor].ID()}
}

func (h *historyPane) prune(remaining []loop.Task) {
	live := make(map[uint64]struct{}, len(remaining))
	for _, t := range remaining {
		live[t.ID()] = struct{}{}
	}
	for id := range h.selected {
		if _, ok := live[id]; !ok {
			delete(h.selected, id)
		}
	}
	h.clamp(len(remaining))
}

func (h *historyPane) syncScroll(total, visibleRows int) {
	h.clamp(total)
	if visibleRows <= 0 || total <= visibleRows {
		h.scroll = 0
		return
	}
	if h.cursor < h.scroll {
		h.scroll = h.cursor
	}
	if h.cursor >= h.scroll+visibleRows {
		h.scroll = h.cursor - visibleRows + 1
	}
	maxScroll := total - visibleRows
	if h.scroll > maxScroll {
		h.scroll = maxScroll
	}
}

func (m model) historyPanel(l layout, g taskGroups) []string {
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

	items := g.finished
	hint := "no saved reviews"
	switch {
	case m.history.deleting:
		hint = "deleting…"
	case len(items) > 0:
		hint = fmt.Sprintf("%d selected · %d saved", m.history.selectedCount(items), len(items))
	}

	pane := m.history
	listRows := rows
	if pane.err != nil && listRows > 1 {
		listRows -= 2
	}
	pane.syncScroll(len(items), max(1, listRows))

	width := l.width - panelFrameCols
	body := m.underScene(m.historyLines(pane, items, rows, width), rows, width)
	energy := 0.35
	if len(items) > 0 {
		energy = 1
	}
	return m.panel("Wipe Review History", tint(slate500, hint), body, l.width, rows, borderLook{energy: energy, pulse: 0, pulseColor: rose})
}

func (m model) historyLines(h historyPane, items []loop.Task, rows, width int) []string {
	var lines []string
	if h.err != nil {
		lines = append(lines, fit(tint(rose, "▲ Could not delete reviews: "+errorText(h.err)), width), "")
	}
	if len(items) == 0 {
		lines = append(lines, "", fit(tint(slate500, "No finished reviews saved yet."), width), fit(tint(slate600, "Press esc to go back."), width))
		return lines[:min(len(lines), rows)]
	}

	var cols pickerColumns
	for _, t := range items {
		cols.ref = max(cols.ref, visibleWidth(m.prRef(t.PR(), white)))
		cols.author = max(cols.author, visibleWidth(author(t.PR().Author(), 0)))
	}

	avail := max(0, rows-len(lines))
	end := min(len(items), h.scroll+avail)
	for i := h.scroll; i < end; i++ {
		t := items[i]
		_, checked := h.selected[t.ID()]
		lines = append(lines, m.historyRow(t, i == h.cursor, checked, cols, width))
	}
	return lines[:min(len(lines), rows)]
}

func (m model) historyRow(t loop.Task, focused, checked bool, cols pickerColumns, width int) string {
	const (
		barDrift   = 0.25
		lift       = 0.35
		authorMin  = 90
		detailsMin = 62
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
	status := tint(statusColor(t.Status()), statusMark(t.Status()))
	left := bar + " " + mark + "  " + status + " " + pad(m.prRef(t.PR(), refColor), cols.ref) + "  " + tint(titleColor, title)

	var tags []string
	if width >= detailsMin {
		tags = append(tags, modelGlyphs(t))
		took := formatTook(t.Duration(m.now))
		tags = append(tags, tint(slate500, strings.Repeat(" ", max(0, tookWidth-visibleWidth(took)))+took))
	}
	if width >= timeoutBarMin && !t.StartedAt().IsZero() {
		const clockColWidth = 8 // "12:59 PM"
		clock, half, _ := strings.Cut(t.StartedAt().Local().Format("3:04 PM"), " ")
		formatted := clock + " " + half
		tags = append(tags, blank(max(0, clockColWidth-len(formatted)))+tint(slate400, clock)+" "+tint(slate600, half))
	}
	if width >= authorMin && cols.author > 0 {
		tags = append(tags, pad(author(t.PR().Author(), 0), cols.author))
	}
	if !t.FinishedAt().IsZero() {
		age := formatRelativeAge(m.now, t.FinishedAt())
		tags = append(tags, strings.Repeat(" ", max(0, pickerAgeWidth-visibleWidth(age)))+tint(slate600, age))
	}

	right := strings.Join(tags, "  ")
	row := spread(left, right, width)
	if focused {
		return onBackground(slate800, row)
	}
	return row
}

func (m model) historyFooter(width int, g taskGroups) string {
	items := g.finished
	actionLabel := "delete this one"
	if n := m.history.selectedCount(items); n > 0 {
		actionLabel = fmt.Sprintf("delete %d", n)
	}
	keys := []string{
		keyHelp("enter", "") + tint(rose, actionLabel),
		keyHelp("space", "select"),
		keyHelp("a", "all"),
		keyHelp("↑↓", "move"),
		keyHelp("esc", "back"),
	}
	if m.history.deleting {
		keys = []string{tint(rose, m.spinner(0)) + tint(slate400, " deleting selected reviews…")}
	}

	position := ""
	if n := len(items); n > 0 {
		cursor := min(max(0, m.history.cursor), n-1)
		position = tint(slate500, fmt.Sprintf("%d/%d", cursor+1, n))
	}
	room := width
	if position != "" {
		room = max(0, width-visibleWidth(position)-1)
	}
	return spread(m.fitKeys(keys, room), position, width)
}
