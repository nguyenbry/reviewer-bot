package main

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// wordmark is "reviewer-bot" in two rows of half blocks.
var wordmark = [...]string{
	"█▀█ █▀▀ █ █ █ █▀▀ █ █ █ █▀▀ █▀█ ▄▄ █▄▄ █▀█ ▀█▀",
	"█▀▄ ██▄ ▀▄▀ █ ██▄ ▀▄▀▄▀ ██▄ █▀▄    █▄█ █▄█  █ ",
}

// bump is 1 at center and falls off smoothly to 0 within a few times reach.
func bump(x, center, reach float64) float64 {
	d := (x - center) / reach
	return math.Exp(-d * d)
}

// chance turns seeds into an evenly spread number from 0 to 1. The same seeds
// always give the same number, so scattered things stay where they are from one
// frame to the next.
func chance(seeds ...uint64) float64 {
	var h uint64
	for _, seed := range seeds {
		// splitmix64
		h += seed + 0x9e3779b97f4a7c15
		h = (h ^ (h >> 30)) * 0xbf58476d1ce4e5b9
		h = (h ^ (h >> 27)) * 0x94d049bb133111eb
		h ^= h >> 31
	}
	return float64(h) / math.MaxUint64
}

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

// decode settles s out of static from left to right. At progress 1 it is s. It
// always takes the same width, so wide characters are left alone.
func decode(s string, progress, seconds float64) string {
	const (
		static = 7.0 // how many runes flicker ahead of the settled ones
		flips  = 24.0
	)
	if progress >= 1 {
		return s
	}
	glyphs := []rune("▘▝▖▗▚▞░▒/\\<>+=#")
	settled := progress * (float64(utf8.RuneCountInString(s)) + static)
	i := 0
	return strings.Map(func(r rune) rune {
		ahead := float64(i) - settled + static
		i++
		switch {
		case ahead < 0 || r > unicode.MaxASCII && !isBlock(r):
			return r
		case ahead >= static:
			return ' '
		default:
			pick := chance(uint64(i), uint64(seconds*flips)) //nolint:gosec // G115: i counts runes up from 0
			return glyphs[int(pick*float64(len(glyphs)-1))]
		}
	}, s)
}

// isBlock reports whether r is one of the block characters the logo uses.
func isBlock(r rune) bool { return r >= '▀' && r <= '▟' }

// sparkle fills width cells with scattered sparks that fade with strength.
func sparkle(width int, c rgb, strength float64, seed uint64, seconds float64) string {
	const (
		density = 0.30
		twinkle = 9.0
		spread  = 0.5
	)
	glyphs := []rune("·+✦·✧")
	sparks := make([]rune, max(0, width))
	for x := range sparks {
		sparks[x] = ' '
		if chance(seed, uint64(x)) < density*math.Sqrt(strength) {
			sparks[x] = glyphs[int(chance(seed, uint64(x), 1)*float64(len(glyphs)-1)+spread)]
		}
	}
	return paint(string(sparks), func(x int) rgb {
		phase := chance(seed, uint64(x), 2) * 2 * math.Pi //nolint:gosec // G115: x counts cells up from 0
		lit := 0.5 + 0.5*math.Sin(seconds*twinkle+phase)
		return slate700.mix(c.mix(white, lit*spread), strength*(spread+lit*spread))
	})
}
