package main

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	pickerPRLimit     = 20
	pickerChromeLines = 6
	pickerMinRows     = 5
	pickerMinTitleCol = 16
	pickerFixedPad    = 4
	hoursPerDay       = 24
)

type prsLoadedMsg struct {
	prs []trigger.Summary
	err error
}

type prPicker struct {
	open     bool
	loading  bool
	prs      []trigger.Summary
	err      error
	cursor   int
	scroll   int
	selected map[string]struct{}
}

func newPRPicker() prPicker {
	return prPicker{
		open:     false,
		loading:  false,
		prs:      nil,
		err:      nil,
		cursor:   0,
		scroll:   0,
		selected: make(map[string]struct{}),
	}
}

func (p *prPicker) startLoading() {
	p.open = true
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

func (p *prPicker) close() {
	p.open = false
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

func (m model) pickerRowBudget() int {
	if m.height <= 0 {
		return pickerPRLimit
	}
	return max(pickerMinRows, m.height-pickerChromeLines)
}

func (m model) renderPickerView(panelWidth, pending, running, succeeded, failed int) string {
	header := m.renderHeader(panelWidth, pending, running, succeeded, failed)
	innerWidth := max(1, panelWidth-panelInnerChrome)
	rows := m.pickerRowBudget()

	hint := fmt.Sprintf("latest %d", pickerPRLimit)
	if m.picker.loading {
		hint = "fetching..."
	} else if len(m.picker.prs) > 0 {
		hint = fmt.Sprintf("%d selected · %d open", m.picker.selectedCount(), len(m.picker.prs))
	}

	pickerCopy := m.picker
	pickerCopy.syncScroll(rows)
	body := m.renderPickerBody(pickerCopy, rows, innerWidth)
	panel := m.renderPanel("Pick Pull Requests", hint, body, panelWidth, rows, true)
	footer := m.renderPickerFooter(panelWidth)

	return lipgloss.JoinVertical(lipgloss.Left, header, panel, footer)
}

func (m model) renderPickerBody(p prPicker, rows, innerWidth int) string {
	if p.loading {
		frame := spinnerFrames[m.spinnerFrame]
		return m.styles.statusLive.Render(frame) + " " + m.styles.meta.Render(fmt.Sprintf("Fetching latest %d open PRs from GitHub...", pickerPRLimit))
	}
	if p.err != nil {
		return m.styles.errDetail.Render("▲ Failed to fetch PRs: "+oneLine(p.err.Error())) + "\n\n" +
			m.styles.emptyState.Render("Press r to retry or esc to go back.")
	}
	if len(p.prs) == 0 {
		return m.styles.emptyState.Render("No open pull requests found in the watched repositories.")
	}

	activeKeys := m.activeTaskKeys()
	refWidth := m.pickerRefWidth(p.prs)
	end := min(len(p.prs), p.scroll+rows)

	lines := make([]string, 0, end-p.scroll)
	for i := p.scroll; i < end; i++ {
		summary := p.prs[i]
		_, checked := p.selected[summary.IdempotencyKey()]
		_, isActive := activeKeys[summary.IdempotencyKey()]
		lines = append(lines, m.renderPickerRow(summary, i == p.cursor, checked, isActive, refWidth, innerWidth))
	}
	return strings.Join(lines, "\n")
}

func (m model) renderPickerRow(
	s trigger.Summary,
	focused bool,
	checked bool,
	isActive bool,
	refWidth int,
	innerWidth int,
) string {
	pointer := "  "
	if focused {
		pointer = m.styles.pickerPointer.Render("▸ ")
	}

	box := m.styles.pickerUnchecked.Render("[ ]")
	if checked {
		box = m.styles.pickerChecked.Render("[✓]")
	}

	refText := m.formatPickerRef(s)
	refPadded := fmt.Sprintf("%-*s", refWidth, refText)
	ref := m.styles.prRef.Render(refPadded)

	stateTag := m.styles.pickerReadyTag.Render("READY")
	if s.Draft() {
		stateTag = m.styles.pickerDraftTag.Render("DRAFT")
	}

	activeTag := ""
	if isActive {
		activeTag = " " + m.styles.pickerActiveTag.Render("ACTIVE")
	}

	prefix := pointer + box + "  " + ref + "  " + stateTag + activeTag + "  "

	var rightParts []string
	if s.Author() != "" {
		rightParts = append(rightParts, m.styles.meta.Render("@"+s.Author()))
	}
	if !s.UpdatedAt().IsZero() {
		rightParts = append(rightParts, m.styles.duration.Render(formatRelativeAge(m.now, s.UpdatedAt())))
	}
	right := strings.Join(rightParts, "  ")

	titleBudget := innerWidth - lipgloss.Width(prefix) - lipgloss.Width(right) - pickerFixedPad
	titleText := oneLine(s.Title())
	if titleText == "" {
		titleText = "(untitled)"
	}
	if titleBudget < pickerMinTitleCol {
		titleBudget = pickerMinTitleCol
	}
	titleStyle := m.styles.meta
	if focused || checked {
		titleStyle = m.styles.prRef
	}
	left := prefix + titleStyle.Render(truncateRunes(titleText, titleBudget))

	row := left
	if right != "" {
		row = spreadLine(left, right, innerWidth)
	}
	if focused {
		return m.styles.pickerCursorRow.Width(innerWidth).Render(row)
	}
	return row
}

func (m model) renderPickerFooter(width int) string {
	enterLabel := "queue PR"
	if n := m.picker.selectedCount(); n > 0 {
		enterLabel = fmt.Sprintf("queue %d", n)
	}

	sep := "  "
	left := strings.Join([]string{
		m.styles.keycap.Render("↑/↓") + " " + m.styles.helpText.Render("move"),
		m.styles.keycap.Render("space") + " " + m.styles.helpText.Render("select"),
		m.styles.keycap.Render("a") + " " + m.styles.helpText.Render("all/none"),
		m.styles.keycap.Render("r") + " " + m.styles.helpText.Render("refresh"),
		m.styles.keycap.Render("enter") + " " + m.styles.statusLive.Render(enterLabel),
		m.styles.keycap.Render("esc") + " " + m.styles.helpText.Render("back"),
	}, sep)

	var right string
	if n := len(m.picker.prs); n > 0 && !m.picker.loading {
		right = m.styles.panelHint.Render(fmt.Sprintf("%d/%d", m.picker.cursor+1, n))
	}
	return spreadLine(left, right, width)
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

func (m model) formatPickerRef(s trigger.Summary) string {
	if m.repoCount > 1 {
		return s.String()
	}
	return fmt.Sprintf("#%d", s.Number())
}

func (m model) pickerRefWidth(prs []trigger.Summary) int {
	width := 0
	for _, pr := range prs {
		if n := len(m.formatPickerRef(pr)); n > width {
			width = n
		}
	}
	return width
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
