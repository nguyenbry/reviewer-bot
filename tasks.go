package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
)

// taskGroups sorts tasks by what they need from the viewer: running in the
// order they started, then queued in line order, then finished, latest first.
type taskGroups struct {
	running  []loop.Task
	queued   []loop.Task
	finished []loop.Task
	failed   int
}

func (m model) groups() taskGroups {
	var g taskGroups
	for _, t := range m.tasks {
		switch t.Status() {
		case loop.StatusRunning:
			g.running = append(g.running, t)
		case loop.StatusPending:
			g.queued = append(g.queued, t)
		case loop.StatusSuccess:
			g.finished = append(g.finished, t)
		case loop.StatusError:
			g.finished = append(g.finished, t)
			g.failed++
		}
	}
	slices.SortStableFunc(g.finished, func(a, b loop.Task) int {
		return b.FinishedAt().Compare(a.FinishedAt())
	})
	return g
}

// pulse is the color of the latest finished task and how brightly it still
// glows. Borders and the header line pick it up, so a result is hard to miss.
func (m model) pulse(g taskGroups) (rgb, float64) {
	if len(g.finished) == 0 {
		return emerald, 0
	}
	latest := g.finished[0]
	return statusColor(latest.Status()), m.glow(latest.FinishedAt())
}

func (m model) tasksPanel(l layout, g taskGroups) []string {
	const idleEnergy = 0.22
	hint := "waiting for pull requests"
	if len(m.tasks) > 0 {
		hint = fmt.Sprintf("%d total", len(m.tasks))
	}
	look := borderLook{energy: idleEnergy, pulse: 0, pulseColor: emerald}
	if len(g.running) > 0 {
		look.energy = 1
	}
	look.pulseColor, look.pulse = m.pulse(g)
	body := m.taskLines(g, l.taskRows, l.width-panelFrameCols)
	return m.panel("Reviews", tint(slate500, hint), body, l.width, l.taskRows, look)
}

func (m model) taskLines(g taskGroups, rows, width int) []string {
	if len(m.tasks) == 0 {
		return m.welcome(rows, width)
	}

	budget := newOutputBudget(g, rows)
	var active [][]string
	for _, t := range g.running {
		active = append(active, m.runningCard(t, width, &budget))
	}
	if len(g.queued) > 0 {
		queued := make([]string, 0, len(g.queued))
		for _, t := range g.queued {
			queued = append(queued, m.queuedRow(t, width))
		}
		active = append(active, queued)
	}

	// Leave a blank row after each active block when there's room to spare.
	used := 0
	for _, block := range active {
		used += len(block)
	}
	airy := used+len(active) <= rows
	var lines []string
	for _, block := range active {
		lines = append(lines, block...)
		if airy {
			lines = append(lines, "")
		}
	}
	for _, t := range g.finished {
		if len(lines) >= rows {
			break
		}
		lines = append(lines, m.finishedRows(t, width)...)
	}
	lines = lines[:min(len(lines), rows)]

	if len(active) == 0 {
		return m.overWave(lines, rows, width)
	}
	return lines
}

// overWave puts the wave at the bottom of a panel whose lines leave room for it.
func (m model) overWave(lines []string, rows, width int) []string {
	free := rows - len(lines) - 1
	if free < waveMinRows {
		return lines
	}
	height := min(free, waveMaxRows)
	lines = append(lines, make([]string, rows-len(lines)-height)...)
	return append(lines, wave(width, height, m.seconds())...)
}

// welcome fills the panel before the first task: a greeting over the wave.
func (m model) welcome(rows, width int) []string {
	const (
		waveShare = 2
		bright    = 0.5
	)
	greeting := []string{
		bold(shimmer("Listening for pull requests", slate400, white, m.seconds())),
		m.nextCheck(),
	}
	if m.loadPRs != nil {
		greeting = append(greeting, "", tint(slate500, "press ")+bold(tint(violet.mix(white, bright), "p"))+tint(slate500, " to pick one yourself"))
	}

	height := min(rows/waveShare, waveMaxRows)
	if height < waveMinRows {
		height = 0
	}
	top := max(0, (rows-height-len(greeting)+1)/2)
	lines := make([]string, top, rows)
	for _, line := range greeting {
		lines = append(lines, strings.Repeat(" ", max(0, (width-visibleWidth(line))/2))+line)
	}
	if blank := rows - height - len(lines); blank > 0 {
		lines = append(lines, make([]string, blank)...)
	}
	return append(lines, wave(width, height, m.seconds())...)
}

// outputBudget shares the rows left for trailing output between the runs that
// have some, so one run's output can't push another running task off the panel.
type outputBudget struct {
	rows int
	runs int
}

func newOutputBudget(g taskGroups, maxRows int) outputBudget {
	// Keep gaps between tasks and a little history when every run can still
	// show a few lines.
	const (
		history  = 2
		fewLines = 2
	)
	budget := outputBudget{rows: maxRows, runs: 0}
	for _, t := range g.running {
		runs := t.Runs()
		budget.rows -= 1 + len(runs)
		for _, run := range runs {
			if len(run.Output()) > 0 {
				budget.runs++
			}
		}
	}
	extras := len(g.running) + min(len(g.finished), history)
	if budget.rows-extras >= budget.runs*fewLines {
		budget.rows -= extras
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

// runningCard draws a running task with each of its runs nested below it.
func (m model) runningCard(t loop.Task, width int, budget *outputBudget) []string {
	right := tint(slate200, formatTook(t.Duration(m.now)))
	right = strings.Repeat(" ", max(0, tookWidth-visibleWidth(right))) + right
	if width >= timeoutBarMin {
		right = m.timeoutBar(t) + " " + right
	}
	lines := []string{spread(tint(sky, m.spinner(t.ID()))+" "+m.prLabel(t.PR(), white, slate200), right, width)}

	runs := t.Runs()
	modelWidth, promptWidth := 0, 0
	for _, run := range runs {
		modelWidth = max(modelWidth, visibleWidth(run.Model())+2)
		promptWidth = max(promptWidth, visibleWidth(run.Prompt().Name()))
	}
	for i, run := range runs {
		branch, stem := "├─ ", "│  "
		if i == len(runs)-1 {
			branch, stem = "╰─ ", "   "
		}
		look := lookOf(run.Model())
		glow := m.glow(run.FinishedAt())

		row := "  " + tint(look.color, branch) + m.runMark(t, run) + " " +
			pad(bold(tint(look.color.mix(white, glow), look.glyph+" "+run.Model())), modelWidth)
		if len(runs) > 1 {
			row += strings.Repeat(" ", promptGap) + pad(tint(slate400.mix(white, glow), run.Prompt().Name()), promptWidth)
		}
		if err := run.Err(); err != nil {
			row += "  " + tint(rose, errorText(err))
		}
		took := ""
		if run.Status() != loop.StatusRunning {
			took = tint(statusColor(run.Status()).mix(slate500, 1-glow), formatTook(run.Duration(m.now)))
		}
		lines = append(lines, spread(row, took, width))
		lines = append(lines, m.outputTrail(run, "  "+tint(look.color, stem)+"   ", budget)...)
	}
	return lines
}

// outputTrail draws the latest output lines, older ones sinking into the dark
// and light sweeping across the newest.
func (m model) outputTrail(run loop.Run, indent string, budget *outputBudget) []string {
	const deepest = 0.75
	out := run.Output()
	if len(out) == 0 {
		return nil
	}
	out = out[len(out)-budget.take(len(out)):]
	lines := make([]string, 0, len(out))
	for i, line := range out {
		if i == len(out)-1 {
			lines = append(lines, indent+shimmer(line, slate400, white, m.seconds()))
			continue
		}
		age := float64(len(out)-1-i) / float64(loop.MaxTrailingOutputLines)
		lines = append(lines, indent+tint(slate500.mix(ink, age*deepest), line))
	}
	return lines
}

// timeoutBar shows how much of the per-run timeout is used. It warms up as the
// timeout gets close.
func (m model) timeoutBar(t loop.Task) string {
	const (
		warmFrom = 0.65
		warmTo   = 0.90
		stretch  = 26.0
		drift    = 0.15
	)
	used := min(float64(t.Duration(m.now))/float64(m.taskTimeout), 1)
	halves := int(used * timeoutBarWidth * 2)
	bar := strings.Repeat("━", halves/2)
	if halves%2 == 1 {
		bar += "╸"
	}
	filled := paint(bar, func(i int) rgb {
		c := aurora.at(float64(i)/stretch - m.seconds()*drift)
		c = c.mix(amber, (used-warmFrom)/(warmTo-warmFrom))
		return c.mix(rose, (used-warmTo)/(1-warmTo))
	})
	return filled + tint(slate700, strings.Repeat("─", timeoutBarWidth-visibleWidth(bar)))
}

func (m model) queuedRow(t loop.Task, width int) string {
	waited := "queued"
	if age := formatRelativeAge(m.now, t.EnqueuedAt()); age != "now" {
		waited += " " + age
	}
	right := modelGlyphs(t) + "  " + tint(slate500, waited)
	return spread(tint(amber, "◷")+" "+m.prLabel(t.PR(), slate200, slate400), right, width)
}

// finishedRows draws a finished task as one quiet row that glows when it is
// new. A failed task also keeps a row for each run that failed.
func (m model) finishedRows(t loop.Task, width int) []string {
	glow := m.glow(t.FinishedAt())
	c := statusColor(t.Status())
	took := tint(slate500.mix(c, glow), formatTook(t.Duration(m.now)))
	ago := formatRelativeAge(m.now, t.FinishedAt())
	if ago != "now" {
		ago += " ago"
	}
	right := modelGlyphs(t) +
		strings.Repeat(" ", max(1, tookWidth-visibleWidth(took))) + took +
		tint(slate600, strings.Repeat(" ", max(1, agoWidth-visibleWidth(ago)))+ago)
	lines := []string{spread(
		tint(c, statusMark(t.Status()))+" "+m.prLabel(t.PR(), slate400.mix(c, glow), slate500.mix(white, glow)), right, width,
	)}

	for _, run := range t.Runs() {
		if run.Err() == nil {
			continue
		}
		look := lookOf(run.Model())
		row := "  " + tint(look.color, "╰─ ") + m.runName(t, run)
		lines = append(lines, fit(row+"  "+tint(rose, errorText(run.Err())), width))
	}
	return lines
}

func (m model) runMark(t loop.Task, run loop.Run) string {
	if run.Status() == loop.StatusRunning {
		return tint(lookOf(run.Model()).color, m.spinner(t.ID()+uint64(len(run.Model()))))
	}
	return tint(statusColor(run.Status()), statusMark(run.Status()))
}

func statusMark(s loop.Status) string {
	switch s {
	case loop.StatusPending:
		return "◷"
	case loop.StatusRunning:
		return "●"
	case loop.StatusSuccess:
		return "✓"
	case loop.StatusError:
		return "✗"
	}
	return "?"
}

func statusColor(s loop.Status) rgb {
	switch s {
	case loop.StatusPending:
		return amber
	case loop.StatusRunning:
		return sky
	case loop.StatusSuccess:
		return emerald
	case loop.StatusError:
		return rose
	}
	return slate400
}

func modelGlyphs(t loop.Task) string {
	glyphs := make([]string, 0, len(t.Runs()))
	for _, run := range t.Runs() {
		look := lookOf(run.Model())
		glyphs = append(glyphs, tint(look.color, look.glyph))
	}
	return strings.Join(glyphs, " ")
}
