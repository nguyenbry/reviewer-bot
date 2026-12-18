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
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	demoPollInterval = 9 * time.Second
	demoTimeout      = 40 * time.Second
	demoConcurrency  = 3
	demoFirstPR      = 212
	demoListCount    = 120
	demoListDelay    = 1500 * time.Millisecond
	demoMoreDelay    = 450 * time.Millisecond
	demoMinSteps     = 9
	demoMoreSteps    = 22
	demoMinPause     = 350 * time.Millisecond
	demoMorePause    = 900 * time.Millisecond
	demoBurstOneIn   = 5
	demoBurst        = 7
	demoFailOneIn    = 7
	demoAskOneIn     = 3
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
	prs := make([]trigger.Summary, 0, demoListCount)
	for i := range demoListCount {
		num := demoFirstPR + demoListCount - 1 - i
		title := demoTitles[i%len(demoTitles)]
		pr, err := trigger.NewPullRequest(repo, num)
		if err != nil {
			return session{}, fmt.Errorf("demo pull request: %w", err)
		}
		age := time.Duration(i*i+1) * 13 * time.Minute
		state := trigger.PRStateOpen
		draft := false
		switch i % 6 {
		case 3:
			draft = true
		case 4:
			state = trigger.PRStateMerged
		case 5:
			state = trigger.PRStateClosed
		}
		prs = append(prs, trigger.NewSummaryWithState(pr.WithTitle(title).WithAuthor(demoAuthors[i%len(demoAuthors)]), state, draft, time.Now().Add(-age)))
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
			databaseURL:             "",
			githubToken:             "",
			githubAppID:             "",
			githubAppInstallationID: "",
			githubAppPrivateKeyPath: "",
			githubAppPrivateKey:     "",
			repos:                   []trigger.Repo{repo},
			reposDir:                "",
			disableMCP:              true,
			linearAPIKey:            "",
			linearClientID:          "",
			linearClientSecret:      "",
			slackUserToken:          "",
			slackBotToken:           "",
			slackNotifyChannel:      "",
			slackAllowDMs:           false,
			pollInterval:            demoPollInterval,
			maxConcurrency:          demoConcurrency,
			taskTimeout:             demoTimeout,
			promptFiles:             nil,
			agyWeight:               defaultAgyWeight,
			claudeWeight:            defaultClaudeWeight,
			codexWeight:             defaultCodexWeight,
			palette:                 palettes[0],
			notifications:           notify.ModeOff,
		},
		source:        source,
		lister:        source,
		router:        router,
		prompts:       prompts,
		skipped:       nil,
		history:       nil,
		initialTasks:  nil,
		initialNextID: 0,
		close:         removeDir,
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

func (s *demoSource) ListPage(ctx context.Context, page, pageSize int) (trigger.Page, error) {
	delay := demoListDelay
	if page > 1 {
		delay = demoMoreDelay
	}
	select {
	case <-time.After(delay):
		if page <= 0 || pageSize <= 0 {
			return trigger.Page{}, nil
		}
		start := (page - 1) * pageSize
		if start >= len(s.prs) {
			return trigger.NewPage(nil, 0, false), nil
		}
		end := min(start+pageSize, len(s.prs))
		hasMore := end < len(s.prs)
		nextPage := 0
		if hasMore {
			nextPage = page + 1
		}
		return trigger.NewPage(s.prs[start:end], nextPage, hasMore), nil
	case <-ctx.Done():
		return trigger.Page{}, ctx.Err()
	}
}

// demoRunner prints made-up progress for a while and sometimes fails.
type demoRunner struct {
	model string
}

func (r demoRunner) Model() string { return r.model }

func (r demoRunner) Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(string)) error {
	return r.RunInteractive(ctx, pr, file, emit, nil)
}

func (r demoRunner) RunInteractive(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(string), ask loop.AskFunc) error {
	emit("session started (" + r.model + ")")
	steps := demoMinSteps + rand.IntN(demoMoreSteps)
	askAt := -1
	if ask != nil && rand.IntN(demoAskOneIn) == 0 {
		askAt = steps / 2
	}
	for step := range steps {
		if step == askAt {
			emit("waiting for approval: Post formal GitHub review")
			ans, err := ask(ctx, loop.PromptRequest{
				Kind:  loop.InteractionPermission,
				Title: "Post formal GitHub review",
				Body:  fmt.Sprintf("gh api repos/%s/pulls/%d/reviews --method POST --input review.json", pr.Repo().FullName(), pr.Number()),
				Options: []loop.Option{
					{ID: "allow", Label: "Allow", Description: "allow_once"},
					{ID: "deny", Label: "Deny", Description: "reject_once"},
				},
				AllowFreeText: false,
			})
			if err != nil {
				return err
			}
			emit("permission response: " + ans.OptionID)
		}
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
