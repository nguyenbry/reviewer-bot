-- name: UpsertReviewTask :exec
INSERT INTO review_tasks (
    id,
    repo_id,
    repo_owner,
    repo_name,
    repo_url,
    pr_number,
    pr_title,
    pr_author,
    enqueued_at
) VALUES (
    @id,
    @repo_id,
    @repo_owner,
    @repo_name,
    @repo_url,
    @pr_number,
    @pr_title,
    @pr_author,
    @enqueued_at
)
ON CONFLICT (id) DO UPDATE SET
    repo_id = EXCLUDED.repo_id,
    repo_owner = EXCLUDED.repo_owner,
    repo_name = EXCLUDED.repo_name,
    repo_url = EXCLUDED.repo_url,
    pr_number = EXCLUDED.pr_number,
    pr_title = EXCLUDED.pr_title,
    pr_author = EXCLUDED.pr_author,
    enqueued_at = EXCLUDED.enqueued_at;

-- name: UpsertReviewRun :exec
INSERT INTO review_runs (
    task_id,
    run_index,
    prompt_path,
    model,
    status,
    daemon_id,
    pid,
    pgid,
    proc_start_time,
    started_at,
    finished_at,
    printed,
    error_text
) VALUES (
    @task_id,
    @run_index,
    @prompt_path,
    @model,
    @status,
    @daemon_id,
    @pid,
    @pgid,
    @proc_start_time,
    @started_at,
    @finished_at,
    @printed,
    @error_text
)
ON CONFLICT (task_id, run_index) DO UPDATE SET
    prompt_path = EXCLUDED.prompt_path,
    model = EXCLUDED.model,
    status = EXCLUDED.status,
    daemon_id = COALESCE(EXCLUDED.daemon_id, review_runs.daemon_id),
    pid = CASE
        WHEN EXCLUDED.status IN ('success', 'error', 'lost') THEN NULL
        ELSE COALESCE(EXCLUDED.pid, review_runs.pid)
    END,
    pgid = CASE
        WHEN EXCLUDED.status IN ('success', 'error', 'lost') THEN NULL
        ELSE COALESCE(EXCLUDED.pgid, review_runs.pgid)
    END,
    proc_start_time = CASE
        WHEN EXCLUDED.status IN ('success', 'error', 'lost') THEN NULL
        ELSE COALESCE(EXCLUDED.proc_start_time, review_runs.proc_start_time)
    END,
    started_at = COALESCE(EXCLUDED.started_at, review_runs.started_at),
    finished_at = EXCLUDED.finished_at,
    printed = EXCLUDED.printed,
    error_text = EXCLUDED.error_text;

-- name: RecordReviewRunProcess :exec
UPDATE review_runs
SET daemon_id = @daemon_id,
    pid = @pid,
    pgid = @pgid,
    proc_start_time = @proc_start_time
WHERE task_id = @task_id
  AND run_index = @run_index
  AND status = 'running';

-- name: ListActiveReviewRuns :many
SELECT
    task_id,
    run_index,
    status,
    daemon_id,
    pid,
    pgid,
    proc_start_time
FROM review_runs
WHERE status IN ('pending', 'running')
ORDER BY task_id ASC, run_index ASC;

-- name: MarkReviewRunLost :execrows
UPDATE review_runs
SET status = 'lost',
    finished_at = COALESCE(finished_at, @finished_at),
    error_text = @error_text,
    pid = NULL,
    pgid = NULL,
    proc_start_time = NULL
WHERE task_id = @task_id
  AND run_index = @run_index
  AND status IN ('pending', 'running');

-- name: ListReviewTasks :many
SELECT
    id,
    repo_id,
    repo_owner,
    repo_name,
    repo_url,
    pr_number,
    pr_title,
    pr_author,
    enqueued_at
FROM review_tasks
ORDER BY enqueued_at ASC, id ASC;

-- name: ListReviewRuns :many
SELECT
    task_id,
    run_index,
    prompt_path,
    model,
    status,
    started_at,
    finished_at,
    printed,
    error_text
FROM review_runs
ORDER BY task_id ASC, run_index ASC;

-- name: DeleteReviewTasks :execrows
DELETE FROM review_tasks
WHERE id = ANY(@ids::bigint[]);

-- name: RegisterDaemonInstance :exec
INSERT INTO daemon_instances (
    daemon_id,
    pid,
    proc_start_time,
    socket_path,
    config_hash,
    work_dir,
    started_at,
    heartbeat_at
) VALUES (
    @daemon_id,
    @pid,
    @proc_start_time,
    @socket_path,
    @config_hash,
    @work_dir,
    @started_at,
    @heartbeat_at
);

-- name: HeartbeatDaemonInstance :exec
UPDATE daemon_instances
SET heartbeat_at = @heartbeat_at
WHERE daemon_id = @daemon_id
  AND stopped_at IS NULL;

-- name: StopDaemonInstance :exec
UPDATE daemon_instances
SET stopped_at = @stopped_at
WHERE daemon_id = @daemon_id
  AND stopped_at IS NULL;

-- name: StopOtherDaemonInstances :exec
UPDATE daemon_instances
SET stopped_at = @stopped_at
WHERE daemon_id <> @current_daemon_id
  AND stopped_at IS NULL;

-- name: GetActiveDaemonInstance :one
SELECT
    daemon_id,
    pid,
    proc_start_time,
    socket_path,
    config_hash,
    work_dir,
    started_at,
    heartbeat_at
FROM daemon_instances
WHERE stopped_at IS NULL
ORDER BY heartbeat_at DESC
LIMIT 1;

-- name: ProbeReviewTables :one
SELECT
    (SELECT COUNT(*) FROM review_tasks) AS task_count,
    (SELECT COUNT(*) FROM review_runs) AS run_count,
    (SELECT COUNT(*) FROM daemon_instances) AS daemon_count;
