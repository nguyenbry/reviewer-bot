package daemon

import (
	"context"
	"slices"
	"testing"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

type stubWorkspaces struct {
	dir     string
	cleaned bool
}

func (w *stubWorkspaces) Prepare(_ context.Context, _ trigger.PullRequest) (string, func(), error) {
	return w.dir, func() { w.cleaned = true }, nil
}

type stubProxy struct {
	url     string
	token   string
	revoked bool
}

func (p *stubProxy) BaseURL() string { return p.url }

func (p *stubProxy) IssueRunToken(_ trigger.PullRequest) (string, func()) {
	return p.token, func() { p.revoked = true }
}

type captureEnvRunner struct {
	gotEnv loop.RunEnvironment
	gotOK  bool
}

func (r *captureEnvRunner) Model() string { return "claude-opus-5-5" }

func (r *captureEnvRunner) Run(ctx context.Context, _ trigger.PullRequest, _ prompt.File, _ func(string)) error {
	r.gotEnv, r.gotOK = loop.RunEnvironmentFromContext(ctx)
	return nil
}

type captureInteractiveRunner struct {
	captureEnvRunner

	interactiveCalled bool
}

func (r *captureInteractiveRunner) RunInteractive(ctx context.Context, _ trigger.PullRequest, _ prompt.File, _ func(string), _ loop.AskFunc) error {
	r.interactiveCalled = true
	r.gotEnv, r.gotOK = loop.RunEnvironmentFromContext(ctx)
	return nil
}

func TestWrapRouterInjectsWorktreeAndProxyAndCleansUp(t *testing.T) {
	t.Parallel()

	repo, _ := trigger.ParseRepo("acme/app")
	pr, _ := trigger.NewPullRequest(repo, 99)

	ws := &stubWorkspaces{dir: "/tmp/wt-99", cleaned: false}
	px := &stubProxy{url: "http://127.0.0.1:41234", token: "id.sec", revoked: false}

	// Non-interactive runner stays non-interactive.
	plain := &captureEnvRunner{gotEnv: loop.RunEnvironment{}, gotOK: false}
	wrappedPlain := WrapRouter(loop.SingleRunner(plain), ws, px).Select(pr)
	if _, isInteractive := wrappedPlain.(loop.InteractiveRunner); isInteractive {
		t.Fatal("non-interactive runner must not implement InteractiveRunner when wrapped")
	}
	if err := wrappedPlain.Run(t.Context(), pr, testPromptFile(t), nil); err != nil {
		t.Fatalf("wrappedPlain.Run: %v", err)
	}
	if !plain.gotOK || plain.gotEnv.Dir != "/tmp/wt-99" {
		t.Fatalf("gotEnv = (%+v, %v), want dir=/tmp/wt-99", plain.gotEnv, plain.gotOK)
	}
	for _, want := range []string{
		"REVIEW_BOT_WORKTREE=/tmp/wt-99",
		"REVIEW_BOT_PROXY_URL=http://127.0.0.1:41234",
		"REVIEW_BOT_PROXY_TOKEN=id.sec",
	} {
		if !slices.Contains(plain.gotEnv.ExtraEnv, want) {
			t.Errorf("ExtraEnv = %q missing %q", plain.gotEnv.ExtraEnv, want)
		}
	}
	if !ws.cleaned || !px.revoked {
		t.Fatalf("cleanup not called: cleaned=%v revoked=%v", ws.cleaned, px.revoked)
	}

	// Interactive runner preserves InteractiveRunner interface.
	ws2 := &stubWorkspaces{dir: "/tmp/wt-100", cleaned: false}
	px2 := &stubProxy{url: "http://127.0.0.1:41235", token: "id2.sec2", revoked: false}
	inter := &captureInteractiveRunner{
		gotEnv: loop.RunEnvironment{}, gotOK: false,
		interactiveCalled: false,
	}
	wrappedInter := WrapRouter(loop.SingleRunner(inter), ws2, px2).Select(pr)
	ir, ok := wrappedInter.(loop.InteractiveRunner)
	if !ok {
		t.Fatal("interactive runner lost InteractiveRunner interface when wrapped")
	}
	if err := ir.RunInteractive(t.Context(), pr, testPromptFile(t), nil, nil); err != nil {
		t.Fatalf("RunInteractive: %v", err)
	}
	if !inter.interactiveCalled || !inter.gotOK || inter.gotEnv.Dir != "/tmp/wt-100" {
		t.Fatalf("unexpected interactive outcome: called=%v env=%+v", inter.interactiveCalled, inter.gotEnv)
	}
	if !ws2.cleaned || !px2.revoked {
		t.Fatalf("interactive cleanup not called: cleaned=%v revoked=%v", ws2.cleaned, px2.revoked)
	}
}
