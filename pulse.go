package main

import (
	"math"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
)

const (
	// beatTime is how much time one bar of a run's pulse covers.
	beatTime   = 1500 * time.Millisecond
	pulseWidth = timeoutBarWidth
	// quietAfter is how long a run can print nothing before the pulse gives way
	// to how long it has been quiet.
	quietAfter = pulseWidth * beatTime
)

// runRef names one run of a task.
type runRef struct {
	task uint64
	run  int
}

// beat is output that reached the TUI from a run at one moment.
type beat struct {
	at    time.Time
	lines int
}

// recordBeats notes how much each run printed since before.
func (m *model) recordBeats(before, t loop.Task) {
	seen := before.Runs()
	for i, run := range t.Runs() {
		ref := runRef{task: t.ID(), run: i}
		if run.Status() != loop.StatusRunning {
			delete(m.beats, ref)
			continue
		}
		lines := run.Printed()
		if i < len(seen) {
			lines -= seen[i].Printed()
		}
		if lines <= 0 {
			continue
		}
		recent := m.beats[ref]
		for len(recent) > 0 && m.now.Sub(recent[0].at) > quietAfter {
			recent = recent[1:]
		}
		m.beats[ref] = append(recent, beat{at: m.now, lines: lines})
	}
}

// beatGlow is 1 when a run has just printed something and fades quickly.
func (m model) beatGlow(t loop.Task, i int) float64 {
	const fade = 700 * time.Millisecond
	beats := m.beats[runRef{task: t.ID(), run: i}]
	if len(beats) == 0 {
		return 0
	}
	return 1 - m.progress(beats[len(beats)-1].at, fade)
}

// pulseLine draws how much a run printed lately, newest on the right, or how
// long it has been quiet. A CLI that hangs shows up at a glance.
func (m model) pulseLine(t loop.Task, i int) string {
	const (
		worrying = 4 * quietAfter
		dimmest  = 0.35
	)
	run := t.Runs()[i]
	beats := m.beats[runRef{task: t.ID(), run: i}]
	quiet := run.Duration(m.now)
	if len(beats) > 0 {
		quiet = m.now.Sub(beats[len(beats)-1].at)
	}
	if quiet >= quietAfter {
		c := slate500.mix(amber, float64(quiet-quietAfter)/float64(worrying))
		return blank(pulseWidth-len("quiet ")-len(formatTook(quiet))) + tint(c, "quiet "+formatTook(quiet))
	}

	// Bars line up with the clock, so they march left instead of flickering.
	bar := func(at time.Time) int64 { return at.UnixMilli() / beatTime.Milliseconds() }
	var lines [pulseWidth]int
	for _, b := range beats {
		if ago := bar(m.now) - bar(b.at); ago >= 0 && ago < pulseWidth {
			lines[pulseWidth-1-ago] += b.lines
		}
	}
	blocks := []rune("▁▂▃▄▅▆▇█")
	bars := make([]rune, pulseWidth)
	for x, n := range lines {
		level := 0
		if n > 0 {
			level = min(1+int(2*math.Log2(float64(n)+1)), len(blocks)-1)
		}
		bars[x] = blocks[level]
	}
	color := lookOf(run.Model()).color
	return paint(string(bars), func(x int) rgb {
		if lines[x] == 0 {
			return slate700
		}
		age := float64(pulseWidth-1-x) / pulseWidth
		c := color.mix(m.night, age*(1-dimmest))
		if x == pulseWidth-1 {
			c = c.mix(white, m.beatGlow(t, i))
		}
		return c
	})
}
