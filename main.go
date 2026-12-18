package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/log/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/joho/godotenv"

	"github.com/nguyenbry/reviewer-bot/daemon"
	"github.com/nguyenbry/reviewer-bot/githubapp"
	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/proxy"
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/task"
	"github.com/nguyenbry/reviewer-bot/trigger"
	"github.com/nguyenbry/reviewer-bot/workspace"
)

const (
	dbStartupTimeout  = 30 * time.Second
	dbOpTimeout       = 10 * time.Second
	saveQueueBuffer   = 64
	daemonLogFilePerm = 0o600
	daemonDirPerm     = 0o700
)

var (
	errNoRunningDaemon = errors.New("no reviewer-bot daemon is currently running")
	errConflictingMode = errors.New("only one mode flag (--demo, --daemon, --attach, --stop, --status) may be specified")
)

type prLister interface {
	ListPage(ctx context.Context, page, pageSize int) (trigger.Page, error)
}

type taskHistoryStore interface {
	SaveTask(ctx context.Context, t loop.Task) error
	DeleteTasks(ctx context.Context, ids []uint64) (int64, error)
}

var (
	_ loop.Source              = (*trigger.Poller)(nil)
	_ prLister                 = (*trigger.Poller)(nil)
	_ availableRunner          = (*task.CommandRunner)(nil)
	_ availableRunner          = (*task.ClaudeRunner)(nil)
	_ availableRunner          = (*task.AgyRunner)(nil)
	_ availableRunner          = (*task.CodexRunner)(nil)
	_ loop.InteractiveRunner   = (*task.AgyRunner)(nil)
	_ loop.InteractiveRunner   = (*task.ClaudeRunner)(nil)
	_ loop.Router              = (*loop.WeightedRouter)(nil)
	_ taskHistoryStore         = (*store.Store)(nil)
	_ daemon.HistoryStore      = (*store.Store)(nil)
	_ daemon.PRLister          = (*trigger.Poller)(nil)
	_ daemon.WorkspacePreparer = (*workspace.Manager)(nil)
	_ daemon.ProxyTokenIssuer  = (*proxy.Server)(nil)
)

func main() {
	demo := flag.Bool("demo", false, "show the TUI with made-up pull requests and reviews; needs no setup")
	runAsDaemon := flag.Bool("daemon", false, "run the headless reviewer-bot backend daemon in the foreground")
	attachOnly := flag.Bool("attach", false, "attach the TUI to an already-running daemon without starting one")
	stopFlag := flag.Bool("stop", false, "stop the running daemon and terminate any active review tasks")
	statusFlag := flag.Bool("status", false, "print the status of the running daemon")
	socketOverride := flag.String("socket", "", "override Unix socket path for daemon client/server")
	logFile := flag.String("log-file", "", "write daemon structured logs to this file instead of stderr")
	flag.Parse()

	stderrLogger := newLogger(os.Stderr, colorprofile.Detect(os.Stderr, os.Environ()))

	modes := 0
	for _, enabled := range []bool{*demo, *runAsDaemon, *attachOnly, *stopFlag, *statusFlag} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		stderrLogger.Fatal("invalid flags", "err", errConflictingMode)
	}

	switch {
	case *demo:
		s, err := newDemoSession(context.Background())
		if err != nil {
			stderrLogger.Fatal("startup failed", "err", err)
		}
		defer s.close()
		if err := s.run(context.Background(), os.Stdin, os.Stdout, os.Environ()); err != nil {
			stderrLogger.Error("reviewer-bot exited with error", "err", err)
			s.close()
			os.Exit(1)
		}

	case *runAsDaemon:
		if err := runDaemonMode(*socketOverride, *logFile); err != nil {
			stderrLogger.Fatal("daemon failed", "err", err)
		}

	case *statusFlag:
		if err := runStatusMode(*socketOverride, os.Stdout); err != nil {
			stderrLogger.Fatal("status check failed", "err", err)
		}

	case *stopFlag:
		if err := runStopMode(*socketOverride, os.Stdout); err != nil {
			stderrLogger.Fatal("stop daemon failed", "err", err)
		}

	default:
		if err := runClientTUIMode(*attachOnly, *socketOverride); err != nil {
			stderrLogger.Fatal("reviewer-bot exited with error", "err", err)
		}
	}
}

func loadAppConfig() (appConfig, error) {
	// Load local .env if present without overriding existing environment variables.
	_ = godotenv.Load()

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return appConfig{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, nil
}

func resolveDaemonPaths(cfg appConfig, socketOverride string) daemon.Paths {
	paths := daemon.ResolvePaths(cfg.databaseURL)
	if trimmed := strings.TrimSpace(socketOverride); trimmed != "" {
		paths.SocketPath = trimmed
	}
	return paths
}

func openLookupStore(ctx context.Context, databaseURL string) (*store.Store, error) {
	dbCtx, cancel := context.WithTimeout(ctx, dbStartupTimeout)
	defer cancel()
	st, err := store.Open(dbCtx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	return st, nil
}

func runDaemonMode(socketOverride, logFilePath string) error {
	logWriter := io.Writer(os.Stderr)
	profile := colorprofile.Detect(os.Stderr, os.Environ())
	var closeLog func()
	if trimmed := strings.TrimSpace(logFilePath); trimmed != "" {
		if err := os.MkdirAll(filepath.Dir(trimmed), daemonDirPerm); err != nil {
			return fmt.Errorf("create daemon log dir: %w", err)
		}
		f, err := os.OpenFile(trimmed, os.O_CREATE|os.O_WRONLY|os.O_APPEND, daemonLogFilePerm)
		if err != nil {
			return fmt.Errorf("open daemon log file %s: %w", trimmed, err)
		}
		logWriter = f
		profile = colorprofile.Ascii
		closeLog = func() { _ = f.Close() }
		defer closeLog()
	}
	logger := newLogger(logWriter, profile)

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	cfg, err := loadAppConfig()
	if err != nil {
		logger.Error("daemon configuration error", "err", err)
		return err
	}
	paths := resolveDaemonPaths(cfg, socketOverride)

	dbCtx, cancelDB := context.WithTimeout(sigCtx, dbStartupTimeout)
	historyStore, err := store.Open(dbCtx, cfg.databaseURL)
	cancelDB()
	if err != nil {
		logger.Error("database startup failed", "err", err)
		return fmt.Errorf("initialize database: %w", err)
	}
	defer historyStore.Close()

	lockKey := daemon.AdvisoryLockKey(cfg.databaseURL)
	lockCtx, cancelLock := context.WithTimeout(sigCtx, dbStartupTimeout)
	releaseLock, acquired, err := historyStore.AcquireDaemonLock(lockCtx, lockKey)
	cancelLock()
	if err != nil {
		logger.Error("failed to acquire daemon lock", "err", err)
		return fmt.Errorf("acquire daemon db lock: %w", err)
	}
	if !acquired {
		logger.Error("another daemon already owns this database")
		return daemon.ErrDaemonAlreadyRunning
	}
	defer releaseLock()

	daemonID := daemon.NewDaemonID()
	recCtx, cancelRec := context.WithTimeout(sigCtx, dbStartupTimeout)
	reconciled, err := historyStore.ReconcileStaleRuns(recCtx, daemonID, task.KillVerifiedProcessTree)
	cancelRec()
	if err != nil {
		logger.Error("stale run reconciliation failed", "err", err)
		return fmt.Errorf("reconcile stale runs: %w", err)
	}
	if reconciled.LostRuns > 0 {
		logger.Warn("recovered lost runs from previous daemon",
			"lost_runs", reconciled.LostRuns,
			"lost_queued", reconciled.LostQueued,
			"killed_orphans", reconciled.KilledOrphans,
		)
	}

	loadCtx, cancelLoad := context.WithTimeout(sigCtx, dbStartupTimeout)
	initialTasks, initialNextID, err := historyStore.LoadTasks(loadCtx)
	cancelLoad()
	if err != nil {
		logger.Error("load saved review history failed", "err", err)
		return fmt.Errorf("load saved review history: %w", err)
	}

	tokenProvider, authMode, err := initGitHubAuth(sigCtx, cfg)
	if err != nil {
		logger.Error("github authentication preflight failed", "err", err)
		return err
	}

	poller, err := trigger.NewPoller(trigger.Config{
		Token:         "",
		TokenProvider: tokenProvider,
		Repos:         cfg.repos,
		BaseURL:       "",
		HTTPClient:    nil,
	})
	if err != nil {
		logger.Error("github trigger init failed", "err", err)
		return fmt.Errorf("initialize github trigger: %w", err)
	}
	prompts, err := openPrompts(cfg.promptFiles)
	if err != nil {
		logger.Error("prompt file open failed", "err", err)
		return fmt.Errorf("invalid prompt file: %w", err)
	}

	cliCtx, cancelCLI := context.WithTimeout(sigCtx, cliAvailabilityTimeout)
	router, skipped, err := selectAvailableRunners(cliCtx, enabledRunners(cfg))
	cancelCLI()
	if err != nil {
		logger.Error("no available CLI runners", "err", err)
		return err
	}

	proxySrv, err := proxy.Start(proxy.Config{
		GitHubTokenProvider:     tokenProvider,
		GitHubBaseURL:           "",
		LinearAPIKey:            cfg.linearAPIKey,
		LinearClientID:          cfg.linearClientID,
		LinearClientSecret:      cfg.linearClientSecret,
		LinearBaseURL:           "",
		SlackUserToken:          cfg.slackUserToken,
		SlackBotToken:           cfg.slackBotToken,
		SlackAllowDMs:           cfg.slackAllowDMs,
		SlackBaseURL:            "",
		SlackFileHost:           "",
		AllowInsecureFileScheme: false,
		HTTPClient:              nil,
	})
	if err != nil {
		logger.Error("start local mirror api proxy failed", "err", err)
		return fmt.Errorf("start local mirror proxy: %w", err)
	}
	defer proxySrv.Close()
	logger.Info("local mirror api proxy listening",
		"url", proxySrv.BaseURL(),
		"github_auth", authMode,
		"disable_mcp", cfg.disableMCP,
		"linear", cfg.linearAPIKey != "" || (cfg.linearClientID != "" && cfg.linearClientSecret != ""),
		"slack", cfg.slackUserToken != "" || cfg.slackBotToken != "",
		"slack_dms", cfg.slackAllowDMs,
	)

	var wsMgr daemon.WorkspacePreparer
	if cfg.reposDir != "" {
		mgr, wsErr := workspace.New(workspace.Config{
			BaseDir:       cfg.reposDir,
			TokenProvider: tokenProvider,
			RemoteURL:     nil,
		})
		if wsErr != nil {
			logger.Error("workspace manager init failed", "err", wsErr)
			return fmt.Errorf("initialize workspace manager: %w", wsErr)
		}
		cleanCtx, cancelClean := context.WithTimeout(sigCtx, dbStartupTimeout)
		cleaned, cleanErr := mgr.CleanupOrphanedWorktrees(cleanCtx)
		cancelClean()
		if cleanErr != nil {
			logger.Warn("orphaned worktree sweep reported errors", "err", cleanErr)
		}
		if cleaned > 0 {
			logger.Info("cleaned orphaned worktrees from previous run", "count", cleaned)
		}
		wsMgr = mgr
	}

	managedRouter := daemon.WrapRouter(router, wsMgr, proxySrv)

	skippedDTOs := make([]daemon.SkippedCLIDTO, 0, len(skipped))
	for _, s := range skipped {
		skippedDTOs = append(skippedDTOs, daemon.SkippedCLIDTO{
			Model: s.model,
			Err:   s.err.Error(),
		})
	}
	workDir, _ := os.Getwd()

	notifySenders := []notify.Sender{notify.NewDefaultSender()}
	if cfg.slackBotToken != "" && cfg.slackNotifyChannel != "" {
		slackSender, slackErr := notify.NewSlackSender(cfg.slackBotToken, cfg.slackNotifyChannel, nil)
		if slackErr != nil {
			logger.Error("slack notifier init failed", "err", slackErr)
			return fmt.Errorf("initialize slack notifier: %w", slackErr)
		}
		notifySenders = append(notifySenders, slackSender)
	}
	notifier := notify.NewDispatcher(notify.NewMultiSender(notifySenders...), cfg.notifications, func(notifyErr error) {
		logger.Warn("notification delivery failed", "err", notifyErr)
	})
	defer notifier.Close()

	srv, err := daemon.NewServer(daemon.ServerConfig{
		DaemonID:        daemonID,
		SocketPath:      paths.SocketPath,
		ConfigHash:      cfg.configHash(),
		WorkDir:         workDir,
		AdvisoryLockKey: lockKey,
		LockHeld:        true,
		Repos:           cfg.repos,
		Shares:          router.Shares(),
		MaxConcurrency:  cfg.maxConcurrency,
		TaskTimeout:     cfg.taskTimeout,
		PollInterval:    cfg.pollInterval,
		Skipped:         skippedDTOs,
		Source:          poller,
		Lister:          poller,
		Router:          managedRouter,
		Prompts:         prompts,
		Store:           historyStore,
		InitialTasks:    initialTasks,
		InitialNextID:   initialNextID,
		Reconciled:      reconciled,
		Notifier:        notifier,
		Logger:          logger,
	})
	if err != nil {
		logger.Error("create daemon server failed", "err", err)
		return fmt.Errorf("create daemon server: %w", err)
	}
	if err := srv.Run(sigCtx); err != nil {
		logger.Error("daemon exited with error", "err", err)
		return fmt.Errorf("run daemon: %w", err)
	}
	return nil
}

func runClientTUIMode(attachOnly bool, socketOverride string) error {
	ctx := context.Background()
	cfg, err := loadAppConfig()
	if err != nil {
		return err
	}
	paths := resolveDaemonPaths(cfg, socketOverride)

	lookupStore, err := openLookupStore(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}

	var (
		sockPath string
		started  bool
	)
	if attachOnly {
		sock, _, ok := daemon.FindRunningSocket(ctx, paths, lookupStore)
		lookupStore.Close()
		if !ok {
			return errNoRunningDaemon
		}
		sockPath = sock
	} else {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			lookupStore.Close()
			return fmt.Errorf("locate reviewer-bot binary: %w", exeErr)
		}
		workDir, _ := os.Getwd()
		sock, didStart, ensureErr := daemon.EnsureRunning(ctx, paths, lookupStore,
			func(_ context.Context, p daemon.Paths) (<-chan error, error) {
				args := []string{"--daemon", "--socket", p.SocketPath, "--log-file", p.LogPath}
				return daemon.SpawnDetached(exe, args, workDir, p)
			})
		lookupStore.Close()
		if ensureErr != nil {
			return fmt.Errorf("start or connect to daemon: %w", ensureErr)
		}
		sockPath = sock
		started = didStart
	}

	return runRemoteTUI(ctx, daemon.NewClient(sockPath), cfg, started, os.Stdin, os.Stdout, os.Environ())
}

func runStatusMode(socketOverride string, out io.Writer) error {
	ctx := context.Background()
	cfg, err := loadAppConfig()
	if err != nil {
		return err
	}
	paths := resolveDaemonPaths(cfg, socketOverride)
	lookupStore, err := openLookupStore(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	sock, st, ok := daemon.FindRunningSocket(ctx, paths, lookupStore)
	lookupStore.Close()
	if !ok {
		_, _ = fmt.Fprintln(out, "reviewer-bot daemon is not running")
		return nil
	}

	_, _ = fmt.Fprintf(out, "reviewer-bot daemon running\n")
	_, _ = fmt.Fprintf(out, "  pid:      %d\n", st.PID)
	_, _ = fmt.Fprintf(out, "  uptime:   %s\n", formatTook(time.Since(st.StartedAt)))
	_, _ = fmt.Fprintf(out, "  socket:   %s\n", sock)
	_, _ = fmt.Fprintf(out, "  repos:    %s\n", strings.Join(st.Repos, ", "))
	_, _ = fmt.Fprintf(out, "  tasks:    %d running, %d queued, %d waiting, %d finished (%d failed)\n",
		st.Running, st.Queued, st.Waiting, st.Finished, st.Failed)
	return nil
}

func runStopMode(socketOverride string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), daemonActionTimeout)
	defer cancel()
	cfg, err := loadAppConfig()
	if err != nil {
		return err
	}
	paths := resolveDaemonPaths(cfg, socketOverride)
	lookupStore, err := openLookupStore(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	sock, st, ok := daemon.FindRunningSocket(ctx, paths, lookupStore)
	lookupStore.Close()
	if !ok {
		_, _ = fmt.Fprintln(out, "reviewer-bot daemon is not running")
		return nil
	}
	if err := daemon.NewClient(sock).Shutdown(ctx, true); err != nil {
		return fmt.Errorf("stop daemon (pid %d): %w", st.PID, err)
	}
	_, _ = fmt.Fprintf(out, "stopped reviewer-bot daemon (pid %d)\n", st.PID)
	return nil
}

// session is everything one standalone in-process run of the app needs (used by
// --demo and unit tests).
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

func initGitHubAuth(ctx context.Context, cfg appConfig) (func(context.Context) (string, error), string, error) {
	ghCtx, cancel := context.WithTimeout(ctx, ghPreflightTimeout)
	defer cancel()

	if cfg.useGitHubApp() {
		var pemBytes []byte
		if cfg.githubAppPrivateKeyPath != "" {
			raw, err := os.ReadFile(cfg.githubAppPrivateKeyPath)
			if err != nil {
				return nil, "", fmt.Errorf("read GITHUB_APP_PRIVATE_KEY_PATH %q: %w", cfg.githubAppPrivateKeyPath, err)
			}
			pemBytes = raw
		} else {
			pemBytes = []byte(cfg.githubAppPrivateKey)
		}

		ghApp, err := githubapp.New(githubapp.Config{
			AppID:          cfg.githubAppID,
			InstallationID: cfg.githubAppInstallationID,
			PrivateKeyPEM:  pemBytes,
			BaseURL:        "",
			HTTPClient:     nil,
			Now:            nil,
		})
		if err != nil {
			return nil, "", fmt.Errorf("initialize github app auth: %w", err)
		}
		if err := ghApp.Preflight(ghCtx, cfg.repos); err != nil {
			return nil, "", err
		}
		return ghApp.Token, "github-app", nil
	}

	if cfg.reposDir != "" {
		if err := checkGitHubTokenAccess(ghCtx, cfg.githubToken, cfg.repos); err != nil {
			return nil, "", err
		}
	} else {
		if err := checkGHAccess(ghCtx, cfg.repos); err != nil {
			return nil, "", err
		}
	}
	staticToken := cfg.githubToken
	return func(context.Context) (string, error) { return staticToken, nil }, "pat", nil
}

// enabledRunners returns every runner whose configured weight is above 0.
func enabledRunners(cfg appConfig) []runnerCandidate {
	all := []runnerCandidate{
		{runner: task.NewAgyRunner(), weight: cfg.agyWeight},
		{runner: task.NewClaudeRunnerWithOptions(task.ClaudeOptions{DisableMCP: cfg.disableMCP}), weight: cfg.claudeWeight},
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

// run shows the standalone TUI and reviews pull requests until the user quits.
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

	enqueuePRs := func(prs []trigger.PullRequest, promptIndices []int) tea.Cmd {
		batch := slices.Clone(prs)
		selectedPrompts := slices.Clone(promptIndices)
		return func() tea.Msg {
			runnerLoop.EnqueueWithPrompts(ctx, batch, selectedPrompts)
			return nil
		}
	}

	killTasks := func(targets []loop.KillTarget) tea.Cmd {
		batch := slices.Clone(targets)
		return func() tea.Msg {
			runnerLoop.KillTargets(ctx, batch...)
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

	promptNames := make([]string, 0, len(s.prompts))
	for _, f := range s.prompts {
		promptNames = append(promptNames, f.Name())
	}

	m := newModel(modelConfig{
		loadPRPage:           loadPRPage,
		enqueuePRs:           enqueuePRs,
		killTasks:            killTasks,
		answerQuestion:       answerQuestion,
		deleteTasks:          deleteTasks,
		setNotifications:     nil,
		stopDaemon:           nil,
		initialTasks:         s.initialTasks,
		initialQuestions:     nil,
		initialLastPollAt:    time.Time{},
		initialLastPollErr:   nil,
		initialNotifications: s.cfg.notifications,
		daemonInfo:           nil,
		prompts:              promptNames,
		shares:               s.router.Shares(),
		repos:                s.cfg.repos,
		maxConcur:            s.cfg.maxConcurrency,
		taskTimeout:          s.cfg.taskTimeout,
		pollInterval:         s.cfg.pollInterval,
		palette:              s.cfg.palette,
		clock:                time.Now,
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
