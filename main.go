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
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/task"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	dbStartupTimeout = 30 * time.Second
	dbOpTimeout      = 10 * time.Second
	saveQueueBuffer  = 64
)

type prLister interface {
	ListPage(ctx context.Context, page, pageSize int) (trigger.Page, error)
}

type taskHistoryStore interface {
	SaveTask(ctx context.Context, t loop.Task) error
	DeleteTasks(ctx context.Context, ids []uint64) (int64, error)
}

var (
	_ loop.Source            = (*trigger.Poller)(nil)
	_ prLister               = (*trigger.Poller)(nil)
	_ availableRunner        = (*task.CommandRunner)(nil)
	_ availableRunner        = (*task.ClaudeRunner)(nil)
	_ availableRunner        = (*task.AgyRunner)(nil)
	_ availableRunner        = (*task.CodexRunner)(nil)
	_ loop.InteractiveRunner = (*task.AgyRunner)(nil)
	_ loop.InteractiveRunner = (*task.ClaudeRunner)(nil)
	_ loop.Router            = (*loop.WeightedRouter)(nil)
	_ taskHistoryStore       = (*store.Store)(nil)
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
	cfg           appConfig
	source        loop.Source
	lister        prLister
	router        *loop.WeightedRouter
	prompts       []prompt.File
	skipped       []skippedCLI
	history       taskHistoryStore
	initialTasks  []loop.Task
	initialNextID uint64
	close         func()
}

// newSession loads the configuration, probes and migrates Postgres, loads saved
// review history, and checks every CLI the bot relies on.
func newSession(ctx context.Context) (session, error) {
	// Load local .env if present without overriding existing environment variables.
	_ = godotenv.Load()

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return session{}, fmt.Errorf("invalid configuration: %w", err)
	}

	dbCtx, cancelDB := context.WithTimeout(ctx, dbStartupTimeout)
	defer cancelDB()
	historyStore, err := store.Open(dbCtx, cfg.databaseURL)
	if err != nil {
		return session{}, fmt.Errorf("initialize database: %w", err)
	}
	keepStore := false
	defer func() {
		if !keepStore {
			historyStore.Close()
		}
	}()
	initialTasks, initialNextID, err := historyStore.LoadTasks(dbCtx)
	if err != nil {
		return session{}, fmt.Errorf("load saved review history: %w", err)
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
	keepStore = true
	return session{
		cfg:           cfg,
		source:        poller,
		lister:        poller,
		router:        router,
		prompts:       prompts,
		skipped:       skipped,
		history:       historyStore,
		initialTasks:  initialTasks,
		initialNextID: initialNextID,
		close:         historyStore.Close,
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

	type historyOp struct {
		save   *loop.Task
		delIDs []uint64
		delRes chan tasksDeletedMsg
	}

	var p *tea.Program
	var opCh chan historyOp
	var stopOps chan struct{}
	var opsDone chan struct{}
	if s.history != nil {
		opCh = make(chan historyOp, saveQueueBuffer)
		stopOps = make(chan struct{})
		opsDone = make(chan struct{})
		go func() {
			defer close(opsDone)
			runOp := func(op historyOp) {
				if op.save != nil {
					saveCtx, cancelSave := context.WithTimeout(context.Background(), dbOpTimeout)
					saveErr := s.history.SaveTask(saveCtx, *op.save)
					cancelSave()
					if saveErr != nil && ctx.Err() == nil {
						p.Send(historySaveFailedMsg{taskID: op.save.ID(), err: saveErr})
					}
					return
				}
				delCtx, cancelDel := context.WithTimeout(ctx, dbOpTimeout)
				removed, delErr := s.history.DeleteTasks(delCtx, op.delIDs)
				cancelDel()
				op.delRes <- tasksDeletedMsg{ids: op.delIDs, removed: removed, err: delErr}
			}
			for {
				select {
				case op := <-opCh:
					runOp(op)
				case <-stopOps:
					for {
						select {
						case op := <-opCh:
							runOp(op)
						default:
							return
						}
					}
				}
			}
		}()
	}

	runnerLoop, err := loop.NewWithRouter(s.source, s.router, loop.Config{
		Prompts:        s.prompts,
		PollInterval:   s.cfg.pollInterval,
		MaxConcurrency: s.cfg.maxConcurrency,
		TaskTimeout:    s.cfg.taskTimeout,
		InitialNextID:  s.initialNextID,
		OnEvent: func(ev loop.Event) {
			if opCh != nil && ctx.Err() == nil {
				if u, ok := ev.(loop.TaskUpdatedEvent); ok &&
					(u.Task.Status() == loop.StatusSuccess || u.Task.Status() == loop.StatusError) {
					finished := u.Task
					opCh <- historyOp{save: &finished, delIDs: nil, delRes: nil}
				}
			}
			p.Send(ev)
		},
	})
	if err != nil {
		if stopOps != nil {
			close(stopOps)
			<-opsDone
		}
		return fmt.Errorf("create loop: %w", err)
	}

	var loadPRPage func(gen uint64, page int, prefetch bool) tea.Cmd
	if s.lister != nil {
		loadPRPage = func(gen uint64, page int, prefetch bool) tea.Cmd {
			return func() tea.Msg {
				data, listErr := s.lister.ListPage(ctx, page, pickerPageSize)
				return prPageLoadedMsg{
					gen:      gen,
					page:     page,
					prefetch: prefetch,
					data:     data,
					err:      listErr,
				}
			}
		}
	}

	enqueuePRs := func(prs []trigger.PullRequest) tea.Cmd {
		return func() tea.Msg {
			runnerLoop.Enqueue(ctx, prs...)
			return nil
		}
	}

	killTasks := func(ids []uint64) tea.Cmd {
		targets := slices.Clone(ids)
		return func() tea.Msg {
			runnerLoop.Kill(ctx, targets...)
			return nil
		}
	}

	answerQuestion := func(id uint64, ans loop.Answer) tea.Cmd {
		return func() tea.Msg {
			runnerLoop.Answer(ctx, id, ans)
			return nil
		}
	}

	deleteTasks := func(ids []uint64) tea.Cmd {
		targets := slices.Clone(ids)
		return func() tea.Msg {
			if opCh == nil {
				return tasksDeletedMsg{ids: targets, removed: int64(len(targets)), err: nil}
			}
			resCh := make(chan tasksDeletedMsg, 1)
			select {
			case opCh <- historyOp{save: nil, delIDs: targets, delRes: resCh}:
			case <-ctx.Done():
				return tasksDeletedMsg{ids: targets, removed: 0, err: ctx.Err()}
			}
			select {
			case res := <-resCh:
				return res
			case <-ctx.Done():
				return tasksDeletedMsg{ids: targets, removed: 0, err: ctx.Err()}
			}
		}
	}

	m := newModel(modelConfig{
		loadPRPage:     loadPRPage,
		enqueuePRs:     enqueuePRs,
		killTasks:      killTasks,
		answerQuestion: answerQuestion,
		deleteTasks:    deleteTasks,
		initialTasks:   s.initialTasks,
		shares:         s.router.Shares(),
		repos:          s.cfg.repos,
		maxConcur:      s.cfg.maxConcurrency,
		taskTimeout:    s.cfg.taskTimeout,
		pollInterval:   s.cfg.pollInterval,
		palette:        s.cfg.palette,
		clock:          time.Now,
	})

	for _, skipped := range s.skipped {
		m.warn(skipped.model+" is unavailable, so it gets no reviews", skipped.err)
	}
	if n := len(s.initialTasks); n > 0 {
		noun := "reviews"
		if n == 1 {
			noun = "review"
		}
		m.note("●", emerald, tint(slate200, fmt.Sprintf("loaded %d saved %s", n, noun)))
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
	if stopOps != nil {
		close(stopOps)
		<-opsDone
	}

	if runErr != nil {
		return fmt.Errorf("run tui: %w", runErr)
	}
	return nil
}
