package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/nguyenbry/reviewer-bot/loop"
	"github.com/nguyenbry/reviewer-bot/prompt"
	"github.com/nguyenbry/reviewer-bot/trigger"
)

const (
	testPostgresImage     = "postgres:18-alpine"
	testStartupTimeout    = 60 * time.Second
	testContainerShutdown = 15 * time.Second
)

var (
	sharedAdminDSN string
	dbSeq          atomic.Int64

	errSampleFailure = errors.New("exit status 1: rate limited")
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), testStartupTimeout)
	container, err := tcpostgres.Run(ctx, testPostgresImage,
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("password"),
		tcpostgres.WithDatabase("postgres"),
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(testStartupTimeout),
		),
	)
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start postgres testcontainer: %v\n", err)
		os.Exit(1)
	}

	dsn, err := container.ConnectionString(context.Background(), "sslmode=disable")
	if err != nil {
		fmt.Fprintf(os.Stderr, "postgres connection string: %v\n", err)
		_ = container.Terminate(context.Background())
		os.Exit(1)
	}
	sharedAdminDSN = dsn

	code := m.Run()

	stopCtx, stopCancel := context.WithTimeout(context.Background(), testContainerShutdown)
	_ = container.Terminate(stopCtx)
	stopCancel()

	os.Exit(code)
}

// newTestDatabase creates an isolated empty database inside the shared Postgres
// container and drops it on test cleanup.
func newTestDatabase(t *testing.T) string {
	t.Helper()

	dbName := fmt.Sprintf("reviewer_bot_test_%d", dbSeq.Add(1))
	execAdminSQL(t, t.Context(), "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize())

	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), testContainerShutdown)
		defer cancel()
		conn, err := pgx.Connect(dropCtx, sharedAdminDSN)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(dropCtx) }()
		_, _ = conn.Exec(dropCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
	})

	u, err := url.Parse(sharedAdminDSN)
	if err != nil {
		t.Fatalf("parse admin dsn: %v", err)
	}
	u.Path = "/" + dbName
	return u.String()
}

func execAdminSQL(t *testing.T, ctx context.Context, query string) {
	t.Helper()
	conn, err := pgx.Connect(ctx, sharedAdminDSN)
	if err != nil {
		t.Fatalf("connect admin db: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(ctx, query); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func mustTestPR(t *testing.T, repoID int64, owner, name string, number int, title, author string) trigger.PullRequest {
	t.Helper()
	repo, err := trigger.NewRepo(repoID, owner, name, "https://github.com/"+owner+"/"+name)
	if err != nil {
		t.Fatalf("NewRepo: %v", err)
	}
	pr, err := trigger.NewPullRequest(repo, number)
	if err != nil {
		t.Fatalf("NewPullRequest: %v", err)
	}
	return pr.WithTitle(title).WithAuthor(author)
}

func TestOpenFailsFastOnEmptyMalformedOrUnreachableURL(t *testing.T) {
	t.Parallel()

	if _, err := Open(t.Context(), "   "); !errors.Is(err, ErrEmptyDatabaseURL) {
		t.Fatalf("Open(blank) error = %v, want ErrEmptyDatabaseURL", err)
	}

	if _, err := Open(t.Context(), "postgres://[::1"); err == nil {
		t.Fatal("Open(malformed) succeeded, want error")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := Open(ctx, "postgres://postgres:password@127.0.0.1:1/nope?sslmode=disable"); err == nil {
		t.Fatal("Open(unreachable) succeeded, want connection probe failure")
	}
}

func TestOpenRunsRuntimeGooseMigrationsIdempotently(t *testing.T) {
	t.Parallel()

	dsn := newTestDatabase(t)

	first, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("first Open() error = %v", err)
	}
	defer first.Close()

	// Verify goose recorded the migration version.
	var versions int
	if err := first.pool.QueryRow(t.Context(), "SELECT COUNT(*) FROM goose_db_version WHERE version_id > 0").Scan(&versions); err != nil {
		t.Fatalf("query goose_db_version: %v", err)
	}
	if versions != 1 {
		t.Fatalf("applied goose migrations = %d, want 1", versions)
	}

	// Opening a second time on the already-migrated DB must succeed cleanly.
	second, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("second Open() error = %v", err)
	}
	defer second.Close()

	tasks, maxID, err := second.LoadTasks(t.Context())
	if err != nil {
		t.Fatalf("LoadTasks() on empty DB error = %v", err)
	}
	if len(tasks) != 0 || maxID != 0 {
		t.Fatalf("LoadTasks() = (%d tasks, maxID=%d), want empty", len(tasks), maxID)
	}
}

func TestSaveAndLoadTasksRoundTripAcrossRestart(t *testing.T) {
	t.Parallel()

	dsn := newTestDatabase(t)
	st, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	base := time.Date(2026, time.May, 12, 14, 30, 0, 123456000, time.UTC)
	task1 := loop.RestoreTask(
		5,
		mustTestPR(t, 98765, "acme", "api", 101, "Retry expired upload tokens", "maya"),
		base,
		[]loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/review.md"), "gemini-4-neon-xhigh", base.Add(time.Second), base.Add(15*time.Second), 42, nil),
			loop.RestoreRun(prompt.Saved("prompts/deleted-later.md"), "claude-opus-5-5", base.Add(time.Second), base.Add(22*time.Second), 19, errSampleFailure),
		},
	)
	task2 := loop.RestoreTask(
		12,
		mustTestPR(t, 54321, "acme", "web", 204, "Show dates in reader timezone", "theo"),
		base.Add(5*time.Minute),
		[]loop.Run{
			loop.RestoreRun(prompt.Saved("prompts/review.md"), "gpt-6.3-astra", base.Add(5*time.Minute+2*time.Second), base.Add(6*time.Minute), 7, nil),
		},
	)

	if err := st.SaveTask(t.Context(), task2); err != nil {
		t.Fatalf("SaveTask(task2) error = %v", err)
	}
	if err := st.SaveTask(t.Context(), task1); err != nil {
		t.Fatalf("SaveTask(task1) error = %v", err)
	}
	// Saving the same task ID twice must upsert cleanly without duplicating runs.
	if err := st.SaveTask(t.Context(), task1); err != nil {
		t.Fatalf("SaveTask(task1 upsert) error = %v", err)
	}
	st.Close()

	// Simulate an app restart with a brand new Store.
	restarted, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("restarted Open() error = %v", err)
	}
	defer restarted.Close()

	got, maxID, err := restarted.LoadTasks(t.Context())
	if err != nil {
		t.Fatalf("LoadTasks() error = %v", err)
	}
	if maxID != 12 {
		t.Fatalf("maxID = %d, want 12", maxID)
	}
	if len(got) != 2 {
		t.Fatalf("len(tasks) = %d, want 2", len(got))
	}

	// Chronological order: task1 (enqueued earlier) then task2.
	g1 := got[0]
	if g1.ID() != 5 || g1.PR().Repo().ID() != 98765 || g1.PR().Repo().FullName() != "acme/api" ||
		g1.PR().Repo().URL() != "https://github.com/acme/api" || g1.PR().Number() != 101 ||
		g1.PR().Title() != "Retry expired upload tokens" || g1.PR().Author() != "maya" ||
		!g1.EnqueuedAt().Equal(base) || g1.Status() != loop.StatusError {
		t.Fatalf("task1 mismatch: id=%d pr=%+v enqueued=%v status=%s", g1.ID(), g1.PR(), g1.EnqueuedAt(), g1.Status())
	}
	runs1 := g1.Runs()
	if len(runs1) != 2 {
		t.Fatalf("len(task1.Runs) = %d, want 2", len(runs1))
	}
	if runs1[0].Prompt().String() != "prompts/review.md" || runs1[0].Prompt().Name() != "review.md" ||
		runs1[0].Model() != "gemini-4-neon-xhigh" || runs1[0].Printed() != 42 ||
		runs1[0].Status() != loop.StatusSuccess || runs1[0].Err() != nil ||
		!runs1[0].StartedAt().Equal(base.Add(time.Second)) || !runs1[0].FinishedAt().Equal(base.Add(15*time.Second)) {
		t.Fatalf("task1 run[0] mismatch: %+v", runs1[0])
	}
	if runs1[1].Prompt().String() != "prompts/deleted-later.md" || runs1[1].Prompt().Name() != "deleted-later.md" ||
		runs1[1].Model() != "claude-opus-5-5" || runs1[1].Printed() != 19 ||
		runs1[1].Status() != loop.StatusError || runs1[1].Err() == nil || runs1[1].Err().Error() != errSampleFailure.Error() {
		t.Fatalf("task1 run[1] mismatch: %+v", runs1[1])
	}

	g2 := got[1]
	if g2.ID() != 12 || g2.Status() != loop.StatusSuccess || len(g2.Runs()) != 1 || g2.Runs()[0].Model() != "gpt-6.3-astra" {
		t.Fatalf("task2 mismatch: id=%d status=%s runs=%+v", g2.ID(), g2.Status(), g2.Runs())
	}
}

func TestDeleteTasksRemovesSelectedAndCascadesRuns(t *testing.T) {
	t.Parallel()

	dsn := newTestDatabase(t)
	st, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer st.Close()

	base := time.Date(2026, time.May, 15, 9, 0, 0, 0, time.UTC)
	for i := uint64(1); i <= 3; i++ {
		ts := base.Add(time.Duration(i) * time.Minute)
		task := loop.RestoreTask(
			i,
			mustTestPR(t, 1, "acme", "app", int(100+i), fmt.Sprintf("PR %d", i), "maya"),
			ts,
			[]loop.Run{
				loop.RestoreRun(prompt.Saved("prompts/a.md"), "claude-opus-5-5", ts, ts.Add(10*time.Second), 3, nil),
				loop.RestoreRun(prompt.Saved("prompts/b.md"), "gpt-6.3-astra", ts, ts.Add(12*time.Second), 4, nil),
			},
		)
		if err := st.SaveTask(t.Context(), task); err != nil {
			t.Fatalf("SaveTask(%d) error = %v", i, err)
		}
	}

	removed, err := st.DeleteTasks(t.Context(), nil)
	if err != nil || removed != 0 {
		t.Fatalf("DeleteTasks(nil) = (%d, %v), want (0, nil)", removed, err)
	}

	removed, err = st.DeleteTasks(t.Context(), []uint64{1, 3, 999})
	if err != nil {
		t.Fatalf("DeleteTasks([1, 3, 999]) error = %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}

	remaining, maxID, err := st.LoadTasks(t.Context())
	if err != nil {
		t.Fatalf("LoadTasks() error = %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID() != 2 || maxID != 2 {
		t.Fatalf("remaining = %+v (maxID=%d), want only task 2", remaining, maxID)
	}

	var runCount int
	if err := st.pool.QueryRow(t.Context(), "SELECT COUNT(*) FROM review_runs").Scan(&runCount); err != nil {
		t.Fatalf("count review_runs: %v", err)
	}
	if runCount != 2 {
		t.Fatalf("review_runs count = %d, want 2 (deleted task runs should cascade)", runCount)
	}
}
