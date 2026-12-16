package main

import (
	"bytes"
	"context"
	"strings"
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
		githubToken:      "pat",
		repos:            []trigger.Repo{repo},
		pollInterval:     time.Hour,
		maxConcurrency:   2,
		taskTimeout:      5 * time.Second,
		claudePromptFile: "prompts/claude.md",
		agyWeight:        defaultAgyWeight,
		claudeWeight:     defaultClaudeWeight,
		codexWeight:      defaultCodexWeight,
	}
	src := &stubSource{
		called: atomic.Int32{},
		prs:    []trigger.PullRequest{pr},
	}
	runner := task.NewEchoRunner()

	stdin := bytes.NewBufferString("q")
	var stdout bytes.Buffer

	if err := run(t.Context(), stdin, &stdout, []string{"TERM=xterm-256color"}, cfg, src, nil, loop.SingleRunner(runner), []prompt.File{testPrompt(t)}, runner.Model(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}
}
