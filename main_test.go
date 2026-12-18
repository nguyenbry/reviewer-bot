package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/colorprofile"

	"github.com/nguyenbry/reviewer-bot/daemon"
	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/task"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

type stubSource struct {
	called atomic.Int32
	prs    []trigger.PullRequest
}

func (s *stubSource) Poll(_ context.Context) ([]trigger.PullRequest, error) {
	if s.called.Add(1) == 1 {
		return s.prs, nil
	}
	return nil, nil
}

func TestNewLoggerFormatsStructuredOutput(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger := newLogger(&buf, colorprofile.TrueColor)
	logger.Info("hello world", "component", "cli")

	got := buf.String()
	for _, want := range []string{"\x1b[", "reviewer-bot:", "INFO", "hello world", "component", "cli"} {
		if !strings.Contains(got, want) {
			t.Errorf("log output %q missing %q", got, want)
		}
	}
}

func TestOpenPromptsNamesEveryBadFile(t *testing.T) {
	t.Parallel()

	good := testPrompt(t).String()
	files, err := openPrompts([]string{good, good})
	if err != nil || len(files) != 2 {
		t.Fatalf("openPrompts(good, good) = %v, %v, want both files", files, err)
	}

	_, err = openPrompts([]string{"no-such-1.md", good, "no-such-2.md"})
	if err == nil || !strings.Contains(err.Error(), "no-such-1.md") || !strings.Contains(err.Error(), "no-such-2.md") {
		t.Fatalf("openPrompts() error = %v, want both missing files named", err)
	}
}

func TestRunWiresLoopAndExitsOnQuitKey(t *testing.T) {
	t.Parallel()

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 42)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}

	cfg := appConfig{
		databaseURL:             "postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable",
		githubToken:             "pat",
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
		pollInterval:            time.Hour,
		maxConcurrency:          2,
		taskTimeout:             5 * time.Second,
		promptFiles:             []string{"prompts/claude.md"},
		agyWeight:               defaultAgyWeight,
		claudeWeight:            defaultClaudeWeight,
		codexWeight:             defaultCodexWeight,
		palette:                 palettes[0],
		notifications:           notify.ModeOff,
	}
	src := &stubSource{
		called: atomic.Int32{},
		prs:    []trigger.PullRequest{pr},
	}
	router, err := loop.NewWeightedRouter(loop.WeightedOption{Runner: task.NewEchoRunner(), Weight: 1})
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	stdin := bytes.NewBufferString("q")
	var stdout bytes.Buffer

	s := session{
		cfg:           cfg,
		source:        src,
		lister:        nil,
		router:        router,
		prompts:       []prompt.File{testPrompt(t)},
		skipped:       []skippedCLI{{model: "gpt-6.3-astra", err: errStubCLIUnavailable}},
		history:       nil,
		initialTasks:  nil,
		initialNextID: 0,
		close:         func() {},
	}
	if err := s.run(t.Context(), stdin, &stdout, []string{"TERM=xterm-256color"}); err != nil {
		t.Fatalf("run() error = %v", err)
	}
}

type memoryHistoryStore struct {
	mu      sync.Mutex
	saved   []loop.Task
	savedCh chan loop.Task
}

func (s *memoryHistoryStore) SaveTask(_ context.Context, t loop.Task) error {
	s.mu.Lock()
	s.saved = append(s.saved, t)
	s.mu.Unlock()
	select {
	case s.savedCh <- t:
	default:
	}
	return nil
}

func (s *memoryHistoryStore) DeleteTasks(_ context.Context, ids []uint64) (int64, error) {
	return int64(len(ids)), nil
}

func TestSessionPersistsCompletedTasksAboveInitialNextID(t *testing.T) {
	t.Parallel()

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 88)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	router, err := loop.NewWeightedRouter(loop.WeightedOption{Runner: task.NewEchoRunner(), Weight: 1})
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	mem := &memoryHistoryStore{
		mu:      sync.Mutex{},
		saved:   nil,
		savedCh: make(chan loop.Task, 1),
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
	}()

	var stdout bytes.Buffer
	s := session{
		cfg: appConfig{
			databaseURL:             "postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable",
			githubToken:             "pat",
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
			pollInterval:            time.Hour,
			maxConcurrency:          1,
			taskTimeout:             5 * time.Second,
			promptFiles:             []string{"prompts/claude.md"},
			agyWeight:               defaultAgyWeight,
			claudeWeight:            defaultClaudeWeight,
			codexWeight:             defaultCodexWeight,
			palette:                 palettes[0],
			notifications:           notify.ModeOff,
		},
		source:        &stubSource{called: atomic.Int32{}, prs: []trigger.PullRequest{pr}},
		lister:        nil,
		router:        router,
		prompts:       []prompt.File{testPrompt(t)},
		skipped:       nil,
		history:       mem,
		initialTasks:  nil,
		initialNextID: 50,
		close:         func() {},
	}

	runErr := make(chan error, 1)
	go func() {
		runErr <- s.run(t.Context(), stdinR, &stdout, []string{"TERM=xterm-256color"})
	}()

	select {
	case saved := <-mem.savedCh:
		if saved.ID() != 51 || saved.PR().Number() != 88 || saved.Status() != loop.StatusSuccess {
			t.Fatalf("saved task = (id=%d pr=#%d status=%s), want (51, #88, success)", saved.ID(), saved.PR().Number(), saved.Status())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for completed task to persist")
	}

	if _, err := stdinW.WriteString("q"); err != nil {
		t.Fatalf("write quit key: %v", err)
	}
	if err := <-runErr; err != nil {
		t.Fatalf("run() error = %v", err)
	}
}

func TestDemoRunsWithoutAnySetup(t *testing.T) {
	t.Parallel()

	s, err := newDemoSession(t.Context())
	if err != nil {
		t.Fatalf("newDemoSession: %v", err)
	}
	var stdout bytes.Buffer
	if err := s.run(t.Context(), bytes.NewBufferString("q"), &stdout, []string{"TERM=xterm-256color"}); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	s.close()
	if _, err := os.Stat(s.prompts[0].String()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("demo prompt file after close: err = %v, want it removed", err)
	}
}

func TestRemoteTUIAttachesDetachesReattachesAndStopsDaemon(t *testing.T) {
	t.Parallel()

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 77)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	router, err := loop.NewWeightedRouter(loop.WeightedOption{Runner: task.NewEchoRunner(), Weight: 1})
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	paths := daemon.PathsInDir(t.TempDir(), "remote-tui-e2e")
	cfg := appConfig{
		databaseURL:             "postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable",
		githubToken:             "pat",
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
		pollInterval:            time.Hour,
		maxConcurrency:          1,
		taskTimeout:             5 * time.Second,
		promptFiles:             []string{"prompts/claude.md"},
		agyWeight:               defaultAgyWeight,
		claudeWeight:            defaultClaudeWeight,
		codexWeight:             defaultCodexWeight,
		palette:                 palettes[0],
		notifications:           notify.ModeOff,
	}

	srv, err := daemon.NewServer(daemon.ServerConfig{
		DaemonID:        "daemon-tui-test",
		SocketPath:      paths.SocketPath,
		ConfigHash:      cfg.configHash(),
		WorkDir:         t.TempDir(),
		AdvisoryLockKey: 99,
		LockHeld:        false,
		Repos:           []trigger.Repo{repo},
		Shares:          router.Shares(),
		MaxConcurrency:  1,
		TaskTimeout:     5 * time.Second,
		PollInterval:    time.Hour,
		Skipped:         nil,
		Source:          &stubSource{called: atomic.Int32{}, prs: []trigger.PullRequest{pr}},
		Lister:          nil,
		Router:          router,
		Prompts:         []prompt.File{testPrompt(t)},
		Store:           nil,
		InitialTasks:    nil,
		InitialNextID:   0,
		Reconciled:      store.ReconcileReport{},
		Notifier:        nil,
		Logger:          nil,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srvCtx, cancelSrv := context.WithCancel(t.Context())
	defer cancelSrv()
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(srvCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, stErr := daemon.NewClient(paths.SocketPath).Status(t.Context()); stErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	client := daemon.NewClient(paths.SocketPath)

	// Session 1: attach and press q -> d (detach). Daemon must stay alive!
	var out1 bytes.Buffer
	if err := runRemoteTUI(t.Context(), client, cfg, true, bytes.NewBufferString("qd"), &out1, []string{"TERM=xterm-256color"}); err != nil {
		t.Fatalf("runRemoteTUI(detach) error = %v", err)
	}
	if _, err := client.Status(t.Context()); err != nil {
		t.Fatalf("daemon died after detach: %v", err)
	}

	// Session 2: reattach and press q -> x (stop daemon & kill active tasks). Daemon must exit cleanly!
	var out2 bytes.Buffer
	if err := runRemoteTUI(t.Context(), client, cfg, false, bytes.NewBufferString("qx"), &out2, []string{"TERM=xterm-256color"}); err != nil {
		t.Fatalf("runRemoteTUI(stop) error = %v", err)
	}
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("Server.Run() after stop error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon to exit after q -> x")
	}
}
