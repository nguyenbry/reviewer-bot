package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

var (
	errMissingEnvVar = errors.New("required environment variable is missing")
	errInvalidEnvInt = errors.New("must be a positive integer")
)

type appConfig struct {
	githubToken      string
	repos            []trigger.Repo
	pollInterval     time.Duration
	maxConcurrency   int
	taskTimeout      time.Duration
	claudePromptFile string
}

func loadConfig(getenv func(string) string) (appConfig, error) {
	var errs []error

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

	if err := errors.Join(errs...); err != nil {
		return appConfig{}, err
	}

	return appConfig{
		githubToken:      token,
		repos:            repos,
		pollInterval:     time.Duration(pollSecs) * time.Second,
		maxConcurrency:   maxConcur,
		taskTimeout:      time.Duration(timeoutSecs) * time.Second,
		claudePromptFile: promptFile,
	}, nil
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
