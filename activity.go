package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/nguyenbry/reviewer-bot/loop"
)

// maxNotes is how many notes the Activity feed keeps.
const maxNotes = 200

// note is one line in the Activity feed. text is already colored.
type note struct {
	at    time.Time
	mark  string
	color rgb
	text  string
}

func (m *model) note(mark string, c rgb, text string) {
	m.notes = append(m.notes, note{at: m.now, mark: mark, color: c, text: text})
	if extra := len(m.notes) - maxNotes; extra > 0 {
		m.notes = append([]note(nil), m.notes[extra:]...)
	}
}

func (m *model) warn(what string, err error) {
	text := tint(slate200, what)
	if err != nil {
		text += "  " + tint(rose, errorText(err))
	}
	m.note("▲", amber, text)
}

// noteChanges adds a note for each step t took since before, which is the zero
// Task when t is new. Runs start together but finish on their own.
func (m *model) noteChanges(before, t loop.Task) {
	ref := m.prRef(t.PR(), slate200)
	switch {
	case t.Status() == loop.StatusPending && len(before.Runs()) == 0:
		m.note("◷", amber, ref+tint(slate400, " queued"))
	case t.Status() == loop.StatusRunning && before.Status() == loop.StatusPending:
		who := make([]string, 0, len(t.Runs()))
		for _, run := range t.Runs() {
			name := m.runName(t, run)
			if len(t.Runs()) > 1 {
				look := lookOf(run.Model())
				name = tint(look.color, look.glyph) + tint(slate400, " "+run.Prompt().Name())
			}
			who = append(who, name)
		}
		m.note("▸", sky, ref+tint(slate400, " started  ")+strings.Join(who, tint(slate600, "  ·  ")))
	}

	seen := before.Runs()
	for i, run := range t.Runs() {
		if i < len(seen) && seen[i].Status() == run.Status() {
			continue
		}
		mark, c := statusMark(run.Status()), statusColor(run.Status())
		switch run.Status() {
		case loop.StatusPending, loop.StatusRunning:
		case loop.StatusSuccess:
			m.note(mark, c, ref+" "+m.runName(t, run)+tint(slate400, "  done in "+formatTook(run.Duration(m.now))))
		case loop.StatusError:
			m.note(mark, c, ref+" "+m.runName(t, run)+"  "+tint(rose, errorText(run.Err())))
		}
	}
}

// runName names a run by its model, and by its prompt when the task or bot has
// several prompts.
func (m model) runName(t loop.Task, run loop.Run) string {
	look := lookOf(run.Model())
	name := tint(look.color, look.glyph+" "+run.Model())
	if len(t.Runs()) > 1 || len(m.prompts) > 1 {
		name += tint(slate500, " "+run.Prompt().Name())
	}
	return name
}

// activityLines draws the latest notes. New ones start bright.
func (m model) activityLines(rows int) []string {
	if len(m.notes) == 0 {
		return []string{tint(slate600, "Nothing yet.")}
	}
	lines := make([]string, 0, rows)
	for _, n := range m.notes[max(0, len(m.notes)-rows):] {
		stamp := tint(slate600.mix(white, m.glow(n.at)), n.at.Format(time.TimeOnly))
		lines = append(lines, fmt.Sprintf("%s  %s %s", stamp, tint(n.color, n.mark), n.text))
	}
	return lines
}

// errorText is err on one line. CLI output ends up in errors, so it drops any
// terminal codes.
func errorText(err error) string { return oneLine(ansi.Strip(err.Error())) }
