package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
)

type questionPane struct {
	index  int
	cursor int
	typing bool
	input  string
}

func newQuestionPane() questionPane {
	return questionPane{
		index:  0,
		cursor: 0,
		typing: false,
		input:  "",
	}
}

func (q *questionPane) open(total int) {
	q.clamp(total)
	q.cursor = 0
	q.typing = false
	q.input = ""
}

func (q *questionPane) clamp(total int) {
	if total <= 0 {
		q.index = 0
		q.cursor = 0
		q.typing = false
		q.input = ""
		return
	}
	q.index = min(max(0, q.index), total-1)
}

func (q *questionPane) optionCount(cur loop.Question) int {
	n := len(cur.Options())
	if cur.AllowFreeText() {
		n++
	}
	return n
}

func (q *questionPane) clampCursor(cur loop.Question) {
	n := q.optionCount(cur)
	if n <= 0 {
		q.cursor = 0
		return
	}
	q.cursor = min(max(0, q.cursor), n-1)
}

func (m model) waitingBanner(width int) string {
	const bg = 0.84
	first := m.questions[0]
	label := "1 bot waiting"
	if n := len(m.questions); n > 1 {
		label = fmt.Sprintf("%d bots waiting", n)
	}
	ref := fmt.Sprintf("#%d", first.PR().Number())
	if len(m.repos) != 1 {
		ref = first.PR().String()
	}
	detail := oneLine(first.Title())
	text := fmt.Sprintf(" ? %s — %s · %s  (press i to answer)", label, ref, detail)
	return onBackground(amber.mix(m.night, bg), pad(bold(tint(amber, fit(text, width))), width))
}

func (m model) hasPendingQuestion(taskID uint64, runIndex int) bool {
	for _, q := range m.questions {
		if q.TaskID() == taskID && q.RunIndex() == runIndex {
			return true
		}
	}
	return false
}

func (m model) questionPanel(l layout) []string {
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

	hint := "none waiting"
	if n := len(m.questions); n > 0 {
		idx := min(max(0, m.inbox.index), n-1)
		hint = fmt.Sprintf("%d of %d waiting", idx+1, n)
	}

	width := l.width - panelFrameCols
	body := m.underScene(m.questionLines(rows, width), rows, width)
	energy := 0.35
	if len(m.questions) > 0 {
		energy = 1
	}
	return m.panel("Bot Questions", tint(slate500, hint), body, l.width, rows, borderLook{energy: energy, pulse: 0, pulseColor: amber})
}

func (m model) questionLines(rows, width int) []string {
	if len(m.questions) == 0 {
		lines := []string{
			"",
			fit(tint(slate500, "No bots are waiting for input right now."), width),
			fit(tint(slate600, "Press esc to go back."), width),
		}
		return lines[:min(len(lines), rows)]
	}

	pane := m.inbox
	pane.clamp(len(m.questions))
	q := m.questions[pane.index]
	pane.clampCursor(q)

	look := lookOf(q.Model())
	waited := formatRelativeAge(m.now, q.AskedAt())
	if waited == "now" {
		waited = "just now"
	} else {
		waited += " ago"
	}

	metaLeft := m.prRef(q.PR(), white) + "  " + tint(slate200, oneLine(q.PR().Title()))
	metaRight := bold(tint(look.color, look.glyph+" "+q.Model()))
	if q.PromptName() != "" {
		metaRight += tint(slate500, " · "+q.PromptName())
	}
	metaRight += tint(slate600, "  "+waited)

	kindTag := tint(amber, "? QUESTION")
	if q.Kind() == loop.InteractionPermission {
		kindTag = tint(amber, "? PERMISSION")
	}
	heading := kindTag + "  " + bold(tint(white, oneLine(q.Title())))

	opts := q.Options()
	optRows := len(opts)
	if q.AllowFreeText() {
		optRows++
	}
	// Reserve rows for header + blank separators + options so options stay visible.
	const (
		overhead = 4
		bodyPad  = 4
	)
	bodyBudget := max(1, rows-overhead-optRows)
	wrapped := wrapText(q.Body(), max(1, width-bodyPad), bodyBudget)

	lines := make([]string, 0, rows)
	lines = append(lines, spread(metaLeft, metaRight, width))
	if len(lines) < rows {
		lines = append(lines, fit(heading, width))
	}
	if len(lines) < rows && len(wrapped) > 0 {
		lines = append(lines, "")
		for _, wline := range wrapped {
			if len(lines) >= rows {
				break
			}
			lines = append(lines, onBackground(slate800, pad("  "+tint(slate200, wline), width)))
		}
	}
	if len(lines) < rows {
		lines = append(lines, "")
	}

	const (
		barDrift  = 0.25
		focusLift = 0.4
	)
	for i, opt := range opts {
		if len(lines) >= rows {
			break
		}
		focused := !pane.typing && i == pane.cursor
		bar := " "
		labelColor := optionColor(q.Kind(), opt)
		if focused {
			bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
			labelColor = labelColor.mix(white, focusLift)
		}
		num := tint(slate500, fmt.Sprintf("[%d]", i+1))
		row := bar + " " + num + " " + bold(tint(labelColor, oneLine(opt.Label)))
		if desc := oneLine(opt.Description); desc != "" && q.Kind() != loop.InteractionPermission {
			row += tint(slate500, "  "+desc)
		}
		row = fit(row, width)
		if focused {
			row = onBackground(slate800, pad(row, width))
		}
		lines = append(lines, row)
	}

	if q.AllowFreeText() && len(lines) < rows {
		customIdx := len(opts)
		focused := pane.typing || pane.cursor == customIdx
		bar := " "
		if focused {
			bar = tint(m.colors().at(m.seconds()*barDrift), "▌")
		}
		var row string
		if pane.typing {
			row = bar + " " + tint(amber, "> ") + tint(white, pane.input) + tint(amber, "█")
		} else {
			num := tint(slate500, fmt.Sprintf("[%d]", customIdx+1))
			row = bar + " " + num + " " + tint(slate400, "Type a custom answer…")
		}
		row = fit(row, width)
		if focused {
			row = onBackground(slate800, pad(row, width))
		}
		lines = append(lines, row)
	}

	return lines[:min(len(lines), rows)]
}

func optionColor(kind loop.InteractionKind, opt loop.Option) rgb {
	if kind == loop.InteractionPermission {
		lowerID := strings.ToLower(opt.ID + " " + opt.Description + " " + opt.Label)
		switch {
		case strings.Contains(lowerID, "allow"):
			return emerald
		case strings.Contains(lowerID, "deny"), strings.Contains(lowerID, "reject"):
			return rose
		}
	}
	return sky
}

func (m model) questionFooter(width int) string {
	if len(m.questions) == 0 {
		return spread(m.fitKeys([]string{keyHelp("esc", "back")}, width), "", width)
	}
	pane := m.inbox
	pane.clamp(len(m.questions))
	q := m.questions[pane.index]

	var keys []string
	if pane.typing {
		keys = []string{
			keyHelp("enter", "") + tint(emerald, "send reply"),
			keyHelp("esc", "cancel typing"),
		}
	} else {
		keys = append(keys, keyHelp("enter", "")+tint(emerald, "submit"))
		if q.Kind() == loop.InteractionPermission {
			keys = append(keys, keyHelp("y", "allow"), keyHelp("n", "deny"))
		} else if q.AllowFreeText() {
			keys = append(keys, keyHelp("c", "type answer"))
		}
		keys = append(keys, keyHelp("↑↓", "choose"))
		if len(m.questions) > 1 {
			keys = append(keys, keyHelp("tab", "next bot"))
		}
		keys = append(keys, keyHelp("esc", "back"))
	}

	position := tint(slate500, fmt.Sprintf("%d/%d", pane.index+1, len(m.questions)))
	return spread(m.fitKeys(keys, max(0, width-visibleWidth(position)-1)), position, width)
}

func (m model) handleQuestionKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if len(m.questions) == 0 {
		if key == "esc" || key == "q" {
			m.show(dashboardScreen)
		}
		return m, nil
	}

	m.inbox.clamp(len(m.questions))
	q := m.questions[m.inbox.index]
	m.inbox.clampCursor(q)

	if m.inbox.typing {
		switch key {
		case "esc":
			m.inbox.typing = false
			return m, nil
		case "enter":
			text := strings.TrimSpace(m.inbox.input)
			if text == "" {
				return m, nil
			}
			return m.submitQuestionAnswer(q, loop.Answer{OptionID: "", Text: text}, text)
		case "backspace":
			if len(m.inbox.input) > 0 {
				_, size := utf8.DecodeLastRuneInString(m.inbox.input)
				m.inbox.input = m.inbox.input[:len(m.inbox.input)-size]
			}
			return m, nil
		default:
			if msg.Text != "" {
				for _, r := range msg.Text {
					if !unicode.IsControl(r) {
						m.inbox.input += string(r)
					}
				}
			}
			return m, nil
		}
	}

	switch key {
	case "esc", "q":
		m.show(dashboardScreen)
		return m, nil
	case "tab", "right", "l":
		if len(m.questions) > 1 {
			m.inbox.index = (m.inbox.index + 1) % len(m.questions)
			m.inbox.cursor = 0
		}
		return m, nil
	case "shift+tab", "left", "h":
		if len(m.questions) > 1 {
			m.inbox.index = (m.inbox.index - 1 + len(m.questions)) % len(m.questions)
			m.inbox.cursor = 0
		}
		return m, nil
	case "up", "k":
		m.inbox.cursor = max(0, m.inbox.cursor-1)
		return m, nil
	case "down", "j":
		if n := m.inbox.optionCount(q); n > 0 {
			m.inbox.cursor = min(n-1, m.inbox.cursor+1)
		}
		return m, nil
	case "c":
		if q.AllowFreeText() {
			m.inbox.cursor = len(q.Options())
			m.inbox.typing = true
			m.inbox.input = ""
		}
		return m, nil
	case "y":
		if q.Kind() == loop.InteractionPermission {
			if opt, ok := findPermissionChoice(q.Options(), true); ok {
				return m.submitQuestionAnswer(q, loop.Answer{OptionID: opt.ID, Text: ""}, opt.Label)
			}
		}
		return m, nil
	case "n":
		if q.Kind() == loop.InteractionPermission {
			if opt, ok := findPermissionChoice(q.Options(), false); ok {
				return m.submitQuestionAnswer(q, loop.Answer{OptionID: opt.ID, Text: ""}, opt.Label)
			}
		}
		return m, nil
	case "enter":
		opts := q.Options()
		if q.AllowFreeText() && m.inbox.cursor == len(opts) {
			m.inbox.typing = true
			m.inbox.input = ""
			return m, nil
		}
		if m.inbox.cursor < len(opts) {
			opt := opts[m.inbox.cursor]
			return m.submitQuestionAnswer(q, loop.Answer{OptionID: opt.ID, Text: ""}, opt.Label)
		}
		return m, nil
	}

	// Quick numeric selection 1..9.
	if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		idx := int(key[0] - '1')
		opts := q.Options()
		if idx < len(opts) {
			opt := opts[idx]
			return m.submitQuestionAnswer(q, loop.Answer{OptionID: opt.ID, Text: ""}, opt.Label)
		}
		if q.AllowFreeText() && idx == len(opts) {
			m.inbox.cursor = len(opts)
			m.inbox.typing = true
			m.inbox.input = ""
		}
	}
	return m, nil
}

func (m model) submitQuestionAnswer(q loop.Question, ans loop.Answer, summary string) (tea.Model, tea.Cmd) {
	m.removeQuestion(q.ID())
	m.inbox.cursor = 0
	m.inbox.typing = false
	m.inbox.input = ""
	m.note("●", emerald, tint(slate200, "answered ")+m.prRef(q.PR(), slate200)+tint(slate400, ": "+oneLine(summary)))
	if len(m.questions) == 0 {
		m.show(dashboardScreen)
	}
	if m.answerQuestion == nil {
		return m, nil
	}
	return m, m.answerQuestion(q.ID(), ans)
}

func (m *model) removeQuestion(id uint64) {
	kept := make([]loop.Question, 0, len(m.questions))
	for _, q := range m.questions {
		if q.ID() != id {
			kept = append(kept, q)
		}
	}
	m.questions = kept
	m.inbox.clamp(len(m.questions))
}

func findPermissionChoice(opts []loop.Option, allow bool) (loop.Option, bool) {
	for _, opt := range opts {
		lower := strings.ToLower(opt.ID + " " + opt.Description + " " + opt.Label)
		if allow && strings.Contains(lower, "allow") {
			return opt, true
		}
		if !allow && (strings.Contains(lower, "deny") || strings.Contains(lower, "reject")) {
			return opt, true
		}
	}
	return loop.Option{}, false
}

// wrapText splits s into at most maxLines lines of at most width columns,
// breaking on spaces when possible and ellipsizing the final line if clipped.
func wrapText(s string, width, maxLines int) []string {
	if width <= 0 || maxLines <= 0 {
		return nil
	}
	text := oneLine(s)
	if text == "" {
		return nil
	}
	var lines []string
	for text != "" && len(lines) < maxLines {
		if len(lines) == maxLines-1 {
			lines = append(lines, fit(text, width))
			break
		}
		if visibleWidth(text) <= width {
			lines = append(lines, text)
			break
		}
		// Walk runes up to width, remembering the last space to split cleanly.
		cut, lastSpace, cols := 0, -1, 0
		for i, r := range text {
			w := visibleWidth(string(r))
			if cols+w > width {
				break
			}
			cols += w
			cut = i + utf8.RuneLen(r)
			if r == ' ' {
				lastSpace = i
			}
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(text)
			cut = size
		} else if lastSpace > 0 {
			cut = lastSpace
		}
		lines = append(lines, strings.TrimSpace(text[:cut]))
		text = strings.TrimSpace(text[cut:])
	}
	return lines
}
