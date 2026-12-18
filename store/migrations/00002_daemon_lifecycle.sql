-- +goose Up
CREATE TABLE daemon_instances (
    daemon_id TEXT PRIMARY KEY,
    pid INTEGER NOT NULL CHECK (pid > 0),
    proc_start_time TEXT NOT NULL DEFAULT '',
    socket_path TEXT NOT NULL,
    config_hash TEXT NOT NULL,
    work_dir TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL,
    heartbeat_at TIMESTAMPTZ NOT NULL,
    stopped_at TIMESTAMPTZ
);

ALTER TABLE review_runs
    ADD COLUMN status TEXT NOT NULL DEFAULT 'pending',
    ADD COLUMN daemon_id TEXT,
    ADD COLUMN pid INTEGER,
    ADD COLUMN pgid INTEGER,
    ADD COLUMN proc_start_time TEXT;

UPDATE review_runs
SET status = CASE
    WHEN finished_at IS NOT NULL AND error_text IS NOT NULL THEN 'error'
    WHEN finished_at IS NOT NULL THEN 'success'
    WHEN started_at IS NOT NULL THEN 'running'
    ELSE 'pending'
END;

ALTER TABLE review_runs
    ADD CONSTRAINT review_runs_status_check
    CHECK (status IN ('pending', 'running', 'success', 'error', 'lost'));

CREATE INDEX review_runs_active_idx
    ON review_runs (status, daemon_id)
    WHERE status IN ('pending', 'running');

-- +goose Down
DROP INDEX IF EXISTS review_runs_active_idx;
ALTER TABLE review_runs
    DROP CONSTRAINT IF EXISTS review_runs_status_check,
    DROP COLUMN IF EXISTS proc_start_time,
    DROP COLUMN IF EXISTS pgid,
    DROP COLUMN IF EXISTS pid,
    DROP COLUMN IF EXISTS daemon_id,
    DROP COLUMN IF EXISTS status;
DROP TABLE IF EXISTS daemon_instances;
