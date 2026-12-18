package main

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

func fullTestEnv() map[string]string {
	return map[string]string{
		"DATABASE_URL":          "postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable",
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
	if cfg.databaseURL != env["DATABASE_URL"] {
		t.Fatalf("databaseURL = %q", cfg.databaseURL)
	}
	if cfg.githubToken != "ghp_test" {
		t.Fatalf("token = %q", cfg.githubToken)
	}
	if len(cfg.repos) != 2 || cfg.repos[0].FullName() != "acme/api" || cfg.repos[1].FullName() != "acme/web" {
		t.Fatalf("repos = %v", cfg.repos)
	}
	if cfg.pollInterval != 10*time.Second || cfg.maxConcurrency != 4 || cfg.taskTimeout != 45*time.Second || !slices.Equal(cfg.promptFiles, []string{"prompts/claude.md"}) {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.agyWeight != defaultAgyWeight || cfg.claudeWeight != defaultClaudeWeight || cfg.codexWeight != defaultCodexWeight {
		t.Fatalf("default weights = (%d,%d,%d), want (%d,%d,%d)",
			cfg.agyWeight, cfg.claudeWeight, cfg.codexWeight,
			defaultAgyWeight, defaultClaudeWeight, defaultCodexWeight)
	}
	if !cfg.disableMCP {
		t.Fatal("disableMCP = false, want default true on cloud-server")
	}
	if cfg.slackAllowDMs {
		t.Fatal("slackAllowDMs = true, want default false")
	}
}

func TestLoadConfigGitHubAppAndCloudOptions(t *testing.T) {
	t.Parallel()

	env := fullTestEnv()
	delete(env, "GITHUB_TOKEN")
	env["GITHUB_APP_ID"] = "123456"
	env["GITHUB_APP_INSTALLATION_ID"] = "987654"
	env["GITHUB_APP_PRIVATE_KEY_PATH"] = "/etc/reviewer-bot/github-app.pem"
	env["REPOS_DIR"] = "/var/lib/reviewer-bot/repos"
	env["DISABLE_MCP"] = "false"
	env["LINEAR_API_KEY"] = "lin_api_test"
	env["SLACK_USER_TOKEN"] = "xoxp-test"
	env["SLACK_BOT_TOKEN"] = "xoxb-test"
	env["SLACK_NOTIFY_CHANNEL"] = "C012345"
	env["SLACK_ALLOW_DMS"] = "true"
	env["AGY_WEIGHT"] = "0"
	env["CLAUDE_WEIGHT"] = "1"
	env["CODEX_WEIGHT"] = "0"

	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if !cfg.useGitHubApp() || cfg.githubAppID != "123456" || cfg.githubAppInstallationID != "987654" {
		t.Fatalf("unexpected github app config: %+v", cfg)
	}
	if cfg.reposDir != "/var/lib/reviewer-bot/repos" || cfg.disableMCP || !cfg.slackAllowDMs {
		t.Fatalf("unexpected cloud options: reposDir=%q disableMCP=%v slackAllowDMs=%v", cfg.reposDir, cfg.disableMCP, cfg.slackAllowDMs)
	}
	if cfg.linearAPIKey != "lin_api_test" || cfg.slackNotifyChannel != "C012345" {
		t.Fatalf("unexpected integration options: linear=%q slackCh=%q", cfg.linearAPIKey, cfg.slackNotifyChannel)
	}
}

func TestLoadConfigSecondPromptFileIsOptional(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string][]string{
		"":                       {"prompts/claude.md"},
		"   ":                    {"prompts/claude.md"},
		" prompts/claude-2.md  ": {"prompts/claude.md", "prompts/claude-2.md"},
	} {
		env := fullTestEnv()
		env["CLAUDE_PROMPT_FILE_2"] = raw
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("CLAUDE_PROMPT_FILE_2=%q: loadConfig() error = %v", raw, err)
		}
		if !slices.Equal(cfg.promptFiles, want) {
			t.Errorf("CLAUDE_PROMPT_FILE_2=%q: promptFiles = %q, want %q", raw, cfg.promptFiles, want)
		}
	}
}

func TestLoadConfigTheme(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{"": "aurora", " Ember ": "ember", "moonlight": "moonlight"} {
		env := fullTestEnv()
		env["THEME"] = raw
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("THEME=%q: loadConfig() error = %v", raw, err)
		}
		if cfg.palette.name != want {
			t.Errorf("THEME=%q: palette = %s, want %s", raw, cfg.palette.name, want)
		}
	}
}

func TestLoadConfigNotifications(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]notify.Mode{
		"":       notify.ModeOn,
		"on":     notify.ModeOn,
		"silent": notify.ModeSilent,
		"off":    notify.ModeOff,
	} {
		env := fullTestEnv()
		env["NOTIFICATIONS"] = raw
		cfg, err := loadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("NOTIFICATIONS=%q: loadConfig() error = %v", raw, err)
		}
		if cfg.notifications != want {
			t.Errorf("NOTIFICATIONS=%q: notifications = %v, want %v", raw, cfg.notifications, want)
		}
	}
}

func TestLoadConfigCustomModelWeights(t *testing.T) {
	t.Parallel()

	env := fullTestEnv()
	env["AGY_WEIGHT"] = "0"
	env["CLAUDE_WEIGHT"] = "3"
	env["CODEX_WEIGHT"] = "1"

	cfg, err := loadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("loadConfig() error = %v", err)
	}
	if cfg.agyWeight != 0 || cfg.claudeWeight != 3 || cfg.codexWeight != 1 {
		t.Fatalf("weights = (%d,%d,%d), want (0,3,1)", cfg.agyWeight, cfg.claudeWeight, cfg.codexWeight)
	}
}

func TestLoadConfigMissingAnyRequiredVarFails(t *testing.T) {
	t.Parallel()

	requiredKeys := []string{
		"DATABASE_URL",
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
		"DATABASE_URL",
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
			name:  "non-postgres database url",
			patch: map[string]string{"DATABASE_URL": "sqlite:///tmp/reviews.db"},
			want:  errInvalidDatabaseURL,
		},
		{
			name:  "postgres database url without host",
			patch: map[string]string{"DATABASE_URL": "postgres:///reviews"},
			want:  errInvalidDatabaseURL,
		},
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
		{
			name:  "negative model weight",
			patch: map[string]string{"AGY_WEIGHT": "-1"},
			want:  errInvalidWeightEnv,
		},
		{
			name:  "non-numeric model weight",
			patch: map[string]string{"CODEX_WEIGHT": "off"},
			want:  errInvalidWeightEnv,
		},
		{
			name:  "unknown theme",
			patch: map[string]string{"THEME": "beige"},
			want:  errUnknownTheme,
		},
		{
			name:  "unknown notifications mode",
			patch: map[string]string{"NOTIFICATIONS": "verbose"},
			want:  notify.ErrUnknownMode,
		},
		{
			name: "all models disabled",
			patch: map[string]string{
				"AGY_WEIGHT":    "0",
				"CLAUDE_WEIGHT": "0",
				"CODEX_WEIGHT":  "0",
			},
			want: errAllModelsDisabled,
		},
		{
			name:  "partial github app config",
			patch: map[string]string{"GITHUB_APP_ID": "123"},
			want:  errMissingEnvVar,
		},
		{
			name:  "partial linear oauth config",
			patch: map[string]string{"LINEAR_CLIENT_ID": "cid"},
			want:  errPartialLinearOAuth,
		},
		{
			name:  "slack notify channel without bot token",
			patch: map[string]string{"SLACK_NOTIFY_CHANNEL": "C123"},
			want:  errSlackNotifyNoToken,
		},
		{
			name:  "invalid bool for DISABLE_MCP",
			patch: map[string]string{"DISABLE_MCP": "maybe"},
			want:  errInvalidEnvBool,
		},
		{
			name:  "invalid bool for SLACK_ALLOW_DMS",
			patch: map[string]string{"SLACK_ALLOW_DMS": "sometimes"},
			want:  errInvalidEnvBool,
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
