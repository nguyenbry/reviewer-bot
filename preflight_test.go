package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

func TestCheckGHAccessSuccess(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls.txt")
	fakeGH := filepath.Join(dir, "gh")
	script := "#!/bin/sh\necho \"$*\" >> " + logFile + "\nexit 0\n"
	if err := os.WriteFile(fakeGH, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}

	if err := checkGHAccessWithBinary(t.Context(), fakeGH, []trigger.Repo{repo}); err != nil {
		t.Fatalf("checkGHAccessWithBinary() error = %v", err)
	}

	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read calls log: %v", err)
	}
	got := strings.TrimSpace(string(raw))
	want := "auth status --active --hostname github.com\napi repos/acme/app --silent"
	if got != want {
		t.Fatalf("gh invocations =\n%s\nwant:\n%s", got, want)
	}
}

func TestCheckGHAccessAuthFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fakeGH := filepath.Join(dir, "gh")
	script := "#!/bin/sh\necho 'You are not logged into any GitHub hosts.' >&2\nexit 1\n"
	if err := os.WriteFile(fakeGH, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}

	err = checkGHAccessWithBinary(t.Context(), fakeGH, []trigger.Repo{repo})
	if !errors.Is(err, errGHPreflight) {
		t.Fatalf("error = %v, want errGHPreflight", err)
	}
	if !strings.Contains(err.Error(), "not logged into") {
		t.Fatalf("error %q missing stderr reason", err.Error())
	}
}

func TestCheckGHAccessRepoFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fakeGH := filepath.Join(dir, "gh")
	script := "#!/bin/sh\nif [ \"$1\" = \"auth\" ]; then exit 0; fi\necho 'HTTP 404: Not Found' >&2\nexit 1\n"
	if err := os.WriteFile(fakeGH, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	repo, err := trigger.ParseRepo("acme/private-repo")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}

	err = checkGHAccessWithBinary(t.Context(), fakeGH, []trigger.Repo{repo})
	if !errors.Is(err, errGHPreflight) {
		t.Fatalf("error = %v, want errGHPreflight", err)
	}
	if !strings.Contains(err.Error(), "acme/private-repo") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("error %q missing repo/status detail", err.Error())
	}
}

func TestCheckGHAccessTimeout(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fakeGH := filepath.Join(dir, "gh")
	if err := os.WriteFile(fakeGH, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil {
		t.Fatalf("write fake gh: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	err := checkGHAccessWithBinary(ctx, fakeGH, nil)
	if !errors.Is(err, errGHPreflight) {
		t.Fatalf("error = %v, want errGHPreflight", err)
	}
}

var errStubCLIUnavailable = errors.New("executable not found")

type stubAvailableRunner struct {
	model        string
	availableErr error
}

func (r stubAvailableRunner) Model() string { return r.model }

func (r stubAvailableRunner) Available(_ context.Context) error { return r.availableErr }

func (r stubAvailableRunner) Run(_ context.Context, _ trigger.PullRequest, _ prompt.File, _ func(string)) error {
	return nil
}

func TestSelectAvailableRunnersReproportionalizesWeights(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		agyErr      error
		claudeErr   error
		codexErr    error
		wantSummary string
		wantSkipped int
	}{
		{
			name:        "all three available",
			agyErr:      nil,
			claudeErr:   nil,
			codexErr:    nil,
			wantSummary: "2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra",
			wantSkipped: 0,
		},
		{
			name:        "codex unavailable re-proportionalizes to 2/3 and 1/3",
			agyErr:      nil,
			claudeErr:   nil,
			codexErr:    errStubCLIUnavailable,
			wantSummary: "2/3 gemini-4-neon-xhigh · 1/3 claude-opus-5-5",
			wantSkipped: 1,
		},
		{
			name:        "agy unavailable re-proportionalizes to 1/2 and 1/2",
			agyErr:      errStubCLIUnavailable,
			claudeErr:   nil,
			codexErr:    nil,
			wantSummary: "1/2 claude-opus-5-5 · 1/2 gpt-6.3-astra",
			wantSkipped: 1,
		},
		{
			name:        "only agy available normalizes weight 2 to 1/1",
			agyErr:      nil,
			claudeErr:   errStubCLIUnavailable,
			codexErr:    errStubCLIUnavailable,
			wantSummary: "1/1 gemini-4-neon-xhigh",
			wantSkipped: 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			router, skipped, err := selectAvailableRunners(t.Context(), []runnerCandidate{
				{runner: stubAvailableRunner{model: "gemini-4-neon-xhigh", availableErr: tc.agyErr}, weight: defaultAgyWeight},
				{runner: stubAvailableRunner{model: "claude-opus-5-5", availableErr: tc.claudeErr}, weight: defaultClaudeWeight},
				{runner: stubAvailableRunner{model: "gpt-6.3-astra", availableErr: tc.codexErr}, weight: defaultCodexWeight},
			})
			if err != nil {
				t.Fatalf("selectAvailableRunners() error = %v", err)
			}
			if got := router.Summary(); got != tc.wantSummary {
				t.Fatalf("router.Summary() = %q, want %q", got, tc.wantSummary)
			}
			if len(skipped) != tc.wantSkipped {
				t.Fatalf("len(skipped) = %d, want %d", len(skipped), tc.wantSkipped)
			}
		})
	}
}

func TestSelectAvailableRunnersFailsWhenZeroAvailable(t *testing.T) {
	t.Parallel()

	_, skipped, err := selectAvailableRunners(t.Context(), []runnerCandidate{
		{runner: stubAvailableRunner{model: "gemini-4-neon-xhigh", availableErr: errStubCLIUnavailable}, weight: defaultAgyWeight},
		{runner: stubAvailableRunner{model: "claude-opus-5-5", availableErr: errStubCLIUnavailable}, weight: defaultClaudeWeight},
		{runner: stubAvailableRunner{model: "gpt-6.3-astra", availableErr: errStubCLIUnavailable}, weight: defaultCodexWeight},
	})
	if !errors.Is(err, errNoAvailableCLIs) {
		t.Fatalf("error = %v, want errNoAvailableCLIs", err)
	}
	if len(skipped) != 3 {
		t.Fatalf("len(skipped) = %d, want 3", len(skipped))
	}
	for _, want := range []string{"gemini-4-neon-xhigh", "claude-opus-5-5", "gpt-6.3-astra"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}
