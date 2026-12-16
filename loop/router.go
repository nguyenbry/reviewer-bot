package loop

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

var (
	// ErrEmptyWeightedRouter reports a weighted router with no entries.
	ErrEmptyWeightedRouter = errors.New("at least one weighted runner is required")
	// ErrInvalidWeight reports a non-positive runner weight.
	ErrInvalidWeight = errors.New("runner weight must be positive")
)

// WeightedOption pairs a Runner with a positive relative selection weight.
type WeightedOption struct {
	Runner Runner
	Weight int
}

// WeightedRouter selects a Runner randomly according to integer weights.
type WeightedRouter struct {
	entries     []WeightedOption
	totalWeight int
	intN        func(int) int
}

// NewWeightedRouter validates entries and returns a WeightedRouter.
func NewWeightedRouter(entries ...WeightedOption) (*WeightedRouter, error) {
	if len(entries) == 0 {
		return nil, ErrEmptyWeightedRouter
	}

	divisor := 0
	for _, entry := range entries {
		if entry.Runner == nil {
			return nil, ErrNilRunner
		}
		if entry.Weight <= 0 {
			return nil, fmt.Errorf("%s weight %d: %w", entry.Runner.Model(), entry.Weight, ErrInvalidWeight)
		}
		divisor = gcd(divisor, entry.Weight)
	}

	normalized := make([]WeightedOption, len(entries))
	total := 0
	for i, entry := range entries {
		w := entry.Weight / divisor
		normalized[i] = WeightedOption{
			Runner: entry.Runner,
			Weight: w,
		}
		total += w
	}

	return &WeightedRouter{
		entries:     normalized,
		totalWeight: total,
		intN:        rand.IntN,
	}, nil
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// Select chooses a Runner according to the configured weights.
func (r *WeightedRouter) Select(_ trigger.PullRequest) Runner {
	roll := r.intN(r.totalWeight)
	acc := 0
	for _, entry := range r.entries {
		acc += entry.Weight
		if roll < acc {
			return entry.Runner
		}
	}
	return r.entries[len(r.entries)-1].Runner
}

// Share is how often a WeightedRouter picks one model.
type Share struct {
	Model  string
	Weight int
	Total  int
}

// Fraction returns the share as a number from 0 to 1.
func (s Share) Fraction() float64 { return float64(s.Weight) / float64(s.Total) }

// String returns the share as a label, e.g. "2/3 gemini-4-neon-xhigh".
func (s Share) String() string { return fmt.Sprintf("%d/%d %s", s.Weight, s.Total, s.Model) }

// Shares returns each model's share of the picks, in entry order.
func (r *WeightedRouter) Shares() []Share {
	shares := make([]Share, 0, len(r.entries))
	for _, entry := range r.entries {
		shares = append(shares, Share{Model: entry.Runner.Model(), Weight: entry.Weight, Total: r.totalWeight})
	}
	return shares
}

// Summary returns a concise label showing each model and its weight share,
// e.g. "2/3 gemini-4-neon-xhigh · 1/3 claude-opus-5-5".
func (r *WeightedRouter) Summary() string {
	parts := make([]string, 0, len(r.entries))
	for _, share := range r.Shares() {
		parts = append(parts, share.String())
	}
	return strings.Join(parts, " · ")
}
