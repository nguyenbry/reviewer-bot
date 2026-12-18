package daemon

import (
	"errors"
	"fmt"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	soundQuestion = "Ping"
	soundSuccess  = "Glass"
	soundFailure  = "Basso"
)

func (s *Server) notifyReconciled() {
	rec := s.cfg.Reconciled
	if s.cfg.Notifier == nil || rec.LostRuns == 0 {
		return
	}
	sub := fmt.Sprintf("%d interrupted run(s) marked lost", rec.LostRuns)
	body := "Daemon restarted after an unexpected exit"
	if rec.KilledOrphans > 0 {
		body = fmt.Sprintf("%s (terminated %d orphaned subprocess)", body, rec.KilledOrphans)
	}
	s.cfg.Notifier.Notify(notify.Message{
		Title:    "reviewer-bot · Recovered Lost Runs",
		Subtitle: sub,
		Body:     body,
		Sound:    soundFailure,
	})
}

func (s *Server) notifyQuestion(q loop.Question) {
	if s.cfg.Notifier == nil {
		return
	}
	sub := s.formatPRRef(q.PR()) + " · " + q.Model()
	if q.PromptName() != "" {
		sub += " (" + q.PromptName() + ")"
	}
	body := q.Title()
	if body == "" {
		body = q.Body()
	}
	body += " — open reviewer-bot and press i to answer"
	s.cfg.Notifier.Notify(notify.Message{
		Title:    "reviewer-bot · Needs Input",
		Subtitle: sub,
		Body:     body,
		Sound:    soundQuestion,
	})
}

func (s *Server) notifyTaskFinished(before loop.Task, existed bool, after loop.Task) {
	if s.cfg.Notifier == nil {
		return
	}
	if existed && (before.Status() == loop.StatusSuccess || before.Status() == loop.StatusError) {
		return
	}
	switch after.Status() {
	case loop.StatusPending, loop.StatusRunning:
		return
	case loop.StatusSuccess:
		s.notifyTaskSuccess(after)
	case loop.StatusError:
		s.notifyTaskFailure(after)
	}
}

func (s *Server) notifyTaskSuccess(t loop.Task) {
	runs := t.Runs()
	took := formatDurationCompact(t.Duration(time.Now()))
	body := "✓ Review finished · " + took
	switch len(runs) {
	case 1:
		r := runs[0]
		body = fmt.Sprintf("✓ %s (%s) · %s", r.Prompt().Name(), r.Model(), took)
	default:
		if len(runs) > 1 {
			body = fmt.Sprintf("✓ %d prompts finished · %s", len(runs), took)
		}
	}
	s.cfg.Notifier.Notify(notify.Message{
		Title:    "reviewer-bot · Review Complete",
		Subtitle: s.formatPRSubtitle(t.PR()),
		Body:     body,
		Sound:    soundSuccess,
	})
}

func (s *Server) notifyTaskFailure(t loop.Task) {
	// Skip notifying when every failed run was explicitly killed by the user.
	var firstErr error
	var failedPrompt string
	for _, r := range t.Runs() {
		if r.Err() == nil || errors.Is(r.Err(), loop.ErrKilled) {
			continue
		}
		firstErr = r.Err()
		failedPrompt = r.Prompt().Name()
		break
	}
	if firstErr == nil {
		return
	}
	body := notify.TrimError(firstErr.Error())
	if failedPrompt != "" {
		body = failedPrompt + ": " + body
	}
	s.cfg.Notifier.Notify(notify.Message{
		Title:    "reviewer-bot · Review Failed",
		Subtitle: s.formatPRSubtitle(t.PR()),
		Body:     body,
		Sound:    soundFailure,
	})
}

func (s *Server) notifyPollOutage(errText string) {
	if s.cfg.Notifier == nil || errText == "" {
		return
	}
	s.cfg.Notifier.Notify(notify.Message{
		Title:    "reviewer-bot · GitHub Poll Failed",
		Subtitle: "Still listening",
		Body:     notify.TrimError(errText),
		Sound:    "",
	})
}

func (s *Server) formatPRRef(pr trigger.PullRequest) string {
	if len(s.cfg.Repos) == 1 {
		return fmt.Sprintf("PR #%d", pr.Number())
	}
	return pr.String()
}

func (s *Server) formatPRSubtitle(pr trigger.PullRequest) string {
	ref := s.formatPRRef(pr)
	if title := pr.Title(); title != "" {
		return ref + " · " + title
	}
	return ref
}

func formatDurationCompact(d time.Duration) string {
	d = max(0, d).Truncate(time.Second)
	const (
		secsPerMin = 60
		minsPerHr  = 60
	)
	totalSecs := int(d.Seconds())
	h := totalSecs / (secsPerMin * minsPerHr)
	m := (totalSecs / secsPerMin) % minsPerHr
	sec := totalSecs % secsPerMin
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, sec)
	default:
		return fmt.Sprintf("%ds", sec)
	}
}
