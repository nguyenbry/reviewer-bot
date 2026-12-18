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
	if versions != 2 {
		t.Fatalf("applied goose migrations = %d, want 2", versions)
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

func TestDaemonRegistryAndAdvisoryLockExclusivity(t *testing.T) {
	t.Parallel()

	dsn := newTestDatabase(t)
	st1, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("Open(1): %v", err)
	}
	defer st1.Close()

	st2, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("Open(2): %v", err)
	}
	defer st2.Close()

	const lockKey int64 = 424242
	release1, ok1, err := st1.AcquireDaemonLock(t.Context(), lockKey)
	if err != nil || !ok1 {
		t.Fatalf("AcquireDaemonLock(1) = (%v, %v), want (true, nil)", ok1, err)
	}
	defer release1()

	release2, ok2, err := st2.AcquireDaemonLock(t.Context(), lockKey)
	if err != nil || ok2 {
		if release2 != nil {
			release2()
		}
		t.Fatalf("AcquireDaemonLock(2 while held) = (%v, %v), want (false, nil)", ok2, err)
	}

	if _, found, err := st1.GetActiveDaemon(t.Context()); err != nil || found {
		t.Fatalf("GetActiveDaemon(empty) = (%v, %v), want (false, nil)", found, err)
	}

	started := time.Date(2026, time.May, 20, 12, 0, 0, 0, time.UTC)
	want := DaemonInstance{
		DaemonID:      "daemon-alpha",
		PID:           99123,
		ProcStartTime: "Wed May 20 12:00:00 2026",
		SocketPath:    "/tmp/reviewer-bot/d.sock",
		ConfigHash:    "abc123",
		WorkDir:       "/tmp/work",
		StartedAt:     started,
		HeartbeatAt:   started,
	}
	if err := st1.RegisterDaemon(t.Context(), want); err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	hb := started.Add(15 * time.Second)
	if err := st1.HeartbeatDaemon(t.Context(), want.DaemonID, hb); err != nil {
		t.Fatalf("HeartbeatDaemon: %v", err)
	}

	got, found, err := st2.GetActiveDaemon(t.Context())
	if err != nil || !found {
		t.Fatalf("GetActiveDaemon: found=%v err=%v", found, err)
	}
	if got.DaemonID != want.DaemonID || got.PID != want.PID || got.SocketPath != want.SocketPath ||
		got.ConfigHash != want.ConfigHash || !got.HeartbeatAt.Equal(hb) {
		t.Fatalf("GetActiveDaemon = %+v, want %+v (hb=%v)", got, want, hb)
	}

	if err := st1.StopDaemon(t.Context(), want.DaemonID, hb.Add(time.Second)); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if _, found, err := st2.GetActiveDaemon(t.Context()); err != nil || found {
		t.Fatalf("GetActiveDaemon(after stop) = (%v, %v), want (false, nil)", found, err)
	}

	release1()
	release3, ok3, err := st2.AcquireDaemonLock(t.Context(), lockKey)
	if err != nil || !ok3 {
		t.Fatalf("AcquireDaemonLock(after release) = (%v, %v), want (true, nil)", ok3, err)
	}
	release3()
}

func TestReconcileStaleRunsHandlesPendingDeadPIDOrphanAndLeavesFinishedAlone(t *testing.T) {
	t.Parallel()

	dsn := newTestDatabase(t)
	st, err := Open(t.Context(), dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	base := time.Date(2026, time.May, 21, 10, 0, 0, 0, time.UTC)
	if err := st.RegisterDaemon(t.Context(), DaemonInstance{
		DaemonID:      "crashed-daemon",
		PID:           11111,
		ProcStartTime: "Thu May 21 10:00:00 2026",
		SocketPath:    "/tmp/old.sock",
		ConfigHash:    "old",
		WorkDir:       "/tmp",
		StartedAt:     base,
		HeartbeatAt:   base,
	}); err != nil {
		t.Fatalf("RegisterDaemon(old): %v", err)
	}

	// Task 1: finished cleanly before crash — must NOT be touched.
	tFinished := loop.RestoreTask(1, mustTestPR(t, 1, "acme", "app", 1, "Done", "maya"), base, []loop.Run{
		loop.RestoreRun(prompt.Saved("p.md"), "claude-opus-5-5", base, base.Add(10*time.Second), 5, nil),
	})
	// Task 2: still queued (pending) when daemon crashed.
	tPending := loop.RestoreTask(2, mustTestPR(t, 1, "other", "app", 2, "Queued", "theo"), base.Add(time.Minute), []loop.Run{
		loop.RestoreRun(prompt.Saved("p.md"), "gemini-4-neon-xhigh", time.Time{}, time.Time{}, 0, nil),
	})
	// Task 3: running with two runs: run[0] dead/recycled PID, run[1] surviving orphan PID.
	tRunning := loop.RestoreTask(3, mustTestPR(t, 1, "acme", "app", 3, "In flight", "priya"), base.Add(2*time.Minute), []loop.Run{
		loop.RestoreRun(prompt.Saved("a.md"), "claude-opus-5-5", base.Add(2*time.Minute), time.Time{}, 12, nil),
		loop.RestoreRun(prompt.Saved("b.md"), "gemini-4-neon-xhigh", base.Add(2*time.Minute), time.Time{}, 8, nil),
	})

	for _, tsk := range []loop.Task{tFinished, tPending, tRunning} {
		if err := st.SaveTaskForDaemon(t.Context(), "crashed-daemon", tsk); err != nil {
			t.Fatalf("SaveTaskForDaemon(%d): %v", tsk.ID(), err)
		}
	}
	if err := st.RecordRunProcess(t.Context(), 3, 0, "crashed-daemon", loop.ProcessInfo{PID: 22222, PGID: 22222, StartTime: "DEAD_TS"}); err != nil {
		t.Fatalf("RecordRunProcess(3[0]): %v", err)
	}
	if err := st.RecordRunProcess(t.Context(), 3, 1, "crashed-daemon", loop.ProcessInfo{PID: 33333, PGID: 33333, StartTime: "ALIVE_TS"}); err != nil {
		t.Fatalf("RecordRunProcess(3[1]): %v", err)
	}

	var inspected []int
	report, err := st.ReconcileStaleRuns(t.Context(), "new-daemon", func(pid int, startTime string) (bool, error) {
		inspected = append(inspected, pid)
		if pid == 33333 && startTime == "ALIVE_TS" {
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("ReconcileStaleRuns: %v", err)
	}
	if report.LostRuns != 3 || report.LostQueued != 1 || report.KilledOrphans != 1 || len(report.TaskIDs) != 2 {
		t.Fatalf("report = %+v, want LostRuns=3 LostQueued=1 KilledOrphans=1 len(TaskIDs)=2", report)
	}
	if len(inspected) != 2 || inspected[0] != 22222 || inspected[1] != 33333 {
		t.Fatalf("inspected PIDs = %v, want [22222 33333]", inspected)
	}

	// Old daemon instance should now be marked stopped.
	if _, found, err := st.GetActiveDaemon(t.Context()); err != nil || found {
		t.Fatalf("GetActiveDaemon after reconcile = (%v, %v), want (false, nil)", found, err)
	}

	loaded, _, err := st.LoadTasks(t.Context())
	if err != nil {
		t.Fatalf("LoadTasks: %v", err)
	}
	if len(loaded) != 3 {
		t.Fatalf("len(loaded) = %d, want 3", len(loaded))
	}
	if loaded[0].Status() != loop.StatusSuccess {
		t.Fatalf("finished task 1 status = %s, want success", loaded[0].Status())
	}
	for _, lostTask := range loaded[1:] {
		if lostTask.Status() != loop.StatusError {
			t.Fatalf("lost task %d status = %s, want error", lostTask.ID(), lostTask.Status())
		}
		for idx, run := range lostTask.Runs() {
			if !errors.Is(run.Err(), ErrLostRun) {
				t.Errorf("task %d run[%d] err = %v, want errors.Is(_, ErrLostRun)", lostTask.ID(), idx, run.Err())
			}
		}
	}
	if got := loaded[2].Runs()[1].Err().Error(); !errors.Is(loaded[2].Runs()[1].Err(), ErrLostRun) || got == "" {
		t.Fatalf("orphan run error = %q, want non-empty ErrLostRun", got)
	}
}
