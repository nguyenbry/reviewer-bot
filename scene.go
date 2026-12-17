package main

import (
	"fmt"
	"math"
	"strings"

	"github.com/nguyenbry/reviewer-bot/loop"
)

const (
	sceneMinRows = 4
	hillMaxRows  = 13
	// lanternMinRows is the sky a lantern needs to have room to rise.
	lanternMinRows  = 16
	fireworkMinRows = 9
	moonMinRows     = 12
	clockMinRows    = 22
	// maxReviewStars is how many past reviews keep a star in the sky.
	maxReviewStars = 80
)

// scene paints the night sky for right now. Every review is in it: a run is a
// lantern while it works, a firework when it succeeds, and a star from then on.
func (m model) scene(width, rows int, quiet area) canvas {
	const (
		calm      = 0.72 // how strong the aurora is with nothing running
		hillShare = 0.4
	)
	// The background fills the screen, and every cell that changes has to reach
	// the terminal. It moves slowly, so it keeps the idle pace even while
	// something on top of it needs smooth frames.
	seconds := math.Floor(m.seconds()/idleFrame.Seconds()) * idleFrame.Seconds()
	c := newCanvas(width, rows, m.colors(), quiet)
	hills := min(rows, max(sceneMinRows, min(int(hillShare*float64(rows)), hillMaxRows)))
	sky := rows - hills/2 // it goes on behind the hills
	if rows > 2*sceneMinRows {
		strength := calm
		if len(m.groups().running) > 0 {
			strength = 1
		}
		c.aurora(sky, seconds, strength)
	}
	if rows >= moonMinRows {
		x, y, radius := c.moonPlace()
		c.moon(x, y, radius, moonPhase(m.now))
	}
	c.stars(rows-hills/2, seconds)
	c.shootingStar(sky, m.seconds())
	m.paintReviews(c, rows-hills)
	c.hills(hills, seconds)
	return c
}

// paintReviews draws a light for each recent run in the top rows of c.
func (m model) paintReviews(c canvas, rows int) {
	const (
		fall    = 46.0
		flicker = 0.25
		settle  = 0.35
	)
	for _, t := range m.tasks[max(0, len(m.tasks)-maxReviewStars):] {
		for i, run := range t.Runs() {
			color := lookOf(run.Model()).color
			x, y := m.perch(c, rows, t, i)
			since := m.progress(run.FinishedAt(), glowTime)
			seed := t.ID()<<1 + uint64(i)
			switch run.Status() {
			case loop.StatusPending:
			case loop.StatusRunning:
				if c.rows >= lanternMinRows {
					c.lantern(x, y, color, fmt.Sprintf("#%d", t.PR().Number()), 1-flicker+flicker*m.beatGlow(t, i))
				}
			case loop.StatusSuccess:
				twinkle := settle * (0.5 + 0.5*math.Sin(m.seconds()*1.3+float64(seed)))
				c.put(int(x), int(y)/2, '✦', color.mix(white, 1-since).mix(c.night, twinkle*since))
				if since < 1 && c.rows >= fireworkMinRows {
					c.firework(x, y, color, seed, since)
				}
			case loop.StatusError:
				if since < 1 { // it goes out and drops
					c.glow(x, y+fall*since*since, rose, 2+2*since, 1-since)
				}
			}
		}
	}
}

// perch is the pixel where a run's light is. It rises while the run works and
// stays where it was when the run finished.
func (m model) perch(c canvas, rows int, t loop.Task, i int) (x, y float64) {
	const (
		golden  = 0.61803398875 // spreads neighbors far apart
		margin  = 0.07
		highest = 0.14
		lowest  = 0.62
		rise    = 4.0 // seconds
		sway    = 1.6
		caption = 62.0 // columns in the middle to keep free for a caption
		most    = 0.62 // of the width, on a narrow screen
		nearby  = 4.0  // how close to the moon is too close
		slow    = 0.5
		bob     = 0.8
	)
	age := t.Runs()[i].Duration(m.now).Seconds()
	place := float64(t.ID())*golden + float64(i)*golden/2
	place -= math.Floor(place)
	height := float64(2 * rows)
	top := height * (highest + (lowest-highest)*chance(t.ID(), uint64(i))) //nolint:gosec // G115: i is an index
	phase := place * 2 * math.Pi
	width := float64(c.width)
	middle := 0.0
	if c.quiet.width > 0 {
		middle = min(caption, width*most)
	}
	x = width*margin + (width*(1-2*margin)-middle)*place
	if x > (width-middle)/2 {
		x += middle
	}
	if moonX, moonY, radius := c.moonPlace(); c.rows >= moonMinRows && math.Abs(x-moonX) < radius+nearby {
		top = max(top, moonY+radius+nearby)
	}
	x += sway * math.Sin(age*slow+phase)
	y = top + (height-top)*math.Exp(-age/rise) + math.Sin(age*bob+phase)
	return x, y
}

// underScene fills a panel whose lines leave room with a night sky.
func (m model) underScene(lines []string, rows, width int) []string {
	free := rows - len(lines) - 1
	if free < sceneMinRows {
		return lines
	}
	return append(append(lines, ""), m.scene(width, free, area{}).lines(nil)...)
}

// captioned paints the scene with caption centered on it, its first line on row
// top, and keeps the light away from the words.
func (m model) captioned(caption []string, top, width, rows int) []string {
	widest := 0
	text := make(map[int]string, len(caption))
	for i, line := range caption {
		text[top+i] = line
		widest = max(widest, visibleWidth(line))
	}
	quiet := area{x: (width - widest) / 2, y: top, width: widest, rows: len(caption)}
	return m.scene(width, rows, quiet).lines(text)
}

// welcome fills the panel before the first task.
func (m model) welcome(rows, width int) []string {
	const (
		bright = 0.5
		high   = 0.42 // where the middle of the greeting is
	)
	greeting := []string{
		bold(shimmer("Listening for pull requests", slate400, white, m.seconds())),
		m.nextCheck(),
	}
	if m.loadPRPage != nil {
		key := tint(m.colors().ring[0].mix(white, bright), "p")
		greeting = append(greeting, "", tint(slate500, "press ")+bold(key)+tint(slate500, " to pick one yourself"))
	}
	greeting = greeting[:min(len(greeting), rows)]
	top := max(0, int(high*float64(rows))-len(greeting)/2)
	return m.captioned(greeting, top, width, rows)
}

// skyScreen is the whole terminal as a night sky with a clock, for leaving on a
// second monitor.
func (m model) skyScreen(g taskGroups) []string {
	const (
		high  = 0.44
		slant = 2
		width = 70.0
		drift = 0.05
		pale  = 0.25
	)
	l := m.layout()
	rows := max(1, l.height-1)
	c := m.colors()
	var caption []string
	if rows >= clockMinRows {
		caption = append(bigText(m.now.Format("15:04"), func(x, y int) rgb {
			return c.at(float64(x+slant*y)/width-m.seconds()*drift).mix(white, pale)
		}), "")
	}
	status := shimmer("Listening for pull requests", slate400, white, m.seconds())
	if len(m.tasks) > 0 {
		status = m.chips(g, true)
	}
	caption = append(caption, status, m.nextCheck())
	if m.lastPollErr != nil {
		caption[len(caption)-1] = tint(rose, "▲ poll error: "+errorText(m.lastPollErr))
	}
	caption = caption[max(0, len(caption)-rows):]
	top := max(0, int(high*float64(rows))-len(caption)/2)

	margin := blank(sideMargin)
	keys := strings.Join([]string{keyHelp("z", "back"), keyHelp("t", "theme"), keyHelp("q", "quit")}, "  ")
	footer := margin + spread(keys, tint(slate500, m.palette.name), l.terminal-2*sideMargin)
	return append(m.captioned(caption, top, l.terminal, rows), footer)
}
