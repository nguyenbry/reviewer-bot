package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	clientDialTimeout = 2 * time.Second
	clientRPCTimeout  = 25 * time.Second
)

var (
	// ErrDaemonError wraps an error string returned by the daemon over RPC.
	ErrDaemonError = errors.New("daemon error")
	// ErrEmptyResponse reports a closed socket before a JSON response arrived.
	ErrEmptyResponse = errors.New("daemon closed connection without replying")
)

// Client speaks the Unix-socket NDJSON protocol to a running daemon Server.
type Client struct {
	socketPath string
}

// NewClient constructs a Client bound to socketPath.
func NewClient(socketPath string) *Client {
	return &Client{socketPath: socketPath}
}

// SocketPath returns the Unix socket path this Client targets.
func (c *Client) SocketPath() string { return c.socketPath }

// Subscription holds a live event stream from a running daemon. Closing it
// cleanly detaches without stopping the daemon or its running reviews.
type Subscription struct {
	Snapshot Snapshot

	conn           net.Conn
	events         chan EventMessage
	mu             sync.Mutex
	err            error
	once           sync.Once
	closedByClient atomic.Bool
}

// Events yields live daemon events until the subscription closes or the daemon
// disconnects.
func (s *Subscription) Events() <-chan EventMessage { return s.events }

// Err returns the disconnect error after Events() closes, or nil when closed
// cleanly by the caller or a graceful daemon_stopping event.
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close detaches from the daemon without interrupting any running reviews.
func (s *Subscription) Close() {
	s.once.Do(func() {
		s.closedByClient.Store(true)
		_ = s.conn.Close()
	})
}

// Status queries a running daemon's live status metadata.
func (c *Client) Status(ctx context.Context) (StatusInfo, error) {
	resp, err := c.call(ctx, Request{
		Type:            reqStatus,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     false,
	})
	if err != nil {
		return StatusInfo{}, err
	}
	if resp.Status == nil {
		return StatusInfo{}, ErrEmptyResponse
	}
	return *resp.Status, nil
}

// Subscribe opens a streaming connection to the daemon, returns the immediate
// full state Snapshot, and starts delivering live EventMessages on Events().
func (c *Client) Subscribe(ctx context.Context, configHash string) (*Subscription, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}

	req := Request{
		Type:            reqSubscribe,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      configHash,
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     false,
	}
	if err := writeClientJSON(conn, req); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("send subscribe request: %w", err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(clientRPCTimeout))
	scanner := newLineScanner(conn)
	if !scanner.Scan() {
		scanErr := scanner.Err()
		_ = conn.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("read subscribe snapshot: %w", scanErr)
		}
		return nil, ErrEmptyResponse
	}
	var resp Response
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("decode subscribe snapshot: %w", err)
	}
	if !resp.OK {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: %s", ErrDaemonError, resp.Error)
	}
	if resp.Snapshot == nil {
		_ = conn.Close()
		return nil, ErrEmptyResponse
	}
	_ = conn.SetReadDeadline(time.Time{})

	sub := &Subscription{
		Snapshot:       *resp.Snapshot,
		conn:           conn,
		events:         make(chan EventMessage, subQueueBuffer),
		mu:             sync.Mutex{},
		err:            nil,
		once:           sync.Once{},
		closedByClient: atomic.Bool{},
	}

	go func() {
		defer close(sub.events)
		defer func() { _ = conn.Close() }()
		var lastType string
		for scanner.Scan() {
			var ev EventMessage
			if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
				sub.setErr(fmt.Errorf("decode daemon event: %w", err))
				return
			}
			lastType = ev.Type
			sub.events <- ev
		}
		if sub.closedByClient.Load() {
			return
		}
		if err := scanner.Err(); err != nil && !errors.Is(err, net.ErrClosed) {
			sub.setErr(err)
			return
		}
		if lastType != EventDaemonStopping {
			sub.setErr(io.EOF)
		}
	}()

	return sub, nil
}

func (s *Subscription) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

// ListPRPage fetches a page of pull requests through the daemon's GitHub poller.
func (c *Client) ListPRPage(ctx context.Context, page, pageSize int) (trigger.Page, error) {
	resp, err := c.call(ctx, Request{
		Type:            reqListPRPage,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            page,
		PageSize:        pageSize,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     false,
	})
	if err != nil {
		return trigger.Page{}, err
	}
	if resp.Page == nil {
		return trigger.Page{}, ErrEmptyResponse
	}
	return PageFromDTO(*resp.Page)
}

// Enqueue submits pull requests to the daemon's FIFO review queue using all
// configured prompts.
func (c *Client) Enqueue(ctx context.Context, prs []trigger.PullRequest) error {
	return c.EnqueueWithPrompts(ctx, prs, nil)
}

// EnqueueWithPrompts submits pull requests to the daemon's FIFO review queue
// using only the configured prompts at promptIndices (empty means all prompts).
func (c *Client) EnqueueWithPrompts(ctx context.Context, prs []trigger.PullRequest, promptIndices []int) error {
	dtos := make([]PullRequestDTO, 0, len(prs))
	for _, pr := range prs {
		dtos = append(dtos, PRToDTO(pr))
	}
	_, err := c.call(ctx, Request{
		Type:            reqEnqueue,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             dtos,
		PromptIndices:   promptIndices,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     false,
	})
	return err
}

// KillTasks terminates all running runs of the selected task IDs on the daemon.
func (c *Client) KillTasks(ctx context.Context, ids []uint64) error {
	targets := make([]loop.KillTarget, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, loop.KillTask(id))
	}
	return c.KillTargets(ctx, targets)
}

// KillTargets terminates either whole running tasks (RunIndex < 0) or
// individual running prompt runs (RunIndex >= 0) on the daemon.
func (c *Client) KillTargets(ctx context.Context, targets []loop.KillTarget) error {
	dtos := make([]KillTargetDTO, 0, len(targets))
	for _, t := range targets {
		dtos = append(dtos, KillTargetDTO{
			TaskID:   t.TaskID,
			RunIndex: t.RunIndex,
		})
	}
	_, err := c.call(ctx, Request{
		Type:            reqKillTasks,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     dtos,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     false,
	})
	return err
}

// AnswerQuestion delivers the user's answer to a pending bot question.
func (c *Client) AnswerQuestion(ctx context.Context, id uint64, ans loop.Answer) error {
	dto := AnswerDTO{
		OptionID: ans.OptionID,
		Text:     ans.Text,
	}
	_, err := c.call(ctx, Request{
		Type:            reqAnswerQuestion,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      id,
		Answer:          &dto,
		Notifications:   "",
		KillRunning:     false,
	})
	return err
}

// DeleteTasks wipes saved review rows from Postgres and active daemon state.
func (c *Client) DeleteTasks(ctx context.Context, ids []uint64) (int64, error) {
	resp, err := c.call(ctx, Request{
		Type:            reqDeleteTasks,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         ids,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     false,
	})
	if err != nil {
		return 0, err
	}
	return resp.Removed, nil
}

// SetNotifications updates the running daemon's live notification mode
// (on, silent, or off) and broadcasts the change to all attached TUIs.
func (c *Client) SetNotifications(ctx context.Context, mode notify.Mode) error {
	_, err := c.call(ctx, Request{
		Type:            reqSetNotifications,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   mode.String(),
		KillRunning:     false,
	})
	return err
}

// Shutdown asks the daemon to stop cleanly (optionally killing all running
// review subprocess trees first) and waits for confirmation.
func (c *Client) Shutdown(ctx context.Context, killRunning bool) error {
	_, err := c.call(ctx, Request{
		Type:            reqShutdown,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      "",
		Page:            0,
		PageSize:        0,
		PRs:             nil,
		PromptIndices:   nil,
		TaskIDs:         nil,
		KillTargets:     nil,
		QuestionID:      0,
		Answer:          nil,
		Notifications:   "",
		KillRunning:     killRunning,
	})
	return err
}

func (c *Client) call(ctx context.Context, req Request) (Response, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return Response{}, err
	}
	defer func() { _ = conn.Close() }()

	deadline := time.Now().Add(clientRPCTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	if err := writeClientJSON(conn, req); err != nil {
		return Response{}, fmt.Errorf("send daemon request %s: %w", req.Type, err)
	}

	scanner := newLineScanner(conn)
	if !scanner.Scan() {
		if scanErr := scanner.Err(); scanErr != nil {
			return Response{}, fmt.Errorf("read daemon response %s: %w", req.Type, scanErr)
		}
		return Response{}, ErrEmptyResponse
	}
	var resp Response
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return Response{}, fmt.Errorf("decode daemon response %s: %w", req.Type, err)
	}
	if !resp.OK {
		return Response{}, fmt.Errorf("%w: %s", ErrDaemonError, resp.Error)
	}
	return resp, nil
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, clientDialTimeout)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(dialCtx, "unix", c.socketPath)
	if err != nil {
		return nil, fmt.Errorf("dial daemon %s: %w", c.socketPath, err)
	}
	return conn, nil
}

func writeClientJSON(conn net.Conn, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	raw = append(raw, '\n')
	_, err = conn.Write(raw)
	if err != nil {
		return fmt.Errorf("write request: %w", err)
	}
	return nil
}
