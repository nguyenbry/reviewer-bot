package task

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

// repoPlaceholder stands for the pull request's owner/repo in a prompt file, so
// one file serves every watched repo.
const repoPlaceholder = "{{repo}}"

var (
	// ErrEmptyPromptFile reports a missing prompt file path.
	ErrEmptyPromptFile = errors.New("prompt file path is required")
	// ErrEmptyPrompt reports a prompt file containing only whitespace.
	ErrEmptyPrompt = errors.New("prompt file is empty")
)

// buildReviewPrompt reads promptFile, fills in repoPlaceholder from pr, and
// prefixes the PR number and the runner's invocation mode.
func buildReviewPrompt(promptFile, runningIn string, pr trigger.PullRequest) (string, error) {
	msg, err := readPromptMessage(promptFile)
	if err != nil {
		return "", err
	}
	msg = strings.ReplaceAll(msg, repoPlaceholder, pr.Repo().FullName())
	return fmt.Sprintf("The PR number is %d. You're running in the `%s` mode. %s", pr.Number(), runningIn, msg), nil
}

func readPromptMessage(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read prompt file %q: %w", path, err)
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		return "", fmt.Errorf("%q: %w", path, ErrEmptyPrompt)
	}
	return msg, nil
}
