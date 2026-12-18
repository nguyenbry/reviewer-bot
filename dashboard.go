package main

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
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
	clockWidth      = 10 // "  12:59 PM"
	agoWidth        = 8
	timeoutBarWidth = 18
	timeoutBarMin   = 72
	promptGap       = 2
	sparkleGap      = 4 // two spaces on each side

	// sceneMinRoom is the room the sky needs to show under running tasks.
	sceneMinRoom = 7
)

// spinnerFrames advance by the clock, spinnerRate frames a second.
const spinnerRate = 12

var spinnerFrames = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// layout is how the terminal's space is divided for one frame.
type layout struct {
	terminal  int // the full width
	height    int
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
	room := height - fixedRows - panelFrameRows - m.bannerCount()
	lower := 0
	if room >= lowerMinRoom {
		lower = min(max((room-panelFrameRows)/lowerShare, lowerMinRows), lowerMaxRows)
		room -= lower + panelFrameRows
	}
	return layout{
		terminal:  width,
		height:    height,
		margin:    (width - content) / 2,
		width:     content,
		logo:      content >= logoMinWidth && height >= logoMinHeight,
		taskRows:  max(1, room),
		lowerRows: lower,
		models:    content >= modelsMinWidth && lower >= len(m.shares),
	}
}

func (m model) bannerCount() int {
	n := 0
	if m.daemonErr != nil {
		n++
	} else if m.daemonInfo != nil && m.daemonInfo.configMismatch {
		n++
	}
	if m.lastPollErr != nil {
		n++
	}
	if len(m.questions) > 0 {
		n++
	}
	return n
}

func (m model) fullPanelRows(l layout) int {
	rows := l.taskRows
	if l.lowerRows > 0 {
		rows += l.lowerRows + panelFrameRows
	}
	return rows + m.bannerCount()
}

func (m model) View() tea.View {
	l, g := m.layout(), m.groups()

	var lines []string
	switch m.screen {
	case skyScreen:
		lines = m.skyScreen(g)
	case pickerScreen:
		lines = append(m.header(l, g), m.pickerPanel(l)...)
		lines = inset(append(lines, m.pickerFooter(l.width)), l.margin)
	case killScreen:
		lines = append(m.header(l, g), m.killPanel(l, g)...)
		lines = inset(append(lines, m.killFooter(l.width, g)), l.margin)
	case questionScreen:
		lines = append(m.header(l, g), m.questionPanel(l)...)
		lines = inset(append(lines, m.questionFooter(l.width)), l.margin)
	case historyScreen:
		lines = append(m.header(l, g), m.historyPanel(l, g)...)
		lines = inset(append(lines, m.historyFooter(l.width, g)), l.margin)
	case quitScreen:
		lines = append(m.header(l, g), m.quitPanel(l, g)...)
		lines = inset(append(lines, m.quitFooter(l.width)), l.margin)
	case dashboardScreen:
		lines = m.header(l, g)
		if m.daemonErr != nil {
			lines = append(lines, m.daemonDisconnectedBanner(l.width))
		} else if m.daemonInfo != nil && m.daemonInfo.configMismatch {
			lines = append(lines, m.daemonConfigMismatchBanner(l.width))
		}
		if m.lastPollErr != nil {
			lines = append(lines, m.pollErrorBanner(l.width))
		}
		if len(m.questions) > 0 {
			lines = append(lines, m.waitingBanner(l.width))
		}
		lines = append(lines, m.tasksPanel(l, g)...)
		lines = append(lines, m.lowerPanels(l)...)
		lines = inset(append(lines, m.footer(l.width, g)), l.margin)
	}

	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	v.WindowTitle = "reviewer-bot"
	switch {
	case len(m.questions) > 0:
		v.WindowTitle = fmt.Sprintf("? %d waiting · reviewer-bot", len(m.questions))
	case len(g.running) > 0:
		v.WindowTitle = fmt.Sprintf("● %d running · reviewer-bot", len(g.running))
	}
	v.ProgressBar = m.progressBar(g)
	return v
}

// inset puts lines below a blank row and margin columns from the left.
func inset(lines []string, margin int) []string {
	for i, line := range lines {
		lines[i] = blank(margin) + line
	}
	return append([]string{""}, lines...)
}

// progressBar is the bar some terminals draw in their own frame: how much of
// its timeout the oldest running task has used, or red while GitHub is down.
func (m model) progressBar(g taskGroups) *tea.ProgressBar {
	const full = 100
	switch {
	case m.lastPollErr != nil:
		return tea.NewProgressBar(tea.ProgressBarError, full)
	case len(g.running) > 0:
		return tea.NewProgressBar(tea.ProgressBarDefault, int(m.timeoutUsed(g.running[0])*full))
	default:
		return nil
	}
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
		logo := decode(wordmark[y], m.progress(m.startedAt, revealTime), m.seconds())
		rows = append(rows, spread(paint(logo, func(i int) rgb { return m.logoColor(i, y) }), right, l.width))
	}
	return append(rows, m.hairline(l.width, g))
}

// logoColor drifts the ring across the logo, with a glint passing over it now
// and then. At startup a white edge leads the letters in.
func (m model) logoColor(x, y int) rgb {
	const (
		stretch    = 62.0
		slant      = 3
		drift      = 0.06
		litWidth   = 56.0
		edge       = 5.0
		glintSpeed = 34.0
		glintEvery = 300.0 // columns from one glint to the next
		glintReach = 5.0
		glint      = 0.75
	)
	pos := float64(x + slant*y)
	c := m.colors().at(pos/stretch - m.seconds()*drift)
	if in := m.progress(m.startedAt, revealTime); in < 1 {
		return c.mix(white, bump(pos, in*litWidth, edge))
	}
	return c.mix(white, glint*bump(pos, math.Mod(m.seconds()*glintSpeed, glintEvery), glintReach))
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
	const maxHeaderChips = 5
	items := make([]string, 0, maxHeaderChips)
	if n := len(m.questions); n > 0 {
		items = append(items, chip(amber, "?", n, "waiting"))
	}
	items = append(items,
		chip(sky, mark, len(g.running), "running"),
		chip(amber, "◷", len(g.queued), "queued"),
		chip(emerald, "✓", len(g.finished)-g.failed, "ok"),
		chip(rose, "✗", g.failed, "failed"),
	)
	return strings.Join(items, "   ")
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
	c := m.colors()
	var b strings.Builder
	for i := range m.maxConcur {
		if i < running {
			b.WriteString(tint(c.at(float64(i)*spacing-m.seconds()*spacing), "● "))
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

// hairline is the rule under the header. Each run in progress sends a comet in
// its model's color across it.
func (m model) hairline(width int, g taskGroups) string {
	const (
		stretch = 120.0
		drift   = 0.05
		speed   = 38.0
		vary    = 22.0
		rest    = 40
		tail    = 15.0
		base    = 0.30
	)
	type comet struct {
		head  float64
		color rgb
	}
	var comets []comet
	for _, t := range g.running {
		for i, run := range t.Runs() {
			if run.Status() != loop.StatusRunning {
				continue
			}
			own := chance(t.ID(), uint64(i))
			head := math.Mod(m.seconds()*(speed+vary*own)+own*float64(width), float64(width+rest))
			comets = append(comets, comet{head: head, color: lookOf(run.Model()).color})
		}
	}
	ring := m.colors()
	drawn := m.drawnIn()
	pulseColor, pulse := m.pulse(g)
	return paint(strings.Repeat("─", width), func(i int) rgb {
		c := slate700.mix(ring.at(float64(i)/stretch-m.seconds()*drift), base)
		for _, k := range comets {
			if behind := k.head - float64(i); behind >= 0 {
				c = c.mix(k.color.mix(white, math.Exp(-behind/2)), math.Exp(-behind/tail))
			}
		}
		return drawn(c.mix(pulseColor, pulse), float64(i)/float64(width))
	})
}

// drawnIn returns how lines draw themselves when a screen comes up: what they
// look like at a place from 0, where they start, to 1. A white point leads.
func (m model) drawnIn() func(c rgb, place float64) rgb {
	const tip = 0.06
	in := m.progress(m.screenAt, drawInTime)
	if in == 1 {
		return func(c rgb, _ float64) rgb { return c }
	}
	in *= 1 + 2*tip
	return func(c rgb, place float64) rgb {
		if place > in {
			return m.night
		}
		return c.mix(white, bump(place, in, tip))
	}
}

func (m model) pollErrorBanner(width int) string {
	const bg = 0.82
	text := " ▲ poll error: " + errorText(m.lastPollErr) + " (still listening)"
	return onBackground(rose.mix(m.night, bg), pad(bold(tint(rose, fit(text, width))), width))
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
	ring, drawn := m.colors(), m.drawnIn()
	edge := func(x, y int) rgb {
		hue := ring.at(float64(x+slant*y)/stretch - m.seconds()*drift)
		c := slate700.mix(hue, look.energy).mix(look.pulseColor, look.pulse)
		return drawn(c, float64(x+slant*y)/float64(width+slant*rows))
	}
	stroke := func(s string, x, y int) string {
		return paint(s, func(i int) rgb { return edge(x+i, y) })
	}

	heading := bold(paint(decode(title, m.progress(m.screenAt, drawInTime), m.seconds()), func(i int) rgb {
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
	right := tint(slate600.mix(emerald, dimmed+swing*math.Sin(m.seconds()*breath)), "●") + tint(slate400, " listening")
	switch {
	case m.daemonErr != nil:
		right = tint(rose, "▲ disconnected")
	case m.lastPollErr != nil:
		right = tint(rose, "▲ poll error")
	case len(g.running) > 0:
		right = tint(sky, m.spinner(0)) + tint(slate400, fmt.Sprintf(" %d active", len(g.running)))
	}

	keys := []string{keyHelp("q", "quit")}
	if m.answerQuestion != nil && len(m.questions) > 0 {
		keys = append(keys, onBackground(amber, bold(tint(ink, " i ")))+tint(amber, fmt.Sprintf(" answer (%d)", len(m.questions))))
	}
	if m.loadPRPage != nil {
		keys = append(keys, keyHelp("p", "pick PRs"))
	}
	if m.answerQuestion != nil && len(m.questions) == 0 {
		keys = append(keys, keyHelp("i", "inbox"))
	}
	if m.killTasks != nil {
		keys = append(keys, keyHelp("x", "kill"))
	}
	if m.deleteTasks != nil {
		keys = append(keys, keyHelp("d", "wipe"))
	}
	if m.setNotifications != nil {
		label := "alerts"
		switch m.notifications {
		case notify.ModeOn:
		case notify.ModeSilent:
			label = "silent"
		case notify.ModeOff:
			label = "muted"
		}
		keys = append(keys, keyHelp("m", label))
	}
	keys = append(keys, keyHelp("z", "sky"), keyHelp("t", "theme"))
	return spread(m.fitKeys(keys, width-visibleWidth(right)-1), right, width)
}

// fitKeys joins the keys that fit in width, most needed first.
func (m model) fitKeys(keys []string, width int) string {
	const gap = "  "
	for len(keys) > 1 && visibleWidth(strings.Join(keys, gap)) > width {
		keys = keys[:len(keys)-1]
	}
	return strings.Join(keys, gap)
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

// prLabel names a pull request with its title and author in room columns.
func (m model) prLabel(pr trigger.PullRequest, ref, title rgb, quiet float64, room int) string {
	return byline(m.prRef(pr, ref)+"  "+tint(title, oneLine(pr.Title())), pr, quiet, room)
}

// byline ends head with who opened pr, in room columns. head gives way first,
// so the author keeps their place.
func byline(head string, pr trigger.PullRequest, quiet float64, room int) string {
	const (
		gap     = 2
		minHead = 24
	)
	by := author(pr.Author(), quiet)
	if by == "" || room-visibleWidth(by)-gap < minHead {
		return fit(head, room)
	}
	return fit(head, room-visibleWidth(by)-gap) + blank(gap) + by
}

// author draws a login after a round badge with its initial, all in the
// person's own color. quiet, from 0 to 1, fades it toward gray.
func author(login string, quiet float64) string {
	const (
		fade = 0.35
		soft = 0.35
	)
	if login == "" {
		return ""
	}
	c := authorColor(login).mix(slate500, quiet*fade)
	initial, _ := utf8.DecodeRuneInString(login)
	badge := tint(c, "▐") + onBackground(c, bold(tint(ink, string(unicode.ToUpper(initial))))) + tint(c, "▌")
	return badge + " " + tint(c.mix(slate200, soft), login)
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
