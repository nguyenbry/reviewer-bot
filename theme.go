package main

import (
	"errors"
	"fmt"
	"hash/fnv"
	"image/color"
	"math"
	"slices"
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
)

// rgbOf drops what a color has beyond 24 bits.
func rgbOf(c color.Color) rgb {
	const drop = 8 // color.Color has 16 bits for each channel
	r, g, b, _ := c.RGBA()
	return rgb{r: uint8(r >> drop), g: uint8(g >> drop), b: uint8(b >> drop)} //nolint:gosec // G115: RGBA returns 16-bit values
}

// mix returns the color t of the way from c to other, with t held to 0..1.
func (c rgb) mix(other rgb, t float64) rgb {
	t = min(max(t, 0), 1)
	channel := func(from, to uint8) uint8 {
		return uint8(float64(from) + (float64(to)-float64(from))*t)
	}
	return rgb{r: channel(c.r, other.r), g: channel(c.g, other.g), b: channel(c.b, other.b)}
}

// ring is a gradient that wraps around, so it can drift forever without a
// visible jump.
type ring [3]rgb

// at returns the ring's color at pos, where every whole number is the same
// point on it.
func (r ring) at(pos float64) rgb {
	scaled := (pos - math.Floor(pos)) * float64(len(r))
	i := int(scaled)
	return r[i%len(r)].mix(r[(i+1)%len(r)], scaled-float64(i))
}

// palette is a color theme. It sets the ring that borders, the logo and the sky
// drift through. Status and model colors mean something, so they never change.
type palette struct {
	name string
	ring ring
}

var palettes = [...]palette{
	{name: "aurora", ring: ring{violet, fuchsia, sky}},
	{name: "ember", ring: ring{{r: 244, g: 63, b: 94}, {r: 251, g: 146, b: 60}, {r: 250, g: 214, b: 90}}},
	{name: "ocean", ring: ring{{r: 37, g: 99, b: 235}, {r: 34, g: 211, b: 238}, {r: 110, g: 231, b: 203}}},
	{name: "forest", ring: ring{{r: 16, g: 150, b: 110}, {r: 163, g: 230, b: 83}, {r: 45, g: 212, b: 191}}},
	{name: "sakura", ring: ring{{r: 244, g: 114, b: 182}, {r: 253, g: 196, b: 214}, {r: 167, g: 139, b: 250}}},
	{name: "moonlight", ring: ring{{r: 96, g: 112, b: 160}, {r: 226, g: 232, b: 245}, {r: 129, g: 161, b: 222}}},
}

var errUnknownTheme = errors.New("unknown theme")

// paletteNamed returns the palette called name, or the first one for "".
func paletteNamed(name string) (palette, error) {
	if name == "" {
		return palettes[0], nil
	}
	names := make([]string, 0, len(palettes))
	for _, p := range palettes {
		if strings.EqualFold(p.name, name) {
			return p, nil
		}
		names = append(names, p.name)
	}
	return palette{}, fmt.Errorf("%w %q, pick one of %s", errUnknownTheme, name, strings.Join(names, ", "))
}

// next returns the palette after p, starting over after the last.
func (p palette) next() palette {
	i := slices.Index(palettes[:], p)
	return palettes[(i+1)%len(palettes)]
}

// colors is what one frame is drawn with.
type colors struct {
	ring
	// night is what fades sink into: the terminal's own background when it is
	// known, so nothing leaves a box around itself.
	night rgb
}

// near reports whether c and other look the same.
func (c rgb) near(other rgb) bool {
	const visible = 4
	apart := func(a, b uint8) bool { return max(a, b)-min(a, b) >= visible }
	return !apart(c.r, other.r) && !apart(c.g, other.g) && !apart(c.b, other.b)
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
	if r != ' ' && (!b.hasFG || b.fg != fg) {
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

// authorColors tell people apart. None of them is a status or model color.
var authorColors = [...]rgb{
	{r: 244, g: 114, b: 182}, // pink
	{r: 163, g: 230, b: 53},  // lime
	{r: 129, g: 140, b: 248}, // indigo
	{r: 253, g: 230, b: 138}, // lemon
	{r: 165, g: 243, b: 252}, // ice
	{r: 214, g: 180, b: 140}, // sand
}

// authorColor gives each login its own color, the same one every time.
func authorColor(login string) rgb {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(login)))
	return authorColors[h.Sum64()%uint64(len(authorColors))]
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
