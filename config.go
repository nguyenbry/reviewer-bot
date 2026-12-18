package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nguyenbry/reviewer-bot/daemon"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	defaultAgyWeight    = 2
	defaultClaudeWeight = 1
	defaultCodexWeight  = 1
)

var (
	errMissingEnvVar      = errors.New("required environment variable is missing")
	errInvalidEnvInt      = errors.New("must be a positive integer")
	errInvalidEnvBool     = errors.New("must be true or false")
	errInvalidWeightEnv   = errors.New("must be a non-negative integer")
	errInvalidDatabaseURL = errors.New("must be a valid postgres:// or postgresql:// URL")
	errAllModelsDisabled  = errors.New("at least one model weight must be positive")
	errPartialLinearOAuth = errors.New("LINEAR_CLIENT_ID and LINEAR_CLIENT_SECRET must both be set together")
	errSlackNotifyNoToken = errors.New("SLACK_NOTIFY_CHANNEL requires SLACK_BOT_TOKEN")
)

type appConfig struct {
	databaseURL             string
	githubToken             string
	githubAppID             string
	githubAppInstallationID string
	githubAppPrivateKeyPath string
	githubAppPrivateKey     string
	repos                   []trigger.Repo
	reposDir                string
	disableMCP              bool
	linearAPIKey            string
	linearClientID          string
	linearClientSecret      string
	slackUserToken          string
	slackBotToken           string
	slackNotifyChannel      string
	slackAllowDMs           bool
	pollInterval            time.Duration
	maxConcurrency          int
	taskTimeout             time.Duration
	promptFiles             []string
	agyWeight               int
	claudeWeight            int
	codexWeight             int
	palette                 palette
	notifications           notify.Mode
}

func (c appConfig) useGitHubApp() bool {
	return c.githubAppID != "" ||
		c.githubAppInstallationID != "" ||
		c.githubAppPrivateKeyPath != "" ||
		c.githubAppPrivateKey != ""
}

func loadConfig(getenv func(string) string) (appConfig, error) {
	var errs []error

	databaseURL, err := requireDatabaseURL(getenv, "DATABASE_URL")
	if err != nil {
		errs = append(errs, err)
	}

	githubAppID := strings.TrimSpace(getenv("GITHUB_APP_ID"))
	githubAppInstallationID := strings.TrimSpace(getenv("GITHUB_APP_INSTALLATION_ID"))
	githubAppPrivateKeyPath := strings.TrimSpace(getenv("GITHUB_APP_PRIVATE_KEY_PATH"))
	githubAppPrivateKey := strings.TrimSpace(getenv("GITHUB_APP_PRIVATE_KEY"))
	token := strings.TrimSpace(getenv("GITHUB_TOKEN"))

	anyAppVar := githubAppID != "" ||
		githubAppInstallationID != "" ||
		githubAppPrivateKeyPath != "" ||
		githubAppPrivateKey != ""
	if anyAppVar {
		if githubAppID == "" {
			errs = append(errs, fmt.Errorf("GITHUB_APP_ID: %w", errMissingEnvVar))
		}
		if githubAppInstallationID == "" {
			errs = append(errs, fmt.Errorf("GITHUB_APP_INSTALLATION_ID: %w", errMissingEnvVar))
		}
		if githubAppPrivateKeyPath == "" && githubAppPrivateKey == "" {
			errs = append(errs, fmt.Errorf("GITHUB_APP_PRIVATE_KEY_PATH (or GITHUB_APP_PRIVATE_KEY): %w", errMissingEnvVar))
		}
	} else if token == "" {
		errs = append(errs, fmt.Errorf("GITHUB_TOKEN (or GITHUB_APP_ID + GITHUB_APP_INSTALLATION_ID + GITHUB_APP_PRIVATE_KEY_PATH): %w", errMissingEnvVar))
	}

	var repos []trigger.Repo
	rawRepos, err := requireEnv(getenv, "GITHUB_REPOS")
	if err != nil {
		errs = append(errs, err)
	} else {
		for part := range strings.SplitSeq(rawRepos, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			repo, parseErr := trigger.ParseRepo(part)
			if parseErr != nil {
				errs = append(errs, fmt.Errorf("GITHUB_REPOS: %w", parseErr))
				continue
			}
			repos = append(repos, repo)
		}
		if len(repos) == 0 && len(errs) == 0 {
			errs = append(errs, fmt.Errorf("GITHUB_REPOS: %w", errMissingEnvVar))
		}
	}

	pollSecs, err := requirePositiveIntEnv(getenv, "POLL_INTERVAL_SECONDS")
	if err != nil {
		errs = append(errs, err)
	}
	maxConcur, err := requirePositiveIntEnv(getenv, "MAX_CONCURRENCY")
	if err != nil {
		errs = append(errs, err)
	}
	timeoutSecs, err := requirePositiveIntEnv(getenv, "TASK_TIMEOUT_SECONDS")
	if err != nil {
		errs = append(errs, err)
	}
	promptFile, err := requireEnv(getenv, "CLAUDE_PROMPT_FILE")
	if err != nil {
		errs = append(errs, err)
	}
	promptFiles := []string{promptFile}
	if second := strings.TrimSpace(getenv("CLAUDE_PROMPT_FILE_2")); second != "" {
		promptFiles = append(promptFiles, second)
	}

	weightErrs := 0
	agyWeight, err := optionalNonNegativeIntEnv(getenv, "AGY_WEIGHT", defaultAgyWeight)
	if err != nil {
		errs = append(errs, err)
		weightErrs++
	}
	claudeWeight, err := optionalNonNegativeIntEnv(getenv, "CLAUDE_WEIGHT", defaultClaudeWeight)
	if err != nil {
		errs = append(errs, err)
		weightErrs++
	}
	codexWeight, err := optionalNonNegativeIntEnv(getenv, "CODEX_WEIGHT", defaultCodexWeight)
	if err != nil {
		errs = append(errs, err)
		weightErrs++
	}
	if weightErrs == 0 && agyWeight == 0 && claudeWeight == 0 && codexWeight == 0 {
		errs = append(errs, errAllModelsDisabled)
	}

	reposDir := strings.TrimSpace(getenv("REPOS_DIR"))
	disableMCP, err := optionalBoolEnv(getenv, "DISABLE_MCP", true)
	if err != nil {
		errs = append(errs, err)
	}

	linearAPIKey := strings.TrimSpace(getenv("LINEAR_API_KEY"))
	linearClientID := strings.TrimSpace(getenv("LINEAR_CLIENT_ID"))
	linearClientSecret := strings.TrimSpace(getenv("LINEAR_CLIENT_SECRET"))
	if (linearClientID == "") != (linearClientSecret == "") {
		errs = append(errs, errPartialLinearOAuth)
	}

	slackUserToken := strings.TrimSpace(getenv("SLACK_USER_TOKEN"))
	slackBotToken := strings.TrimSpace(getenv("SLACK_BOT_TOKEN"))
	slackNotifyChannel := strings.TrimSpace(getenv("SLACK_NOTIFY_CHANNEL"))
	if slackNotifyChannel != "" && slackBotToken == "" {
		errs = append(errs, errSlackNotifyNoToken)
	}
	slackAllowDMs, err := optionalBoolEnv(getenv, "SLACK_ALLOW_DMS", false)
	if err != nil {
		errs = append(errs, err)
	}

	theme, err := paletteNamed(strings.TrimSpace(getenv("THEME")))
	if err != nil {
		errs = append(errs, fmt.Errorf("THEME: %w", err))
	}

	notifMode, err := notify.ParseMode(getenv("NOTIFICATIONS"))
	if err != nil {
		errs = append(errs, fmt.Errorf("NOTIFICATIONS: %w", err))
	}

	if err := errors.Join(errs...); err != nil {
		return appConfig{}, err
	}

	return appConfig{
		databaseURL:             databaseURL,
		githubToken:             token,
		githubAppID:             githubAppID,
		githubAppInstallationID: githubAppInstallationID,
		githubAppPrivateKeyPath: githubAppPrivateKeyPath,
		githubAppPrivateKey:     githubAppPrivateKey,
		repos:                   repos,
		reposDir:                reposDir,
		disableMCP:              disableMCP,
		linearAPIKey:            linearAPIKey,
		linearClientID:          linearClientID,
		linearClientSecret:      linearClientSecret,
		slackUserToken:          slackUserToken,
		slackBotToken:           slackBotToken,
		slackNotifyChannel:      slackNotifyChannel,
		slackAllowDMs:           slackAllowDMs,
		pollInterval:            time.Duration(pollSecs) * time.Second,
		maxConcurrency:          maxConcur,
		taskTimeout:             time.Duration(timeoutSecs) * time.Second,
		promptFiles:             promptFiles,
		agyWeight:               agyWeight,
		claudeWeight:            claudeWeight,
		codexWeight:             codexWeight,
		palette:                 theme,
		notifications:           notifMode,
	}, nil
}

func (c appConfig) configHash() string {
	repoNames := make([]string, 0, len(c.repos))
	for _, r := range c.repos {
		repoNames = append(repoNames, r.FullName())
	}
	return daemon.ConfigFingerprint{
		Repos:          repoNames,
		PromptFiles:    c.promptFiles,
		PollInterval:   c.pollInterval,
		MaxConcurrency: c.maxConcurrency,
		TaskTimeout:    c.taskTimeout,
		AgyWeight:      c.agyWeight,
		ClaudeWeight:   c.claudeWeight,
		CodexWeight:    c.codexWeight,
	}.Hash()
}

func requireDatabaseURL(getenv func(string) string, key string) (string, error) {
	raw, err := requireEnv(getenv, key)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return "", fmt.Errorf("%s: %w", key, errInvalidDatabaseURL)
	}
	return raw, nil
}

func requireEnv(getenv func(string) string, key string) (string, error) {
	val := strings.TrimSpace(getenv(key))
	if val == "" {
		return "", fmt.Errorf("%s: %w", key, errMissingEnvVar)
	}
	return val, nil
}

func requirePositiveIntEnv(getenv func(string) string, key string) (int, error) {
	raw, err := requireEnv(getenv, key)
	if err != nil {
		return 0, err
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val <= 0 {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, errInvalidEnvInt)
	}
	return val, nil
}

func optionalNonNegativeIntEnv(getenv func(string) string, key string, fallback int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	val, err := strconv.Atoi(raw)
	if err != nil || val < 0 {
		return 0, fmt.Errorf("%s=%q: %w", key, raw, errInvalidWeightEnv)
	}
	return val, nil
}

func optionalBoolEnv(getenv func(string) string, key string, fallback bool) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(getenv(key)))
	switch raw {
	case "":
		return fallback, nil
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s=%q: %w", key, raw, errInvalidEnvBool)
	}
}
