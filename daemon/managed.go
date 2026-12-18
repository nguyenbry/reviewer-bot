package daemon

import (
	"context"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

// WorkspacePreparer prepares an isolated git worktree for a single review run
// and returns a cleanup function to remove it when the run completes.
type WorkspacePreparer interface {
	Prepare(ctx context.Context, pr trigger.PullRequest) (dir string, cleanup func(), err error)
}

// ProxyTokenIssuer issues and revokes ephemeral per-run bearer tokens for the
// local loopback mirror API proxy.
type ProxyTokenIssuer interface {
	BaseURL() string
	IssueRunToken(pr trigger.PullRequest) (token string, revoke func())
}

// WrapRouter wraps inner so every dispatched review run receives an isolated
// git worktree (when workspaces is non-nil) and an ephemeral per-run loopback
// mirror API token (when proxyServer is non-nil). Both resources are cleaned
// up automatically when the run finishes, times out, or is killed.
func WrapRouter(inner loop.Router, workspaces WorkspacePreparer, proxyServer ProxyTokenIssuer) loop.Router {
	if inner == nil || (workspaces == nil && proxyServer == nil) {
		return inner
	}
	return managedRouter{
		inner:      inner,
		workspaces: workspaces,
		proxy:      proxyServer,
	}
}

type managedRouter struct {
	inner      loop.Router
	workspaces WorkspacePreparer
	proxy      ProxyTokenIssuer
}

func (r managedRouter) Select(pr trigger.PullRequest) loop.Runner {
	picked := r.inner.Select(pr)
	if picked == nil {
		return nil
	}
	base := managedRunner{
		inner:      picked,
		workspaces: r.workspaces,
		proxy:      r.proxy,
	}
	if interactive, ok := picked.(loop.InteractiveRunner); ok {
		return managedInteractiveRunner{
			managedRunner: base,
			interactive:   interactive,
		}
	}
	return base
}

type managedRunner struct {
	inner      loop.Runner
	workspaces WorkspacePreparer
	proxy      ProxyTokenIssuer
}

func (r managedRunner) Model() string { return r.inner.Model() }

func (r managedRunner) Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(line string)) error {
	runCtx, cleanup, err := r.prepare(ctx, pr, emit)
	if err != nil {
		return err
	}
	defer cleanup()
	return r.inner.Run(runCtx, pr, file, emit)
}

type managedInteractiveRunner struct {
	managedRunner

	interactive loop.InteractiveRunner
}

func (r managedInteractiveRunner) RunInteractive(
	ctx context.Context,
	pr trigger.PullRequest,
	file prompt.File,
	emit func(line string),
	ask loop.AskFunc,
) error {
	runCtx, cleanup, err := r.prepare(ctx, pr, emit)
	if err != nil {
		return err
	}
	defer cleanup()
	return r.interactive.RunInteractive(runCtx, pr, file, emit, ask)
}

func (r managedRunner) prepare(
	ctx context.Context,
	pr trigger.PullRequest,
	emit func(line string),
) (context.Context, func(), error) {
	var (
		worktreeDir string
		cleanWT     func()
		revokeTok   func()
		extraEnv    []string
	)

	if r.workspaces != nil {
		if emit != nil {
			emit("preparing isolated worktree...")
		}
		dir, clean, err := r.workspaces.Prepare(ctx, pr)
		if err != nil {
			return ctx, nil, err
		}
		worktreeDir = dir
		cleanWT = clean
		extraEnv = append(extraEnv, "REVIEW_BOT_WORKTREE="+dir)
	}

	if r.proxy != nil {
		tok, revoke := r.proxy.IssueRunToken(pr)
		revokeTok = revoke
		extraEnv = append(extraEnv,
			"REVIEW_BOT_PROXY_URL="+r.proxy.BaseURL(),
			"REVIEW_BOT_PROXY_TOKEN="+tok,
		)
	}

	runCtx := loop.WithRunEnvironment(ctx, loop.RunEnvironment{
		Dir:      worktreeDir,
		ExtraEnv: extraEnv,
	})
	cleanup := func() {
		// Revoke the proxy bearer token first so nothing can call the proxy while
		// the worktree is being removed.
		if revokeTok != nil {
			revokeTok()
		}
		if cleanWT != nil {
			cleanWT()
		}
	}
	return runCtx, cleanup, nil
}
