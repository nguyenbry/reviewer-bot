package main

import (
	"math"
	"strings"
	"time"
)

// canvas is a picture made of terminal cells. A cell holds two square pixels,
// one above the other, and can have a glyph on top of them.
type canvas struct {
	colors

	width, rows int
	pixels      []rgb // width across, two for each row
	glyphs      []glyph
	quiet       area
}

// glyph is one character on a canvas. Its zero value is none.
type glyph struct {
	char  rune
	color rgb
}

// area is a part of a canvas that light stays away from, so text reads well
// there. Its zero value is nowhere.
type area struct {
	x, y, width, rows int
}

func newCanvas(width, rows int, c colors, quiet area) canvas {
	pixels := make([]rgb, width*rows*2)
	for i := range pixels {
		pixels[i] = c.night
	}
	return canvas{
		colors: c,
		width:  width, rows: rows,
		pixels: pixels,
		glyphs: make([]glyph, width*rows),
		quiet:  quiet,
	}
}

// open is how much light pixel x, y lets through: 0 in the quiet area, rising
// to 1 a few cells away from it.
func (c canvas) open(x, y int) float64 {
	const reach = 7.0
	if c.quiet.width == 0 {
		return 1
	}
	dx := max(c.quiet.x-x, x-(c.quiet.x+c.quiet.width-1), 0)
	dy := max(2*c.quiet.y-y, y-(2*(c.quiet.y+c.quiet.rows)-1), 0)
	return 1 - bump(math.Hypot(float64(dx), float64(dy)), 0, reach)
}

// light mixes color into pixel x, y, less so in the quiet area.
func (c canvas) light(x, y int, color rgb, strength float64) {
	c.dot(x, y, color, strength*c.open(x, y))
}

// dot mixes color into pixel x, y wherever it is.
func (c canvas) dot(x, y int, color rgb, strength float64) {
	if x >= 0 && x < c.width && y >= 0 && y < 2*c.rows {
		i := y*c.width + x
		c.pixels[i] = c.pixels[i].mix(color, strength)
	}
}

// inSteps rounds v to one of a few levels, so a slow change repaints only a few
// cells a frame.
func inSteps(v, steps float64) float64 { return math.Round(v*steps) / steps }

// glow lights a soft disc around a point.
func (c canvas) glow(x, y float64, color rgb, reach, strength float64) {
	const cutoff = 2.2
	far := int(reach * cutoff)
	for py := int(y) - far; py <= int(y)+far; py++ {
		for px := int(x) - far; px <= int(x)+far; px++ {
			c.light(px, py, color, strength*bump(math.Hypot(float64(px)-x, float64(py)-y), 0, reach))
		}
	}
}

// put draws a glyph over a cell.
func (c canvas) put(x, row int, char rune, color rgb) {
	if x >= 0 && x < c.width && row >= 0 && row < c.rows {
		c.glyphs[row*c.width+x] = glyph{char: char, color: color}
	}
}

// write draws s from a cell to the right.
func (c canvas) write(x, row int, s string, color rgb) {
	for _, char := range s {
		c.put(x, row, char, color)
		x++
	}
}

// cell returns the two pixels of a cell.
func (c canvas) cell(x, row int) (top, bottom rgb) {
	return c.pixels[2*row*c.width+x], c.pixels[(2*row+1)*c.width+x]
}

// dark reports whether no light you could see reaches a cell.
func (c canvas) dark(x, row int) bool {
	top, bottom := c.cell(x, row)
	return top.near(c.night) && bottom.near(c.night)
}

// segment returns the cells of a row from one column up to another.
func (c canvas) segment(row, from, to int) string {
	const half = 0.5
	b := newBrush(max(0, to-from))
	for x := from; x < to; x++ {
		top, bottom := c.cell(x, row)
		g := c.glyphs[row*c.width+x]
		switch {
		case g.char == '█' || g.char != 0 && c.dark(x, row):
			b.cell(g.char, g.color)
		case g.char != 0:
			b.cellOn(g.char, g.color, top.mix(bottom, half))
		case c.dark(x, row):
			b.cell(' ', c.night)
		case top.near(bottom):
			b.cellOn(' ', top, top)
		case bottom.near(c.night):
			b.cell('▀', top)
		case top.near(c.night):
			b.cell('▄', bottom)
		default:
			b.cellOn('▀', top, bottom)
		}
	}
	return b.String()
}

// lines returns every row, with text centered over the rows it is given for.
func (c canvas) lines(text map[int]string) []string {
	lines := make([]string, 0, c.rows)
	for row := range c.rows {
		over := fit(text[row], c.width)
		from := (c.width - visibleWidth(over)) / 2
		if over == "" {
			lines = append(lines, c.segment(row, 0, c.width))
			continue
		}
		lines = append(lines, c.segment(row, 0, from)+over+c.segment(row, from+visibleWidth(over), c.width))
	}
	return lines
}

// stars scatters faint twinkling stars over the top rows.
func (c canvas) stars(rows int, seconds float64) {
	const (
		density  = 0.032
		bright   = 0.12 // share of stars that are big
		dimmest  = 0.15
		levels   = 6
		clearest = 0.6
	)
	for row := range rows {
		for x := range c.width {
			id := []uint64{uint64(x), uint64(row)}
			if chance(id...) >= density || !c.dark(x, row) || c.open(x, 2*row) < clearest {
				continue
			}
			kind, phase := chance(append(id, 1)...), chance(append(id, 2)...)
			lit := 0.5 + 0.5*math.Sin(seconds*(0.4+phase)+phase*2*math.Pi)
			lit = dimmest + (1-dimmest)*inSteps(lit, levels)
			char, color := '·', slate400
			switch {
			case kind < bright/2:
				char, color = '✦', white
			case kind < bright:
				char, color = '+', slate200
			}
			c.put(x, row, char, c.night.mix(color.mix(c.at(phase), 1-dimmest*2-phase/2), lit))
		}
	}
}

// aurora hangs curtains of light in the sky, each a wandering lower edge with
// rays fading upward from it. strength is from 0 to 1.
func (c canvas) aurora(rows int, seconds, strength float64) {
	const (
		falloff = 2.6 // how fast light fades below the edge, in pixels
		fade    = 1.7 // how much faster it fades near the top
		hueSpan = 0.34
		hues    = 60
		levels  = 44
	)
	type curtain struct {
		base, sway   float64 // where the lower edge is, in shares of the sky
		stretch      float64
		speed        float64
		height, glow float64
		hue          float64
	}
	height := float64(2 * rows)
	for _, k := range []curtain{
		{base: 0.46, sway: 0.13, stretch: 0.031, speed: 0.16, height: 0.50, glow: 0.50, hue: 0.35},
		{base: 0.66, sway: 0.12, stretch: 0.043, speed: -0.12, height: 0.55, glow: 0.62, hue: 0},
	} {
		for x := range c.width {
			pos, shift := float64(x)*k.stretch, seconds*k.speed
			edge := height * (k.base + k.sway*math.Sin(pos+shift) + k.sway*0.5*math.Sin(pos*2.7-shift*1.6))
			tall := height * k.height * (0.75 + 0.25*math.Sin(pos*1.3-shift*2))
			// Patches of the curtain come and go, and rays run through them.
			patch := 0.55 + 0.45*math.Sin(pos*0.8-shift*1.3+k.hue*9)
			ray := 0.70 + 0.20*math.Sin(float64(x)*0.55+3*math.Sin(pos+shift*2)) + 0.10*math.Sin(float64(x)*1.31-shift*5)
			hue := float64(x)/210 - seconds*0.012 + k.hue
			for y := max(0, int(edge-tall)); y < min(2*rows, int(edge+falloff*2)); y++ {
				up := (edge - float64(y)) / tall
				lit := math.Pow(max(0, 1-up), fade)
				if up < 0 {
					lit = bump(float64(y), edge, falloff)
				}
				color := c.at(inSteps(hue+max(0, up)*hueSpan, hues))
				c.light(x, y, color, inSteps(lit*patch*ray*k.glow*strength, levels))
			}
		}
	}
}

// moonPhase is how far the moon is through its cycle: 0 is new, 0.5 is full.
func moonPhase(at time.Time) float64 {
	const cycle = 29.530588853 * 24 // hours
	newMoon := time.Date(2000, time.January, 6, 18, 14, 0, 0, time.UTC)
	turns := at.Sub(newMoon).Hours() / cycle
	return turns - math.Floor(turns)
}

// moonPlace is the pixel the moon is around and its radius.
func (c canvas) moonPlace() (x, y, radius float64) {
	const (
		across, down     = 0.86, 0.22
		share            = 0.22
		smallest, widest = 3.6, 7.5
		gap              = 2 // from the top
	)
	radius = min(max(float64(c.rows)*share, smallest), widest)
	return across * float64(c.width), max(down*float64(c.rows), radius+gap), radius
}

// moon draws a moon around a pixel, lit as it is at phase.
func (c canvas) moon(x, y, radius, phase float64) {
	const (
		samples    = 4 // across each pixel, for a smooth edge
		earthshine = 0.10
		halo       = 0.16
		haloReach  = 1.7 // in moons
		craterDark = 0.5
	)
	surface := rgb{r: 244, g: 241, b: 226}
	craters := [...]struct{ x, y, size float64 }{{-0.35, -0.25, 0.34}, {0.30, 0.10, 0.24}, {-0.10, 0.48, 0.26}, {0.22, -0.52, 0.18}}
	turn := math.Cos(2 * math.Pi * phase)
	full := (1 - turn) / 2
	c.glow(x, y, surface, radius*haloReach, halo*full)
	for py := int(y - radius); py <= int(y+radius+1); py++ {
		for px := int(x - radius); px <= int(x+radius+1); px++ {
			var disc, sun float64
			for i := range samples * samples {
				u := (float64(px) + (float64(i%samples)+0.5)/samples - x) / radius
				v := (float64(py) + (float64(i/samples)+0.5)/samples - y) / radius
				if u*u+v*v > 1 {
					continue
				}
				disc++
				edge := turn * math.Sqrt(1-v*v)
				if (phase < 0.5 && u > edge) || (phase >= 0.5 && u < -edge) {
					sun++
				}
			}
			shade := surface
			for _, k := range craters {
				u, v := (float64(px)+0.5-x)/radius, (float64(py)+0.5-y)/radius
				shade = shade.mix(slate400, craterDark*bump(math.Hypot(u-k.x, v-k.y), 0, k.size))
			}
			c.light(px, py, slate400, earthshine*disc/(samples*samples))
			c.light(px, py, shade, sun/(samples*samples))
		}
	}
}

// What chance decides about each shooting star.
const (
	starStart uint64 = iota
	starSkips
	starWay
	starX
	starY
)

// shootingStar reports how far along the current shooting star is, from 0 to 1,
// and which one it is. There is none most of the time.
func shootingStar(seconds float64) (progress float64, id uint64, falling bool) {
	const (
		every  = 9.0
		lasts  = 0.9
		seldom = 0.25
	)
	id = uint64(seconds / every)
	starts := chance(id, starStart) * (every - lasts)
	progress = (math.Mod(seconds, every) - starts) / lasts
	return progress, id, progress >= 0 && progress < 1 && chance(id, starSkips) > seldom
}

func (c canvas) shootingStar(rows int, seconds float64) {
	const (
		travel = 46.0
		tail   = 16
		slope  = 0.42
		ahead  = 0.25 // it starts out already bright
	)
	progress, id, falling := shootingStar(seconds)
	if !falling {
		return
	}
	way := 1.0
	if chance(id, starWay) < 0.5 {
		way = -1
	}
	x := (0.2 + 0.6*chance(id, starX)) * float64(c.width)
	y := chance(id, starY) * float64(rows) * 0.7
	for i := range tail {
		along := progress*travel - float64(i)
		if along < 0 {
			break
		}
		fade := (1 - float64(i)/tail) * math.Sin(math.Pi*min(progress+ahead, 1))
		c.light(int(x+way*along), int(y+slope*along), white.mix(c.at(float64(i)/tail), float64(i)/tail), fade*fade)
	}
}

// firework bursts at a pixel. age goes from 0 to 1.
func (c canvas) firework(x, y float64, color rgb, seed uint64, age float64) {
	const (
		sparks  = 34
		trail   = 5
		echo    = 0.035 // how far apart a spark's trail is, in age
		gravity = 5.0
		burst   = 3.2
		flash   = 0.18
		crackle = 30.0
		across  = 0.16 // the most of the canvas it covers
		down    = 0.62
		biggest = 15.0
		core    = 0.5
		halo    = 0.8
	)
	reach := min(float64(c.width)*across, float64(c.rows)*down, biggest)
	if age < flash {
		c.glow(x, y, white, reach*core, 1-age/flash)
	}
	c.glow(x, y, color, reach*halo, 0.30*(1-age)*(1-age))
	for i := range sparks {
		angle := (float64(i) + chance(seed, uint64(i))) / sparks * 2 * math.Pi
		speed := 0.45 + 0.55*chance(seed, uint64(i), 1)
		for j := range trail {
			then := age - float64(j)*echo
			if then < 0 {
				break
			}
			out := reach * speed * (1 - math.Exp(-burst*then))
			fade := (1 - age) * (1 - float64(j)/trail)
			if age > 0.5 { // sparks crackle on their way out
				fade *= 0.45 + 0.55*chance(seed, uint64(i), uint64(age*crackle))
			}
			hot := color.mix(white, (1-age)*0.7-float64(j)*0.15)
			c.light(int(x+out*math.Cos(angle)), int(y+out*math.Sin(angle)+gravity*then*then), hot, fade)
		}
	}
}

// lantern floats at a pixel with its label below it.
func (c canvas) lantern(x, y float64, color rgb, label string, lit float64) {
	const (
		halo  = 5.5
		haloY = 0.34
		warm  = 0.45
	)
	c.glow(x, y, color, halo, haloY*lit)
	body := color.mix(white, warm*lit)
	for dy := -1; dy <= 1; dy++ {
		for dx := range 2 {
			c.dot(int(x)+dx, int(y)+dy, body, 1)
		}
	}
	c.write(int(x)+1-len([]rune(label))/2, int(y)/2+2, label, slate400.mix(color, 1-warm))
}

// hills draws two layers of drifting hills over the bottom rows.
func (c canvas) hills(rows int, seconds float64) {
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
		return hue.mix(c.night, l.dimTop+(l.dimBottom-l.dimTop)*depth)
	}
	height := func(x int, l layer) int {
		pos, shift := float64(x)*l.stretch, seconds*l.speed
		swell := 0.26*math.Sin(pos+shift) + 0.16*math.Sin(pos*2.3-shift*0.7)
		return int((l.level + swell) * float64(rows*cellSteps))
	}
	blocks := []rune(" ▁▂▃▄▅▆▇█")
	for x := range c.width {
		hue := float64(x)/colorWidth - seconds*colorDrift
		nearTop, farTop := height(x, nearHills), height(x, farHills)
		nearHue, farHue := c.at(hue), c.at(hue+hueGap)
		for y := range rows {
			row := c.rows - rows + y
			floor := (rows - 1 - y) * cellSteps
			depth := float64(y) / float64(rows)
			near := min(max(nearTop-floor, 0), cellSteps)
			far := min(max(farTop-floor, 0), cellSteps)
			front, back := dim(nearHue, nearHills, depth), dim(farHue, farHills, depth)
			// A cell has room for two colors. Where both hills end in it, the far
			// one blends with the sky by how much of the rest it covers.
			if near > 0 && far > near {
				covers := float64(far-near) / float64(cellSteps-near)
				for y := 2 * row; y <= 2*row+1; y++ {
					c.pixels[y*c.width+x] = c.pixels[y*c.width+x].mix(back, covers)
				}
			}
			switch {
			case near > 0:
				c.put(x, row, blocks[near], front)
			case far > 0:
				c.put(x, row, blocks[far], back)
			}
		}
	}
}

// bigDigits is a 3 by 5 pixel font, one bit for each pixel, top row first.
var bigDigits = map[rune][5]uint8{
	'0': {0b111, 0b101, 0b101, 0b101, 0b111},
	'1': {0b010, 0b110, 0b010, 0b010, 0b111},
	'2': {0b111, 0b001, 0b111, 0b100, 0b111},
	'3': {0b111, 0b001, 0b111, 0b001, 0b111},
	'4': {0b101, 0b101, 0b111, 0b001, 0b001},
	'5': {0b111, 0b100, 0b111, 0b001, 0b111},
	'6': {0b111, 0b100, 0b111, 0b101, 0b111},
	'7': {0b111, 0b001, 0b001, 0b001, 0b001},
	'8': {0b111, 0b101, 0b111, 0b101, 0b111},
	'9': {0b111, 0b101, 0b111, 0b001, 0b111},
	':': {0b000, 0b010, 0b000, 0b010, 0b000},
}

const (
	digitColumns = 3
	digitRows    = 5
	digitScale   = 2 // pixels a font pixel takes each way
	digitStep    = (digitColumns + 1) * digitScale
)

// bigText returns how s looks in big digits: one string for each cell row, two
// pixels high.
func bigText(s string, color func(x, y int) rgb) []string {
	width := len(s)*digitStep - digitScale
	on := func(x, y int) bool {
		bits := bigDigits[rune(s[x/digitStep])]
		column := x % digitStep / digitScale
		return column < digitColumns && bits[y/digitScale]>>(digitColumns-1-column)&1 == 1
	}
	lines := make([]string, 0, digitRows)
	for row := range digitRows * digitScale / 2 {
		b := newBrush(width)
		for x := range width {
			if on(x, 2*row) {
				b.cell('█', color(x, 2*row))
			} else {
				b.cell(' ', color(x, 2*row))
			}
		}
		lines = append(lines, b.String())
	}
	return lines
}

func blank(width int) string { return strings.Repeat(" ", max(0, width)) }
