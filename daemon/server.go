package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/log/v2"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/notify"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/store"
	"github.com/nguyenbry/reviewer-bot/task"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	dbOpTimeout          = 10 * time.Second
	dbRetryAttempts      = 3
	dbRetryInitialDelay  = 150 * time.Millisecond
	saveQueueBuffer      = 128
	subQueueBuffer       = 256
	heartbeatInterval    = 10 * time.Second
	staleDialTimeout     = 300 * time.Millisecond
	rpcReadTimeout       = 30 * time.Second
	rpcWriteTimeout      = 10 * time.Second
	shutdownGraceTimeout = 15 * time.Second
	socketPerm           = 0o600
	scannerInitBufBytes  = 64 * 1024
	scannerMaxBufBytes   = 16 * 1024 * 1024
)

var (
	// ErrDaemonAlreadyRunning reports another live daemon already owns the socket
	// or PostgreSQL advisory lock.
	ErrDaemonAlreadyRunning = errors.New("daemon is already running")
	// ErrIncompatibleProtocol reports a wire protocol mismatch between client and daemon.
	ErrIncompatibleProtocol = errors.New("incompatible daemon protocol version")
	// ErrUnknownRequest reports an unrecognized RPC request type.
	ErrUnknownRequest = errors.New("unknown request type")
	// ErrListerUnavailable reports a list_pr_page call when no PR lister is configured.
	ErrListerUnavailable = errors.New("pull request lister is not available")
	// ErrInvalidPromptIndex reports an out-of-range prompt selection index.
	ErrInvalidPromptIndex = errors.New("invalid prompt index")
)

// HistoryStore is the subset of *store.Store required by the daemon server.
type HistoryStore interface {
	AcquireDaemonLock(ctx context.Context, key int64) (release func(), acquired bool, err error)
	RegisterDaemon(ctx context.Context, d store.DaemonInstance) error
	HeartbeatDaemon(ctx context.Context, daemonID string, at time.Time) error
	StopDaemon(ctx context.Context, daemonID string, at time.Time) error
	SaveTaskForDaemon(ctx context.Context, daemonID string, t loop.Task) error
	RecordRunProcess(ctx context.Context, taskID uint64, runIndex int, daemonID string, info loop.ProcessInfo) error
	DeleteTasks(ctx context.Context, ids []uint64) (int64, error)
}

// PRLister fetches paginated pull request lists for the TUI picker.
type PRLister interface {
	ListPage(ctx context.Context, page, pageSize int) (trigger.Page, error)
}

// ServerConfig wires all backend dependencies into a daemon Server.
type ServerConfig struct {
	DaemonID        string
	SocketPath      string
	ConfigHash      string
	WorkDir         string
	AdvisoryLockKey int64
	LockHeld        bool
	Repos           []trigger.Repo
	Shares          []loop.Share
	MaxConcurrency  int
	TaskTimeout     time.Duration
	PollInterval    time.Duration
	Skipped         []SkippedCLIDTO
	Source          loop.Source
	Lister          PRLister
	Router          loop.Router
	Prompts         []prompt.File
	Store           HistoryStore
	InitialTasks    []loop.Task
	InitialNextID   uint64
	Reconciled      store.ReconcileReport
	Notifier        *notify.Dispatcher
	Logger          *log.Logger
}

type persistOp struct {
	save       *loop.Task
	procTaskID uint64
	procRunIdx int
	procInfo   *loop.ProcessInfo
	delIDs     []uint64
	delRes     chan deleteResult
}

type deleteResult struct {
	removed int64
	err     error
}

type shutdownSignal struct {
	killRunning bool
	reason      string
}

// Server hosts the long-lived reviewer-bot backend and serves TUI/CLI clients
// over a local Unix domain socket.
type Server struct {
	cfg        ServerConfig
	startedAt  time.Time
	runnerLoop *loop.Loop

	mu          sync.Mutex
	tasks       []loop.Task
	taskIndex   map[uint64]int
	questions   []loop.Question
	lastPollAt  time.Time
	lastPollErr string
	subscribers map[uint64]chan EventMessage
	nextSubID   uint64
	stopping    bool

	opCh             chan persistOp
	shutdownCh       chan shutdownSignal
	shutdownOnce     sync.Once
	shutdownComplete chan struct{}
	closed           atomic.Bool
}

// NewServer validates cfg and initializes a Server ready to Run.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.DaemonID == "" {
		cfg.DaemonID = NewDaemonID()
	}
	if cfg.WorkDir == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.WorkDir = wd
		}
	}

	tasks := slices.Clone(cfg.InitialTasks)
	taskIndex := make(map[uint64]int, len(tasks))
	for i, t := range tasks {
		taskIndex[t.ID()] = i
	}

	s := &Server{
		cfg:              cfg,
		startedAt:        time.Now().UTC(),
		runnerLoop:       nil,
		mu:               sync.Mutex{},
		tasks:            tasks,
		taskIndex:        taskIndex,
		questions:        nil,
		lastPollAt:       time.Time{},
		lastPollErr:      "",
		subscribers:      make(map[uint64]chan EventMessage),
		nextSubID:        0,
		stopping:         false,
		opCh:             nil,
		shutdownCh:       make(chan shutdownSignal, 1),
		shutdownOnce:     sync.Once{},
		shutdownComplete: make(chan struct{}),
		closed:           atomic.Bool{},
	}

	if cfg.Store != nil {
		s.opCh = make(chan persistOp, saveQueueBuffer)
	}

	rl, err := loop.NewWithRouter(cfg.Source, cfg.Router, loop.Config{
		Prompts:        cfg.Prompts,
		PollInterval:   cfg.PollInterval,
		MaxConcurrency: cfg.MaxConcurrency,
		TaskTimeout:    cfg.TaskTimeout,
		InitialNextID:  cfg.InitialNextID,
		OnEvent:        s.handleLoopEvent,
	})
	if err != nil {
		return nil, fmt.Errorf("create daemon loop: %w", err)
	}
	s.runnerLoop = rl
	return s, nil
}

// Run starts the Unix socket server, Postgres heartbeat & persistence worker,
// and review loop, blocking until ctx is canceled or a Shutdown RPC completes.
func (s *Server) Run(ctx context.Context) error {
	var releaseLock func()
	if s.cfg.Store != nil && !s.cfg.LockHeld {
		rel, acquired, err := s.cfg.Store.AcquireDaemonLock(ctx, s.cfg.AdvisoryLockKey)
		if err != nil {
			return fmt.Errorf("acquire daemon db lock: %w", err)
		}
		if !acquired {
			return ErrDaemonAlreadyRunning
		}
		releaseLock = rel
		defer releaseLock()
	}

	ln, err := s.listenSocket()
	if err != nil {
		return err
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(s.cfg.SocketPath)
	}()

	if s.cfg.Store != nil {
		pid := os.Getpid()
		regErr := s.cfg.Store.RegisterDaemon(ctx, store.DaemonInstance{
			DaemonID:      s.cfg.DaemonID,
			PID:           pid,
			ProcStartTime: task.ProcessStartTime(pid),
			SocketPath:    s.cfg.SocketPath,
			ConfigHash:    s.cfg.ConfigHash,
			WorkDir:       s.cfg.WorkDir,
			StartedAt:     s.startedAt,
			HeartbeatAt:   s.startedAt,
		})
		if regErr != nil {
			return fmt.Errorf("register daemon instance: %w", regErr)
		}
	}

	var (
		stopOps chan struct{}
		opsDone chan struct{}
	)
	if s.opCh != nil {
		stopOps = make(chan struct{})
		opsDone = make(chan struct{})
		go s.persistWorker(stopOps, opsDone)
	}

	hbCtx, cancelHB := context.WithCancel(context.Background())
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		s.heartbeatLoop(hbCtx)
	}()

	loopCtx, cancelLoop := context.WithCancelCause(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = s.runnerLoop.Run(loopCtx)
	}()

	var connWG sync.WaitGroup
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		s.acceptLoop(ln, &connWG)
	}()

	s.logInfo("daemon listening", "daemon_id", s.cfg.DaemonID, "pid", os.Getpid(), "socket", s.cfg.SocketPath)
	s.notifyReconciled()

	var sig shutdownSignal
	select {
	case <-ctx.Done():
		sig = shutdownSignal{killRunning: true, reason: "daemon received termination signal"}
	case sig = <-s.shutdownCh:
	}

	s.logInfo("daemon shutting down", "reason", sig.reason, "kill_running", sig.killRunning)
	s.broadcastStopping(sig.reason)

	if sig.killRunning {
		cancelLoop(loop.ErrKilled)
	} else {
		cancelLoop(context.Canceled)
	}
	<-loopDone

	cancelHB()
	<-hbDone

	if stopOps != nil {
		close(stopOps)
		<-opsDone
	}

	if s.cfg.Store != nil {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), dbOpTimeout)
		_ = s.cfg.Store.StopDaemon(stopCtx, s.cfg.DaemonID, time.Now().UTC())
		cancelStop()
	}

	// Signal any waiting Shutdown RPC so it can return OK before the listener closes.
	close(s.shutdownComplete)
	s.closed.Store(true)
	_ = ln.Close()
	<-acceptDone
	connWG.Wait()
	return nil
}

func (s *Server) listenSocket() (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(s.cfg.SocketPath), stateDirPerm); err != nil {
		return nil, fmt.Errorf("create socket directory: %w", err)
	}
	if _, err := os.Stat(s.cfg.SocketPath); err == nil {
		conn, dialErr := net.DialTimeout("unix", s.cfg.SocketPath, staleDialTimeout)
		if dialErr == nil {
			_ = conn.Close()
			return nil, ErrDaemonAlreadyRunning
		}
		if rmErr := os.Remove(s.cfg.SocketPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, fmt.Errorf("remove stale socket %s: %w", s.cfg.SocketPath, rmErr)
		}
	}

	ln, err := net.Listen("unix", s.cfg.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix socket %s: %w", s.cfg.SocketPath, err)
	}
	if err := os.Chmod(s.cfg.SocketPath, socketPerm); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.cfg.SocketPath)
		return nil, fmt.Errorf("chmod unix socket %s: %w", s.cfg.SocketPath, err)
	}
	return ln, nil
}

func (s *Server) acceptLoop(ln net.Listener, wg *sync.WaitGroup) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.closed.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		wg.Go(func() {
			s.serveConn(conn)
		})
	}
}

func (s *Server) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetReadDeadline(time.Now().Add(rpcReadTimeout))
	scanner := newLineScanner(conn)
	if !scanner.Scan() {
		return
	}
	var req Request
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		s.writeResponse(conn, Response{
			OK:              false,
			Error:           fmt.Sprintf("invalid json request: %v", err),
			ProtocolVersion: ProtocolVersion,
			Snapshot:        nil,
			Status:          nil,
			Page:            nil,
			Removed:         0,
		})
		return
	}
	if req.ProtocolVersion != 0 && req.ProtocolVersion != ProtocolVersion {
		s.writeResponse(conn, Response{
			OK:              false,
			Error:           fmt.Sprintf("%v: client=%d daemon=%d", ErrIncompatibleProtocol, req.ProtocolVersion, ProtocolVersion),
			ProtocolVersion: ProtocolVersion,
			Snapshot:        nil,
			Status:          nil,
			Page:            nil,
			Removed:         0,
		})
		return
	}

	switch req.Type {
	case reqSubscribe:
		_ = conn.SetReadDeadline(time.Time{})
		s.serveSubscriber(conn)
	case reqStatus:
		st := s.statusInfo()
		s.writeResponse(conn, Response{
			OK:              true,
			Error:           "",
			ProtocolVersion: ProtocolVersion,
			Snapshot:        nil,
			Status:          &st,
			Page:            nil,
			Removed:         0,
		})
	case reqListPRPage:
		s.handleListPRPage(conn, req)
	case reqEnqueue:
		s.handleEnqueue(conn, req)
	case reqKillTasks:
		s.handleKillTasks(conn, req)
	case reqAnswerQuestion:
		s.handleAnswerQuestion(conn, req)
	case reqDeleteTasks:
		s.handleDeleteTasks(conn, req)
	case reqSetNotifications:
		s.handleSetNotifications(conn, req)
	case reqShutdown:
		s.handleShutdownRPC(conn, req)
	default:
		s.writeResponse(conn, Response{
			OK:              false,
			Error:           fmt.Sprintf("%v: %q", ErrUnknownRequest, req.Type),
			ProtocolVersion: ProtocolVersion,
			Snapshot:        nil,
			Status:          nil,
			Page:            nil,
			Removed:         0,
		})
	}
}

func (s *Server) serveSubscriber(conn net.Conn) {
	subID, ch, snap, ok := s.addSubscriber()
	if !ok {
		s.writeResponse(conn, Response{
			OK:              false,
			Error:           "daemon is shutting down",
			ProtocolVersion: ProtocolVersion,
			Snapshot:        nil,
			Status:          nil,
			Page:            nil,
			Removed:         0,
		})
		return
	}
	defer s.removeSubscriber(subID)

	if !s.writeResponse(conn, Response{
		OK:              true,
		Error:           "",
		ProtocolVersion: ProtocolVersion,
		Snapshot:        &snap,
		Status:          nil,
		Page:            nil,
		Removed:         0,
	}) {
		return
	}

	// Watch for client disconnect on a background reader so detaching closes the
	// subscriber immediately without waiting for the next broadcast event.
	peerClosed := make(chan struct{})
	go func() {
		defer close(peerClosed)
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
	}()

	for {
		select {
		case <-peerClosed:
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			if !s.writeJSONLine(conn, ev) {
				return
			}
			if ev.Type == EventDaemonStopping {
				return
			}
		}
	}
}

func (s *Server) handleListPRPage(conn net.Conn, req Request) {
	if s.cfg.Lister == nil {
		s.writeResponse(conn, errorResponse(ErrListerUnavailable))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcReadTimeout)
	defer cancel()
	page, err := s.cfg.Lister.ListPage(ctx, req.Page, req.PageSize)
	if err != nil {
		s.writeResponse(conn, errorResponse(err))
		return
	}
	dto := PageToDTO(page)
	s.writeResponse(conn, Response{
		OK:              true,
		Error:           "",
		ProtocolVersion: ProtocolVersion,
		Snapshot:        nil,
		Status:          nil,
		Page:            &dto,
		Removed:         0,
	})
}

func (s *Server) handleEnqueue(conn net.Conn, req Request) {
	prs := make([]trigger.PullRequest, 0, len(req.PRs))
	for _, dto := range req.PRs {
		pr, err := PRFromDTO(dto)
		if err != nil {
			s.writeResponse(conn, errorResponse(err))
			return
		}
		prs = append(prs, pr)
	}
	for _, idx := range req.PromptIndices {
		if idx < 0 || idx >= len(s.cfg.Prompts) {
			s.writeResponse(conn, errorResponse(fmt.Errorf("%w: %d", ErrInvalidPromptIndex, idx)))
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcWriteTimeout)
	defer cancel()
	if !s.runnerLoop.EnqueueWithPrompts(ctx, prs, req.PromptIndices) {
		s.writeResponse(conn, errorResponse(context.DeadlineExceeded))
		return
	}
	s.writeResponse(conn, okResponse())
}

func (s *Server) handleKillTasks(conn net.Conn, req Request) {
	ctx, cancel := context.WithTimeout(context.Background(), rpcWriteTimeout)
	defer cancel()
	if len(req.KillTargets) > 0 {
		targets := make([]loop.KillTarget, 0, len(req.KillTargets))
		for _, t := range req.KillTargets {
			targets = append(targets, loop.KillTarget{
				TaskID:   t.TaskID,
				RunIndex: t.RunIndex,
			})
		}
		if !s.runnerLoop.KillTargets(ctx, targets...) {
			s.writeResponse(conn, errorResponse(context.DeadlineExceeded))
			return
		}
		s.writeResponse(conn, okResponse())
		return
	}
	if !s.runnerLoop.Kill(ctx, req.TaskIDs...) {
		s.writeResponse(conn, errorResponse(context.DeadlineExceeded))
		return
	}
	s.writeResponse(conn, okResponse())
}

func (s *Server) handleAnswerQuestion(conn net.Conn, req Request) {
	var ans loop.Answer
	if req.Answer != nil {
		ans = loop.Answer{
			OptionID: req.Answer.OptionID,
			Text:     req.Answer.Text,
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), rpcWriteTimeout)
	defer cancel()
	if !s.runnerLoop.Answer(ctx, req.QuestionID, ans) {
		s.writeResponse(conn, errorResponse(context.DeadlineExceeded))
		return
	}
	s.writeResponse(conn, okResponse())
}

func (s *Server) handleDeleteTasks(conn net.Conn, req Request) {
	var removed int64
	if s.opCh != nil {
		resCh := make(chan deleteResult, 1)
		ctx, cancel := context.WithTimeout(context.Background(), dbOpTimeout)
		defer cancel()
		select {
		case s.opCh <- persistOp{
			save:       nil,
			procTaskID: 0,
			procRunIdx: 0,
			procInfo:   nil,
			delIDs:     slices.Clone(req.TaskIDs),
			delRes:     resCh,
		}:
		case <-ctx.Done():
			s.writeResponse(conn, errorResponse(ctx.Err()))
			return
		}
		select {
		case res := <-resCh:
			if res.err != nil {
				s.writeResponse(conn, errorResponse(res.err))
				return
			}
			removed = res.removed
		case <-ctx.Done():
			s.writeResponse(conn, errorResponse(ctx.Err()))
			return
		}
	} else {
		removed = int64(len(req.TaskIDs))
	}

	s.dropTasksAndBroadcast(req.TaskIDs)
	s.writeResponse(conn, Response{
		OK:              true,
		Error:           "",
		ProtocolVersion: ProtocolVersion,
		Snapshot:        nil,
		Status:          nil,
		Page:            nil,
		Removed:         removed,
	})
}

func (s *Server) handleSetNotifications(conn net.Conn, req Request) {
	mode, err := notify.ParseMode(req.Notifications)
	if err != nil {
		s.writeResponse(conn, errorResponse(err))
		return
	}
	if s.cfg.Notifier != nil {
		s.cfg.Notifier.SetMode(mode)
	}
	s.mu.Lock()
	s.broadcastLocked(EventMessage{
		Type:          EventNotificationsChanged,
		Task:          nil,
		PR:            nil,
		Question:      nil,
		QuestionID:    0,
		PollErr:       "",
		PollAt:        time.Time{},
		Eligible:      0,
		DeletedIDs:    nil,
		SaveTaskID:    0,
		SaveErr:       "",
		Notifications: mode.String(),
		StopReason:    "",
	})
	s.mu.Unlock()
	s.writeResponse(conn, okResponse())
}

func (s *Server) handleShutdownRPC(conn net.Conn, req Request) {
	s.requestShutdown(req.KillRunning, "stopped by client")
	select {
	case <-s.shutdownComplete:
		s.writeResponse(conn, okResponse())
	case <-time.After(shutdownGraceTimeout):
		s.writeResponse(conn, errorResponse(context.DeadlineExceeded))
	}
}

func (s *Server) requestShutdown(killRunning bool, reason string) {
	s.shutdownOnce.Do(func() {
		s.shutdownCh <- shutdownSignal{killRunning: killRunning, reason: reason}
	})
}

func (s *Server) addSubscriber() (uint64, chan EventMessage, Snapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return 0, nil, Snapshot{}, false
	}
	s.nextSubID++
	id := s.nextSubID
	ch := make(chan EventMessage, subQueueBuffer)
	s.subscribers[id] = ch
	return id, ch, s.snapshotLocked(), true
}

func (s *Server) removeSubscriber(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.subscribers[id]; ok {
		delete(s.subscribers, id)
		close(ch)
	}
}

func (s *Server) broadcastLocked(ev EventMessage) {
	for id, ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
			// Slow/stuck client: drop it rather than stalling the review loop.
			delete(s.subscribers, id)
			close(ch)
		}
	}
}

func (s *Server) broadcastStopping(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopping = true
	ev := EventMessage{
		Type:          EventDaemonStopping,
		Task:          nil,
		PR:            nil,
		Question:      nil,
		QuestionID:    0,
		PollErr:       "",
		PollAt:        time.Time{},
		Eligible:      0,
		DeletedIDs:    nil,
		SaveTaskID:    0,
		SaveErr:       "",
		Notifications: "",
		StopReason:    reason,
	}
	for id, ch := range s.subscribers {
		select {
		case ch <- ev:
		default:
		}
		delete(s.subscribers, id)
		close(ch)
	}
}

func (s *Server) dropTasksAndBroadcast(ids []uint64) {
	if len(ids) == 0 {
		return
	}
	drop := make(map[uint64]struct{}, len(ids))
	for _, id := range ids {
		drop[id] = struct{}{}
	}

	s.mu.Lock()
	kept := make([]loop.Task, 0, len(s.tasks))
	index := make(map[uint64]int, len(s.tasks))
	for _, t := range s.tasks {
		if _, ok := drop[t.ID()]; ok {
			continue
		}
		index[t.ID()] = len(kept)
		kept = append(kept, t)
	}
	s.tasks = kept
	s.taskIndex = index
	s.broadcastLocked(EventMessage{
		Type:          EventTasksDeleted,
		Task:          nil,
		PR:            nil,
		Question:      nil,
		QuestionID:    0,
		PollErr:       "",
		PollAt:        time.Time{},
		Eligible:      0,
		DeletedIDs:    slices.Clone(ids),
		SaveTaskID:    0,
		SaveErr:       "",
		Notifications: "",
		StopReason:    "",
	})
	s.mu.Unlock()
}

func (s *Server) handleLoopEvent(ev loop.Event) {
	switch e := ev.(type) {
	case loop.TaskUpdatedEvent:
		s.mu.Lock()
		var before loop.Task
		existed := false
		if idx, ok := s.taskIndex[e.Task.ID()]; ok {
			before = s.tasks[idx]
			existed = true
			s.tasks[idx] = e.Task
		} else {
			s.taskIndex[e.Task.ID()] = len(s.tasks)
			s.tasks = append(s.tasks, e.Task)
		}
		dto := TaskToDTO(e.Task)
		s.broadcastLocked(EventMessage{
			Type:          EventTaskUpdated,
			Task:          &dto,
			PR:            nil,
			Question:      nil,
			QuestionID:    0,
			PollErr:       "",
			PollAt:        time.Time{},
			Eligible:      0,
			DeletedIDs:    nil,
			SaveTaskID:    0,
			SaveErr:       "",
			Notifications: "",
			StopReason:    "",
		})
		s.mu.Unlock()
		s.notifyTaskFinished(before, existed, e.Task)

		if s.opCh != nil && shouldPersistTask(before, existed, e.Task) {
			snap := e.Task
			s.opCh <- persistOp{
				save:       &snap,
				procTaskID: 0,
				procRunIdx: 0,
				procInfo:   nil,
				delIDs:     nil,
				delRes:     nil,
			}
		}

	case loop.ProcessStartedEvent:
		if s.opCh != nil {
			info := e.Process
			s.opCh <- persistOp{
				save:       nil,
				procTaskID: e.TaskID,
				procRunIdx: e.RunIndex,
				procInfo:   &info,
				delIDs:     nil,
				delRes:     nil,
			}
		}

	case loop.TaskSkippedEvent:
		dto := PRToDTO(e.PR)
		s.mu.Lock()
		s.broadcastLocked(EventMessage{
			Type:          EventTaskSkipped,
			Task:          nil,
			PR:            &dto,
			Question:      nil,
			QuestionID:    0,
			PollErr:       "",
			PollAt:        time.Time{},
			Eligible:      0,
			DeletedIDs:    nil,
			SaveTaskID:    0,
			SaveErr:       "",
			Notifications: "",
			StopReason:    "",
		})
		s.mu.Unlock()

	case loop.QuestionAskedEvent:
		dto := QuestionToDTO(e.Question)
		s.mu.Lock()
		s.questions = append(s.questions, e.Question)
		s.broadcastLocked(EventMessage{
			Type:          EventQuestionAsked,
			Task:          nil,
			PR:            nil,
			Question:      &dto,
			QuestionID:    0,
			PollErr:       "",
			PollAt:        time.Time{},
			Eligible:      0,
			DeletedIDs:    nil,
			SaveTaskID:    0,
			SaveErr:       "",
			Notifications: "",
			StopReason:    "",
		})
		s.mu.Unlock()
		s.notifyQuestion(e.Question)

	case loop.QuestionResolvedEvent:
		s.mu.Lock()
		kept := make([]loop.Question, 0, len(s.questions))
		for _, q := range s.questions {
			if q.ID() != e.ID {
				kept = append(kept, q)
			}
		}
		s.questions = kept
		s.broadcastLocked(EventMessage{
			Type:          EventQuestionResolved,
			Task:          nil,
			PR:            nil,
			Question:      nil,
			QuestionID:    e.ID,
			PollErr:       "",
			PollAt:        time.Time{},
			Eligible:      0,
			DeletedIDs:    nil,
			SaveTaskID:    0,
			SaveErr:       "",
			Notifications: "",
			StopReason:    "",
		})
		s.mu.Unlock()

	case loop.PollFailedEvent:
		now := time.Now().UTC()
		errText := ""
		if e.Err != nil {
			errText = e.Err.Error()
		}
		s.mu.Lock()
		wasHealthy := s.lastPollErr == ""
		s.lastPollAt = now
		s.lastPollErr = errText
		s.broadcastLocked(EventMessage{
			Type:          EventPollFailed,
			Task:          nil,
			PR:            nil,
			Question:      nil,
			QuestionID:    0,
			PollErr:       errText,
			PollAt:        now,
			Eligible:      0,
			DeletedIDs:    nil,
			SaveTaskID:    0,
			SaveErr:       "",
			Notifications: "",
			StopReason:    "",
		})
		s.mu.Unlock()
		if wasHealthy {
			s.notifyPollOutage(errText)
		}

	case loop.PollSucceededEvent:
		now := time.Now().UTC()
		s.mu.Lock()
		s.lastPollAt = now
		s.lastPollErr = ""
		s.broadcastLocked(EventMessage{
			Type:          EventPollSucceeded,
			Task:          nil,
			PR:            nil,
			Question:      nil,
			QuestionID:    0,
			PollErr:       "",
			PollAt:        now,
			Eligible:      e.Eligible,
			DeletedIDs:    nil,
			SaveTaskID:    0,
			SaveErr:       "",
			Notifications: "",
			StopReason:    "",
		})
		s.mu.Unlock()
	}
}

func shouldPersistTask(before loop.Task, existed bool, after loop.Task) bool {
	if !existed || before.Status() != after.Status() {
		return true
	}
	prevRuns, nextRuns := before.Runs(), after.Runs()
	if len(prevRuns) != len(nextRuns) {
		return true
	}
	for i := range nextRuns {
		if prevRuns[i].Status() != nextRuns[i].Status() {
			return true
		}
	}
	return false
}

func (s *Server) persistWorker(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	runOp := func(op persistOp) {
		switch {
		case op.save != nil:
			if err := s.retryDB(func(ctx context.Context) error {
				return s.cfg.Store.SaveTaskForDaemon(ctx, s.cfg.DaemonID, *op.save)
			}); err != nil {
				s.logError("save task failed", "task_id", op.save.ID(), "err", err)
				s.mu.Lock()
				s.broadcastLocked(EventMessage{
					Type:          EventHistorySaveFailed,
					Task:          nil,
					PR:            nil,
					Question:      nil,
					QuestionID:    0,
					PollErr:       "",
					PollAt:        time.Time{},
					Eligible:      0,
					DeletedIDs:    nil,
					SaveTaskID:    op.save.ID(),
					SaveErr:       err.Error(),
					Notifications: "",
					StopReason:    "",
				})
				s.mu.Unlock()
			}
		case op.procInfo != nil:
			if err := s.retryDB(func(ctx context.Context) error {
				return s.cfg.Store.RecordRunProcess(ctx, op.procTaskID, op.procRunIdx, s.cfg.DaemonID, *op.procInfo)
			}); err != nil {
				s.logError("record run process failed", "task_id", op.procTaskID, "run_index", op.procRunIdx, "err", err)
			}
		case op.delRes != nil:
			ctx, cancel := context.WithTimeout(context.Background(), dbOpTimeout)
			removed, err := s.cfg.Store.DeleteTasks(ctx, op.delIDs)
			cancel()
			op.delRes <- deleteResult{removed: removed, err: err}
		}
	}
	for {
		select {
		case op := <-s.opCh:
			runOp(op)
		case <-stop:
			for {
				select {
				case op := <-s.opCh:
					runOp(op)
				default:
					return
				}
			}
		}
	}
}

func (s *Server) retryDB(fn func(ctx context.Context) error) error {
	delay := dbRetryInitialDelay
	var lastErr error
	for attempt := range dbRetryAttempts {
		if attempt > 0 {
			time.Sleep(delay)
			delay *= 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), dbOpTimeout)
		lastErr = fn(ctx)
		cancel()
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

func (s *Server) heartbeatLoop(ctx context.Context) {
	if s.cfg.Store == nil {
		return
	}
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			hbCtx, cancel := context.WithTimeout(ctx, dbOpTimeout)
			_ = s.cfg.Store.HeartbeatDaemon(hbCtx, s.cfg.DaemonID, time.Now().UTC())
			cancel()
		}
	}
}

func (s *Server) snapshotLocked() Snapshot {
	repos := make([]RepoDTO, 0, len(s.cfg.Repos))
	for _, r := range s.cfg.Repos {
		repos = append(repos, RepoToDTO(r))
	}
	prompts := make([]string, 0, len(s.cfg.Prompts))
	for _, f := range s.cfg.Prompts {
		prompts = append(prompts, f.Name())
	}
	tasks := make([]TaskDTO, 0, len(s.tasks))
	for _, t := range s.tasks {
		tasks = append(tasks, TaskToDTO(t))
	}
	questions := make([]QuestionDTO, 0, len(s.questions))
	for _, q := range s.questions {
		questions = append(questions, QuestionToDTO(q))
	}
	return Snapshot{
		DaemonID:        s.cfg.DaemonID,
		PID:             os.Getpid(),
		StartedAt:       s.startedAt,
		ProtocolVersion: ProtocolVersion,
		ConfigHash:      s.cfg.ConfigHash,
		WorkDir:         s.cfg.WorkDir,
		Repos:           repos,
		Prompts:         prompts,
		Shares:          SharesToDTO(s.cfg.Shares),
		MaxConcurrency:  s.cfg.MaxConcurrency,
		TaskTimeout:     s.cfg.TaskTimeout,
		PollInterval:    s.cfg.PollInterval,
		Skipped:         slices.Clone(s.cfg.Skipped),
		Tasks:           tasks,
		Questions:       questions,
		LastPollAt:      s.lastPollAt,
		LastPollErr:     s.lastPollErr,
		Notifications:   s.cfg.Notifier.Mode().String(),
		Reconciled:      ReconcileToDTO(s.cfg.Reconciled),
	}
}

func (s *Server) statusInfo() StatusInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	repos := make([]string, 0, len(s.cfg.Repos))
	for _, r := range s.cfg.Repos {
		repos = append(repos, r.FullName())
	}
	var running, queued, finished, failed int
	for _, t := range s.tasks {
		switch t.Status() {
		case loop.StatusRunning:
			running++
		case loop.StatusPending:
			queued++
		case loop.StatusSuccess:
			finished++
		case loop.StatusError:
			finished++
			failed++
		}
	}
	return StatusInfo{
		DaemonID:        s.cfg.DaemonID,
		PID:             os.Getpid(),
		StartedAt:       s.startedAt,
		ProtocolVersion: ProtocolVersion,
		SocketPath:      s.cfg.SocketPath,
		ConfigHash:      s.cfg.ConfigHash,
		WorkDir:         s.cfg.WorkDir,
		Repos:           repos,
		Running:         running,
		Queued:          queued,
		Waiting:         len(s.questions),
		Finished:        finished,
		Failed:          failed,
	}
}

func (s *Server) writeResponse(conn net.Conn, resp Response) bool {
	return s.writeJSONLine(conn, resp)
}

func (s *Server) writeJSONLine(conn net.Conn, v any) bool {
	raw, err := json.Marshal(v)
	if err != nil {
		return false
	}
	raw = append(raw, '\n')
	_ = conn.SetWriteDeadline(time.Now().Add(rpcWriteTimeout))
	_, err = conn.Write(raw)
	return err == nil
}

func (s *Server) logInfo(msg string, kvs ...any) {
	if s.cfg.Logger != nil {
		s.cfg.Logger.Info(msg, kvs...)
	}
}

func (s *Server) logError(msg string, kvs ...any) {
	if s.cfg.Logger != nil {
		s.cfg.Logger.Error(msg, kvs...)
	}
}

func okResponse() Response {
	return Response{
		OK:              true,
		Error:           "",
		ProtocolVersion: ProtocolVersion,
		Snapshot:        nil,
		Status:          nil,
		Page:            nil,
		Removed:         0,
	}
}

func errorResponse(err error) Response {
	return Response{
		OK:              false,
		Error:           err.Error(),
		ProtocolVersion: ProtocolVersion,
		Snapshot:        nil,
		Status:          nil,
		Page:            nil,
		Removed:         0,
	}
}

func newLineScanner(r net.Conn) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, scannerInitBufBytes), scannerMaxBufBytes)
	return sc
}
