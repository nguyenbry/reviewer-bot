// Package store persists review task history, daemon registry metadata, and
// live run lifecycle state in PostgreSQL using pgx, sqlc-generated queries, and
// embedded runtime goose migrations.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	dbsqlc "github.com/nguyenbry/reviewer-bot/store/sqlc"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	runStatusPending = "pending"
	runStatusRunning = "running"
	runStatusSuccess = "success"
	runStatusError   = "error"
	runStatusLost    = "lost"

	advisoryUnlockTimeout = 3 * time.Second
)

var (
	// ErrEmptyDatabaseURL reports a blank PostgreSQL connection URL.
	ErrEmptyDatabaseURL = errors.New("database URL is required")
	// ErrProbeFailed reports an unexpected result from the startup DB probe.
	ErrProbeFailed = errors.New("database health probe returned unexpected result")
	// ErrValueOutOfRange reports an integer value outside PostgreSQL column bounds.
	ErrValueOutOfRange = errors.New("integer value out of database column range")
	// ErrLostRun reports a review run that was interrupted when a daemon exited
	// unexpectedly and could not be reattached on restart.
	ErrLostRun = errors.New("review run lost")
)

// SavedError carries the persisted error message of a failed historical run.
type SavedError struct {
	message string
}

// NewSavedError constructs a SavedError carrying message.
func NewSavedError(message string) SavedError { return SavedError{message: message} }

// Error returns the persisted error text.
func (e SavedError) Error() string { return e.message }

// LostError carries the persisted recovery reason for a run lost across a
// daemon crash or restart. It unwraps to ErrLostRun.
type LostError struct {
	message string
}

// NewLostError constructs a LostError carrying message.
func NewLostError(message string) LostError { return LostError{message: message} }

// Error returns the persisted lost-run explanation.
func (e LostError) Error() string { return e.message }

// Unwrap lets callers match ErrLostRun via errors.Is.
func (e LostError) Unwrap() error { return ErrLostRun }

// DaemonInstance describes a registered background daemon in PostgreSQL.
type DaemonInstance struct {
	DaemonID      string
	PID           int
	ProcStartTime string
	SocketPath    string
	ConfigHash    string
	WorkDir       string
	StartedAt     time.Time
	HeartbeatAt   time.Time
}

// ReconcileReport summarizes stale pending or running rows recovered after a
// previous daemon crashed or exited unexpectedly.
type ReconcileReport struct {
	LostRuns      int
	LostQueued    int
	KilledOrphans int
	TaskIDs       []uint64
}

// Store owns the PostgreSQL connection pool and typed sqlc queries for review
// task history and daemon coordination.
type Store struct {
	pool    *pgxpool.Pool
	queries *dbsqlc.Queries
}

// Open connects to PostgreSQL, probes connectivity, runs embedded goose
// migrations, and verifies the migrated tables are readable before returning.
// Any error closes the pool so callers can fail fast on startup.
func Open(ctx context.Context, databaseURL string) (*Store, error) {
	dsn := strings.TrimSpace(databaseURL)
	if dsn == "" {
		return nil, ErrEmptyDatabaseURL
	}

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("open database pool: %w", err)
	}

	if err := probeConnection(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	if err := runMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}

	queries := dbsqlc.New(pool)
	if _, err := queries.ProbeReviewTables(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("verify migrated review tables: %w", err)
	}

	return &Store{
		pool:    pool,
		queries: queries,
	}, nil
}

// Close releases all pooled database connections.
func (s *Store) Close() {
	if s == nil || s.pool == nil {
		return
	}
	s.pool.Close()
}

// AcquireDaemonLock attempts to acquire a session-scoped PostgreSQL advisory
// lock on a dedicated connection so at most one daemon owns this database at a
// time. When acquired is true, callers must invoke release on shutdown.
func (s *Store) AcquireDaemonLock(ctx context.Context, key int64) (func(), bool, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("acquire daemon lock connection: %w", err)
	}

	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil {
		conn.Release()
		return nil, false, fmt.Errorf("try daemon advisory lock: %w", err)
	}
	if !locked {
		conn.Release()
		return nil, false, nil
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			unlockCtx, cancel := context.WithTimeout(context.Background(), advisoryUnlockTimeout)
			defer cancel()
			_, _ = conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", key)
			conn.Release()
		})
	}
	return release, true, nil
}

// RegisterDaemon records a live daemon instance in daemon_instances.
func (s *Store) RegisterDaemon(ctx context.Context, d DaemonInstance) error {
	pid, err := intToInt32(d.PID)
	if err != nil {
		return fmt.Errorf("daemon pid %d: %w", d.PID, err)
	}
	started := d.StartedAt.UTC()
	if started.IsZero() {
		started = time.Now().UTC()
	}
	heartbeat := d.HeartbeatAt.UTC()
	if heartbeat.IsZero() {
		heartbeat = started
	}
	if err := s.queries.RegisterDaemonInstance(ctx, dbsqlc.RegisterDaemonInstanceParams{
		DaemonID:      d.DaemonID,
		Pid:           pid,
		ProcStartTime: d.ProcStartTime,
		SocketPath:    d.SocketPath,
		ConfigHash:    d.ConfigHash,
		WorkDir:       d.WorkDir,
		StartedAt:     started,
		HeartbeatAt:   heartbeat,
	}); err != nil {
		return fmt.Errorf("register daemon %s: %w", d.DaemonID, err)
	}
	return nil
}

// HeartbeatDaemon updates heartbeat_at for an active daemon instance.
func (s *Store) HeartbeatDaemon(ctx context.Context, daemonID string, at time.Time) error {
	if err := s.queries.HeartbeatDaemonInstance(ctx, dbsqlc.HeartbeatDaemonInstanceParams{
		HeartbeatAt: at.UTC(),
		DaemonID:    daemonID,
	}); err != nil {
		return fmt.Errorf("heartbeat daemon %s: %w", daemonID, err)
	}
	return nil
}

// StopDaemon marks daemonID stopped in daemon_instances.
func (s *Store) StopDaemon(ctx context.Context, daemonID string, at time.Time) error {
	if err := s.queries.StopDaemonInstance(ctx, dbsqlc.StopDaemonInstanceParams{
		StoppedAt: optionalUTC(at),
		DaemonID:  daemonID,
	}); err != nil {
		return fmt.Errorf("stop daemon %s: %w", daemonID, err)
	}
	return nil
}

// GetActiveDaemon returns the most recently heartbeated unstopped daemon row,
// if one exists.
func (s *Store) GetActiveDaemon(ctx context.Context) (DaemonInstance, bool, error) {
	row, err := s.queries.GetActiveDaemonInstance(ctx)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return DaemonInstance{}, false, nil
		}
		return DaemonInstance{}, false, fmt.Errorf("get active daemon: %w", err)
	}
	return DaemonInstance{
		DaemonID:      row.DaemonID,
		PID:           int(row.Pid),
		ProcStartTime: row.ProcStartTime,
		SocketPath:    row.SocketPath,
		ConfigHash:    row.ConfigHash,
		WorkDir:       row.WorkDir,
		StartedAt:     row.StartedAt,
		HeartbeatAt:   row.HeartbeatAt,
	}, true, nil
}

// SaveTask upserts a task and all of its runs atomically in a single
// transaction.
func (s *Store) SaveTask(ctx context.Context, t loop.Task) error {
	return s.SaveTaskForDaemon(ctx, "", t)
}

// SaveTaskForDaemon upserts a task and all of its runs atomically in a single
// transaction, attributing active runs to daemonID when non-empty.
func (s *Store) SaveTaskForDaemon(ctx context.Context, daemonID string, t loop.Task) error {
	taskID, err := uint64ToInt64(t.ID())
	if err != nil {
		return fmt.Errorf("task id %d: %w", t.ID(), err)
	}
	prNum, err := intToInt32(t.PR().Number())
	if err != nil {
		return fmt.Errorf("pr number %d: %w", t.PR().Number(), err)
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadWrite})
	if err != nil {
		return fmt.Errorf("begin save task tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.queries.WithTx(tx)
	repo := t.PR().Repo()
	if err := qtx.UpsertReviewTask(ctx, dbsqlc.UpsertReviewTaskParams{
		ID:         taskID,
		RepoID:     repo.ID(),
		RepoOwner:  repo.Owner(),
		RepoName:   repo.Name(),
		RepoUrl:    repo.URL(),
		PrNumber:   prNum,
		PrTitle:    t.PR().Title(),
		PrAuthor:   t.PR().Author(),
		EnqueuedAt: t.EnqueuedAt().UTC(),
	}); err != nil {
		return fmt.Errorf("upsert review task %d: %w", t.ID(), err)
	}

	var daemonPtr *string
	if daemonID != "" {
		d := daemonID
		daemonPtr = &d
	}

	for i, run := range t.Runs() {
		runIdx, err := intToInt32(i)
		if err != nil {
			return fmt.Errorf("run index %d: %w", i, err)
		}
		printed, err := intToInt32(max(0, run.Printed()))
		if err != nil {
			return fmt.Errorf("run printed %d: %w", run.Printed(), err)
		}
		var errText *string
		if runErr := run.Err(); runErr != nil {
			msg := runErr.Error()
			errText = &msg
		}
		if err := qtx.UpsertReviewRun(ctx, dbsqlc.UpsertReviewRunParams{
			TaskID:        taskID,
			RunIndex:      runIdx,
			PromptPath:    run.Prompt().String(),
			Model:         run.Model(),
			Status:        dbStatusForRun(run),
			DaemonID:      daemonPtr,
			Pid:           nil,
			Pgid:          nil,
			ProcStartTime: nil,
			StartedAt:     optionalUTC(run.StartedAt()),
			FinishedAt:    optionalUTC(run.FinishedAt()),
			Printed:       printed,
			ErrorText:     errText,
		}); err != nil {
			return fmt.Errorf("upsert review run %d[%d]: %w", t.ID(), i, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit save task %d: %w", t.ID(), err)
	}
	return nil
}

// RecordRunProcess records the live OS subprocess identity for a running task
// run so crash recovery can verify or safely reap orphaned processes.
func (s *Store) RecordRunProcess(ctx context.Context, taskID uint64, runIndex int, daemonID string, info loop.ProcessInfo) error {
	dbTaskID, err := uint64ToInt64(taskID)
	if err != nil {
		return fmt.Errorf("record process task id %d: %w", taskID, err)
	}
	dbRunIndex, err := intToInt32(runIndex)
	if err != nil {
		return fmt.Errorf("record process run index %d: %w", runIndex, err)
	}
	pid32, err := intToInt32(info.PID)
	if err != nil {
		return fmt.Errorf("record process pid %d: %w", info.PID, err)
	}
	pgid32, err := intToInt32(info.PGID)
	if err != nil {
		return fmt.Errorf("record process pgid %d: %w", info.PGID, err)
	}

	var daemonPtr *string
	if daemonID != "" {
		d := daemonID
		daemonPtr = &d
	}
	var startPtr *string
	if info.StartTime != "" {
		st := info.StartTime
		startPtr = &st
	}

	if err := s.queries.RecordReviewRunProcess(ctx, dbsqlc.RecordReviewRunProcessParams{
		DaemonID:      daemonPtr,
		Pid:           &pid32,
		Pgid:          &pgid32,
		ProcStartTime: startPtr,
		TaskID:        dbTaskID,
		RunIndex:      dbRunIndex,
	}); err != nil {
		return fmt.Errorf("record process for task %d[%d]: %w", taskID, runIndex, err)
	}
	return nil
}

// ReconcileStaleRuns closes out any unstopped previous daemon instances and
// reconciles any runs still marked pending or running from an earlier daemon.
// When a stale running row recorded a verified OS PID and start time,
// reapOrphan is invoked to terminate any surviving orphaned subprocess before
// marking the run lost.
func (s *Store) ReconcileStaleRuns(
	ctx context.Context,
	currentDaemonID string,
	reapOrphan func(pid int, startTime string) (killed bool, err error),
) (ReconcileReport, error) {
	now := time.Now().UTC()
	if err := s.queries.StopOtherDaemonInstances(ctx, dbsqlc.StopOtherDaemonInstancesParams{
		StoppedAt:       &now,
		CurrentDaemonID: currentDaemonID,
	}); err != nil {
		return ReconcileReport{}, fmt.Errorf("mark stale daemons stopped: %w", err)
	}

	rows, err := s.queries.ListActiveReviewRuns(ctx)
	if err != nil {
		return ReconcileReport{}, fmt.Errorf("list active review runs: %w", err)
	}

	var (
		report    ReconcileReport
		seenTasks = make(map[uint64]struct{})
	)
	for _, row := range rows {
		if currentDaemonID != "" && row.DaemonID != nil && *row.DaemonID == currentDaemonID {
			continue
		}

		reason := "lost: daemon stopped before run finished"
		switch row.Status {
		case runStatusPending:
			reason = "lost: daemon stopped while task was queued"
			report.LostQueued++
		case runStatusRunning:
			if row.Pid != nil && *row.Pid > 1 && row.ProcStartTime != nil && *row.ProcStartTime != "" && reapOrphan != nil {
				killed, reapErr := reapOrphan(int(*row.Pid), *row.ProcStartTime)
				switch {
				case reapErr != nil:
					reason = fmt.Sprintf("lost: daemon crashed mid-run (orphan cleanup failed: %v)", reapErr)
				case killed:
					report.KilledOrphans++
					reason = "lost: daemon crashed mid-run (orphaned subprocess terminated)"
				default:
					reason = "lost: daemon stopped before run finished"
				}
			} else if row.Pid == nil {
				reason = "lost: daemon stopped while starting run"
			}
		}

		updated, err := s.queries.MarkReviewRunLost(ctx, dbsqlc.MarkReviewRunLostParams{
			FinishedAt: &now,
			ErrorText:  &reason,
			TaskID:     row.TaskID,
			RunIndex:   row.RunIndex,
		})
		if err != nil {
			return report, fmt.Errorf("mark run %d[%d] lost: %w", row.TaskID, row.RunIndex, err)
		}
		if updated == 0 {
			continue
		}
		report.LostRuns++
		if tid, convErr := int64ToUint64(row.TaskID); convErr == nil {
			if _, ok := seenTasks[tid]; !ok {
				seenTasks[tid] = struct{}{}
				report.TaskIDs = append(report.TaskIDs, tid)
			}
		}
	}

	return report, nil
}

// LoadTasks returns all persisted tasks in chronological enqueue order along
// with the highest stored task ID so a new Loop can continue monotonically.
func (s *Store) LoadTasks(ctx context.Context) ([]loop.Task, uint64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("begin load tasks tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := s.queries.WithTx(tx)
	taskRows, err := qtx.ListReviewTasks(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list review tasks: %w", err)
	}
	runRows, err := qtx.ListReviewRuns(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("list review runs: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("commit load tasks tx: %w", err)
	}

	runsByTask := make(map[int64][]loop.Run, len(taskRows))
	for _, row := range runRows {
		var runErr error
		if row.ErrorText != nil {
			if row.Status == runStatusLost {
				runErr = LostError{message: *row.ErrorText}
			} else {
				runErr = SavedError{message: *row.ErrorText}
			}
		} else if row.Status == runStatusLost {
			runErr = LostError{message: "lost: daemon stopped before run finished"}
		}
		runsByTask[row.TaskID] = append(runsByTask[row.TaskID], loop.RestoreRun(
			prompt.Saved(row.PromptPath),
			row.Model,
			derefTime(row.StartedAt),
			derefTime(row.FinishedAt),
			int(row.Printed),
			runErr,
		))
	}

	tasks := make([]loop.Task, 0, len(taskRows))
	var maxID uint64
	for _, row := range taskRows {
		id, err := int64ToUint64(row.ID)
		if err != nil {
			return nil, 0, fmt.Errorf("stored task id %d: %w", row.ID, err)
		}
		repo, err := trigger.NewRepo(row.RepoID, row.RepoOwner, row.RepoName, row.RepoUrl)
		if err != nil {
			return nil, 0, fmt.Errorf("stored repo for task %d: %w", row.ID, err)
		}
		pr, err := trigger.NewPullRequest(repo, int(row.PrNumber))
		if err != nil {
			return nil, 0, fmt.Errorf("stored pull request for task %d: %w", row.ID, err)
		}
		pr = pr.WithTitle(row.PrTitle).WithAuthor(row.PrAuthor)
		tasks = append(tasks, loop.RestoreTask(id, pr, row.EnqueuedAt, runsByTask[row.ID]))
		if id > maxID {
			maxID = id
		}
	}
	return tasks, maxID, nil
}

// DeleteTasks deletes the given task IDs (and cascades to their review_runs)
// and returns the number of task rows removed.
func (s *Store) DeleteTasks(ctx context.Context, ids []uint64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	dbIDs := make([]int64, 0, len(ids))
	for _, id := range ids {
		dbID, err := uint64ToInt64(id)
		if err != nil {
			return 0, fmt.Errorf("delete task id %d: %w", id, err)
		}
		dbIDs = append(dbIDs, dbID)
	}
	removed, err := s.queries.DeleteReviewTasks(ctx, dbIDs)
	if err != nil {
		return 0, fmt.Errorf("delete review tasks: %w", err)
	}
	return removed, nil
}

func dbStatusForRun(run loop.Run) string {
	if run.Err() != nil && errors.Is(run.Err(), ErrLostRun) {
		return runStatusLost
	}
	switch run.Status() {
	case loop.StatusPending:
		return runStatusPending
	case loop.StatusRunning:
		return runStatusRunning
	case loop.StatusSuccess:
		return runStatusSuccess
	case loop.StatusError:
		return runStatusError
	}
	return runStatusError
}

func probeConnection(ctx context.Context, pool *pgxpool.Pool) error {
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	var one int
	if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("probe database: %w", err)
	}
	if one != 1 {
		return fmt.Errorf("%w: got %d", ErrProbeFailed, one)
	}
	return nil
}

func runMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	sub, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("open embedded migrations: %w", err)
	}
	names, err := fs.Glob(sub, "*.sql")
	if err != nil {
		return fmt.Errorf("list embedded migrations: %w", err)
	}
	for _, name := range names {
		if _, err := goose.NumericComponent(name); err != nil {
			return fmt.Errorf("invalid migration filename %q: %w", name, err)
		}
	}

	// OpenDBFromPool borrows the caller's pool; Close releases the database/sql
	// wrapper without closing pool.
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { _ = sqlDB.Close() }()

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, sub)
	if err != nil {
		return fmt.Errorf("initialize goose provider: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply goose migrations: %w", err)
	}
	return nil
}

func optionalUTC(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func derefTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func uint64ToInt64(v uint64) (int64, error) {
	if v > math.MaxInt64 {
		return 0, fmt.Errorf("%d: %w", v, ErrValueOutOfRange)
	}
	return int64(v), nil
}

func int64ToUint64(v int64) (uint64, error) {
	if v < 0 {
		return 0, fmt.Errorf("%d: %w", v, ErrValueOutOfRange)
	}
	return uint64(v), nil
}

func intToInt32(v int) (int32, error) {
	if v < math.MinInt32 || v > math.MaxInt32 {
		return 0, fmt.Errorf("%d: %w", v, ErrValueOutOfRange)
	}
	return int32(v), nil
}
