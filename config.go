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
	errInvalidWeightEnv   = errors.New("must be a non-negative integer")
	errInvalidDatabaseURL = errors.New("must be a valid postgres:// or postgresql:// URL")
	errAllModelsDisabled  = errors.New("at least one model weight must be positive")
)

type appConfig struct {
	databaseURL    string
	githubToken    string
	repos          []trigger.Repo
	pollInterval   time.Duration
	maxConcurrency int
	taskTimeout    time.Duration
	promptFiles    []string
	agyWeight      int
	claudeWeight   int
	codexWeight    int
	palette        palette
	notifications  notify.Mode
}

func loadConfig(getenv func(string) string) (appConfig, error) {
	var errs []error

	databaseURL, err := requireDatabaseURL(getenv, "DATABASE_URL")
	if err != nil {
		errs = append(errs, err)
	}

	token, err := requireEnv(getenv, "GITHUB_TOKEN")
	if err != nil {
		errs = append(errs, err)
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
		databaseURL:    databaseURL,
		githubToken:    token,
		repos:          repos,
		pollInterval:   time.Duration(pollSecs) * time.Second,
		maxConcurrency: maxConcur,
		taskTimeout:    time.Duration(timeoutSecs) * time.Second,
		promptFiles:    promptFiles,
		agyWeight:      agyWeight,
		claudeWeight:   claudeWeight,
		codexWeight:    codexWeight,
		palette:        theme,
		notifications:  notifMode,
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
