package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/log/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/joho/godotenv"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/task"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	agyRouterWeight    = 2
	claudeRouterWeight = 1
	codexRouterWeight  = 1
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
	stderrLogger := newLogger(os.Stderr, colorprofile.Detect(os.Stderr, os.Environ()))

	// Load local .env if present without overriding existing environment variables.
	_ = godotenv.Load()

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		stderrLogger.Fatal("invalid configuration", "err", err)
	}

	poller, err := trigger.NewPoller(trigger.Config{
		Token:      cfg.githubToken,
		Repos:      cfg.repos,
		BaseURL:    "",
		HTTPClient: nil,
	})
	if err != nil {
		stderrLogger.Error("failed to initialize github trigger", "err", err)
		os.Exit(1)
	}

	agyRunner, err := task.NewAgyRunner(cfg.claudePromptFile)
	if err != nil {
		stderrLogger.Fatal("failed to initialize agy runner", "err", err)
	}

	claudeRunner, err := task.NewClaudeRunner(cfg.claudePromptFile)
	if err != nil {
		stderrLogger.Fatal("failed to initialize claude runner", "err", err)
	}

	codexRunner, err := task.NewCodexRunner(cfg.claudePromptFile)
	if err != nil {
		stderrLogger.Fatal("failed to initialize codex runner", "err", err)
	}

	cliCtx, cancelCLI := context.WithTimeout(context.Background(), cliAvailabilityTimeout)
	router, skippedCLIs, err := selectAvailableRunners(cliCtx, []runnerCandidate{
		{runner: agyRunner, weight: agyRouterWeight},
		{runner: claudeRunner, weight: claudeRouterWeight},
		{runner: codexRunner, weight: codexRouterWeight},
	})
	cancelCLI()
	if err != nil {
		stderrLogger.Fatal("no review CLI available", "err", err)
	}

	preflightCtx, cancelPreflight := context.WithTimeout(context.Background(), ghPreflightTimeout)
	err = checkGHAccess(preflightCtx, cfg.repos)
	cancelPreflight()
	if err != nil {
		stderrLogger.Fatal("gh preflight failed", "err", err)
	}

	if err := run(context.Background(), os.Stdin, os.Stdout, os.Environ(), cfg, poller, poller, router, router.Summary(), skippedCLIs); err != nil {
		stderrLogger.Error("review-bot exited with error", "err", err)
		os.Exit(1)
	}
}

func newLogger(w io.Writer, profile colorprofile.Profile) *log.Logger {
	logger := log.NewWithOptions(w, log.Options{
		Level:           log.InfoLevel,
		Prefix:          "review-bot",
		ReportTimestamp: true,
		TimeFormat:      time.TimeOnly,
	})
	logger.SetColorProfile(profile)
	return logger
}

func run(
	ctx context.Context,
	stdin io.Reader,
	stdout io.Writer,
	env []string,
	cfg appConfig,
	source loop.Source,
	lister prLister,
	router loop.Router,
	modelLabel string,
	skippedCLIs []skippedCLI,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sink := newLogSink()
	logger := newLogger(sink, colorprofile.Detect(stdout, env))

	var p *tea.Program
	runnerLoop, err := loop.NewWithRouter(source, router, loop.Config{
		PollInterval:   cfg.pollInterval,
		MaxConcurrency: cfg.maxConcurrency,
		TaskTimeout:    cfg.taskTimeout,
		OnEvent: func(ev loop.Event) {
			p.Send(ev)
		},
	})
	if err != nil {
		return fmt.Errorf("create loop: %w", err)
	}

	var loadPRs func() tea.Cmd
	if lister != nil {
		loadPRs = func() tea.Cmd {
			return func() tea.Msg {
				prs, listErr := lister.ListRecent(ctx, pickerPRLimit)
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
		logger:      logger,
		waitLog:     waitForLog(ctx, sink.lines),
		loadPRs:     loadPRs,
		enqueuePRs:  enqueuePRs,
		modelLabel:  modelLabel,
		repoCount:   len(cfg.repos),
		maxConcur:   cfg.maxConcurrency,
		taskTimeout: cfg.taskTimeout,
	})

	p = tea.NewProgram(
		m,
		tea.WithContext(ctx),
		tea.WithInput(stdin),
		tea.WithOutput(stdout),
	)

	for _, skipped := range skippedCLIs {
		logger.Warn("cli unavailable; excluded from router", "model", skipped.model, "err", skipped.err)
	}

	logger.Info(
		"listening for ready pull requests",
		"repos", len(cfg.repos),
		"models", modelLabel,
		"concurrency", cfg.maxConcurrency,
		"timeout", cfg.taskTimeout,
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
