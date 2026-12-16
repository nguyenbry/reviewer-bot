package main

import (
	"context"
	"errors"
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

	prompts, err := openPrompts(cfg.promptFiles)
	if err != nil {
		stderrLogger.Fatal("invalid prompt file", "err", err)
	}

	cliCtx, cancelCLI := context.WithTimeout(context.Background(), cliAvailabilityTimeout)
	router, skippedCLIs, err := selectAvailableRunners(cliCtx, enabledRunners(cfg))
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

	if err := run(context.Background(), os.Stdin, os.Stdout, os.Environ(), cfg, poller, poller, router, prompts, router.Summary(), skippedCLIs); err != nil {
		stderrLogger.Error("reviewer-bot exited with error", "err", err)
		os.Exit(1)
	}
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

func run(
	ctx context.Context,
	stdin io.Reader,
	stdout io.Writer,
	env []string,
	cfg appConfig,
	source loop.Source,
	lister prLister,
	router loop.Router,
	prompts []prompt.File,
	modelLabel string,
	skippedCLIs []skippedCLI,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sink := newLogSink()
	logger := newLogger(sink, colorprofile.Detect(stdout, env))

	var p *tea.Program
	runnerLoop, err := loop.NewWithRouter(source, router, loop.Config{
		Prompts:        prompts,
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
