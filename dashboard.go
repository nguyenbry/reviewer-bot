package main

import (
	"fmt"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	defaultWidth  = 100
	defaultHeight = 30

	maxContentWidth = 180
	sideMargin      = 2
	marginMinWidth  = 70

	// panelFrameCols and panelFrameRows are what a panel's border and padding
	// take from its body.
	panelFrameCols = 4
	panelFrameRows = 2

	headerRows     = 3
	fixedRows      = 1 + headerRows + 1 // top margin, header, footer
	logoMinWidth   = 92
	logoMinHeight  = 28
	lowerMinRoom   = 13
	lowerShare     = 3 // the lower panels get a third of the room
	lowerMinRows   = 3
	lowerMaxRows   = 8
	modelsWidth    = 46
	modelsMinWidth = 120

	maxSlotDots     = 10
	tookWidth       = 7
	agoWidth        = 8
	timeoutBarWidth = 18
	timeoutBarMin   = 72
	promptGap       = 2

	waveMinRows = 4
	waveMaxRows = 9
)

// spinnerFrames advance by the clock, spinnerRate frames a second.
const spinnerRate = 12

var spinnerFrames = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// layout is how the terminal's space is divided for one frame.
type layout struct {
	margin    int
	width     int
	logo      bool
	taskRows  int
	lowerRows int // rows inside the Activity and Models panels, 0 when hidden
	models    bool
}

func (m model) layout() layout {
	width, height := m.width, m.height
	if width <= 0 {
		width = defaultWidth
	}
	if height <= 0 {
		height = defaultHeight
	}

	content := width
	if width >= marginMinWidth {
		content = min(width-2*sideMargin, maxContentWidth)
	}
	room := height - fixedRows - panelFrameRows
	if m.lastPollErr != nil {
		room--
	}
	lower := 0
	if room >= lowerMinRoom {
		lower = min(max((room-panelFrameRows)/lowerShare, lowerMinRows), lowerMaxRows)
		room -= lower + panelFrameRows
	}
	return layout{
		margin:    (width - content) / 2,
		width:     content,
		logo:      content >= logoMinWidth && height >= logoMinHeight,
		taskRows:  max(1, room),
		lowerRows: lower,
		models:    content >= modelsMinWidth && lower >= len(m.shares),
	}
}

func (m model) View() tea.View {
	l, g := m.layout(), m.groups()

	lines := append([]string{""}, m.header(l, g)...)
	switch m.screen {
	case pickerScreen:
		lines = append(lines, m.pickerPanel(l)...)
		lines = append(lines, m.pickerFooter(l.width))
	case dashboardScreen:
		if m.lastPollErr != nil {
			lines = append(lines, m.pollErrorBanner(l.width))
		}
		lines = append(lines, m.tasksPanel(l, g)...)
		lines = append(lines, m.lowerPanels(l)...)
		lines = append(lines, m.footer(l.width, g))
	}

	margin := strings.Repeat(" ", l.margin)
	for i, line := range lines {
		lines[i] = margin + line
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	v.WindowTitle = "reviewer-bot"
	if n := len(g.running); n > 0 {
		v.WindowTitle = fmt.Sprintf("● %d running · reviewer-bot", n)
	}
	return v
}

func (m model) header(l layout, g taskGroups) []string {
	const gap = 3
	chips := m.chips(g, true)
	if !l.logo {
		brand := bold(paint("✦ reviewer-bot", func(i int) rgb { return m.logoColor(i, 0) }))
		if visibleWidth(brand)+gap+visibleWidth(chips) > l.width {
			chips = m.chips(g, false)
		}
		return []string{
			spread(brand, chips, l.width),
			spread(m.repoLabel(), m.headerInfo(g, l.width-visibleWidth(m.repoLabel())-gap, false), l.width),
			m.hairline(l.width, g),
		}
	}
	rows := make([]string, 0, headerRows)
	room := l.width - visibleWidth(wordmark[0]) - gap
	for y, right := range []string{chips, m.headerInfo(g, room, true)} {
		rows = append(rows, spread(paint(wordmark[y], func(i int) rgb { return m.logoColor(i, y) }), right, l.width))
	}
	return append(rows, m.hairline(l.width, g))
}

// logoColor drifts the ring across the logo, which lights up left to right at
// startup.
func (m model) logoColor(x, y int) rgb {
	const (
		stretch  = 62.0
		slant    = 3
		drift    = 0.06
		litWidth = 60.0
		edge     = 8.0
	)
	lit := m.seconds() / revealTime.Seconds() * litWidth
	c := aurora.at(float64(x+slant*y)/stretch - m.seconds()*drift)
	return ink.mix(c, (lit-float64(x))/edge)
}

// chips counts tasks by status, with words when there is room for them.
func (m model) chips(g taskGroups, words bool) string {
	chip := func(c rgb, mark string, count int, label string) string {
		text := fmt.Sprintf("%s %d", mark, count)
		if words {
			text += " " + label
		}
		if count == 0 {
			return tint(slate600, text)
		}
		return bold(tint(c, text))
	}
	mark := "●"
	if len(g.running) > 0 {
		mark = m.spinner(0)
	}
	return strings.Join([]string{
		chip(sky, mark, len(g.running), "running"),
		chip(amber, "◷", len(g.queued), "queued"),
		chip(emerald, "✓", len(g.finished)-g.failed, "ok"),
		chip(rose, "✗", g.failed, "failed"),
	}, "   ")
}

func (m model) repoLabel() string {
	if len(m.repos) == 1 {
		return tint(slate400, m.repos[0].FullName())
	}
	return tint(slate400, fmt.Sprintf("%d repos", len(m.repos)))
}

// headerInfo joins the pieces that fit in width, most useful last to drop.
func (m model) headerInfo(g taskGroups, width int, withRepo bool) string {
	pieces := []string{m.nextCheck(), m.slots(len(g.running))}
	if withRepo {
		pieces = append(pieces, m.repoLabel())
	}
	const sep = "   "
	info := ""
	for _, piece := range pieces {
		joined := piece
		if info != "" {
			joined = piece + sep + info
		}
		if visibleWidth(joined) > width {
			break
		}
		info = joined
	}
	return info
}

// slots shows the concurrency limit as dots, one lit for each running task.
func (m model) slots(running int) string {
	if m.maxConcur > maxSlotDots {
		return tint(slate400, fmt.Sprintf("%d/%d slots", running, m.maxConcur))
	}
	const spacing = 0.12
	var b strings.Builder
	for i := range m.maxConcur {
		if i < running {
			b.WriteString(tint(aurora.at(float64(i)*spacing-m.seconds()*spacing), "● "))
		} else {
			b.WriteString(tint(slate600, "○ "))
		}
	}
	return b.String() + tint(slate500, "slots")
}

func (m model) nextCheck() string {
	if m.lastPollAt.IsZero() {
		return tint(slate500, "first check…")
	}
	left := m.lastPollAt.Add(m.pollInterval).Sub(m.now)
	if left <= 0 {
		return tint(slate400, "checking…")
	}
	return tint(slate500, "next check ") + tint(slate200, formatTook(left+time.Second-1))
}

// hairline is the rule under the header. While reviews run, a comet crosses it.
func (m model) hairline(width int, g taskGroups) string {
	const (
		stretch = 120.0
		drift   = 0.05
		speed   = 46.0
		rest    = 50
		tail    = 16.0
		base    = 0.30
	)
	head := math.Mod(m.seconds()*speed, float64(width+rest))
	pulseColor, pulse := m.pulse(g)
	return paint(strings.Repeat("─", width), func(i int) rgb {
		hue := aurora.at(float64(i)/stretch - m.seconds()*drift)
		c := slate700.mix(hue, base)
		if behind := head - float64(i); len(g.running) > 0 && behind >= 0 {
			c = c.mix(hue.mix(white, math.Exp(-behind)), math.Exp(-behind/tail))
		}
		return c.mix(pulseColor, pulse)
	})
}

func (m model) pollErrorBanner(width int) string {
	const bg = 0.82
	text := " ▲ poll error: " + errorText(m.lastPollErr) + " (still listening)"
	return onBackground(rose.mix(ink, bg), pad(bold(tint(rose, fit(text, width))), width))
}

// borderLook is how a panel's border glows. energy is how far it leaves gray
// for the drifting ring, and pulse mixes in pulseColor.
type borderLook struct {
	energy     float64
	pulse      float64
	pulseColor rgb
}

// panel frames body in a box exactly width wide with rows lines inside.
func (m model) panel(title, hint string, body []string, width, rows int, look borderLook) []string {
	const (
		stretch = 130.0
		slant   = 3
		drift   = 0.07
		lighten = 0.35
		corners = 6 // "╭─ " before the title, " " after it, "─╮" at the end
		minFill = 2
	)
	edge := func(x, y int) rgb {
		hue := aurora.at(float64(x+slant*y)/stretch - m.seconds()*drift)
		return slate700.mix(hue, look.energy).mix(look.pulseColor, look.pulse)
	}
	stroke := func(s string, x, y int) string {
		return paint(s, func(i int) rgb { return edge(x+i, y) })
	}

	heading := bold(paint(title, func(i int) rgb {
		return slate400.mix(edge(i, 0).mix(white, lighten), look.energy)
	}))
	if hint != "" {
		hint = " " + fit(hint, width-visibleWidth(title)-corners-minFill-2) + " "
	}
	fill := max(0, width-visibleWidth(title)-visibleWidth(hint)-corners)
	fillFrom := visibleWidth(title) + panelFrameCols
	lines := make([]string, 0, rows+panelFrameRows)
	lines = append(lines, stroke("╭─ ", 0, 0)+heading+" "+stroke(strings.Repeat("─", fill), fillFrom, 0)+
		hint+stroke("─╮", width-2, 0))
	for y := range rows {
		content := ""
		if y < len(body) {
			content = body[y]
		}
		lines = append(lines, stroke("│ ", 0, y+1)+pad(content, width-panelFrameCols)+stroke(" │", width-2, y+1))
	}
	return append(lines, stroke("╰"+strings.Repeat("─", width-2)+"╯", 0, rows+1))
}

// lowerPanels draws Activity, with Models beside it when the terminal is wide.
func (m model) lowerPanels(l layout) []string {
	if l.lowerRows == 0 {
		return nil
	}
	const energy = 0.12
	look := borderLook{energy: energy, pulse: 0, pulseColor: emerald}
	feed := m.activityLines(l.lowerRows)
	if !l.models {
		return m.panel("Activity", m.split(), feed, l.width, l.lowerRows, look)
	}
	left := m.panel("Activity", "", feed, l.width-modelsWidth-1, l.lowerRows, look)
	right := m.panel("Models", "", m.modelLines(l.lowerRows, modelsWidth-panelFrameCols), modelsWidth, l.lowerRows, look)
	for i := range left {
		left[i] += " " + right[i]
	}
	return left
}

func (m model) footer(width int, g taskGroups) string {
	const (
		breath = 1.6
		dimmed = 0.55
		swing  = 0.45
	)
	var keys []string
	if m.loadPRs != nil {
		keys = append(keys, keyHelp("p", "pick PRs"))
	}
	keys = append(keys, keyHelp("q", "quit"))

	right := tint(slate600.mix(emerald, dimmed+swing*math.Sin(m.seconds()*breath)), "●") + tint(slate400, " listening")
	switch {
	case m.lastPollErr != nil:
		right = tint(rose, "▲ poll error")
	case len(g.running) > 0:
		right = tint(sky, m.spinner(0)) + tint(slate400, fmt.Sprintf(" %d active", len(g.running)))
	}
	return spread(strings.Join(keys, "  "), right, width)
}

func keyHelp(key, does string) string {
	return onBackground(slate800, bold(tint(slate200, " "+key+" "))) + tint(slate500, " "+does)
}

// spinner returns the current frame. Different offsets keep neighbors out of
// step.
func (m model) spinner(offset uint64) string {
	return spinnerFrames[(uint64(m.seconds()*spinnerRate)+offset*3)%uint64(len(spinnerFrames))]
}

// prRef names a pull request, leaving the repo out when only one is watched.
// Clicking it opens the pull request in terminals that support links.
func (m model) prRef(pr trigger.PullRequest, c rgb) string {
	ref := pr.String()
	if len(m.repos) == 1 {
		ref = fmt.Sprintf("#%d", pr.Number())
	}
	return link(pr.URL(), bold(tint(c, ref)))
}

func (m model) prLabel(pr trigger.PullRequest, ref, title rgb) string {
	return m.prRef(pr, ref) + "  " + tint(title, oneLine(pr.Title()))
}

// formatTook shows whole seconds, so a running timer doesn't flicker.
func formatTook(d time.Duration) string {
	d = max(0, d).Truncate(time.Second)
	h, min, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, min)
	case min > 0:
		return fmt.Sprintf("%dm%02ds", min, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}
