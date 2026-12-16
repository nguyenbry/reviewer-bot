package main

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// rgb is a 24-bit color that can be mixed, which is what every gradient, glow
// and fade in the TUI is built from. Bubble Tea converts it for terminals with
// fewer colors.
type rgb struct {
	r, g, b uint8
}

var (
	ink      = rgb{r: 24, g: 28, b: 46}
	slate800 = rgb{r: 34, g: 40, b: 62}
	slate700 = rgb{r: 55, g: 65, b: 92}
	slate600 = rgb{r: 82, g: 94, b: 124}
	slate500 = rgb{r: 112, g: 126, b: 156}
	slate400 = rgb{r: 150, g: 164, b: 190}
	slate200 = rgb{r: 222, g: 229, b: 241}
	white    = rgb{r: 250, g: 251, b: 255}

	violet  = rgb{r: 139, g: 92, b: 246}
	fuchsia = rgb{r: 236, g: 112, b: 242}
	sky     = rgb{r: 56, g: 189, b: 248}
	purple  = rgb{r: 192, g: 132, b: 252}
	orange  = rgb{r: 251, g: 146, b: 60}
	teal    = rgb{r: 45, g: 212, b: 191}
	emerald = rgb{r: 52, g: 211, b: 153}
	rose    = rgb{r: 251, g: 113, b: 133}
	amber   = rgb{r: 251, g: 191, b: 36}

	// ring is the app's signature gradient. It wraps around, so it can drift
	// forever without a visible jump.
	ring = [...]rgb{violet, fuchsia, sky}
)

// mix returns the color t of the way from c to other, with t held to 0..1.
func (c rgb) mix(other rgb, t float64) rgb {
	t = min(max(t, 0), 1)
	channel := func(from, to uint8) uint8 {
		return uint8(float64(from) + (float64(to)-float64(from))*t)
	}
	return rgb{r: channel(c.r, other.r), g: channel(c.g, other.g), b: channel(c.b, other.b)}
}

// ringAt returns the ring's color at pos, where every whole number is the same
// point on it.
func ringAt(pos float64) rgb {
	scaled := (pos - math.Floor(pos)) * float64(len(ring))
	i := int(scaled)
	return ring[i%len(ring)].mix(ring[(i+1)%len(ring)], scaled-float64(i))
}

// bump is 1 at center and falls off smoothly to 0 within a few times reach.
func bump(x, center, reach float64) float64 {
	d := (x - center) / reach
	return math.Exp(-d * d)
}

// brush writes colored cells, repeating a color code only when it changes. It
// draws the whole screen many times a second, so it avoids fmt.
type brush struct {
	buf    []byte
	fg, bg rgb
	hasFG  bool
	hasBG  bool
}

const (
	foreground = "38"
	background = "48"
)

func appendColor(buf []byte, layer string, c rgb) []byte {
	const decimal = 10
	buf = append(buf, "\x1b["+layer+";2;"...)
	buf = strconv.AppendUint(buf, uint64(c.r), decimal)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.g), decimal)
	buf = append(buf, ';')
	buf = strconv.AppendUint(buf, uint64(c.b), decimal)
	return append(buf, 'm')
}

// cell draws r in fg on the terminal's own background.
func (b *brush) cell(r rune, fg rgb) {
	if b.hasBG {
		b.buf = append(b.buf, "\x1b[49m"...)
		b.hasBG = false
	}
	if r != ' ' && (!b.hasFG || b.fg != fg) {
		b.buf = appendColor(b.buf, foreground, fg)
		b.fg, b.hasFG = fg, true
	}
	b.buf = utf8.AppendRune(b.buf, r)
}

// cellOn draws r in fg on bg.
func (b *brush) cellOn(r rune, fg, bg rgb) {
	if !b.hasFG || b.fg != fg {
		b.buf = appendColor(b.buf, foreground, fg)
		b.fg, b.hasFG = fg, true
	}
	if !b.hasBG || b.bg != bg {
		b.buf = appendColor(b.buf, background, bg)
		b.bg, b.hasBG = bg, true
	}
	b.buf = utf8.AppendRune(b.buf, r)
}

// String returns what was drawn and resets only the colors it set, so the
// result can sit on a background.
func (b *brush) String() string {
	if b.hasBG {
		b.buf = append(b.buf, "\x1b[49m"...)
		b.hasBG = false
	}
	if b.hasFG {
		b.buf = append(b.buf, "\x1b[39m"...)
		b.hasFG = false
	}
	return string(b.buf)
}

func newBrush(cells int) brush {
	const bytesPerCell = 12
	return brush{buf: make([]byte, 0, cells*bytesPerCell), fg: ink, bg: ink, hasFG: false, hasBG: false}
}

// paint colors each rune of s with at(i), where i is the rune's position.
func paint(s string, at func(i int) rgb) string {
	b := newBrush(len(s))
	i := 0
	for _, r := range s {
		b.cell(r, at(i))
		i++
	}
	return b.String()
}

func tint(c rgb, s string) string { return paint(s, func(int) rgb { return c }) }

func bold(s string) string { return "\x1b[1m" + s + "\x1b[22m" }

func onBackground(c rgb, s string) string {
	return string(appendColor(nil, background, c)) + s + "\x1b[49m"
}

func link(url, s string) string { return ansi.SetHyperlink(url) + s + ansi.ResetHyperlink() }

// shimmer draws s in base with a band of light sweeping across it.
func shimmer(s string, base, light rgb, seconds float64) string {
	const (
		speed = 26.0
		reach = 5.0
		rest  = 22.0
	)
	center := math.Mod(seconds*speed, float64(utf8.RuneCountInString(s))+rest)
	return paint(s, func(i int) rgb { return base.mix(light, bump(float64(i), center, reach)) })
}

// wave draws two layers of drifting hills, rows high, as background scenery.
func wave(width, rows int, seconds float64) []string {
	const (
		cellSteps  = 8 // "▁" to "█"
		colorWidth = 150.0
		colorDrift = 0.025
		hueGap     = 0.3 // between the two layers
	)
	// Each layer is two sine waves of different lengths moving against each
	// other, so the hills never quite repeat.
	type layer struct {
		stretch, speed, level float64
		dimTop, dimBottom     float64 // how far it sinks into the dark
	}
	nearHills := layer{stretch: 0.052, speed: 0.55, level: 0.40, dimTop: 0.25, dimBottom: 0.95}
	farHills := layer{stretch: 0.037, speed: -0.38, level: 0.58, dimTop: 0.66, dimBottom: 0.96}
	dim := func(hue rgb, l layer, depth float64) rgb {
		return hue.mix(ink, l.dimTop+(l.dimBottom-l.dimTop)*depth)
	}
	blocks := []rune(" ▁▂▃▄▅▆▇█")
	height := func(x int, l layer) int {
		pos, shift := float64(x)*l.stretch, seconds*l.speed
		swell := 0.26*math.Sin(pos+shift) + 0.16*math.Sin(pos*2.3-shift*0.7)
		return int((l.level + swell) * float64(rows*cellSteps))
	}
	type column struct {
		near, far       int // heights in eighths of a cell
		nearHue, farHue rgb
	}
	columns := make([]column, width)
	for x := range columns {
		hue := float64(x)/colorWidth - seconds*colorDrift
		columns[x] = column{
			near:    height(x, nearHills),
			far:     height(x, farHills),
			nearHue: ringAt(hue),
			farHue:  ringAt(hue + hueGap),
		}
	}

	lines := make([]string, 0, rows)
	for y := range rows {
		floor := (rows - 1 - y) * cellSteps
		depth := float64(y) / float64(rows)
		b := newBrush(width)
		for _, c := range columns {
			near := min(max(c.near-floor, 0), cellSteps)
			far := min(max(c.far-floor, 0), cellSteps)
			front, back := dim(c.nearHue, nearHills, depth), dim(c.farHue, farHills, depth)
			switch {
			case near > 0 && near < cellSteps && far == cellSteps:
				b.cellOn(blocks[near], front, back)
			case near >= far && near > 0:
				b.cell(blocks[near], front)
			default:
				b.cell(blocks[far], back)
			}
		}
		lines = append(lines, b.String())
	}
	return lines
}

// wordmark is "reviewer-bot" in two rows of half blocks.
var wordmark = [...]string{
	"█▀█ █▀▀ █ █ █ █▀▀ █ █ █ █▀▀ █▀█ ▄▄ █▄▄ █▀█ ▀█▀",
	"█▀▄ ██▄ ▀▄▀ █ ██▄ ▀▄▀▄▀ ██▄ █▀▄    █▄█ █▄█  █ ",
}

// modelLook is how one model family appears everywhere in the TUI.
type modelLook struct {
	glyph string
	color rgb
}

func lookOf(model string) modelLook {
	switch {
	case strings.Contains(model, "gemini"):
		return modelLook{glyph: "✦", color: purple}
	case strings.Contains(model, "claude"):
		return modelLook{glyph: "◆", color: orange}
	case strings.Contains(model, "gpt") || strings.Contains(model, "codex"):
		return modelLook{glyph: "◈", color: teal}
	default:
		return modelLook{glyph: "•", color: slate400}
	}
}

func visibleWidth(s string) int { return ansi.StringWidth(s) }

// fit cuts s to width, marking the cut with an ellipsis.
func fit(s string, width int) string { return ansi.Truncate(s, max(0, width), "…") }

// pad fits s to width and fills the rest with spaces.
func pad(s string, width int) string {
	s = fit(s, width)
	return s + strings.Repeat(" ", max(0, width-visibleWidth(s)))
}

// spread puts left and right at the two ends of a line exactly width wide,
// cutting left short when they don't both fit.
func spread(left, right string, width int) string {
	right = fit(right, width)
	room := width - visibleWidth(right)
	if right != "" {
		room--
		right = " " + right
	}
	return pad(left, room) + right
}
