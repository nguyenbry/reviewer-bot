package main

import (
	"math"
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
