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

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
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
		databaseURL:    "postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable",
		githubToken:    "pat",
		repos:          []trigger.Repo{repo},
		pollInterval:   time.Hour,
		maxConcurrency: 2,
		taskTimeout:    5 * time.Second,
		promptFiles:    []string{"prompts/claude.md"},
		agyWeight:      defaultAgyWeight,
		claudeWeight:   defaultClaudeWeight,
		codexWeight:    defaultCodexWeight,
		palette:        palettes[0],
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
			databaseURL:    "postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable",
			githubToken:    "pat",
			repos:          []trigger.Repo{repo},
			pollInterval:   time.Hour,
			maxConcurrency: 1,
			taskTimeout:    5 * time.Second,
			promptFiles:    []string{"prompts/claude.md"},
			agyWeight:      defaultAgyWeight,
			claudeWeight:   defaultClaudeWeight,
			codexWeight:    defaultCodexWeight,
			palette:        palettes[0],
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
