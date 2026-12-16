package loop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	maxStoredLineRunes  = 240
	outputChannelFactor = 2
	manualQueueBuffer   = 16
)

var (
	// ErrNilSource reports a missing poll source.
	ErrNilSource = errors.New("poll source is required")
	// ErrNilRunner reports a missing task runner or router.
	ErrNilRunner = errors.New("task runner is required")
	// ErrInvalidPollInterval reports a non-positive poll interval.
	ErrInvalidPollInterval = errors.New("poll interval must be positive")
	// ErrInvalidConcurrency reports a max concurrency below 1.
	ErrInvalidConcurrency = errors.New("max concurrency must be at least 1")
	// ErrInvalidTaskTimeout reports a non-positive per-task timeout.
	ErrInvalidTaskTimeout = errors.New("task timeout must be positive")
	// ErrNoPrompt reports a missing prompt file.
	ErrNoPrompt = errors.New("prompt file is required")
)

// Source polls for newly eligible pull requests.
type Source interface {
	Poll(ctx context.Context) ([]trigger.PullRequest, error)
}

// Runner executes one prompt file against an eligible pull request. Model returns
// a short identifier for the model or command being run. Returning nil marks the
// task as succeeded; returning a non-nil error marks it as errored. emit may be
// called with short single-line progress updates while running; it is safe to
// ignore and never blocks the caller.
type Runner interface {
	Model() string
	Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(line string)) error
}

// Router selects which Runner handles each triggered pull request.
type Router interface {
	Select(pr trigger.PullRequest) Runner
}

type singleRouter struct {
	runner Runner
}

func (r singleRouter) Select(_ trigger.PullRequest) Runner {
	return r.runner
}

// SingleRunner wraps a single Runner as a Router that always returns it.
func SingleRunner(r Runner) Router {
	if r == nil {
		return nil
	}
	return singleRouter{runner: r}
}

// Config configures a Loop.
type Config struct {
	Prompt         prompt.File
	PollInterval   time.Duration
	MaxConcurrency int
	TaskTimeout    time.Duration
	OnEvent        func(Event)
}

// Loop drives periodic polling, in-memory FIFO queuing, active idempotency-key
// deduplication, and bounded concurrent task execution.
type Loop struct {
	source         Source
	router         Router
	prompt         prompt.File
	pollInterval   time.Duration
	maxConcurrency int
	taskTimeout    time.Duration
	onEvent        func(Event)
	now            func() time.Time
	manualCh       chan []trigger.PullRequest
}

// New validates cfg and returns a Loop that runs every eligible PR on runner.
func New(source Source, runner Runner, cfg Config) (*Loop, error) {
	if runner == nil {
		return nil, ErrNilRunner
	}
	return NewWithRouter(source, SingleRunner(runner), cfg)
}

// NewWithRouter validates cfg and returns a Loop that asks router to pick a
// Runner for each triggered pull request.
func NewWithRouter(source Source, router Router, cfg Config) (*Loop, error) {
	if source == nil {
		return nil, ErrNilSource
	}
	if router == nil {
		return nil, ErrNilRunner
	}
	if cfg.Prompt == (prompt.File{}) {
		return nil, ErrNoPrompt
	}
	if cfg.PollInterval <= 0 {
		return nil, ErrInvalidPollInterval
	}
	if cfg.MaxConcurrency < 1 {
		return nil, ErrInvalidConcurrency
	}
	if cfg.TaskTimeout <= 0 {
		return nil, ErrInvalidTaskTimeout
	}

	return &Loop{
		source:         source,
		router:         router,
		prompt:         cfg.Prompt,
		pollInterval:   cfg.PollInterval,
		maxConcurrency: cfg.MaxConcurrency,
		taskTimeout:    cfg.TaskTimeout,
		onEvent:        cfg.OnEvent,
		now:            time.Now,
		manualCh:       make(chan []trigger.PullRequest, manualQueueBuffer),
	}, nil
}

// Enqueue submits pull requests directly into the in-memory FIFO queue.
// Active idempotency-key deduplication and MaxConcurrency apply identically to
// polled triggers. Returns false if ctx is canceled before the batch is accepted.
func (l *Loop) Enqueue(ctx context.Context, prs ...trigger.PullRequest) bool {
	if len(prs) == 0 {
		return true
	}
	batch := slices.Clone(prs)
	select {
	case l.manualCh <- batch:
		return true
	case <-ctx.Done():
		return false
	}
}

type pollResult struct {
	prs []trigger.PullRequest
	err error
}

type completion struct {
	id         uint64
	key        string
	finishedAt time.Time
	err        error
}

// outputRing holds the latest MaxTrailingOutputLines for one running task and
// coalesces update notifications onto the coordinator's output channel so a
// noisy runner can never block on UI rendering.
type outputRing struct {
	mu    sync.Mutex
	lines []string
	dirty atomic.Bool
}

func newOutputRing() *outputRing {
	return &outputRing{
		mu:    sync.Mutex{},
		lines: nil,
		dirty: atomic.Bool{},
	}
}

func (r *outputRing) push(raw string, taskID uint64, notify chan<- uint64) {
	line := sanitizeOutputLine(raw)
	if line == "" {
		return
	}

	r.mu.Lock()
	if len(r.lines) < MaxTrailingOutputLines {
		r.lines = append(r.lines, line)
	} else {
		copy(r.lines, r.lines[1:])
		r.lines[MaxTrailingOutputLines-1] = line
	}
	r.mu.Unlock()

	if r.dirty.CompareAndSwap(false, true) {
		select {
		case notify <- taskID:
		default:
			r.dirty.Store(false)
		}
	}
}

func (r *outputRing) takeSnapshot() []string {
	// Clear dirty before reading so a push racing with this read re-notifies.
	r.dirty.Store(false)
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines)
}

func sanitizeOutputLine(s string) string {
	stripped := stripANSI(s)
	var b strings.Builder
	b.Grow(min(len(stripped), maxStoredLineRunes))
	runes := 0
	prevSpace := true

	for _, r := range stripped {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				runes++
				prevSpace = true
			}
		} else {
			b.WriteRune(r)
			runes++
			prevSpace = false
		}
		if runes >= maxStoredLineRunes {
			break
		}
	}

	return strings.TrimSpace(b.String())
}

// stripANSI removes CSI/OSC ANSI escape sequences from s.
func stripANSI(s string) string {
	if !strings.ContainsRune(s, '\x1b') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] != '\x1b' {
			b.WriteByte(s[i])
			i++
			continue
		}
		i++
		if i >= len(s) {
			break
		}
		switch s[i] {
		case '[':
			i++
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			if i < len(s) {
				i++
			}
		case ']':
			i++
			for i < len(s) && s[i] != '\a' {
				if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
					i++
					break
				}
				i++
			}
			if i < len(s) {
				i++
			}
		default:
			i++
		}
	}
	return b.String()
}

// Run starts polling and dispatching tasks until ctx is canceled. Before
// returning, Run waits for the poller and all in-flight worker goroutines to
// exit cleanly.
func (l *Loop) Run(ctx context.Context) error {
	pollCh := make(chan pollResult, 1)
	doneCh := make(chan completion, l.maxConcurrency)
	outCh := make(chan uint64, l.maxConcurrency*outputChannelFactor)

	var wg sync.WaitGroup
	wg.Go(func() {
		l.pollLoop(ctx, pollCh)
	})

	type queuedTask struct {
		task   *Task
		runner Runner
	}

	var (
		nextID  uint64
		queue   []queuedTask
		active  = make(map[string]uint64)
		tasks   = make(map[uint64]*Task)
		rings   = make(map[uint64]*outputRing)
		running int
	)

	enqueue := func(pr trigger.PullRequest) {
		key := pr.IdempotencyKey()
		if _, exists := active[key]; exists {
			l.emit(TaskSkippedEvent{PR: pr})
			return
		}
		chosen := l.router.Select(pr)
		nextID++
		entry := &Task{
			id:         nextID,
			pr:         pr,
			model:      chosen.Model(),
			enqueuedAt: l.now(),
			startedAt:  time.Time{},
			finishedAt: time.Time{},
			output:     nil,
			err:        nil,
		}
		active[key] = nextID
		tasks[nextID] = entry
		queue = append(queue, queuedTask{task: entry, runner: chosen})
		l.emit(TaskUpdatedEvent{Task: *entry})
	}

	dispatch := func() {
		for ctx.Err() == nil && running < l.maxConcurrency && len(queue) > 0 {
			item := queue[0]
			queue[0] = queuedTask{}
			queue = queue[1:]

			entry := item.task
			chosen := item.runner
			entry.startedAt = l.now()
			running++
			ring := newOutputRing()
			rings[entry.id] = ring

			snapshot := *entry
			l.emit(TaskUpdatedEvent{Task: snapshot})

			wg.Go(func() {
				taskCtx, cancel := context.WithTimeout(ctx, l.taskTimeout)
				defer cancel()

				emitLine := func(line string) {
					ring.push(line, snapshot.id, outCh)
				}
				err := chosen.Run(taskCtx, snapshot.pr, l.prompt, emitLine)
				doneCh <- completion{
					id:         snapshot.id,
					key:        snapshot.pr.IdempotencyKey(),
					finishedAt: l.now(),
					err:        err,
				}
			})
		}
	}

	finish := func(comp completion) {
		running--
		delete(active, comp.key)
		delete(rings, comp.id)
		entry, ok := tasks[comp.id]
		if !ok {
			return
		}
		delete(tasks, comp.id)
		entry.finishedAt = comp.finishedAt
		entry.output = nil
		entry.err = comp.err
		l.emit(TaskUpdatedEvent{Task: *entry})
	}

	for {
		select {
		case <-ctx.Done():
			for running > 0 {
				finish(<-doneCh)
			}
			wg.Wait()
			return ctx.Err()

		case res := <-pollCh:
			for _, pr := range res.prs {
				enqueue(pr)
			}
			if res.err != nil {
				l.emit(PollFailedEvent{Err: res.err})
			} else {
				l.emit(PollSucceededEvent{Eligible: len(res.prs)})
			}
			dispatch()

		case prs := <-l.manualCh:
			for _, pr := range prs {
				enqueue(pr)
			}
			dispatch()

		case taskID := <-outCh:
			entry, ok := tasks[taskID]
			if !ok {
				continue
			}
			ring, ok := rings[taskID]
			if !ok {
				continue
			}
			entry.output = ring.takeSnapshot()
			snapshot := *entry
			snapshot.output = slices.Clone(entry.output)
			l.emit(TaskUpdatedEvent{Task: snapshot})

		case comp := <-doneCh:
			finish(comp)
			dispatch()
		}
	}
}

func (l *Loop) pollLoop(ctx context.Context, pollCh chan<- pollResult) {
	if !l.sendPoll(ctx, pollCh) {
		return
	}

	ticker := time.NewTicker(l.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !l.sendPoll(ctx, pollCh) {
				return
			}
		}
	}
}

func (l *Loop) sendPoll(ctx context.Context, pollCh chan<- pollResult) bool {
	prs, err := l.source.Poll(ctx)
	if ctx.Err() != nil {
		return false
	}
	select {
	case pollCh <- pollResult{prs: prs, err: err}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (l *Loop) emit(ev Event) {
	if l.onEvent != nil {
		l.onEvent(ev)
	}
}
