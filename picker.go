package main

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	pickerPRLimit  = 20
	pickerAgeWidth = 3
	hoursPerDay    = 24
)

type prsLoadedMsg struct {
	prs []trigger.Summary
	err error
}

type prPicker struct {
	loading  bool
	prs      []trigger.Summary
	err      error
	cursor   int
	scroll   int
	selected map[string]struct{}
}

func newPRPicker() prPicker {
	return prPicker{
		loading:  false,
		prs:      nil,
		err:      nil,
		cursor:   0,
		scroll:   0,
		selected: make(map[string]struct{}),
	}
}

func (p *prPicker) startLoading() {
	p.loading = true
	p.err = nil
	p.cursor = 0
	p.scroll = 0
	clear(p.selected)
}

func (p *prPicker) finishLoading(prs []trigger.Summary, err error) {
	p.loading = false
	p.prs = prs
	p.err = err
	if p.cursor >= len(prs) {
		p.cursor = max(0, len(prs)-1)
	}
	p.scroll = 0

	present := make(map[string]struct{}, len(prs))
	for _, pr := range prs {
		present[pr.IdempotencyKey()] = struct{}{}
	}
	for key := range p.selected {
		if _, ok := present[key]; !ok {
			delete(p.selected, key)
		}
	}
}

// reset clears the picker for the next time it opens.
func (p *prPicker) reset() {
	p.loading = false
	p.err = nil
	clear(p.selected)
}

func (p *prPicker) move(delta int) {
	if len(p.prs) == 0 {
		return
	}
	p.cursor = min(max(0, p.cursor+delta), len(p.prs)-1)
}

func (p *prPicker) toggleCurrent() {
	if len(p.prs) == 0 {
		return
	}
	key := p.prs[p.cursor].IdempotencyKey()
	if _, ok := p.selected[key]; ok {
		delete(p.selected, key)
		return
	}
	p.selected[key] = struct{}{}
}

func (p *prPicker) toggleAll() {
	if len(p.prs) == 0 {
		return
	}
	if len(p.selected) == len(p.prs) {
		clear(p.selected)
		return
	}
	for _, pr := range p.prs {
		p.selected[pr.IdempotencyKey()] = struct{}{}
	}
}

func (p *prPicker) selectedCount() int {
	return len(p.selected)
}

// chosenPRs returns all checked pull requests in list order. If none are
// checked, it falls back to the currently highlighted pull request.
func (p *prPicker) chosenPRs() []trigger.PullRequest {
	if len(p.prs) == 0 {
		return nil
	}
	if len(p.selected) == 0 {
		return []trigger.PullRequest{p.prs[p.cursor].PullRequest}
	}
	chosen := make([]trigger.PullRequest, 0, len(p.selected))
	for _, summary := range p.prs {
		if _, ok := p.selected[summary.IdempotencyKey()]; ok {
			chosen = append(chosen, summary.PullRequest)
		}
	}
	return chosen
}

func (p *prPicker) syncScroll(visibleRows int) {
	if visibleRows <= 0 || len(p.prs) <= visibleRows {
		p.scroll = 0
		return
	}
	if p.cursor < p.scroll {
		p.scroll = p.cursor
	}
	if p.cursor >= p.scroll+visibleRows {
		p.scroll = p.cursor - visibleRows + 1
	}
	maxScroll := len(p.prs) - visibleRows
	if p.scroll > maxScroll {
		p.scroll = maxScroll
	}
}

func (m model) pickerPanel(l layout) []string {
	rows := l.taskRows
	if l.lowerRows > 0 {
		rows += l.lowerRows + panelFrameRows
	}
	if m.lastPollErr != nil {
		rows++
	}

	hint := ""
	if m.picker.loading {
		hint = "asking GitHub…"
	} else if n := len(m.picker.prs); n > 0 {
		hint = fmt.Sprintf("%d selected · %d open", m.picker.selectedCount(), n)
	}
	picker := m.picker
	picker.syncScroll(rows)
	width := l.width - panelFrameCols
	body := m.underScene(m.pickerLines(picker, rows, width), rows, width)
	return m.panel("Pick Pull Requests", tint(slate500, hint), body, l.width, rows, borderLook{energy: 1, pulse: 0, pulseColor: emerald})
}

func (m model) pickerLines(p prPicker, rows, width int) []string {
	if p.loading {
		return m.pickerSkeleton(rows, width)
	}
	if p.err != nil {
		return []string{
			"",
			tint(rose, "▲ Failed to fetch PRs: "+errorText(p.err)),
			"",
			tint(slate500, "Press r to retry or esc to go back."),
		}
	}
	if len(p.prs) == 0 {
		return []string{"", tint(slate500, "No open pull requests found in the watched repositories.")}
	}

	activeKeys := m.activeTaskKeys()
	var cols pickerColumns
	for _, pr := range p.prs {
		cols.ref = max(cols.ref, visibleWidth(m.prRef(pr.PullRequest, white)))
		cols.author = max(cols.author, visibleWidth(author(pr.Author(), 0)))
	}
	end := min(len(p.prs), p.scroll+rows)
	lines := make([]string, 0, end-p.scroll)
	for i := p.scroll; i < end; i++ {
		key := p.prs[i].IdempotencyKey()
		_, checked := p.selected[key]
		_, active := activeKeys[key]
		lines = append(lines, m.pickerRow(p.prs[i], i == p.cursor, checked, active, cols, width))
	}
	return lines
}

// pickerSkeleton stands in for the list while it loads: bars shaped like rows,
// with light sweeping down across them.
func (m model) pickerSkeleton(rows, width int) []string {
	const (
		refBar    = 6
		minTitle  = 24
		titleVary = 31
		stagger   = 7
		slant     = 3.0
		speed     = 60.0
		reach     = 14.0
	)
	sweep := math.Mod(m.seconds()*speed, float64(width)+float64(rows)*slant)
	lines := make([]string, 0, rows)
	for y := range min(rows, pickerPRLimit) {
		title := minTitle + (y*stagger*stagger)%titleVary
		row := "  ○  " + strings.Repeat("▆", refBar) + "  " + strings.Repeat("▆", title)
		fade := float64(y) / float64(min(rows, pickerPRLimit))
		lines = append(lines, paint(fit(row, width), func(x int) rgb {
			lit := bump(float64(x)+float64(y)*slant, sweep, reach)
			return slate800.mix(slate600, lit).mix(m.night, fade)
		}))
	}
	return lines
}

// pickerColumns are the widths that line rows up: the widest reference and the
// widest author.
type pickerColumns struct {
	ref    int
	author int
}

func (m model) pickerRow(s trigger.Summary, focused, checked, active bool, cols pickerColumns, width int) string {
	const (
		barDrift = 0.25
		lift     = 0.35
	)
	bar, mark := " ", tint(slate600, "○")
	refColor, titleColor := slate400, slate400
	if checked {
		mark = tint(emerald, "◉")
		refColor, titleColor = emerald, slate200
	}
	if focused {
		bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
		refColor, titleColor = refColor.mix(white, lift*2), white
	}

	title := oneLine(s.Title())
	if title == "" {
		title = "(untitled)"
	}
	left := bar + " " + mark + "  " + pad(m.prRef(s.PullRequest, refColor), cols.ref) + "  " + tint(titleColor, title)

	var tags []string
	if active {
		tags = append(tags, tint(sky, m.spinner(0)+" REVIEWING"))
	}
	if s.Draft() {
		tags = append(tags, tint(amber, "DRAFT"))
	}
	if cols.author > 0 {
		tags = append(tags, pad(author(s.Author(), 0), cols.author))
	}
	if !s.UpdatedAt().IsZero() {
		age := formatRelativeAge(m.now, s.UpdatedAt())
		tags = append(tags, strings.Repeat(" ", max(0, pickerAgeWidth-visibleWidth(age)))+tint(slate600, age))
	}
	row := spread(left, strings.Join(tags, "  "), width)
	if focused {
		return onBackground(slate800, row)
	}
	return row
}

func (m model) pickerFooter(width int) string {
	enterLabel := "review this one"
	if n := m.picker.selectedCount(); n > 0 {
		enterLabel = fmt.Sprintf("review %d", n)
	}
	keys := strings.Join([]string{
		keyHelp("enter", "") + tint(emerald, enterLabel),
		keyHelp("space", "select"),
		keyHelp("a", "all"),
		keyHelp("↑↓", "move"),
		keyHelp("r", "refresh"),
		keyHelp("esc", "back"),
	}, "  ")

	position := ""
	if n := len(m.picker.prs); n > 0 && !m.picker.loading {
		position = tint(slate500, fmt.Sprintf("%d/%d", m.picker.cursor+1, n))
	}
	return spread(keys, position, width)
}

func (m model) activeTaskKeys() map[string]struct{} {
	keys := make(map[string]struct{})
	for _, t := range m.tasks {
		switch t.Status() {
		case loop.StatusPending, loop.StatusRunning:
			keys[t.PR().IdempotencyKey()] = struct{}{}
		case loop.StatusSuccess, loop.StatusError:
		}
	}
	return keys
}

func formatRelativeAge(now, at time.Time) string {
	d := max(0, now.Sub(at))
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < hoursPerDay*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours())/hoursPerDay)
	}
}
