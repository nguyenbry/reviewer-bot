package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	demoPollInterval = 9 * time.Second
	demoTimeout      = 40 * time.Second
	demoConcurrency  = 3
	demoFirstPR      = 212
	demoListDelay    = 1500 * time.Millisecond
	demoMinSteps     = 9
	demoMoreSteps    = 22
	demoMinPause     = 350 * time.Millisecond
	demoMorePause    = 900 * time.Millisecond
	demoBurstOneIn   = 5
	demoBurst        = 7
	demoFailOneIn    = 7
	demoFilePerm     = 0o600
	demoOutagePoll   = 5
)

var demoTitles = []string{
	"Retry the upload when the access token expires",
	"Show due dates in the reader's time zone",
	"Drop the old sessions table after the backfill",
	"Add keyboard shortcuts to the inbox",
	"Fix a race between two saves of the same note",
	"Cache avatars for the length of a session",
	"Split the email worker out of the API process",
	"Use one date picker across the whole app",
	"Rate limit the public webhook endpoint",
	"Explain why an import was rejected",
	"Upgrade the PDF renderer and fix clipped tables",
	"Stream large exports instead of building them in memory",
}

var demoAuthors = []string{"maya", "theo", "priya", "sam"}

var demoOutput = []string{
	"gh pr diff --name-only",
	"gh pr view --json files,headRefOid",
	"Read: internal/upload/retry.go",
	"Read: internal/upload/retry_test.go",
	"git worktree add /tmp/review-7f3a",
	"rg -n 'retryAfter' internal",
	"thinking...",
	"Checking what happens when both requests arrive together",
	"The lock is released before the second write",
	"go test ./internal/upload -run TestRetry",
	"No test covers an expired token on the last chunk",
	"Drafting 3 inline comments",
	"Comparing this with how the other workers handle it",
}

var (
	errDemoRateLimit = errors.New("exit status 1: rate limited, try again in 4 minutes")
	errDemoOutage    = errors.New("github api 503: service unavailable")
	errDemoPost      = errors.New("could not post the review: gh is signed out")
)

// newDemoSession builds a session that reviews made-up pull requests with
// made-up CLIs. It reads no configuration and calls nothing.
func newDemoSession(_ context.Context) (session, error) {
	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		return session{}, fmt.Errorf("demo repo: %w", err)
	}
	prs := make([]trigger.Summary, 0, len(demoTitles))
	for i, title := range demoTitles {
		pr, err := trigger.NewPullRequest(repo, demoFirstPR+i)
		if err != nil {
			return session{}, fmt.Errorf("demo pull request: %w", err)
		}
		age, draft := time.Duration(i*i+1)*13*time.Minute, i%5 == 3
		prs = append(prs, trigger.NewSummary(pr.WithTitle(title).WithAuthor(demoAuthors[i%len(demoAuthors)]), draft, time.Now().Add(-age)))
	}

	router, err := loop.NewWeightedRouter(
		loop.WeightedOption{Runner: demoRunner{model: "gemini-4-neon-xhigh"}, Weight: defaultAgyWeight},
		loop.WeightedOption{Runner: demoRunner{model: "claude-opus-5-5"}, Weight: defaultClaudeWeight},
		loop.WeightedOption{Runner: demoRunner{model: "gpt-6.3-astra"}, Weight: defaultCodexWeight},
	)
	if err != nil {
		return session{}, fmt.Errorf("demo router: %w", err)
	}

	dir, err := os.MkdirTemp("", "reviewer-bot-demo-")
	if err != nil {
		return session{}, fmt.Errorf("demo prompts: %w", err)
	}
	removeDir := func() { _ = os.RemoveAll(dir) }
	prompts, err := writeDemoPrompts(dir)
	if err != nil {
		removeDir()
		return session{}, err
	}

	source := &demoSource{prs: prs, polls: 0, next: 0}
	return session{
		cfg: appConfig{
			githubToken:    "",
			repos:          []trigger.Repo{repo},
			pollInterval:   demoPollInterval,
			maxConcurrency: demoConcurrency,
			taskTimeout:    demoTimeout,
			promptFiles:    nil,
			agyWeight:      defaultAgyWeight,
			claudeWeight:   defaultClaudeWeight,
			codexWeight:    defaultCodexWeight,
			palette:        palettes[0],
		},
		source:  source,
		lister:  source,
		router:  router,
		prompts: prompts,
		skipped: nil,
		close:   removeDir,
	}, nil
}

func writeDemoPrompts(dir string) ([]prompt.File, error) {
	paths := []string{filepath.Join(dir, "review.md"), filepath.Join(dir, "docs.md")}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("Review the pull request."), demoFilePerm); err != nil {
			return nil, fmt.Errorf("demo prompts: %w", err)
		}
	}
	return openPrompts(paths)
}

// demoSource finds nothing on its first check, so the idle screen shows, then
// finds one or two pull requests each time until it has been through them all.
// One check fails, to show what a GitHub outage looks like.
type demoSource struct {
	prs   []trigger.Summary
	polls int
	next  int
}

func (s *demoSource) Poll(_ context.Context) ([]trigger.PullRequest, error) {
	s.polls++
	switch s.polls {
	case 1:
		return nil, nil
	case demoOutagePoll:
		return nil, errDemoOutage
	}
	var found []trigger.PullRequest
	for range 1 + rand.IntN(2) {
		if s.next < len(s.prs) {
			found = append(found, s.prs[s.next].PullRequest)
			s.next++
		}
	}
	return found, nil
}

func (s *demoSource) ListRecent(ctx context.Context, limit int) ([]trigger.Summary, error) {
	select {
	case <-time.After(demoListDelay):
		return s.prs[:min(limit, len(s.prs))], nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// demoRunner prints made-up progress for a while and sometimes fails.
type demoRunner struct {
	model string
}

func (r demoRunner) Model() string { return r.model }

func (r demoRunner) Run(ctx context.Context, _ trigger.PullRequest, _ prompt.File, emit func(string)) error {
	emit("session started (" + r.model + ")")
	for range demoMinSteps + rand.IntN(demoMoreSteps) {
		select {
		case <-time.After(demoMinPause + rand.N(demoMorePause)):
			lines := 1
			if rand.IntN(demoBurstOneIn) == 0 {
				lines += rand.IntN(demoBurst)
			}
			for range lines {
				emit(demoOutput[rand.IntN(len(demoOutput))])
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if rand.IntN(demoFailOneIn) > 0 {
		return nil
	}
	if rand.IntN(2) == 0 {
		return errDemoRateLimit
	}
	return errDemoPost
}
