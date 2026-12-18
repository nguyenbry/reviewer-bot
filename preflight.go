package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	ghBinary               = "gh"
	ghPreflightTimeout     = 15 * time.Second
	cliAvailabilityTimeout = 10 * time.Second
	ghPreflightWaitDelay   = 2 * time.Second
	ghPreflightMaxErrByte  = 4096
)

var (
	errGHPreflight     = errors.New("gh cli preflight failed")
	errGHCommandErr    = errors.New("gh command failed")
	errNoAvailableCLIs = errors.New("no review CLI is available")
)

type availableRunner interface {
	loop.Runner
	Available(ctx context.Context) error
}

type runnerCandidate struct {
	runner availableRunner
	weight int
}

type skippedCLI struct {
	model string
	err   error
}

// selectAvailableRunners checks every candidate CLI concurrently, drops any
// that fail their availability probe, and builds a WeightedRouter over the
// remaining runners so weights re-proportionalize automatically. If zero CLIs
// are available, it returns errNoAvailableCLIs detailing every failure.
func selectAvailableRunners(
	ctx context.Context,
	candidates []runnerCandidate,
) (*loop.WeightedRouter, []skippedCLI, error) {
	errs := make([]error, len(candidates))
	var wg sync.WaitGroup
	for i, cand := range candidates {
		wg.Go(func() {
			errs[i] = cand.runner.Available(ctx)
		})
	}
	wg.Wait()

	var (
		available []loop.WeightedOption
		skipped   []skippedCLI
	)
	for i, cand := range candidates {
		if errs[i] != nil {
			skipped = append(skipped, skippedCLI{
				model: cand.runner.Model(),
				err:   errs[i],
			})
			continue
		}
		available = append(available, loop.WeightedOption{
			Runner: cand.runner,
			Weight: cand.weight,
		})
	}

	if len(available) == 0 {
		reasons := make([]string, 0, len(skipped))
		for _, s := range skipped {
			reasons = append(reasons, fmt.Sprintf("%s (%v)", s.model, s.err))
		}
		if len(reasons) == 0 {
			return nil, skipped, errNoAvailableCLIs
		}
		return nil, skipped, fmt.Errorf("%w: %s", errNoAvailableCLIs, strings.Join(reasons, "; "))
	}

	router, err := loop.NewWeightedRouter(available...)
	if err != nil {
		return nil, skipped, fmt.Errorf("build weighted router: %w", err)
	}
	return router, skipped, nil
}

// checkGitHubTokenAccess verifies that a GitHub token can read every
// configured repository over HTTPS without requiring the gh CLI binary.
func checkGitHubTokenAccess(ctx context.Context, token string, repos []trigger.Repo) error {
	client := &http.Client{Timeout: ghPreflightTimeout}
	for _, repo := range repos {
		endpoint := fmt.Sprintf(
			"https://api.github.com/repos/%s/%s",
			url.PathEscape(repo.Owner()),
			url.PathEscape(repo.Name()),
		)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return fmt.Errorf("%w: repo %s: %w", errGHPreflight, repo.FullName(), err)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "reviewer-bot")

		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("%w: repo %s: %w", errGHPreflight, repo.FullName(), err)
		}
		status := resp.StatusCode
		var body []byte
		if status != http.StatusOK {
			body, _ = io.ReadAll(io.LimitReader(resp.Body, ghPreflightMaxErrByte))
		}
		_ = resp.Body.Close()
		if status != http.StatusOK {
			return fmt.Errorf("%w: repo %s returned status %d: %s", errGHPreflight, repo.FullName(), status, oneLine(strings.TrimSpace(string(body))))
		}
	}
	return nil
}

// checkGHAccess verifies that the gh CLI is installed, authenticated for the
// active github.com account, and can access every configured repository.
func checkGHAccess(ctx context.Context, repos []trigger.Repo) error {
	return checkGHAccessWithBinary(ctx, ghBinary, repos)
}

func checkGHAccessWithBinary(ctx context.Context, binary string, repos []trigger.Repo) error {
	if err := runGHCheck(ctx, binary, "auth", "status", "--active", "--hostname", "github.com"); err != nil {
		return fmt.Errorf("%w: auth check: %w", errGHPreflight, err)
	}
	for _, repo := range repos {
		if err := runGHCheck(ctx, binary, "api", "repos/"+repo.FullName(), "--silent"); err != nil {
			return fmt.Errorf("%w: repo %s: %w", errGHPreflight, repo.FullName(), err)
		}
	}
	return nil
}

func runGHCheck(ctx context.Context, binary string, args ...string) error {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = ghPreflightWaitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return nil
	}

	msg := strings.TrimSpace(stderr.String())
	if len(msg) > ghPreflightMaxErrByte {
		msg = msg[:ghPreflightMaxErrByte]
	}
	if msg != "" {
		return fmt.Errorf("%w: %s (%w)", errGHCommandErr, oneLine(msg), err)
	}
	return fmt.Errorf("%w: %w", errGHCommandErr, err)
}
