package daemon

import (
	"errors"
	"fmt"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

// ProtocolVersion is checked during client/daemon handshakes to detect
// incompatible binary upgrades cleanly.
const ProtocolVersion = 1

const (
	reqSubscribe        = "subscribe"
	reqStatus           = "status"
	reqListPRPage       = "list_pr_page"
	reqEnqueue          = "enqueue"
	reqKillTasks        = "kill_tasks"
	reqAnswerQuestion   = "answer_question"
	reqDeleteTasks      = "delete_tasks"
	reqSetNotifications = "set_notifications"
	reqShutdown         = "shutdown"

	EventTaskUpdated          = "task_updated"
	EventTaskSkipped          = "task_skipped"
	EventQuestionAsked        = "question_asked"
	EventQuestionResolved     = "question_resolved"
	EventPollFailed           = "poll_failed"
	EventPollSucceeded        = "poll_succeeded"
	EventTasksDeleted         = "tasks_deleted"
	EventHistorySaveFailed    = "history_save_failed"
	EventNotificationsChanged = "notifications_changed"
	EventDaemonStopping       = "daemon_stopping"
)

// KillTargetDTO serializes loop.KillTarget over the daemon socket.
type KillTargetDTO struct {
	TaskID   uint64 `json:"task_id"`
	RunIndex int    `json:"run_index"`
}

// Request is one newline-delimited JSON RPC sent from a TUI/CLI client to the
// daemon over its Unix domain socket.
type Request struct {
	Type            string           `json:"type"`
	ProtocolVersion int              `json:"protocol_version"`
	ConfigHash      string           `json:"config_hash,omitempty"`
	Page            int              `json:"page,omitempty"`
	PageSize        int              `json:"page_size,omitempty"`
	PRs             []PullRequestDTO `json:"prs,omitempty"`
	PromptIndices   []int            `json:"prompt_indices,omitempty"`
	TaskIDs         []uint64         `json:"task_ids,omitempty"`
	KillTargets     []KillTargetDTO  `json:"kill_targets,omitempty"`
	QuestionID      uint64           `json:"question_id,omitempty"`
	Answer          *AnswerDTO       `json:"answer,omitempty"`
	Notifications   string           `json:"notifications,omitempty"`
	KillRunning     bool             `json:"kill_running,omitempty"`
}

// Response is the daemon's JSON reply to a Request.
type Response struct {
	OK              bool        `json:"ok"`
	Error           string      `json:"error,omitempty"`
	ProtocolVersion int         `json:"protocol_version"`
	Snapshot        *Snapshot   `json:"snapshot,omitempty"`
	Status          *StatusInfo `json:"status,omitempty"`
	Page            *PageDTO    `json:"page,omitempty"`
	Removed         int64       `json:"removed,omitempty"`
}

// Snapshot is the complete state sent immediately when a TUI subscribes to a
// running daemon so reattaching renders live progress, questions, and history
// with zero loss.
type Snapshot struct {
	DaemonID        string             `json:"daemon_id"`
	PID             int                `json:"pid"`
	StartedAt       time.Time          `json:"started_at"`
	ProtocolVersion int                `json:"protocol_version"`
	ConfigHash      string             `json:"config_hash"`
	WorkDir         string             `json:"work_dir"`
	Repos           []RepoDTO          `json:"repos"`
	Prompts         []string           `json:"prompts,omitempty"`
	Shares          []ShareDTO         `json:"shares"`
	MaxConcurrency  int                `json:"max_concurrency"`
	TaskTimeout     time.Duration      `json:"task_timeout"`
	PollInterval    time.Duration      `json:"poll_interval"`
	Skipped         []SkippedCLIDTO    `json:"skipped,omitempty"`
	Tasks           []TaskDTO          `json:"tasks,omitempty"`
	Questions       []QuestionDTO      `json:"questions,omitempty"`
	LastPollAt      time.Time          `json:"last_poll_at"`
	LastPollErr     string             `json:"last_poll_err,omitempty"`
	Notifications   string             `json:"notifications,omitempty"`
	Reconciled      ReconcileReportDTO `json:"reconciled"`
}

// StatusInfo summarizes a live daemon for CLI --status checks and discovery.
type StatusInfo struct {
	DaemonID        string    `json:"daemon_id"`
	PID             int       `json:"pid"`
	StartedAt       time.Time `json:"started_at"`
	ProtocolVersion int       `json:"protocol_version"`
	SocketPath      string    `json:"socket_path"`
	ConfigHash      string    `json:"config_hash"`
	WorkDir         string    `json:"work_dir"`
	Repos           []string  `json:"repos"`
	Running         int       `json:"running"`
	Queued          int       `json:"queued"`
	Waiting         int       `json:"waiting"`
	Finished        int       `json:"finished"`
	Failed          int       `json:"failed"`
}

// EventMessage is one live event pushed from the daemon to subscribed TUIs.
type EventMessage struct {
	Type          string          `json:"type"`
	Task          *TaskDTO        `json:"task,omitempty"`
	PR            *PullRequestDTO `json:"pr,omitempty"`
	Question      *QuestionDTO    `json:"question,omitempty"`
	QuestionID    uint64          `json:"question_id,omitempty"`
	PollErr       string          `json:"poll_err,omitempty"`
	PollAt        time.Time       `json:"poll_at"`
	Eligible      int             `json:"eligible,omitempty"`
	DeletedIDs    []uint64        `json:"deleted_ids,omitempty"`
	SaveTaskID    uint64          `json:"save_task_id,omitempty"`
	SaveErr       string          `json:"save_err,omitempty"`
	Notifications string          `json:"notifications,omitempty"`
	StopReason    string          `json:"stop_reason,omitempty"`
}

// RepoDTO serializes trigger.Repo.
type RepoDTO struct {
	ID      int64  `json:"id"`
	Owner   string `json:"owner"`
	Name    string `json:"name"`
	HTMLURL string `json:"html_url"`
}

// PullRequestDTO serializes trigger.PullRequest.
type PullRequestDTO struct {
	Repo   RepoDTO `json:"repo"`
	Number int     `json:"number"`
	Title  string  `json:"title"`
	Author string  `json:"author"`
}

// SummaryDTO serializes trigger.Summary.
type SummaryDTO struct {
	PR        PullRequestDTO  `json:"pr"`
	State     trigger.PRState `json:"state"`
	Draft     bool            `json:"draft"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// PageDTO serializes trigger.Page.
type PageDTO struct {
	Items    []SummaryDTO `json:"items"`
	NextPage int          `json:"next_page"`
	HasMore  bool         `json:"has_more"`
}

// RunDTO serializes loop.Run including live ephemeral trailing output lines.
type RunDTO struct {
	PromptPath string    `json:"prompt_path"`
	Model      string    `json:"model"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Output     []string  `json:"output,omitempty"`
	Printed    int       `json:"printed"`
	Error      string    `json:"error,omitempty"`
	Lost       bool      `json:"lost,omitempty"`
}

// TaskDTO serializes loop.Task.
type TaskDTO struct {
	ID         uint64         `json:"id"`
	PR         PullRequestDTO `json:"pr"`
	EnqueuedAt time.Time      `json:"enqueued_at"`
	Runs       []RunDTO       `json:"runs"`
}

// OptionDTO serializes loop.Option.
type OptionDTO struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionDTO serializes loop.Question.
type QuestionDTO struct {
	ID            uint64               `json:"id"`
	TaskID        uint64               `json:"task_id"`
	RunIndex      int                  `json:"run_index"`
	PR            PullRequestDTO       `json:"pr"`
	Model         string               `json:"model"`
	PromptName    string               `json:"prompt_name"`
	Kind          loop.InteractionKind `json:"kind"`
	Title         string               `json:"title"`
	Body          string               `json:"body"`
	Options       []OptionDTO          `json:"options,omitempty"`
	AllowFreeText bool                 `json:"allow_free_text"`
	AskedAt       time.Time            `json:"asked_at"`
}

// AnswerDTO serializes loop.Answer.
type AnswerDTO struct {
	OptionID string `json:"option_id,omitempty"`
	Text     string `json:"text,omitempty"`
}

// ShareDTO serializes loop.Share.
type ShareDTO struct {
	Model  string `json:"model"`
	Weight int    `json:"weight"`
	Total  int    `json:"total"`
}

// SkippedCLIDTO describes an unavailable model CLI reported at daemon startup.
type SkippedCLIDTO struct {
	Model string `json:"model"`
	Err   string `json:"err"`
}

// ReconcileReportDTO serializes store.ReconcileReport.
type ReconcileReportDTO struct {
	LostRuns      int      `json:"lost_runs"`
	LostQueued    int      `json:"lost_queued"`
	KilledOrphans int      `json:"killed_orphans"`
	TaskIDs       []uint64 `json:"task_ids,omitempty"`
}

// RepoToDTO converts a trigger.Repo to its wire representation.
func RepoToDTO(r trigger.Repo) RepoDTO {
	return RepoDTO{
		ID:      r.ID(),
		Owner:   r.Owner(),
		Name:    r.Name(),
		HTMLURL: r.URL(),
	}
}

// RepoFromDTO validates and reconstructs a trigger.Repo.
func RepoFromDTO(d RepoDTO) (trigger.Repo, error) {
	repo, err := trigger.NewRepo(d.ID, d.Owner, d.Name, d.HTMLURL)
	if err != nil {
		return trigger.Repo{}, fmt.Errorf("decode repo: %w", err)
	}
	return repo, nil
}

// PRToDTO converts a trigger.PullRequest to its wire representation.
func PRToDTO(pr trigger.PullRequest) PullRequestDTO {
	return PullRequestDTO{
		Repo:   RepoToDTO(pr.Repo()),
		Number: pr.Number(),
		Title:  pr.Title(),
		Author: pr.Author(),
	}
}

// PRFromDTO validates and reconstructs a trigger.PullRequest.
func PRFromDTO(d PullRequestDTO) (trigger.PullRequest, error) {
	repo, err := RepoFromDTO(d.Repo)
	if err != nil {
		return trigger.PullRequest{}, err
	}
	pr, err := trigger.NewPullRequest(repo, d.Number)
	if err != nil {
		return trigger.PullRequest{}, fmt.Errorf("decode pull request: %w", err)
	}
	return pr.WithTitle(d.Title).WithAuthor(d.Author), nil
}

// PageToDTO converts a trigger.Page to its wire representation.
func PageToDTO(p trigger.Page) PageDTO {
	raw := p.Items()
	items := make([]SummaryDTO, 0, len(raw))
	for _, s := range raw {
		items = append(items, SummaryDTO{
			PR:        PRToDTO(s.PullRequest),
			State:     s.State(),
			Draft:     s.Draft(),
			UpdatedAt: s.UpdatedAt(),
		})
	}
	return PageDTO{
		Items:    items,
		NextPage: p.NextPage(),
		HasMore:  p.HasMore(),
	}
}

// PageFromDTO validates and reconstructs a trigger.Page.
func PageFromDTO(d PageDTO) (trigger.Page, error) {
	items := make([]trigger.Summary, 0, len(d.Items))
	for _, item := range d.Items {
		pr, err := PRFromDTO(item.PR)
		if err != nil {
			return trigger.Page{}, err
		}
		items = append(items, trigger.NewSummaryWithState(pr, item.State, item.Draft, item.UpdatedAt))
	}
	return trigger.NewPage(items, d.NextPage, d.HasMore), nil
}

// TaskToDTO converts a loop.Task (including live trailing output) to its wire
// representation.
func TaskToDTO(t loop.Task) TaskDTO {
	rawRuns := t.Runs()
	runs := make([]RunDTO, 0, len(rawRuns))
	for _, r := range rawRuns {
		errMsg := ""
		lost := false
		if r.Err() != nil {
			errMsg = r.Err().Error()
			lost = errors.Is(r.Err(), store.ErrLostRun)
		}
		runs = append(runs, RunDTO{
			PromptPath: r.Prompt().String(),
			Model:      r.Model(),
			StartedAt:  r.StartedAt(),
			FinishedAt: r.FinishedAt(),
			Output:     r.Output(),
			Printed:    r.Printed(),
			Error:      errMsg,
			Lost:       lost,
		})
	}
	return TaskDTO{
		ID:         t.ID(),
		PR:         PRToDTO(t.PR()),
		EnqueuedAt: t.EnqueuedAt(),
		Runs:       runs,
	}
}

// TaskFromDTO reconstructs a loop.Task from its wire representation.
func TaskFromDTO(d TaskDTO) (loop.Task, error) {
	pr, err := PRFromDTO(d.PR)
	if err != nil {
		return loop.Task{}, err
	}
	runs := make([]loop.Run, 0, len(d.Runs))
	for _, r := range d.Runs {
		var runErr error
		if r.Error != "" {
			if r.Lost {
				runErr = store.NewLostError(r.Error)
			} else {
				runErr = store.NewSavedError(r.Error)
			}
		}
		runs = append(runs, loop.RestoreRunWithOutput(
			prompt.Saved(r.PromptPath),
			r.Model,
			r.StartedAt,
			r.FinishedAt,
			r.Output,
			r.Printed,
			runErr,
		))
	}
	return loop.RestoreTask(d.ID, pr, d.EnqueuedAt, runs), nil
}

// QuestionToDTO converts a loop.Question to its wire representation.
func QuestionToDTO(q loop.Question) QuestionDTO {
	rawOpts := q.Options()
	opts := make([]OptionDTO, 0, len(rawOpts))
	for _, opt := range rawOpts {
		opts = append(opts, OptionDTO{
			ID:          opt.ID,
			Label:       opt.Label,
			Description: opt.Description,
		})
	}
	return QuestionDTO{
		ID:            q.ID(),
		TaskID:        q.TaskID(),
		RunIndex:      q.RunIndex(),
		PR:            PRToDTO(q.PR()),
		Model:         q.Model(),
		PromptName:    q.PromptName(),
		Kind:          q.Kind(),
		Title:         q.Title(),
		Body:          q.Body(),
		Options:       opts,
		AllowFreeText: q.AllowFreeText(),
		AskedAt:       q.AskedAt(),
	}
}

// QuestionFromDTO reconstructs a loop.Question from its wire representation.
func QuestionFromDTO(d QuestionDTO) (loop.Question, error) {
	pr, err := PRFromDTO(d.PR)
	if err != nil {
		return loop.Question{}, err
	}
	opts := make([]loop.Option, 0, len(d.Options))
	for _, opt := range d.Options {
		opts = append(opts, loop.Option{
			ID:          opt.ID,
			Label:       opt.Label,
			Description: opt.Description,
		})
	}
	return loop.NewQuestion(
		d.ID,
		d.TaskID,
		d.RunIndex,
		pr,
		d.Model,
		d.PromptName,
		loop.PromptRequest{
			Kind:          d.Kind,
			Title:         d.Title,
			Body:          d.Body,
			Options:       opts,
			AllowFreeText: d.AllowFreeText,
		},
		d.AskedAt,
	), nil
}

// SharesToDTO converts loop.Shares to wire form.
func SharesToDTO(shares []loop.Share) []ShareDTO {
	out := make([]ShareDTO, 0, len(shares))
	for _, s := range shares {
		out = append(out, ShareDTO{
			Model:  s.Model,
			Weight: s.Weight,
			Total:  s.Total,
		})
	}
	return out
}

// SharesFromDTO converts wire shares back to []loop.Share.
func SharesFromDTO(shares []ShareDTO) []loop.Share {
	out := make([]loop.Share, 0, len(shares))
	for _, s := range shares {
		out = append(out, loop.Share{
			Model:  s.Model,
			Weight: s.Weight,
			Total:  s.Total,
		})
	}
	return out
}

// ReconcileToDTO converts store.ReconcileReport to wire form.
func ReconcileToDTO(r store.ReconcileReport) ReconcileReportDTO {
	return ReconcileReportDTO{
		LostRuns:      r.LostRuns,
		LostQueued:    r.LostQueued,
		KilledOrphans: r.KilledOrphans,
		TaskIDs:       r.TaskIDs,
	}
}
