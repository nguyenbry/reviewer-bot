package main

import (
	"fmt"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
)

// killEntry is one visual line in the Kill Running Tasks pane: either a PR
// task header (runIndex < 0, targeting every running run of that PR) or one
// nested prompt run row (runIndex >= 0).
type killEntry struct {
	task       loop.Task
	runIndex   int
	selectable bool
}

type killPane struct {
	cursor   int
	scroll   int
	selected map[runRef]struct{}
}

func newKillPane() killPane {
	return killPane{
		cursor:   0,
		scroll:   0,
		selected: make(map[runRef]struct{}),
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

func buildKillEntries(items []loop.Task) []killEntry {
	var entries []killEntry
	for _, t := range items {
		runs := t.Runs()
		entries = append(entries, killEntry{
			task:       t,
			runIndex:   -1,
			selectable: true,
		})
		multi := len(runs) > 1
		for i, run := range runs {
			entries = append(entries, killEntry{
				task:       t,
				runIndex:   i,
				selectable: multi && run.Status() == loop.StatusRunning,
			})
		}
	}
	return entries
}

func (k *killPane) clamp(entries []killEntry) {
	if len(entries) == 0 {
		k.cursor = 0
		k.scroll = 0
		return
	}
	k.cursor = min(max(0, k.cursor), len(entries)-1)
	if entries[k.cursor].selectable {
		return
	}
	for i := k.cursor; i >= 0; i-- {
		if entries[i].selectable {
			k.cursor = i
			return
		}
	}
	for i := k.cursor + 1; i < len(entries); i++ {
		if entries[i].selectable {
			k.cursor = i
			return
		}
	}
	k.cursor = 0
}

func (k *killPane) moveUp(items []loop.Task) {
	entries := buildKillEntries(items)
	k.clamp(entries)
	for i := k.cursor - 1; i >= 0; i-- {
		if entries[i].selectable {
			k.cursor = i
			return
		}
	}
}

func (k *killPane) moveDown(items []loop.Task) {
	entries := buildKillEntries(items)
	k.clamp(entries)
	for i := k.cursor + 1; i < len(entries); i++ {
		if entries[i].selectable {
			k.cursor = i
			return
		}
	}
}

func runningRunRefs(t loop.Task) []runRef {
	var refs []runRef
	for i, run := range t.Runs() {
		if run.Status() == loop.StatusRunning {
			refs = append(refs, runRef{task: t.ID(), run: i})
		}
	}
	return refs
}

func (k *killPane) taskSelectionState(t loop.Task) (checked, total int) {
	refs := runningRunRefs(t)
	total = len(refs)
	for _, ref := range refs {
		if _, ok := k.selected[ref]; ok {
			checked++
		}
	}
	return checked, total
}

func (k *killPane) toggleCurrent(items []loop.Task) {
	entries := buildKillEntries(items)
	if len(entries) == 0 {
		return
	}
	k.clamp(entries)
	cur := entries[k.cursor]
	if cur.runIndex < 0 {
		refs := runningRunRefs(cur.task)
		checked, total := k.taskSelectionState(cur.task)
		if total > 0 && checked == total {
			for _, ref := range refs {
				delete(k.selected, ref)
			}
			return
		}
		for _, ref := range refs {
			k.selected[ref] = struct{}{}
		}
		return
	}
	ref := runRef{task: cur.task.ID(), run: cur.runIndex}
	if _, ok := k.selected[ref]; ok {
		delete(k.selected, ref)
		return
	}
	k.selected[ref] = struct{}{}
}

func (k *killPane) toggleAll(items []loop.Task) {
	if len(items) == 0 {
		return
	}
	total, selected := k.runningCounts(items)
	if total > 0 && selected == total {
		clear(k.selected)
		return
	}
	for _, t := range items {
		for _, ref := range runningRunRefs(t) {
			k.selected[ref] = struct{}{}
		}
	}
}

func (k *killPane) runningCounts(items []loop.Task) (total, selected int) {
	for _, t := range items {
		checked, n := k.taskSelectionState(t)
		total += n
		selected += checked
	}
	return total, selected
}

// chosenTargets returns all checked running targets (collapsing to KillTask
// when every running run of a task is checked), falling back to the currently
// highlighted task or individual run when nothing is checked.
func (k *killPane) chosenTargets(items []loop.Task) []loop.KillTarget {
	entries := buildKillEntries(items)
	if len(entries) == 0 {
		return nil
	}
	k.clamp(entries)

	var chosen []loop.KillTarget
	for _, t := range items {
		refs := runningRunRefs(t)
		if len(refs) == 0 {
			continue
		}
		checked, total := k.taskSelectionState(t)
		switch checked {
		case 0:
		case total:
			chosen = append(chosen, loop.KillTask(t.ID()))
		default:
			for _, ref := range refs {
				if _, ok := k.selected[ref]; ok {
					chosen = append(chosen, loop.KillRun(t.ID(), ref.run))
				}
			}
		}
	}
	if len(chosen) > 0 {
		return chosen
	}

	cur := entries[k.cursor]
	if cur.runIndex < 0 {
		return []loop.KillTarget{loop.KillTask(cur.task.ID())}
	}
	return []loop.KillTarget{loop.KillRun(cur.task.ID(), cur.runIndex)}
}

func (k *killPane) syncScroll(entries []killEntry, visibleRows int) {
	k.clamp(entries)
	if visibleRows <= 0 || len(entries) <= visibleRows {
		k.scroll = 0
		return
	}
	if k.cursor < k.scroll {
		k.scroll = k.cursor
	}
	focusBottom := k.cursor
	// Keep a single-run task's read-only run row visible beneath its header.
	if k.cursor+1 < len(entries) && !entries[k.cursor+1].selectable && entries[k.cursor].runIndex < 0 && len(entries[k.cursor].task.Runs()) == 1 {
		focusBottom = k.cursor + 1
	}
	if focusBottom >= k.scroll+visibleRows {
		k.scroll = focusBottom - visibleRows + 1
	}
	maxScroll := len(entries) - visibleRows
	if k.scroll > maxScroll {
		k.scroll = maxScroll
	}
}

func (m model) killPanel(l layout, g taskGroups) []string {
	rows := m.fullPanelRows(l)

	items := g.running
	entries := buildKillEntries(items)
	hint := "no running tasks"
	if len(items) > 0 {
		totalRuns, selectedRuns := m.killer.runningCounts(items)
		hint = fmt.Sprintf("%d selected · %d running", selectedRuns, totalRuns)
	}

	pane := m.killer
	pane.syncScroll(entries, rows)

	width := l.width - panelFrameCols
	body := m.underScene(m.killLines(pane, items, entries, rows, width), rows, width)
	energy := 0.35
	if len(items) > 0 {
		energy = 1
	}
	return m.panel("Kill Running Tasks", tint(slate500, hint), body, l.width, rows, borderLook{energy: energy, pulse: 0, pulseColor: rose})
}

func (m model) killLines(k killPane, items []loop.Task, entries []killEntry, rows, width int) []string {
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

	// Precompute per-task run column widths so nested runs stay aligned even
	// when scrolled partway through a task.
	type runCols struct {
		model  int
		prompt int
	}
	byTask := make(map[uint64]runCols, len(items))
	for _, t := range items {
		var rc runCols
		for _, run := range t.Runs() {
			rc.model = max(rc.model, visibleWidth(run.Model())+2)
			rc.prompt = max(rc.prompt, visibleWidth(run.Prompt().Name()))
		}
		byTask[t.ID()] = rc
	}

	end := min(len(entries), k.scroll+rows)
	lines := make([]string, 0, rows)
	for i := k.scroll; i < end; i++ {
		entry := entries[i]
		focused := i == k.cursor
		if entry.runIndex < 0 {
			checked, total := k.taskSelectionState(entry.task)
			lines = append(lines, m.killTaskHeaderRow(entry.task, focused, checked, total, cols, width))
			continue
		}
		_, checked := k.selected[runRef{task: entry.task.ID(), run: entry.runIndex}]
		rc := byTask[entry.task.ID()]
		lines = append(lines, m.killRunRow(entry.task, entry.runIndex, entry.selectable, focused, checked, rc.model, rc.prompt, width))
	}
	return lines[:min(len(lines), rows)]
}

func (m model) killTaskHeaderRow(t loop.Task, focused bool, checked, total int, cols pickerColumns, width int) string {
	const (
		barDrift  = 0.25
		lift      = 0.35
		authorMin = 84
	)
	bar, mark := " ", tint(slate600, "○")
	refColor, titleColor := slate400, slate400
	switch {
	case total > 0 && checked == total:
		mark = tint(rose, "◉")
		refColor, titleColor = rose, slate200
	case checked > 0:
		mark = tint(amber, "◐")
		refColor, titleColor = amber, slate200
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
	if len(t.Runs()) > 1 {
		tags = append(tags, tint(slate500, fmt.Sprintf("all %d runs", total)))
	}
	if width >= authorMin && cols.author > 0 {
		tags = append(tags, pad(author(t.PR().Author(), 0), cols.author))
	}
	took := formatTook(t.Duration(m.now))
	tags = append(tags, tint(slate200, strings.Repeat(" ", max(0, tookWidth-visibleWidth(took)))+took))

	head := spread(left, strings.Join(tags, "  "), width)
	if focused {
		return onBackground(slate800, head)
	}
	return head
}

func (m model) killRunRow(t loop.Task, runIndex int, selectable, focused, checked bool, modelWidth, promptWidth, width int) string {
	const (
		barDrift = 0.25
		lift     = 0.35
	)
	runs := t.Runs()
	run := runs[runIndex]
	branch := "├─ "
	if runIndex == len(runs)-1 {
		branch = "╰─ "
	}
	look := lookOf(run.Model())

	prefix := "     "
	if selectable {
		bar, mark := " ", tint(slate600, "○")
		if checked {
			mark = tint(rose, "◉")
		}
		if focused {
			bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
		}
		prefix = bar + "  " + mark + " "
	}

	modelColor := look.color
	promptColor := slate400
	if checked {
		modelColor = modelColor.mix(rose, lift)
		promptColor = slate200
	}
	if focused {
		modelColor = modelColor.mix(white, lift)
		promptColor = white
	}

	row := prefix + tint(look.color, branch) + m.runMark(t, run) + " " +
		pad(bold(tint(modelColor, look.glyph+" "+run.Model())), modelWidth)
	if len(runs) > 1 || len(m.prompts) > 1 {
		row += strings.Repeat(" ", promptGap) + pad(tint(promptColor, run.Prompt().Name()), promptWidth)
	}
	if err := run.Err(); err != nil {
		row += "  " + tint(rose, errorText(err))
	}
	right := ""
	if run.Status() != loop.StatusRunning {
		right = tint(statusColor(run.Status()), formatTook(run.Duration(m.now)))
	} else if width >= timeoutBarMin {
		right = m.pulseLine(t, runIndex)
	}
	line := spread(row, right, width)
	if focused {
		return onBackground(slate800, line)
	}
	return line
}

func (m model) killFooter(width int, g taskGroups) string {
	items := g.running
	entries := buildKillEntries(items)
	pane := m.killer
	pane.clamp(entries)

	actionLabel := "kill this one"
	if _, selectedRuns := pane.runningCounts(items); selectedRuns > 0 {
		if selectedRuns == 1 {
			actionLabel = "kill 1 run"
		} else {
			actionLabel = fmt.Sprintf("kill %d runs", selectedRuns)
		}
	} else if len(entries) > 0 {
		cur := entries[pane.cursor]
		if cur.runIndex >= 0 {
			actionLabel = "kill " + cur.task.Runs()[cur.runIndex].Prompt().Name()
		} else if n := len(runningRunRefs(cur.task)); n > 1 {
			actionLabel = fmt.Sprintf("kill PR #%d (%d runs)", cur.task.PR().Number(), n)
		}
	}

	keys := []string{
		keyHelp("enter", "") + tint(rose, actionLabel),
		keyHelp("space", "select"),
		keyHelp("a", "all"),
		keyHelp("↑↓", "move"),
		keyHelp("esc", "back"),
	}

	position := ""
	if len(entries) > 0 {
		selectableTotal, selectablePos := 0, 0
		for i, e := range entries {
			if !e.selectable {
				continue
			}
			selectableTotal++
			if i == pane.cursor {
				selectablePos = selectableTotal
			}
		}
		if selectableTotal > 0 {
			position = tint(slate500, fmt.Sprintf("%d/%d", selectablePos, selectableTotal))
		}
	}
	room := width
	if position != "" {
		room = max(0, width-visibleWidth(position)-1)
	}
	return spread(m.fitKeys(keys, room), position, width)
}
