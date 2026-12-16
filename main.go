package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/log/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/joho/godotenv"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/task"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

type prLister interface {
	ListRecent(ctx context.Context, limit int) ([]trigger.Summary, error)
}

var (
	_ loop.Source     = (*trigger.Poller)(nil)
	_ prLister        = (*trigger.Poller)(nil)
	_ availableRunner = (*task.CommandRunner)(nil)
	_ availableRunner = (*task.ClaudeRunner)(nil)
	_ availableRunner = (*task.AgyRunner)(nil)
	_ availableRunner = (*task.CodexRunner)(nil)
	_ loop.Router     = (*loop.WeightedRouter)(nil)
)

func main() {
	demo := flag.Bool("demo", false, "show the TUI with made-up pull requests and reviews; needs no setup")
	flag.Parse()

	stderrLogger := newLogger(os.Stderr, colorprofile.Detect(os.Stderr, os.Environ()))
	setUp := newSession
	if *demo {
		setUp = newDemoSession
	}
	s, err := setUp(context.Background())
	if err != nil {
		stderrLogger.Fatal("startup failed", "err", err)
	}
	defer s.close()
	if err := s.run(context.Background(), os.Stdin, os.Stdout, os.Environ()); err != nil {
		stderrLogger.Error("reviewer-bot exited with error", "err", err)
		s.close()
		os.Exit(1)
	}
}

// session is everything one run of the app needs, so the real app and the demo
// differ only in how they build it.
type session struct {
	cfg     appConfig
	source  loop.Source
	lister  prLister
	router  *loop.WeightedRouter
	prompts []prompt.File
	skipped []skippedCLI
	close   func()
}

// newSession loads the configuration and checks every CLI the bot relies on.
func newSession(ctx context.Context) (session, error) {
	// Load local .env if present without overriding existing environment variables.
	_ = godotenv.Load()

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return session{}, fmt.Errorf("invalid configuration: %w", err)
	}
	poller, err := trigger.NewPoller(trigger.Config{
		Token:      cfg.githubToken,
		Repos:      cfg.repos,
		BaseURL:    "",
		HTTPClient: nil,
	})
	if err != nil {
		return session{}, fmt.Errorf("initialize github trigger: %w", err)
	}
	prompts, err := openPrompts(cfg.promptFiles)
	if err != nil {
		return session{}, fmt.Errorf("invalid prompt file: %w", err)
	}

	cliCtx, cancelCLI := context.WithTimeout(ctx, cliAvailabilityTimeout)
	defer cancelCLI()
	router, skipped, err := selectAvailableRunners(cliCtx, enabledRunners(cfg))
	if err != nil {
		return session{}, err
	}

	ghCtx, cancelGH := context.WithTimeout(ctx, ghPreflightTimeout)
	defer cancelGH()
	if err := checkGHAccess(ghCtx, cfg.repos); err != nil {
		return session{}, err
	}
	return session{
		cfg:     cfg,
		source:  poller,
		lister:  poller,
		router:  router,
		prompts: prompts,
		skipped: skipped,
		close:   func() {},
	}, nil
}

// openPrompts opens every prompt file in order, or reports all the bad ones.
func openPrompts(paths []string) ([]prompt.File, error) {
	files := make([]prompt.File, 0, len(paths))
	var errs []error
	for _, path := range paths {
		file, err := prompt.Open(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		files = append(files, file)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return files, nil
}

// enabledRunners returns every runner whose configured weight is above 0.
func enabledRunners(cfg appConfig) []runnerCandidate {
	all := []runnerCandidate{
		{runner: task.NewAgyRunner(), weight: cfg.agyWeight},
		{runner: task.NewClaudeRunner(), weight: cfg.claudeWeight},
		{runner: task.NewCodexRunner(), weight: cfg.codexWeight},
	}
	return slices.DeleteFunc(all, func(c runnerCandidate) bool { return c.weight == 0 })
}

func newLogger(w io.Writer, profile colorprofile.Profile) *log.Logger {
	logger := log.NewWithOptions(w, log.Options{
		Level:           log.InfoLevel,
		Prefix:          "reviewer-bot",
		ReportTimestamp: true,
		TimeFormat:      time.TimeOnly,
	})
	logger.SetColorProfile(profile)
	return logger
}

// run shows the TUI and reviews pull requests until the user quits.
func (s session) run(ctx context.Context, stdin io.Reader, stdout io.Writer, env []string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var p *tea.Program
	runnerLoop, err := loop.NewWithRouter(s.source, s.router, loop.Config{
		Prompts:        s.prompts,
		PollInterval:   s.cfg.pollInterval,
		MaxConcurrency: s.cfg.maxConcurrency,
		TaskTimeout:    s.cfg.taskTimeout,
		OnEvent: func(ev loop.Event) {
			p.Send(ev)
		},
	})
	if err != nil {
		return fmt.Errorf("create loop: %w", err)
	}

	var loadPRs func() tea.Cmd
	if s.lister != nil {
		loadPRs = func() tea.Cmd {
			return func() tea.Msg {
				prs, listErr := s.lister.ListRecent(ctx, pickerPRLimit)
				return prsLoadedMsg{prs: prs, err: listErr}
			}
		}
	}

	enqueuePRs := func(prs []trigger.PullRequest) tea.Cmd {
		return func() tea.Msg {
			runnerLoop.Enqueue(ctx, prs...)
			return nil
		}
	}

	m := newModel(modelConfig{
		loadPRs:      loadPRs,
		enqueuePRs:   enqueuePRs,
		shares:       s.router.Shares(),
		repos:        s.cfg.repos,
		maxConcur:    s.cfg.maxConcurrency,
		taskTimeout:  s.cfg.taskTimeout,
		pollInterval: s.cfg.pollInterval,
		palette:      s.cfg.palette,
		clock:        time.Now,
	})

	for _, skipped := range s.skipped {
		m.warn(skipped.model+" is unavailable, so it gets no reviews", skipped.err)
	}
	m.note("●", sky, tint(slate200, "watching ")+m.repoLabel())

	p = tea.NewProgram(
		m,
		tea.WithContext(ctx),
		tea.WithInput(stdin),
		tea.WithOutput(stdout),
		tea.WithEnvironment(env),
	)

	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = runnerLoop.Run(ctx)
	}()

	_, runErr := p.Run()
	cancel()
	<-loopDone

	if runErr != nil {
		return fmt.Errorf("run tui: %w", runErr)
	}
	return nil
}
