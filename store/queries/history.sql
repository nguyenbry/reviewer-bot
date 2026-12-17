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
    started_at,
    finished_at,
    printed,
    error_text
) VALUES (
    @task_id,
    @run_index,
    @prompt_path,
    @model,
    @started_at,
    @finished_at,
    @printed,
    @error_text
)
ON CONFLICT (task_id, run_index) DO UPDATE SET
    prompt_path = EXCLUDED.prompt_path,
    model = EXCLUDED.model,
    started_at = EXCLUDED.started_at,
    finished_at = EXCLUDED.finished_at,
    printed = EXCLUDED.printed,
    error_text = EXCLUDED.error_text;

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
    started_at,
    finished_at,
    printed,
    error_text
FROM review_runs
ORDER BY task_id ASC, run_index ASC;

-- name: DeleteReviewTasks :execrows
DELETE FROM review_tasks
WHERE id = ANY(@ids::bigint[]);

-- name: ProbeReviewTables :one
SELECT
    (SELECT COUNT(*) FROM review_tasks) AS task_count,
    (SELECT COUNT(*) FROM review_runs) AS run_count;
