package main

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
)

// split is the model shares in one short line.
func (m model) split() string {
	const percent = 100
	parts := make([]string, 0, len(m.shares))
	for _, share := range m.shares {
		look := lookOf(share.Model)
		parts = append(parts, tint(look.color, look.glyph)+tint(slate400, fmt.Sprintf(" %.0f%%", share.Fraction()*percent)))
	}
	return strings.Join(parts, "  ")
}

// modelRecord is what one model has done since startup.
type modelRecord struct {
	running int
	ok      int
	failed  int
	okTime  time.Duration
}

func (m model) modelRecords() map[string]modelRecord {
	records := make(map[string]modelRecord)
	for _, t := range m.tasks {
		for _, run := range t.Runs() {
			r := records[run.Model()]
			switch run.Status() {
			case loop.StatusPending:
			case loop.StatusRunning:
				r.running++
			case loop.StatusSuccess:
				r.ok++
				r.okTime += run.Duration(m.now)
			case loop.StatusError:
				r.failed++
			}
			records[run.Model()] = r
		}
	}
	return records
}

// modelLines draws each model's share of the picks and its record. It gives
// each model one or two rows, and a gap between them, as far as rows allow.
func (m model) modelLines(rows, width int) []string {
	const (
		percent    = 100
		barWidth   = 14
		sparkSpeed = 4.0
		sparkRest  = 28 // cells of darkness between two sparks
	)
	records := m.modelRecords()
	twoRows := rows >= 2*len(m.shares)
	gaps := rows >= 3*len(m.shares)-1
	var lines []string
	for i, share := range m.shares {
		look, record := lookOf(share.Model), records[share.Model]
		tally := tint(slate600, "no reviews yet")
		if record.ok+record.failed > 0 {
			tally = tint(emerald, fmt.Sprintf("✓ %d", record.ok)) + "  " + tint(rose, fmt.Sprintf("✗ %d", record.failed))
			if record.failed == 0 {
				tally = tint(emerald, fmt.Sprintf("✓ %d", record.ok))
			}
			if record.ok > 0 {
				tally += tint(slate500, "  ~"+formatTook(record.okTime/time.Duration(record.ok)))
			}
		}
		live := ""
		if record.running > 0 {
			live = tint(look.color, fmt.Sprintf("%s %d", m.spinner(uint64(len(share.Model))), record.running))
		}

		name := bold(tint(look.color, look.glyph+" "+share.Model))
		if !twoRows {
			lines = append(lines, spread(name, tally, width))
			continue
		}
		if gaps && i > 0 {
			lines = append(lines, "")
		}
		lit := max(1, int(math.Round(share.Fraction()*barWidth)))
		spark := math.Mod(m.seconds()*sparkSpeed, barWidth+sparkRest)
		bar := paint(strings.Repeat("━", lit), func(x int) rgb {
			if record.running == 0 {
				return look.color
			}
			return look.color.mix(white, bump(float64(x), spark, 2))
		}) + tint(slate700, strings.Repeat("━", barWidth-lit))
		lines = append(lines,
			spread(name, live, width),
			spread("  "+bar+tint(slate400, fmt.Sprintf(" %.0f%%", share.Fraction()*percent)), tally, width),
		)
	}
	return lines
}
