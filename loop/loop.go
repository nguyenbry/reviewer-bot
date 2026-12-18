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
	// ErrInvalidTaskTimeout reports a non-positive per-run timeout.
	ErrInvalidTaskTimeout = errors.New("task timeout must be positive")
	// ErrNoPrompt reports a missing or unopened prompt file.
	ErrNoPrompt = errors.New("at least one opened prompt file is required")
	// ErrKilled reports a running task terminated explicitly by the user.
	ErrKilled = errors.New("killed by user")
)

// Source polls for newly eligible pull requests.
type Source interface {
	Poll(ctx context.Context) ([]trigger.PullRequest, error)
}

// Runner executes one prompt file against an eligible pull request. Model returns
// a short identifier for the model or command being run. Returning nil marks the
// run as succeeded; returning a non-nil error marks it as errored. emit may be
// called with short single-line progress updates while running; it is safe to
// ignore and never blocks the caller.
type Runner interface {
	Model() string
	Run(ctx context.Context, pr trigger.PullRequest, file prompt.File, emit func(line string)) error
}

// Router selects which Runner handles each run of a triggered pull request.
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

// Config configures a Loop. Every task runs each of Prompts at once.
// MaxConcurrency limits tasks, not runs, and TaskTimeout applies to each run.
// InitialNextID seeds the monotonic task ID counter so new tasks start strictly
// above any persisted history loaded at startup.
type Config struct {
	Prompts        []prompt.File
	PollInterval   time.Duration
	MaxConcurrency int
	TaskTimeout    time.Duration
	InitialNextID  uint64
	OnEvent        func(Event)
}

// Loop drives periodic polling, in-memory FIFO queuing, active idempotency-key
// deduplication, and bounded concurrent task execution.
type Loop struct {
	source         Source
	router         Router
	prompts        []prompt.File
	pollInterval   time.Duration
	maxConcurrency int
	taskTimeout    time.Duration
	initialNextID  uint64
	onEvent        func(Event)
	now            func() time.Time
	manualCh       chan manualEnqueue
	killCh         chan []KillTarget
	askCh          chan askRequest
	answerCh       chan answerDelivery
	cancelAskCh    chan uint64
}

type manualEnqueue struct {
	prs           []trigger.PullRequest
	promptIndices []int
}

type askRequest struct {
	ref     runRef
	pr      trigger.PullRequest
	model   string
	prompt  string
	req     PromptRequest
	replyCh chan Answer
	idCh    chan uint64
}

type answerDelivery struct {
	id  uint64
	ans Answer
}

// New validates cfg and returns a Loop that runs every eligible PR on runner.
func New(source Source, runner Runner, cfg Config) (*Loop, error) {
	if runner == nil {
		return nil, ErrNilRunner
	}
	return NewWithRouter(source, SingleRunner(runner), cfg)
}

// NewWithRouter validates cfg and returns a Loop that asks router to pick a
// Runner for each prompt file of each triggered pull request.
func NewWithRouter(source Source, router Router, cfg Config) (*Loop, error) {
	if source == nil {
		return nil, ErrNilSource
	}
	if router == nil {
		return nil, ErrNilRunner
	}
	if len(cfg.Prompts) == 0 || slices.Contains(cfg.Prompts, prompt.File{}) {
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
		prompts:        slices.Clone(cfg.Prompts),
		pollInterval:   cfg.PollInterval,
		maxConcurrency: cfg.MaxConcurrency,
		taskTimeout:    cfg.TaskTimeout,
		initialNextID:  cfg.InitialNextID,
		onEvent:        cfg.OnEvent,
		now:            time.Now,
		manualCh:       make(chan manualEnqueue, manualQueueBuffer),
		killCh:         make(chan []KillTarget, manualQueueBuffer),
		askCh:          make(chan askRequest, manualQueueBuffer),
		answerCh:       make(chan answerDelivery, manualQueueBuffer),
		cancelAskCh:    make(chan uint64, manualQueueBuffer),
	}, nil
}

// Enqueue submits pull requests directly into the in-memory FIFO queue using
// all configured prompts. Active idempotency-key deduplication and
// MaxConcurrency apply identically to polled triggers. Returns false if ctx is
// canceled before the batch is accepted.
func (l *Loop) Enqueue(ctx context.Context, prs ...trigger.PullRequest) bool {
	return l.EnqueueWithPrompts(ctx, prs, nil)
}

// EnqueueWithPrompts submits pull requests directly into the in-memory FIFO
// queue using only the configured prompts at promptIndices (deduplicated and
// kept in configured order). When promptIndices is empty, all configured
// prompts are used.
func (l *Loop) EnqueueWithPrompts(ctx context.Context, prs []trigger.PullRequest, promptIndices []int) bool {
	if len(prs) == 0 {
		return true
	}
	req := manualEnqueue{
		prs:           slices.Clone(prs),
		promptIndices: slices.Clone(promptIndices),
	}
	select {
	case l.manualCh <- req:
		return true
	case <-ctx.Done():
		return false
	}
}

// Kill cancels the contexts of the running tasks identified by taskIDs with
// ErrKilled, terminating each task's subprocess tree and freeing its slot.
// Unknown or already-finished IDs are ignored. Returns false if ctx is canceled
// before the request is accepted.
func (l *Loop) Kill(ctx context.Context, taskIDs ...uint64) bool {
	if len(taskIDs) == 0 {
		return true
	}
	targets := make([]KillTarget, 0, len(taskIDs))
	for _, id := range taskIDs {
		targets = append(targets, KillTask(id))
	}
	return l.KillTargets(ctx, targets...)
}

// KillTargets cancels either whole running tasks (RunIndex < 0) or individual
// running prompt runs (RunIndex >= 0) with ErrKilled, leaving sibling runs of
// the same task untouched when targeting a single run. Unknown or already-
// finished targets are ignored.
func (l *Loop) KillTargets(ctx context.Context, targets ...KillTarget) bool {
	if len(targets) == 0 {
		return true
	}
	batch := slices.Clone(targets)
	select {
	case l.killCh <- batch:
		return true
	case <-ctx.Done():
		return false
	}
}

// Answer delivers the user's response to a pending Question emitted via
// QuestionAskedEvent. Unknown or already-resolved question IDs are ignored.
func (l *Loop) Answer(ctx context.Context, questionID uint64, ans Answer) bool {
	if questionID == 0 {
		return true
	}
	select {
	case l.answerCh <- answerDelivery{id: questionID, ans: ans}:
		return true
	case <-ctx.Done():
		return false
	}
}

type pollResult struct {
	prs []trigger.PullRequest
	err error
}

// runRef identifies one run by its task and its position in that task's runs.
type runRef struct {
	taskID uint64
	index  int
}

type completion struct {
	ref        runRef
	finishedAt time.Time
	err        error
}

type procStarted struct {
	ref  runRef
	info ProcessInfo
}

// outputRing holds the latest MaxTrailingOutputLines for one run, counts all of
// its lines, and coalesces update notifications onto the coordinator's output channel so a
// noisy runner can never block on UI rendering.
type outputRing struct {
	mu      sync.Mutex
	lines   []string
	printed int
	dirty   atomic.Bool
}

func newOutputRing() *outputRing {
	return &outputRing{
		mu:      sync.Mutex{},
		lines:   nil,
		printed: 0,
		dirty:   atomic.Bool{},
	}
}

func (r *outputRing) push(raw string, ref runRef, notify chan<- runRef) {
	line := sanitizeOutputLine(raw)
	if line == "" {
		return
	}

	r.mu.Lock()
	r.printed++
	if len(r.lines) < MaxTrailingOutputLines {
		r.lines = append(r.lines, line)
	} else {
		copy(r.lines, r.lines[1:])
		r.lines[MaxTrailingOutputLines-1] = line
	}
	r.mu.Unlock()

	if r.dirty.CompareAndSwap(false, true) {
		select {
		case notify <- ref:
		default:
			r.dirty.Store(false)
		}
	}
}

// takeSnapshot returns the latest lines and how many were printed in all.
func (r *outputRing) takeSnapshot() ([]string, int) {
	// Clear dirty before reading so a push racing with this read re-notifies.
	r.dirty.Store(false)
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.lines), r.printed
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
	maxRuns := l.maxConcurrency * len(l.prompts)
	pollCh := make(chan pollResult, 1)
	doneCh := make(chan completion, maxRuns)
	outCh := make(chan runRef, maxRuns*outputChannelFactor)
	procCh := make(chan procStarted, maxRuns*outputChannelFactor)

	var wg sync.WaitGroup
	wg.Go(func() {
		l.pollLoop(ctx, pollCh)
	})

	// runners[i] handles task.runs[i].
	type queuedTask struct {
		task    *Task
		runners []Runner
	}

	type pendingQuestion struct {
		ref     runRef
		replyCh chan Answer
	}

	var (
		nextID           = l.initialNextID
		nextQuestionID   uint64
		queue            []queuedTask
		active           = make(map[string]uint64)
		tasks            = make(map[uint64]*Task)
		cancels          = make(map[uint64]context.CancelCauseFunc)
		runCancels       = make(map[runRef]context.CancelCauseFunc)
		pendingQuestions = make(map[uint64]pendingQuestion)
		rings            = make(map[runRef]*outputRing)
		running          int
	)

	selectPrompts := func(indices []int) []prompt.File {
		if len(indices) == 0 {
			return l.prompts
		}
		wanted := make(map[int]struct{}, len(indices))
		for _, idx := range indices {
			if idx >= 0 && idx < len(l.prompts) {
				wanted[idx] = struct{}{}
			}
		}
		if len(wanted) == 0 {
			return l.prompts
		}
		chosen := make([]prompt.File, 0, len(wanted))
		for i, file := range l.prompts {
			if _, ok := wanted[i]; ok {
				chosen = append(chosen, file)
			}
		}
		return chosen
	}

	enqueue := func(pr trigger.PullRequest, promptIndices []int) {
		key := pr.IdempotencyKey()
		if _, exists := active[key]; exists {
			l.emit(TaskSkippedEvent{PR: pr})
			return
		}
		files := selectPrompts(promptIndices)
		runners := make([]Runner, 0, len(files))
		runs := make([]Run, 0, len(files))
		for _, file := range files {
			chosen := l.router.Select(pr)
			runners = append(runners, chosen)
			runs = append(runs, Run{
				startedAt: time.Time{}, finishedAt: time.Time{},
				prompt:  file,
				model:   chosen.Model(),
				output:  nil,
				printed: 0,
				err:     nil,
			})
		}
		nextID++
		entry := &Task{
			id:         nextID,
			pr:         pr,
			enqueuedAt: l.now(),
			runs:       runs,
		}
		active[key] = nextID
		tasks[nextID] = entry
		queue = append(queue, queuedTask{task: entry, runners: runners})
		l.emit(TaskUpdatedEvent{Task: entry.snapshot()})
	}

	dispatch := func() {
		for ctx.Err() == nil && running < l.maxConcurrency && len(queue) > 0 {
			item := queue[0]
			queue[0] = queuedTask{}
			queue = queue[1:]

			entry := item.task
			running++
			startedAt := l.now()
			for i := range entry.runs {
				entry.runs[i].startedAt = startedAt
			}
			started := entry.snapshot()
			taskCtx, cancelTask := context.WithCancelCause(ctx)
			cancels[started.id] = cancelTask
			l.emit(TaskUpdatedEvent{Task: started})

			for i, chosen := range item.runners {
				ref := runRef{taskID: started.id, index: i}
				ring := newOutputRing()
				rings[ref] = ring
				runBaseCtx, cancelRun := context.WithCancelCause(taskCtx)
				runCancels[ref] = cancelRun

				wg.Go(func() {
					runCtx, cancel := context.WithTimeout(runBaseCtx, l.taskTimeout)
					defer cancel()
					runCtx = WithProcessObserver(runCtx, func(info ProcessInfo) {
						select {
						case procCh <- procStarted{ref: ref, info: info}:
						case <-runCtx.Done():
						}
					})

					emitLine := func(line string) {
						ring.push(line, ref, outCh)
					}
					runPrompt := started.runs[i].prompt
					runModel := started.runs[i].model
					var err error
					if interactive, ok := chosen.(InteractiveRunner); ok {
						ask := func(askCtx context.Context, req PromptRequest) (Answer, error) {
							replyCh := make(chan Answer, 1)
							idCh := make(chan uint64, 1)
							select {
							case l.askCh <- askRequest{
								ref:     ref,
								pr:      started.pr,
								model:   runModel,
								prompt:  runPrompt.Name(),
								req:     req,
								replyCh: replyCh,
								idCh:    idCh,
							}:
							case <-askCtx.Done():
								return Answer{}, context.Cause(askCtx)
							case <-runCtx.Done():
								return Answer{}, context.Cause(runCtx)
							}
							var qid uint64
							select {
							case qid = <-idCh:
							case <-askCtx.Done():
								return Answer{}, context.Cause(askCtx)
							case <-runCtx.Done():
								return Answer{}, context.Cause(runCtx)
							}
							select {
							case ans := <-replyCh:
								return ans, nil
							case <-askCtx.Done():
								select {
								case l.cancelAskCh <- qid:
								default:
								}
								return Answer{}, context.Cause(askCtx)
							case <-runCtx.Done():
								select {
								case l.cancelAskCh <- qid:
								default:
								}
								return Answer{}, context.Cause(runCtx)
							}
						}
						err = interactive.RunInteractive(runCtx, started.pr, runPrompt, emitLine, ask)
					} else {
						err = chosen.Run(runCtx, started.pr, runPrompt, emitLine)
					}
					doneCh <- completion{
						ref:        ref,
						finishedAt: l.now(),
						err:        err,
					}
				})
			}
		}
	}

	// finish records one run. The task gives up its slot with its last run.
	finish := func(comp completion) {
		ring := rings[comp.ref]
		delete(rings, comp.ref)
		if cancelRun, ok := runCancels[comp.ref]; ok {
			cancelRun(nil)
			delete(runCancels, comp.ref)
		}
		for qid, pq := range pendingQuestions {
			if pq.ref == comp.ref {
				delete(pendingQuestions, qid)
				l.emit(QuestionResolvedEvent{ID: qid})
			}
		}
		entry, ok := tasks[comp.ref.taskID]
		if !ok {
			return
		}
		run := &entry.runs[comp.ref.index]
		_, run.printed = ring.takeSnapshot()
		run.finishedAt = comp.finishedAt
		run.output = nil
		run.err = comp.err
		if entry.span().finished() {
			if cancelTask, ok := cancels[entry.id]; ok {
				cancelTask(nil)
				delete(cancels, entry.id)
			}
			for qid, pq := range pendingQuestions {
				if pq.ref.taskID == entry.id {
					delete(pendingQuestions, qid)
					l.emit(QuestionResolvedEvent{ID: qid})
				}
			}
			running--
			delete(active, entry.pr.IdempotencyKey())
			delete(tasks, entry.id)
		}
		l.emit(TaskUpdatedEvent{Task: entry.snapshot()})
	}

	for {
		select {
		case <-ctx.Done():
			cause := context.Cause(ctx)
			if cause == nil {
				cause = ctx.Err()
			}
			for _, cancelTask := range cancels {
				cancelTask(cause)
			}
			now := l.now()
			for _, item := range queue {
				entry := item.task
				for i := range entry.runs {
					entry.runs[i].finishedAt = now
					entry.runs[i].err = cause
				}
				delete(active, entry.pr.IdempotencyKey())
				delete(tasks, entry.id)
				l.emit(TaskUpdatedEvent{Task: entry.snapshot()})
			}
			queue = nil
			for running > 0 {
				finish(<-doneCh)
			}
			wg.Wait()
			return ctx.Err()

		case res := <-pollCh:
			for _, pr := range res.prs {
				enqueue(pr, nil)
			}
			if res.err != nil {
				l.emit(PollFailedEvent{Err: res.err})
			} else {
				l.emit(PollSucceededEvent{Eligible: len(res.prs)})
			}
			dispatch()

		case req := <-l.manualCh:
			for _, pr := range req.prs {
				enqueue(pr, req.promptIndices)
			}
			dispatch()

		case targets := <-l.killCh:
			for _, target := range targets {
				if target.IsWholeTask() {
					if cancelTask, ok := cancels[target.TaskID]; ok {
						cancelTask(ErrKilled)
					}
					continue
				}
				if cancelRun, ok := runCancels[runRef{taskID: target.TaskID, index: target.RunIndex}]; ok {
					cancelRun(ErrKilled)
				}
			}

		case req := <-l.askCh:
			nextQuestionID++
			qid := nextQuestionID
			pendingQuestions[qid] = pendingQuestion{ref: req.ref, replyCh: req.replyCh}
			req.idCh <- qid
			l.emit(QuestionAskedEvent{
				Question: NewQuestion(qid, req.ref.taskID, req.ref.index, req.pr, req.model, req.prompt, req.req, l.now()),
			})

		case del := <-l.answerCh:
			pq, ok := pendingQuestions[del.id]
			if !ok {
				continue
			}
			delete(pendingQuestions, del.id)
			pq.replyCh <- del.ans
			l.emit(QuestionResolvedEvent{ID: del.id})

		case qid := <-l.cancelAskCh:
			if _, ok := pendingQuestions[qid]; ok {
				delete(pendingQuestions, qid)
				l.emit(QuestionResolvedEvent{ID: qid})
			}

		case ref := <-outCh:
			entry, ok := tasks[ref.taskID]
			if !ok {
				continue
			}
			ring, ok := rings[ref]
			if !ok {
				continue
			}
			run := &entry.runs[ref.index]
			run.output, run.printed = ring.takeSnapshot()
			l.emit(TaskUpdatedEvent{Task: entry.snapshot()})

		case ps := <-procCh:
			if _, ok := tasks[ps.ref.taskID]; ok {
				l.emit(ProcessStartedEvent{
					TaskID:   ps.ref.taskID,
					RunIndex: ps.ref.index,
					Process:  ps.info,
				})
			}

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
