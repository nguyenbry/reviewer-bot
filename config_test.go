package main

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

func fullTestEnv() map[string]string {
	return map[string]string{
		"GITHUB_TOKEN":          "ghp_test",
		"GITHUB_REPOS":          "acme/api, acme/web",
		"POLL_INTERVAL_SECONDS": "10",
		"MAX_CONCURRENCY":       "4",
		"TASK_TIMEOUT_SECONDS":  "45",
		"CLAUDE_PROMPT_FILE":    "prompts/claude.md",
	}
}

func TestLoadConfigValid(t *testing.T) {
	t.Parallel()

	env := fullTestEnv()
	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.githubToken != "ghp_test" {
		t.Fatalf("token = %q", cfg.githubToken)
	}
	if len(cfg.repos) != 2 || cfg.repos[0].FullName() != "acme/api" || cfg.repos[1].FullName() != "acme/web" {
		t.Fatalf("repos = %v", cfg.repos)
	}
	if cfg.pollInterval != 10*time.Second || cfg.maxConcurrency != 4 || cfg.taskTimeout != 45*time.Second || cfg.claudePromptFile != "prompts/claude.md" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLoadConfigMissingAnyRequiredVarFails(t *testing.T) {
	t.Parallel()

	requiredKeys := []string{
		"GITHUB_TOKEN",
		"GITHUB_REPOS",
		"POLL_INTERVAL_SECONDS",
		"MAX_CONCURRENCY",
		"TASK_TIMEOUT_SECONDS",
		"CLAUDE_PROMPT_FILE",
	}

	for _, key := range requiredKeys {
		t.Run("missing_"+key, func(t *testing.T) {
			t.Parallel()
			env := fullTestEnv()
			delete(env, key)

			_, err := loadConfig(func(k string) string { return env[k] })
			if !errors.Is(err, errMissingEnvVar) {
				t.Fatalf("loadConfig() error = %v, want errMissingEnvVar", err)
			}
			if !strings.Contains(err.Error(), key) {
				t.Fatalf("error %q does not name missing var %q", err.Error(), key)
			}
		})
	}
}

func TestLoadConfigReportsAllMissingVars(t *testing.T) {
	t.Parallel()

	_, err := loadConfig(func(string) string { return "" })
	if !errors.Is(err, errMissingEnvVar) {
		t.Fatalf("loadConfig() error = %v, want errMissingEnvVar", err)
	}
	for _, key := range []string{
		"GITHUB_TOKEN",
		"GITHUB_REPOS",
		"POLL_INTERVAL_SECONDS",
		"MAX_CONCURRENCY",
		"TASK_TIMEOUT_SECONDS",
		"CLAUDE_PROMPT_FILE",
	} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("combined error %q missing %q", err.Error(), key)
		}
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		patch map[string]string
		want  error
	}{
		{
			name:  "only commas in repos",
			patch: map[string]string{"GITHUB_REPOS": " , , "},
			want:  errMissingEnvVar,
		},
		{
			name:  "bad repo format",
			patch: map[string]string{"GITHUB_REPOS": "not-a-slug"},
			want:  trigger.ErrInvalidRepo,
		},
		{
			name:  "zero timeout",
			patch: map[string]string{"TASK_TIMEOUT_SECONDS": "0"},
			want:  errInvalidEnvInt,
		},
		{
			name:  "non-numeric concurrency",
			patch: map[string]string{"MAX_CONCURRENCY": "abc"},
			want:  errInvalidEnvInt,
		},
		{
			name:  "negative poll interval",
			patch: map[string]string{"POLL_INTERVAL_SECONDS": "-5"},
			want:  errInvalidEnvInt,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := fullTestEnv()
			maps.Copy(env, tc.patch)
			_, err := loadConfig(func(k string) string { return env[k] })
			if !errors.Is(err, tc.want) {
				t.Fatalf("loadConfig() error = %v, want %v", err, tc.want)
			}
		})
	}
}
