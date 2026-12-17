-- +goose Up
CREATE TABLE review_tasks (
    id BIGINT PRIMARY KEY,
    repo_id BIGINT NOT NULL DEFAULT 0,
    repo_owner TEXT NOT NULL,
    repo_name TEXT NOT NULL,
    repo_url TEXT NOT NULL,
    pr_number INTEGER NOT NULL CHECK (pr_number > 0),
    pr_title TEXT NOT NULL DEFAULT '',
    pr_author TEXT NOT NULL DEFAULT '',
    enqueued_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE review_runs (
    task_id BIGINT NOT NULL REFERENCES review_tasks (id) ON DELETE CASCADE,
    run_index INTEGER NOT NULL CHECK (run_index >= 0),
    prompt_path TEXT NOT NULL,
    model TEXT NOT NULL,
    started_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    printed INTEGER NOT NULL DEFAULT 0 CHECK (printed >= 0),
    error_text TEXT,
    PRIMARY KEY (task_id, run_index)
);

CREATE INDEX review_tasks_enqueued_at_idx ON review_tasks (enqueued_at DESC, id DESC);

-- +goose Down
DROP TABLE review_runs;
DROP TABLE review_tasks;
