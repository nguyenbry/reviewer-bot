// Package prompt reads the review prompt files that runners send to their CLI.
package prompt

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	// repoPlaceholder stands for the pull request's owner/repo in a prompt file,
	// so one file serves every watched repo.
	repoPlaceholder = "{{repo}}"
	// prPlaceholder stands for the pull request's integer number in a prompt file.
	prPlaceholder = "{{pr}}"
)

var (
	// ErrEmptyPath reports a missing prompt file path.
	ErrEmptyPath = errors.New("prompt file path is required")
	// ErrEmptyFile reports a prompt file containing only whitespace.
	ErrEmptyFile = errors.New("prompt file is empty")
)

// File is a prompt file on disk. Its text is read again for every run, so an
// edit takes effect on the next run without a restart.
type File struct {
	path string
}

// Open returns the prompt file at path after checking that it has text in it.
func Open(path string) (File, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return File{}, ErrEmptyPath
	}
	f := File{path: trimmed}
	if _, err := f.read(); err != nil {
		return File{}, err
	}
	return f, nil
}

// Saved rebuilds a File from a persisted path without touching disk, so history
// rows still render their prompt name even after a prompt file is moved or
// deleted.
func Saved(path string) File {
	return File{path: strings.TrimSpace(path)}
}

// Name returns the file's name without its directory, for display.
func (f File) Name() string { return filepath.Base(f.path) }

// String returns the path the file was opened with.
func (f File) String() string { return f.path }

// Render returns the full prompt for one run: the PR number and the runner's
// invocation mode, then the file's text with {{repo}} and {{pr}} filled in.
func (f File) Render(pr trigger.PullRequest, runningIn string) (string, error) {
	msg, err := f.read()
	if err != nil {
		return "", err
	}
	msg = strings.ReplaceAll(msg, repoPlaceholder, pr.Repo().FullName())
	msg = strings.ReplaceAll(msg, prPlaceholder, strconv.Itoa(pr.Number()))
	return fmt.Sprintf("The PR number is %d. You're running in the `%s` mode. %s", pr.Number(), runningIn, msg), nil
}

func (f File) read() (string, error) {
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return "", fmt.Errorf("read prompt file %q: %w", f.path, err)
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		return "", fmt.Errorf("%q: %w", f.path, ErrEmptyFile)
	}
	return msg, nil
}
