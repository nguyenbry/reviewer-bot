package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nguyenbry/reviewer-bot/daemon"
	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const daemonActionTimeout = 20 * time.Second

// runRemoteTUI attaches the Bubble Tea frontend to a running daemon over its
// Unix domain socket. Detaching closes only the socket subscription; choosing
// "Stop daemon & kill active tasks" sends a Shutdown RPC and waits for cleanup.
func runRemoteTUI(
	ctx context.Context,
	client *daemon.Client,
	cfg appConfig,
	startedFresh bool,
	stdin io.Reader,
	stdout io.Writer,
	env []string,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	localHash := cfg.configHash()
	sub, err := client.Subscribe(ctx, localHash)
	if err != nil {
		return fmt.Errorf("attach to daemon: %w", err)
	}
	defer sub.Close()

	snap := sub.Snapshot
	repos := make([]trigger.Repo, 0, len(snap.Repos))
	for _, r := range snap.Repos {
		repo, decErr := daemon.RepoFromDTO(r)
		if decErr != nil {
			return fmt.Errorf("decode daemon repo: %w", decErr)
		}
		repos = append(repos, repo)
	}

	initialTasks := make([]loop.Task, 0, len(snap.Tasks))
	for _, dto := range snap.Tasks {
		tsk, decErr := daemon.TaskFromDTO(dto)
		if decErr != nil {
			return fmt.Errorf("decode daemon task %d: %w", dto.ID, decErr)
		}
		initialTasks = append(initialTasks, tsk)
	}

	initialQuestions := make([]loop.Question, 0, len(snap.Questions))
	for _, dto := range snap.Questions {
		q, decErr := daemon.QuestionFromDTO(dto)
		if decErr != nil {
			return fmt.Errorf("decode daemon question %d: %w", dto.ID, decErr)
		}
		initialQuestions = append(initialQuestions, q)
	}

	var initialPollErr error
	if snap.LastPollErr != "" {
		initialPollErr = store.NewSavedError(snap.LastPollErr)
	}

	loadPRPage := func(gen uint64, page int, prefetch bool) tea.Cmd {
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(ctx, daemonActionTimeout)
			defer cancelRPC()
			data, listErr := client.ListPRPage(rpcCtx, page, pickerPageSize)
			return prPageLoadedMsg{
				gen:      gen,
				page:     page,
				prefetch: prefetch,
				data:     data,
				err:      listErr,
			}
		}
	}

	enqueuePRs := func(prs []trigger.PullRequest, promptIndices []int) tea.Cmd {
		batch := slices.Clone(prs)
		selectedPrompts := slices.Clone(promptIndices)
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(ctx, daemonActionTimeout)
			defer cancelRPC()
			if callErr := client.EnqueueWithPrompts(rpcCtx, batch, selectedPrompts); callErr != nil {
				return daemonActionFailedMsg{action: "enqueue", err: callErr}
			}
			return nil
		}
	}

	killTasks := func(targets []loop.KillTarget) tea.Cmd {
		batch := slices.Clone(targets)
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(ctx, daemonActionTimeout)
			defer cancelRPC()
			if callErr := client.KillTargets(rpcCtx, batch); callErr != nil {
				return daemonActionFailedMsg{action: "kill", err: callErr}
			}
			return nil
		}
	}

	answerQuestion := func(id uint64, ans loop.Answer) tea.Cmd {
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(ctx, daemonActionTimeout)
			defer cancelRPC()
			if callErr := client.AnswerQuestion(rpcCtx, id, ans); callErr != nil {
				return daemonActionFailedMsg{action: "answer", err: callErr}
			}
			return nil
		}
	}

	deleteTasks := func(ids []uint64) tea.Cmd {
		targets := slices.Clone(ids)
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(ctx, daemonActionTimeout)
			defer cancelRPC()
			removed, delErr := client.DeleteTasks(rpcCtx, targets)
			return tasksDeletedMsg{ids: targets, removed: removed, err: delErr}
		}
	}

	stopDaemon := func(killRunning bool) tea.Cmd {
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(context.Background(), daemonActionTimeout)
			defer cancelRPC()
			stopErr := client.Shutdown(rpcCtx, killRunning)
			return daemonStoppedMsg{err: stopErr}
		}
	}

	setNotifications := func(mode notify.Mode) tea.Cmd {
		return func() tea.Msg {
			rpcCtx, cancelRPC := context.WithTimeout(ctx, daemonActionTimeout)
			defer cancelRPC()
			if callErr := client.SetNotifications(rpcCtx, mode); callErr != nil {
				return daemonActionFailedMsg{action: "notifications", err: callErr}
			}
			return nil
		}
	}

	initialNotifMode, parseErr := notify.ParseMode(snap.Notifications)
	if parseErr != nil {
		initialNotifMode = cfg.notifications
	}

	configMismatch := localHash != "" && snap.ConfigHash != "" && localHash != snap.ConfigHash
	m := newModel(modelConfig{
		loadPRPage:           loadPRPage,
		enqueuePRs:           enqueuePRs,
		killTasks:            killTasks,
		answerQuestion:       answerQuestion,
		deleteTasks:          deleteTasks,
		setNotifications:     setNotifications,
		stopDaemon:           stopDaemon,
		initialTasks:         initialTasks,
		initialQuestions:     initialQuestions,
		initialLastPollAt:    snap.LastPollAt,
		initialLastPollErr:   initialPollErr,
		initialNotifications: initialNotifMode,
		daemonInfo: &daemonBannerInfo{
			pid:            snap.PID,
			startedAt:      snap.StartedAt,
			configMismatch: configMismatch,
		},
		prompts:      slices.Clone(snap.Prompts),
		shares:       daemon.SharesFromDTO(snap.Shares),
		repos:        repos,
		maxConcur:    snap.MaxConcurrency,
		taskTimeout:  snap.TaskTimeout,
		pollInterval: snap.PollInterval,
		palette:      cfg.palette,
		clock:        time.Now,
	})

	for _, skipped := range snap.Skipped {
		m.warn(skipped.Model+" is unavailable, so it gets no reviews", store.NewSavedError(skipped.Err))
	}
	if rec := snap.Reconciled; rec.LostRuns > 0 {
		msg := fmt.Sprintf("recovered %d lost run(s) from a crashed daemon", rec.LostRuns)
		if rec.KilledOrphans > 0 {
			msg += fmt.Sprintf(" (terminated %d orphaned subprocess)", rec.KilledOrphans)
		}
		m.warn(msg, nil)
	}
	if startedFresh {
		m.note("●", sky, tint(slate200, fmt.Sprintf("started background daemon (pid %d)", snap.PID)))
	} else {
		uptime := formatTook(time.Since(snap.StartedAt))
		m.note("●", emerald, tint(slate200, fmt.Sprintf("attached to running daemon (pid %d · up %s)", snap.PID, uptime)))
	}
	if n := len(initialTasks); n > 0 {
		noun := "reviews"
		if n == 1 {
			noun = "review"
		}
		m.note("●", emerald, tint(slate200, fmt.Sprintf("loaded %d %s from daemon", n, noun)))
	}
	m.note("●", sky, tint(slate200, "watching ")+m.repoLabel())

	p := tea.NewProgram(
		m,
		tea.WithContext(ctx),
		tea.WithInput(stdin),
		tea.WithOutput(stdout),
		tea.WithEnvironment(env),
	)

	forwardDone := make(chan struct{})
	go func() {
		defer close(forwardDone)
		forwardDaemonEvents(ctx, sub, p)
	}()

	_, runErr := p.Run()
	cancel()
	sub.Close()
	<-forwardDone

	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		return fmt.Errorf("run tui: %w", runErr)
	}
	return nil
}

func forwardDaemonEvents(ctx context.Context, sub *daemon.Subscription, p *tea.Program) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-sub.Events():
			if !open {
				if err := sub.Err(); err != nil && ctx.Err() == nil {
					p.Send(daemonDisconnectedMsg{reason: "", err: err})
				}
				return
			}
			sendDaemonEvent(p, ev)
		}
	}
}

func sendDaemonEvent(p *tea.Program, ev daemon.EventMessage) {
	switch ev.Type {
	case daemon.EventTaskUpdated:
		if ev.Task == nil {
			return
		}
		if tsk, err := daemon.TaskFromDTO(*ev.Task); err == nil {
			p.Send(loop.TaskUpdatedEvent{Task: tsk})
		}
	case daemon.EventTaskSkipped:
		if ev.PR == nil {
			return
		}
		if pr, err := daemon.PRFromDTO(*ev.PR); err == nil {
			p.Send(loop.TaskSkippedEvent{PR: pr})
		}
	case daemon.EventQuestionAsked:
		if ev.Question == nil {
			return
		}
		if q, err := daemon.QuestionFromDTO(*ev.Question); err == nil {
			p.Send(loop.QuestionAskedEvent{Question: q})
		}
	case daemon.EventQuestionResolved:
		p.Send(loop.QuestionResolvedEvent{ID: ev.QuestionID})
	case daemon.EventPollFailed:
		p.Send(loop.PollFailedEvent{Err: store.NewSavedError(ev.PollErr)})
	case daemon.EventPollSucceeded:
		p.Send(loop.PollSucceededEvent{Eligible: ev.Eligible})
	case daemon.EventTasksDeleted:
		p.Send(remoteTasksDeletedMsg{ids: ev.DeletedIDs})
	case daemon.EventHistorySaveFailed:
		p.Send(historySaveFailedMsg{taskID: ev.SaveTaskID, err: store.NewSavedError(ev.SaveErr)})
	case daemon.EventNotificationsChanged:
		if mode, err := notify.ParseMode(ev.Notifications); err == nil {
			p.Send(notificationsChangedMsg{mode: mode})
		}
	case daemon.EventDaemonStopping:
		p.Send(daemonDisconnectedMsg{reason: ev.StopReason, err: nil})
	}
}
