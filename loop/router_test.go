package loop

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

type namedRunner struct {
	model string
	fn    func(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(string)) error
}

func (r namedRunner) Model() string { return r.model }

func (r namedRunner) Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(string)) error {
	if r.fn == nil {
		return nil
	}
	return r.fn(ctx, pr, file, emit)
}

func TestWeightedRouterSplitAndSummary(t *testing.T) {
	t.Parallel()

	agy := namedRunner{model: "gemini-4-neon-xhigh", fn: nil}
	claude := namedRunner{model: "claude-opus-5-5", fn: nil}
	codex := namedRunner{model: "gpt-6.3-astra", fn: nil}

	router, err := NewWeightedRouter(
		WeightedOption{Runner: agy, Weight: 2},
		WeightedOption{Runner: claude, Weight: 1},
		WeightedOption{Runner: codex, Weight: 1},
	)
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}

	wantSummary := "2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra"
	if got := router.Summary(); got != wantSummary {
		t.Fatalf("Summary() = %q, want %q", got, wantSummary)
	}

	// Deterministic sweep over all 4 bucket values: 0,1 -> agy, 2 -> claude, 3 -> codex.
	roll := 0
	router.intN = func(n int) int {
		if n != 4 {
			t.Fatalf("intN(%d), want 4", n)
		}
		v := roll
		roll = (roll + 1) % n
		return v
	}

	pr := mustPR(t, 1)
	gotModels := []string{
		router.Select(pr).Model(),
		router.Select(pr).Model(),
		router.Select(pr).Model(),
		router.Select(pr).Model(),
	}
	wantModels := []string{"gemini-4-neon-xhigh", "gemini-4-neon-xhigh", "claude-opus-5-5", "gpt-6.3-astra"}
	for i := range wantModels {
		if gotModels[i] != wantModels[i] {
			t.Fatalf("roll %d selected %q, want %q", i, gotModels[i], wantModels[i])
		}
	}
}

func TestWeightedRouterValidation(t *testing.T) {
	t.Parallel()

	if _, err := NewWeightedRouter(); !errors.Is(err, ErrEmptyWeightedRouter) {
		t.Fatalf("empty error = %v, want ErrEmptyWeightedRouter", err)
	}
	if _, err := NewWeightedRouter(WeightedOption{Runner: nil, Weight: 1}); !errors.Is(err, ErrNilRunner) {
		t.Fatalf("nil runner error = %v, want ErrNilRunner", err)
	}
	r := namedRunner{model: "m", fn: nil}
	if _, err := NewWeightedRouter(WeightedOption{Runner: r, Weight: 0}); !errors.Is(err, ErrInvalidWeight) {
		t.Fatalf("zero weight error = %v, want ErrInvalidWeight", err)
	}
}

func TestWeightedRouterNormalizesWeightsByGCD(t *testing.T) {
	t.Parallel()

	agy := namedRunner{model: "gemini-4-neon-xhigh", fn: nil}
	claude := namedRunner{model: "claude-opus-5-5", fn: nil}

	single, err := NewWeightedRouter(WeightedOption{Runner: agy, Weight: 2})
	if err != nil {
		t.Fatalf("NewWeightedRouter(single): %v", err)
	}
	if got := single.Summary(); got != "1/1 gemini-4-neon-xhigh" {
		t.Fatalf("single Summary() = %q, want %q", got, "1/1 gemini-4-neon-xhigh")
	}

	even, err := NewWeightedRouter(
		WeightedOption{Runner: agy, Weight: 2},
		WeightedOption{Runner: claude, Weight: 2},
	)
	if err != nil {
		t.Fatalf("NewWeightedRouter(even): %v", err)
	}
	if got := even.Summary(); got != "1/2 gemini-4-neon-xhigh · 1/2 claude-opus-5-5" {
		t.Fatalf("even Summary() = %q, want %q", got, "1/2 gemini-4-neon-xhigh · 1/2 claude-opus-5-5")
	}
}

func TestLoopWithRouterAssignsModelPerTask(t *testing.T) {
	t.Parallel()

	agy := namedRunner{model: "gemini-4-neon-xhigh", fn: nil}
	claude := namedRunner{model: "claude-opus-5-5", fn: nil}
	router, err := NewWeightedRouter(
		WeightedOption{Runner: agy, Weight: 2},
		WeightedOption{Runner: claude, Weight: 1},
	)
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	roll := 0
	router.intN = func(n int) int {
		v := roll
		roll = (roll + 1) % n
		return v
	}

	src := &fakeSource{
		mu: sync.Mutex{},
		polls: []pollResult{
			{prs: []trigger.PullRequest{mustPR(t, 1), mustPR(t, 2), mustPR(t, 3)}, err: nil},
		},
		idx: 0,
	}

	var mu sync.Mutex
	modelByPR := make(map[int]string)
	doneCh := make(chan struct{})

	l, err := NewWithRouter(src, router, Config{
		Prompts:        []prompt.File{testPrompt(t)},
		PollInterval:   time.Hour,
		MaxConcurrency: 3,
		TaskTimeout:    5 * time.Second,
		InitialNextID:  0,
		OnEvent: func(ev Event) {
			u, ok := ev.(TaskUpdatedEvent)
			if !ok || u.Task.Status() != StatusSuccess {
				return
			}
			mu.Lock()
			modelByPR[u.Task.PR().Number()] = u.Task.Runs()[0].Model()
			if len(modelByPR) == 3 {
				close(doneCh)
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewWithRouter: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- l.Run(ctx)
	}()

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for routed tasks")
	}

	cancel()
	<-runDone

	mu.Lock()
	defer mu.Unlock()
	if modelByPR[1] != "gemini-4-neon-xhigh" || modelByPR[2] != "gemini-4-neon-xhigh" || modelByPR[3] != "claude-opus-5-5" {
		t.Fatalf("unexpected model assignment: %v", modelByPR)
	}
}

func TestWeightedRouterShares(t *testing.T) {
	t.Parallel()

	router, err := NewWeightedRouter(
		WeightedOption{Runner: namedRunner{model: "a", fn: nil}, Weight: 4},
		WeightedOption{Runner: namedRunner{model: "b", fn: nil}, Weight: 12},
	)
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	shares := router.Shares()
	if len(shares) != 2 || shares[0].String() != "1/4 a" || shares[1].String() != "3/4 b" {
		t.Fatalf("Shares() = %v, want 1/4 a and 3/4 b", shares)
	}
	if got := shares[1].Fraction(); got != 0.75 {
		t.Errorf("Fraction() = %v, want 0.75", got)
	}
}
