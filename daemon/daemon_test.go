package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

var errStubExit = errors.New("exit status 1")

type stubSource struct {
	mu    sync.Mutex
	pages []trigger.Summary
}

func (s *stubSource) Poll(_ context.Context) ([]trigger.PullRequest, error) {
	return nil, nil
}

func (s *stubSource) ListPage(_ context.Context, page, pageSize int) (trigger.Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if page <= 0 || pageSize <= 0 {
		return trigger.Page{}, nil
	}
	start := (page - 1) * pageSize
	if start >= len(s.pages) {
		return trigger.NewPage(nil, 0, false), nil
	}
	end := min(start+pageSize, len(s.pages))
	hasMore := end < len(s.pages)
	next := 0
	if hasMore {
		next = page + 1
	}
	return trigger.NewPage(s.pages[start:end], next, hasMore), nil
}

type interactiveStubRunner struct {
	model string
	fn    func(ctx context.Context, pr trigger.PullRequest, emit func(string), ask loop.AskFunc) error
}

func (r interactiveStubRunner) Model() string { return r.model }

func (r interactiveStubRunner) Run(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(string)) error {
	return r.fn(ctx, pr, emit, nil)
}

func (r interactiveStubRunner) RunInteractive(ctx context.Context, pr trigger.PullRequest, _ prompt.File, emit func(string), ask loop.AskFunc) error {
	return r.fn(ctx, pr, emit, ask)
}

func testPromptFile(t *testing.T) prompt.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "review.md")
	if err := os.WriteFile(path, []byte("Review PR."), 0o600); err != nil {
		t.Fatalf("write prompt: %v", err)
	}
	pf, err := prompt.Open(path)
	if err != nil {
		t.Fatalf("prompt.Open: %v", err)
	}
	return pf
}

func waitForDaemonSocket(t *testing.T, sock string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		_, err := NewClient(sock).Status(ctx)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("daemon socket %s did not become ready", sock)
}

func TestDaemonDetachReattachMidRunPreservesOutputAndInteractiveQuestion(t *testing.T) {
	t.Parallel()

	repo, err := trigger.ParseRepo("acme/app")
	if err != nil {
		t.Fatalf("ParseRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, 42)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	pr = pr.WithTitle("Add background daemon").WithAuthor("maya")

	answerSeen := make(chan loop.Answer, 1)
	runner := interactiveStubRunner{
		model: "gemini-4-neon-xhigh",
		fn: func(ctx context.Context, _ trigger.PullRequest, emit func(string), ask loop.AskFunc) error {
			emit("line 1")
			emit("line 2")
			ans, askErr := ask(ctx, loop.PromptRequest{
				Kind:  loop.InteractionPermission,
				Title: "Post GitHub review",
				Body:  "gh api repos/acme/app/pulls/42/reviews --method POST",
				Options: []loop.Option{
					{ID: "allow", Label: "Allow", Description: "allow_once"},
					{ID: "deny", Label: "Deny", Description: "reject_once"},
				},
				AllowFreeText: false,
			})
			if askErr != nil {
				return askErr
			}
			answerSeen <- ans
			emit("posted review")
			return nil
		},
	}

	router, err := loop.NewWeightedRouter(loop.WeightedOption{Runner: runner, Weight: 1})
	if err != nil {
		t.Fatalf("NewWeightedRouter: %v", err)
	}
	src := &stubSource{
		mu:    sync.Mutex{},
		pages: []trigger.Summary{trigger.NewSummary(pr, false, time.Now().UTC())},
	}
	paths := PathsInDir(t.TempDir(), "test-detach-reattach")

	srv, err := NewServer(ServerConfig{
		DaemonID:        "daemon-test-1",
		SocketPath:      paths.SocketPath,
		ConfigHash:      "cfg-hash-1",
		WorkDir:         "/tmp/work",
		AdvisoryLockKey: 1,
		LockHeld:        false,
		Repos:           []trigger.Repo{repo},
		Shares:          router.Shares(),
		MaxConcurrency:  2,
		TaskTimeout:     30 * time.Second,
		PollInterval:    time.Hour,
		Skipped:         nil,
		Source:          src,
		Lister:          src,
		Router:          router,
		Prompts:         []prompt.File{testPromptFile(t)},
		Store:           nil,
		InitialTasks:    nil,
		InitialNextID:   0,
		Reconciled:      store.ReconcileReport{},
		Notifier:        nil,
		Logger:          nil,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(t.Context())
	defer cancelRun()
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(runCtx) }()
	waitForDaemonSocket(t, paths.SocketPath)

	client := NewClient(paths.SocketPath)

	// Verify ListPRPage works over the socket.
	page, err := client.ListPRPage(t.Context(), 1, 10)
	if err != nil || len(page.Items()) != 1 || page.Items()[0].Number() != 42 {
		t.Fatalf("ListPRPage = (%+v, %v), want PR #42", page.Items(), err)
	}

	// Client 1 attaches and enqueues PR #42.
	sub1, err := client.Subscribe(t.Context(), "cfg-hash-1")
	if err != nil {
		t.Fatalf("Subscribe(1): %v", err)
	}
	if err := client.Enqueue(t.Context(), []trigger.PullRequest{pr}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	// Wait until Client 1 sees the pending interactive question and both output lines.
	var questionID uint64
	sawLines := false
	timeout := time.After(5 * time.Second)
	for questionID == 0 || !sawLines {
		select {
		case ev := <-sub1.Events():
			switch ev.Type {
			case EventQuestionAsked:
				if ev.Question != nil {
					questionID = ev.Question.ID
				}
			case EventTaskUpdated:
				if ev.Task != nil && len(ev.Task.Runs) == 1 && slices.Equal(ev.Task.Runs[0].Output, []string{"line 1", "line 2"}) {
					sawLines = true
				}
			}
		case <-timeout:
			t.Fatalf("timed out waiting for question (%d) and output lines (%v)", questionID, sawLines)
		}
	}

	// Client 1 DETACHES cleanly while the review is still mid-flight.
	sub1.Close()
	for range sub1.Events() {
	}
	if err := sub1.Err(); err != nil {
		t.Fatalf("sub1.Err() after clean detach = %v, want nil", err)
	}

	// Client 2 REATTACHES and must immediately receive the running task, trailing
	// output, and pending question in its initial Snapshot.
	sub2, err := client.Subscribe(t.Context(), "cfg-hash-1")
	if err != nil {
		t.Fatalf("Subscribe(2): %v", err)
	}
	defer sub2.Close()

	if len(sub2.Snapshot.Tasks) != 1 {
		t.Fatalf("reattached snapshot tasks = %d, want 1", len(sub2.Snapshot.Tasks))
	}
	restored, err := TaskFromDTO(sub2.Snapshot.Tasks[0])
	if err != nil {
		t.Fatalf("TaskFromDTO: %v", err)
	}
	if restored.Status() != loop.StatusRunning {
		t.Fatalf("restored task status = %s, want running", restored.Status())
	}
	if got := restored.Runs()[0].Output(); !slices.Equal(got, []string{"line 1", "line 2"}) {
		t.Fatalf("restored output = %q, want [line 1 line 2]", got)
	}
	if len(sub2.Snapshot.Questions) != 1 || sub2.Snapshot.Questions[0].ID != questionID {
		t.Fatalf("reattached questions = %+v, want question #%d", sub2.Snapshot.Questions, questionID)
	}

	// Answer from Client 2 and wait for task completion.
	if err := client.AnswerQuestion(t.Context(), questionID, loop.Answer{OptionID: "allow", Text: ""}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	select {
	case ans := <-answerSeen:
		if ans.OptionID != "allow" {
			t.Fatalf("delivered answer = %+v, want allow", ans)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runner to receive answer")
	}

	completed := false
	resolved := false
	doneTimer := time.After(5 * time.Second)
	for !completed || !resolved {
		select {
		case ev := <-sub2.Events():
			switch ev.Type {
			case EventQuestionResolved:
				if ev.QuestionID == questionID {
					resolved = true
				}
			case EventTaskUpdated:
				if ev.Task != nil {
					tsk, convErr := TaskFromDTO(*ev.Task)
					if convErr == nil && tsk.Status() == loop.StatusSuccess {
						completed = true
					}
				}
			}
		case <-doneTimer:
			t.Fatalf("timed out waiting for completion (%v) and resolution (%v)", completed, resolved)
		}
	}

	// Delete the finished task and verify broadcast + fresh snapshot removal.
	removed, err := client.DeleteTasks(t.Context(), []uint64{restored.ID()})
	if err != nil || removed != 1 {
		t.Fatalf("DeleteTasks = (%d, %v), want (1, nil)", removed, err)
	}
	select {
	case ev := <-sub2.Events():
		if ev.Type != EventTasksDeleted || !slices.Equal(ev.DeletedIDs, []uint64{restored.ID()}) {
			t.Fatalf("expected tasks_deleted event, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tasks_deleted broadcast")
	}

	// Shut down daemon cleanly via RPC.
	if err := client.Shutdown(t.Context(), true); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("Server.Run() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon server exit")
	}
	if _, err := os.Stat(paths.SocketPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket file still exists after shutdown: err=%v", err)
	}
}

func TestDaemonShutdownKillsRunningTasksAndNotifiesSubscribers(t *testing.T) {
	t.Parallel()

	repo, _ := trigger.ParseRepo("acme/app")
	pr, _ := trigger.NewPullRequest(repo, 99)

	started := make(chan struct{})
	causeCh := make(chan error, 1)
	runner := interactiveStubRunner{
		model: "claude-opus-5-5",
		fn: func(ctx context.Context, _ trigger.PullRequest, _ func(string), _ loop.AskFunc) error {
			close(started)
			<-ctx.Done()
			causeCh <- context.Cause(ctx)
			return context.Cause(ctx)
		},
	}
	router, _ := loop.NewWeightedRouter(loop.WeightedOption{Runner: runner, Weight: 1})
	paths := PathsInDir(t.TempDir(), "test-shutdown-kill")

	srv, err := NewServer(ServerConfig{
		DaemonID:        "daemon-kill-test",
		SocketPath:      paths.SocketPath,
		ConfigHash:      "cfg-kill",
		WorkDir:         "/tmp",
		AdvisoryLockKey: 2,
		LockHeld:        false,
		Repos:           []trigger.Repo{repo},
		Shares:          router.Shares(),
		MaxConcurrency:  1,
		TaskTimeout:     30 * time.Second,
		PollInterval:    time.Hour,
		Skipped:         nil,
		Source:          &stubSource{mu: sync.Mutex{}, pages: nil},
		Lister:          nil,
		Router:          router,
		Prompts:         []prompt.File{testPromptFile(t)},
		Store:           nil,
		InitialTasks:    nil,
		InitialNextID:   0,
		Reconciled:      store.ReconcileReport{},
		Notifier:        nil,
		Logger:          nil,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(t.Context()) }()
	waitForDaemonSocket(t, paths.SocketPath)

	client := NewClient(paths.SocketPath)
	sub, err := client.Subscribe(t.Context(), "cfg-kill")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	if err := client.Enqueue(t.Context(), []trigger.PullRequest{pr}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-started

	if err := client.Shutdown(t.Context(), true); err != nil {
		t.Fatalf("Shutdown(true): %v", err)
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("Server.Run() error = %v", err)
	}

	select {
	case cause := <-causeCh:
		if !errors.Is(cause, loop.ErrKilled) {
			t.Fatalf("canceled task cause = %v, want loop.ErrKilled", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for task cancel cause")
	}

	sawStopping := false
	for ev := range sub.Events() {
		if ev.Type == EventDaemonStopping {
			sawStopping = true
		}
	}
	if !sawStopping {
		t.Fatal("subscriber did not receive daemon_stopping event")
	}
}

func TestDaemonCleansStaleSocketAndRejectsDuplicateServer(t *testing.T) {
	t.Parallel()

	repo, _ := trigger.ParseRepo("acme/app")
	runner := interactiveStubRunner{
		model: "claude-opus-5-5",
		fn:    func(_ context.Context, _ trigger.PullRequest, _ func(string), _ loop.AskFunc) error { return nil },
	}
	router, _ := loop.NewWeightedRouter(loop.WeightedOption{Runner: runner, Weight: 1})
	paths := PathsInDir(t.TempDir(), "test-stale-socket")

	// Plant a stale socket file left over from a previous crashed process.
	if err := os.MkdirAll(filepath.Dir(paths.SocketPath), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(paths.SocketPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("plant stale socket: %v", err)
	}

	makeSrv := func(id string) *Server {
		srv, err := NewServer(ServerConfig{
			DaemonID:        id,
			SocketPath:      paths.SocketPath,
			ConfigHash:      "cfg",
			WorkDir:         "/tmp",
			AdvisoryLockKey: 3,
			LockHeld:        false,
			Repos:           []trigger.Repo{repo},
			Shares:          router.Shares(),
			MaxConcurrency:  1,
			TaskTimeout:     10 * time.Second,
			PollInterval:    time.Hour,
			Skipped:         nil,
			Source:          &stubSource{mu: sync.Mutex{}, pages: nil},
			Lister:          nil,
			Router:          router,
			Prompts:         []prompt.File{testPromptFile(t)},
			Store:           nil,
			InitialTasks:    nil,
			InitialNextID:   0,
			Reconciled:      store.ReconcileReport{},
			Notifier:        nil,
			Logger:          nil,
		})
		if err != nil {
			t.Fatalf("NewServer(%s): %v", id, err)
		}
		return srv
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	firstDone := make(chan error, 1)
	go func() { firstDone <- makeSrv("first").Run(ctx) }()
	waitForDaemonSocket(t, paths.SocketPath)

	// A second server targeting the same live socket must fail with ErrDaemonAlreadyRunning.
	if err := makeSrv("second").Run(t.Context()); !errors.Is(err, ErrDaemonAlreadyRunning) {
		t.Fatalf("second Server.Run() = %v, want ErrDaemonAlreadyRunning", err)
	}

	cancel()
	if err := <-firstDone; err != nil {
		t.Fatalf("first Server.Run() = %v", err)
	}
}

func TestEnsureRunningReportsEarlySpawnFailureFromLog(t *testing.T) {
	t.Parallel()

	paths := PathsInDir(t.TempDir(), "test-spawn-fail")
	_, _, err := EnsureRunning(t.Context(), paths, nil, func(_ context.Context, p Paths) (<-chan error, error) {
		if writeErr := os.WriteFile(p.LogPath, []byte("FATAL invalid configuration: DATABASE_URL missing\n"), 0o600); writeErr != nil {
			return nil, writeErr
		}
		ch := make(chan error, 1)
		ch <- errStubExit
		return ch, nil
	})
	if !errors.Is(err, ErrDaemonStartFailed) {
		t.Fatalf("EnsureRunning() err = %v, want ErrDaemonStartFailed", err)
	}
	if !strings.Contains(err.Error(), "DATABASE_URL missing") {
		t.Fatalf("EnsureRunning() err = %q, want daemon log detail", err.Error())
	}
}

func TestDaemonEnqueueWithPromptsAndKillSingleRunOverSocket(t *testing.T) {
	t.Parallel()

	repo, _ := trigger.ParseRepo("acme/app")
	prSingle, _ := trigger.NewPullRequest(repo, 10)
	prDual, _ := trigger.NewPullRequest(repo, 11)

	dir := t.TempDir()
	p1Path := filepath.Join(dir, "review.md")
	p2Path := filepath.Join(dir, "docs.md")
	if err := os.WriteFile(p1Path, []byte("Review code."), 0o600); err != nil {
		t.Fatalf("write p1: %v", err)
	}
	if err := os.WriteFile(p2Path, []byte("Review docs."), 0o600); err != nil {
		t.Fatalf("write p2: %v", err)
	}
	p1, _ := prompt.Open(p1Path)
	p2, _ := prompt.Open(p2Path)

	dualStarted := make(chan string, 2)
	releaseDocs := make(chan struct{})
	runner := &daemonPromptRunner{
		model: "gemini-4-neon-xhigh",
		fn: func(ctx context.Context, pr trigger.PullRequest, file prompt.File) error {
			if pr.Number() == 10 {
				return nil
			}
			dualStarted <- file.Name()
			if file.Name() == "review.md" {
				<-ctx.Done()
				return context.Cause(ctx)
			}
			select {
			case <-releaseDocs:
				return nil
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		},
	}

	router, _ := loop.NewWeightedRouter(loop.WeightedOption{Runner: runner, Weight: 1})
	paths := PathsInDir(t.TempDir(), "test-prompt-subset-and-run-kill")
	srv, err := NewServer(ServerConfig{
		DaemonID:        "daemon-subset",
		SocketPath:      paths.SocketPath,
		ConfigHash:      "cfg-subset",
		WorkDir:         dir,
		AdvisoryLockKey: 7,
		LockHeld:        false,
		Repos:           []trigger.Repo{repo},
		Shares:          router.Shares(),
		MaxConcurrency:  2,
		TaskTimeout:     30 * time.Second,
		PollInterval:    time.Hour,
		Skipped:         nil,
		Source:          &stubSource{mu: sync.Mutex{}, pages: nil},
		Lister:          nil,
		Router:          router,
		Prompts:         []prompt.File{p1, p2},
		Store:           nil,
		InitialTasks:    nil,
		InitialNextID:   0,
		Reconciled:      store.ReconcileReport{},
		Notifier:        nil,
		Logger:          nil,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(ctx) }()
	waitForDaemonSocket(t, paths.SocketPath)

	client := NewClient(paths.SocketPath)
	sub, err := client.Subscribe(t.Context(), "cfg-subset")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()

	if !slices.Equal(sub.Snapshot.Prompts, []string{"review.md", "docs.md"}) {
		t.Fatalf("Snapshot.Prompts = %v, want [review.md docs.md]", sub.Snapshot.Prompts)
	}

	// Out-of-range prompt index must fail loudly.
	if err := client.EnqueueWithPrompts(t.Context(), []trigger.PullRequest{prSingle}, []int{5}); err == nil {
		t.Fatal("EnqueueWithPrompts([5]) succeeded, want error")
	}

	// Enqueue PR #10 with ONLY prompt 1 ("docs.md").
	if err := client.EnqueueWithPrompts(t.Context(), []trigger.PullRequest{prSingle}, []int{1}); err != nil {
		t.Fatalf("EnqueueWithPrompts(pr10, [1]): %v", err)
	}
	// Enqueue PR #11 with ALL prompts (both review.md and docs.md).
	if err := client.EnqueueWithPrompts(t.Context(), []trigger.PullRequest{prDual}, nil); err != nil {
		t.Fatalf("EnqueueWithPrompts(pr11, nil): %v", err)
	}

	// Wait for both runs of PR #11 to start.
	for range 2 {
		select {
		case <-dualStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for dual runs on PR #11")
		}
	}

	// Collect events until we see PR #10 finished with 1 run ("docs.md") and grab PR #11's task ID.
	var (
		pr10Done loop.Task
		pr11ID   uint64
	)
	deadline := time.After(5 * time.Second)
	for pr10Done.ID() == 0 || pr11ID == 0 {
		select {
		case ev := <-sub.Events():
			if ev.Type == EventTaskUpdated && ev.Task != nil {
				tsk, _ := TaskFromDTO(*ev.Task)
				if tsk.PR().Number() == 10 && tsk.Status() == loop.StatusSuccess {
					pr10Done = tsk
				}
				if tsk.PR().Number() == 11 {
					pr11ID = tsk.ID()
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for pr10 (%d) and pr11 (%d)", pr10Done.ID(), pr11ID)
		}
	}
	if runs := pr10Done.Runs(); len(runs) != 1 || runs[0].Prompt().Name() != "docs.md" {
		t.Fatalf("PR #10 runs = %+v, want single docs.md run", runs)
	}

	// Kill ONLY run 0 ("review.md") of PR #11; release run 1 ("docs.md") to succeed.
	if err := client.KillTargets(t.Context(), []loop.KillTarget{loop.KillRun(pr11ID, 0)}); err != nil {
		t.Fatalf("KillTargets(KillRun(0)): %v", err)
	}
	close(releaseDocs)

	var pr11Done loop.Task
	doneTimer := time.After(5 * time.Second)
	for pr11Done.ID() == 0 {
		select {
		case ev := <-sub.Events():
			if ev.Type == EventTaskUpdated && ev.Task != nil && ev.Task.ID == pr11ID {
				tsk, _ := TaskFromDTO(*ev.Task)
				if tsk.Status() == loop.StatusError || tsk.Status() == loop.StatusSuccess {
					pr11Done = tsk
				}
			}
		case <-doneTimer:
			t.Fatal("timed out waiting for PR #11 completion")
		}
	}

	runs11 := pr11Done.Runs()
	if len(runs11) != 2 {
		t.Fatalf("PR #11 len(runs) = %d, want 2", len(runs11))
	}
	if runs11[0].Status() != loop.StatusError || !strings.Contains(runs11[0].Err().Error(), loop.ErrKilled.Error()) {
		t.Fatalf("PR #11 run[0] = (status=%s err=%v), want killed", runs11[0].Status(), runs11[0].Err())
	}
	if runs11[1].Status() != loop.StatusSuccess || runs11[1].Err() != nil {
		t.Fatalf("PR #11 run[1] = (status=%s err=%v), want success", runs11[1].Status(), runs11[1].Err())
	}

	cancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("Server.Run(): %v", err)
	}
}

type daemonPromptRunner struct {
	model string
	fn    func(ctx context.Context, pr trigger.PullRequest, file prompt.File) error
}

func (r *daemonPromptRunner) Model() string { return r.model }

func (r *daemonPromptRunner) Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, _ func(string)) error {
	return r.fn(ctx, pr, file)
}

type testNotifySender struct {
	ch chan notify.Message
}

func (s *testNotifySender) Send(_ context.Context, msg notify.Message) error {
	s.ch <- msg
	return nil
}

func TestDaemonDispatchesNotificationsAndSyncsModeAcrossClients(t *testing.T) {
	t.Parallel()

	repo, _ := trigger.ParseRepo("acme/app")
	prOK, _ := trigger.NewPullRequest(repo, 20)
	prOK = prOK.WithTitle("Add notifications")
	prKilled, _ := trigger.NewPullRequest(repo, 21)
	prKilled = prKilled.WithTitle("Canceled PR")

	killedStarted := make(chan struct{})
	runner := interactiveStubRunner{
		model: "gemini-4-neon-xhigh",
		fn: func(ctx context.Context, pr trigger.PullRequest, _ func(string), ask loop.AskFunc) error {
			if pr.Number() == 21 {
				close(killedStarted)
				<-ctx.Done()
				return context.Cause(ctx)
			}
			_, err := ask(ctx, loop.PromptRequest{
				Kind:  loop.InteractionQuestion,
				Title: "Check migrations too?",
				Body:  "Should I inspect migrations?",
				Options: []loop.Option{
					{ID: "yes", Label: "Yes", Description: ""},
				},
				AllowFreeText: false,
			})
			return err
		},
	}

	router, _ := loop.NewWeightedRouter(loop.WeightedOption{Runner: runner, Weight: 1})
	paths := PathsInDir(t.TempDir(), "test-notifications")
	sender := &testNotifySender{ch: make(chan notify.Message, 8)}
	dispatcher := notify.NewDispatcher(sender, notify.ModeOn, nil)
	defer dispatcher.Close()

	srv, err := NewServer(ServerConfig{
		DaemonID:        "daemon-notify",
		SocketPath:      paths.SocketPath,
		ConfigHash:      "cfg-notify",
		WorkDir:         t.TempDir(),
		AdvisoryLockKey: 12,
		LockHeld:        false,
		Repos:           []trigger.Repo{repo},
		Shares:          router.Shares(),
		MaxConcurrency:  2,
		TaskTimeout:     30 * time.Second,
		PollInterval:    time.Hour,
		Skipped:         nil,
		Source:          &stubSource{mu: sync.Mutex{}, pages: nil},
		Lister:          nil,
		Router:          router,
		Prompts:         []prompt.File{testPromptFile(t)},
		Store:           nil,
		InitialTasks:    nil,
		InitialNextID:   0,
		Reconciled:      store.ReconcileReport{},
		Notifier:        dispatcher,
		Logger:          nil,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Run(ctx) }()
	waitForDaemonSocket(t, paths.SocketPath)

	client := NewClient(paths.SocketPath)
	sub, err := client.Subscribe(t.Context(), "cfg-notify")
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sub.Close()
	if sub.Snapshot.Notifications != "on" {
		t.Fatalf("Snapshot.Notifications = %q, want on", sub.Snapshot.Notifications)
	}

	// Enqueue PR #20 (asks question -> succeeds) and PR #21 (user kills it -> must NOT notify failure).
	if err := client.Enqueue(t.Context(), []trigger.PullRequest{prOK, prKilled}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	<-killedStarted

	// Expect Needs Input notification for PR #20.
	select {
	case msg := <-sender.ch:
		if !strings.Contains(msg.Title, "Needs Input") || msg.Sound != soundQuestion || !strings.Contains(msg.Subtitle, "PR #20") {
			t.Fatalf("question notification = %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for question notification")
	}

	// Find question ID & PR #21 task ID from events.
	var (
		qid      uint64
		pr21Task uint64
	)
	deadline := time.After(3 * time.Second)
	for qid == 0 || pr21Task == 0 {
		select {
		case ev := <-sub.Events():
			if ev.Type == EventQuestionAsked && ev.Question != nil {
				qid = ev.Question.ID
			}
			if ev.Type == EventTaskUpdated && ev.Task != nil && ev.Task.PR.Number == 21 {
				pr21Task = ev.Task.ID
			}
		case <-deadline:
			t.Fatalf("timed out waiting for qid=%d pr21=%d", qid, pr21Task)
		}
	}

	// Kill PR #21 and answer PR #20.
	if err := client.KillTasks(t.Context(), []uint64{pr21Task}); err != nil {
		t.Fatalf("KillTasks: %v", err)
	}
	if err := client.AnswerQuestion(t.Context(), qid, loop.Answer{OptionID: "yes", Text: ""}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}

	// Next notification must be PR #20 Review Complete (PR #21 user-kill must be silent).
	select {
	case msg := <-sender.ch:
		if !strings.Contains(msg.Title, "Review Complete") || msg.Sound != soundSuccess || !strings.Contains(msg.Subtitle, "PR #20") {
			t.Fatalf("completion notification = %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for completion notification")
	}

	// Switch live mode to silent via RPC and verify broadcast.
	if err := client.SetNotifications(t.Context(), notify.ModeSilent); err != nil {
		t.Fatalf("SetNotifications(silent): %v", err)
	}
	sawChange := false
	changeTimer := time.After(3 * time.Second)
	for !sawChange {
		select {
		case ev := <-sub.Events():
			if ev.Type == EventNotificationsChanged && ev.Notifications == "silent" {
				sawChange = true
			}
		case <-changeTimer:
			t.Fatal("timed out waiting for notifications_changed event")
		}
	}
	if dispatcher.Mode() != notify.ModeSilent {
		t.Fatalf("dispatcher.Mode() = %v, want silent", dispatcher.Mode())
	}

	cancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("Server.Run(): %v", err)
	}
}
