// Package store persists review task history in PostgreSQL using pgx,
// sqlc-generated queries, and embedded runtime goose migrations.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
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

var (
	// ErrEmptyDatabaseURL reports a blank PostgreSQL connection URL.
	ErrEmptyDatabaseURL = errors.New("database URL is required")
	// ErrProbeFailed reports an unexpected result from the startup DB probe.
	ErrProbeFailed = errors.New("database health probe returned unexpected result")
	// ErrValueOutOfRange reports an integer value outside PostgreSQL column bounds.
	ErrValueOutOfRange = errors.New("integer value out of database column range")
)

// SavedError carries the persisted error message of a failed historical run.
type SavedError struct {
	message string
}

// Error returns the persisted error text.
func (e SavedError) Error() string { return e.message }

// Store owns the PostgreSQL connection pool and typed sqlc queries for review
// task history.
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

// SaveTask upserts a task and all of its runs atomically in a single
// transaction.
func (s *Store) SaveTask(ctx context.Context, t loop.Task) error {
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
			TaskID:     taskID,
			RunIndex:   runIdx,
			PromptPath: run.Prompt().String(),
			Model:      run.Model(),
			StartedAt:  optionalUTC(run.StartedAt()),
			FinishedAt: optionalUTC(run.FinishedAt()),
			Printed:    printed,
			ErrorText:  errText,
		}); err != nil {
			return fmt.Errorf("upsert review run %d[%d]: %w", t.ID(), i, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit save task %d: %w", t.ID(), err)
	}
	return nil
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
			runErr = SavedError{message: *row.ErrorText}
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
