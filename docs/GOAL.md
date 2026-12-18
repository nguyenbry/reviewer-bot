# Goal & Implementation Plan

`reviewer-bot` is a local terminal UI (TUI) that polls GitHub for pull requests becoming ready for review and runs a local command on this machine for each one, displaying all tasks and their live status in a clean, pretty interface.

## Current State (Implemented)

### Trigger (`trigger/`)

Owns all GitHub polling and PR readiness detection (lightweight GitHub REST client, PAT Bearer auth, single-page ETag / `If-None-Match` conditional requests, host-validated pagination, and per-repo startup baseline tracking).

- `Repo` and `PullRequest` value types with unexported fields, validating constructors, and `PullRequest.IdempotencyKey()` (`<owner>/<name>#<number>`).
- Synchronous `Poller.Poll(ctx) ([]PullRequest, error)` — owns no goroutines. The initial successful poll per repo snapshots open PRs (ready vs. draft) without emitting tasks; subsequent polls emit only newly opened non-draft PRs and draft → ready transitions.
- Transient GitHub API / network errors show in the TUI while polling continues.

### Tasks & Command Abstraction (`task/`)

A task is kicked off for a triggered PR and runs one local process per prompt file.

- **Command-agnostic runner interface:** Consumers depend on `loop.Runner` (`Model() string` and `Run(ctx, trigger.PullRequest, prompt.File, emit func(string)) error`) and `loop.Router` (`Select(trigger.PullRequest) Runner`). Multiple implementers plug in without changing the loop or queue. Each runner also exposes `RunningInString() string` (injected into prompts as `The PR number is <pr-number>. You're running in the \`<mode>\` mode. <message>`) and `Available(ctx) error` for startup probing.
- **Prompt files (`prompt/`):** `prompt.Open` checks a file at startup, and `prompt.File.Render` reads its text again for every run, replaces every `{{repo}}` with the pull request's `owner/repo`, and adds the PR number and mode. The loop passes the file into each run, so runners hold no prompt of their own.
- **`CommandRunner`:** Runs any arbitrary local command (includes `NewEchoRunner()` for `echo 1` testing) and captures bounded stderr.
- **`AgyRunner` (weight 2, `agy acp`):** Runs `agy acp --stdio --dangerously-skip-permissions` over ACP JSON-RPC (`initialize`, `session/new`, `session/set_model` for `gemini-4-neon-xhigh`, `session/prompt`), streams progress updates into the TUI, forwards incoming `session/request_permission` and `ask_question` prompts through `loop.AskFunc` to the TUI inbox, and fails loudly on JSON-RPC errors, abrupt EOF, unhandled permission requests, or `ERROR:`-prefixed responses.
- **`ClaudeRunner` (weight 1, `claude -p`):** Reads the same editable prompt message from `CLAUDE_PROMPT_FILE` fresh on every run and invokes `claude -p --dangerously-skip-permissions --model claude-opus-5-5 --effort xhigh --input-format stream-json --output-format stream-json --verbose --permission-prompts host`, sending the prompt on stdin, streaming NDJSON progress lines, routing any incoming `control_request` (`can_use_tool` / `AskUserQuestion`) through `loop.AskFunc`, and capturing a bounded 4 KiB stderr snippet plus `is_error: true` or `ERROR:`-prefixed results.
- **`CodexRunner` (weight 1, `codex exec`):** Reads the same editable prompt message from `CLAUDE_PROMPT_FILE` fresh on every run and invokes:
  ```text
  codex exec --dangerously-bypass-approvals-and-sandbox --ephemeral --skip-git-repo-check --model gpt-6.3-astra -c model_reasoning_effort="xhigh" --json "The PR number is <pr-number>. You're running in the `codex exec` mode. <message>"
  ```
  Connects stdin directly to `os.DevNull`, streams stdout JSONL (`thread.started`, `item.started`, `item.completed`, `turn.completed`, `turn.failed`) through `lineWriter` into concise progress lines, captures bounded 4 KiB stderr, and fails on `turn.failed` or an `ERROR:` prefixed final `agent_message`.
- **Timeout, quit & granular process-tree kill (`task/kill.go`):** Shared `runProcess` sets `SysProcAttr{Setpgid: true}`, a `cmd.Cancel` calling `killProcessTree(pid)` (which freezes discovered descendants and their PGIDs via `SIGSTOP`, re-scans `ps -axo pid=,ppid=,pgid=` once to catch mid-signal forks, and sends `SIGKILL` to every process group and PID including `setsid()` / new-PGID children), and `cmd.WaitDelay` so timeouts, daemon shutdown, or manual `Loop.KillTargets(ctx, targets...)` kills either a whole task (`KillTask`) or a single prompt run (`KillRun`, leaving sibling runs of the same PR running and immediately resolving only that run's pending question). Cancel causes (`loop.ErrKilled`) propagate cleanly via `context.Cause(ctx)`.
- **Status from process lifecycle & exit code:**
  - **Pending** — waiting in the in-memory queue for an available concurrency slot.
  - **Running** — currently executing (no exit code yet).
  - **Success** — process exited with status code `0`.
  - **Error** — process failed to start, timed out (`ErrTimedOut`), or exited non-zero (`*ExitError`).

### Concurrency, Queue & Idempotency (`loop/`)

- Consumer-defined interfaces: `Source` (`Poll(ctx) ([]trigger.PullRequest, error)`), `Runner` (`Model() string`, `Run(ctx, trigger.PullRequest, prompt.File, emit func(string)) error`), and `Router` (`Select(trigger.PullRequest) Runner`).
- `WeightedRouter` normalizes entry weights by their GCD and selects runners randomly according to the resulting probabilities. At startup, `selectAvailableRunners` probes `AgyRunner` (weight 2), `ClaudeRunner` (weight 1), and `CodexRunner` (weight 1) concurrently, drops any unavailable CLIs (noted in the Activity feed), crashes if zero CLIs are available, and re-proportionalizes the remaining weights automatically (e.g., `2/4 · 1/4 · 1/4` with all three, `2/3 · 1/3` if `codex` is missing, `1/2 · 1/2` if `agy` is missing, or `1/1` if only one is available). `SingleRunner` adapts a single `Runner` when no split is needed.
- Single-owner coordinator (`Loop.Run(ctx)`): one poller goroutine feeds `pollCh` without overlapping polls; the coordinator owns the ephemeral in-memory FIFO queue, `active` idempotency-key map, and `running` count with no mutexes; up to `MAX_CONCURRENCY` tasks run concurrently. A task holds one `Run` per prompt file; its runs start together, and the task keeps its slot until the last one finishes. The `Router` picks a model for each run separately.
- Active idempotency deduplication skips duplicate triggers when a task for the same `<owner>/<name>#<number>` is already `Pending` or `Running`.
- `Run` derives `Status()` from its timestamps and error, and `Task` derives its status and duration from its runs, so impossible states cannot be represented. A task fails if any of its runs failed.
- Emits `TaskUpdatedEvent`, `TaskSkippedEvent`, `PollFailedEvent`, and `PollSucceededEvent`; drains in-flight workers cleanly on `ctx` cancellation.

### Background Daemon & Reattachable Frontend (`daemon/`, `client_tui.go`, `quit.go`)

`reviewer-bot` cleanly splits the long-lived backend daemon from the Bubble Tea TUI frontend inside a single binary:

- **Daemon backend (`daemon/server.go`):** Runs detached (`Setsid: true`) or in the foreground via `--daemon`. Owns `store.Store`, `trigger.Poller`, `loop.Loop`, active CLI subprocesses, interactive question state, and serialized Postgres writes with bounded retry/backoff. Coordinates singleton ownership per `DATABASE_URL` with a local `flock` lockfile plus a session-scoped PostgreSQL advisory lock (`pg_try_advisory_lock`).
- **Local Unix domain socket NDJSON IPC (`daemon/protocol.go`, `daemon/client.go`):** Serves full-state `Snapshot`s on `subscribe` (including active running tasks, trailing 5-line output, pending interactive questions, poll status, and crash reconciliation reports) and streams live `EventMessage` updates to one or more attached TUIs simultaneously, plus command RPCs (`status`, `list_pr_page`, `enqueue`, `kill_tasks`, `answer_question`, `delete_tasks`, `shutdown`).
- **CLI modes (`main.go`):**
  - Default (`go run .`): probes the local socket and Postgres `daemon_instances` table (`GetActiveDaemon`), reattaching immediately if a daemon is alive or spawning `--daemon` detached under `flock` (surfacing the daemon log tail immediately on early startup failure).
  - `--daemon`: runs the backend headless in the foreground (handles `SIGINT`/`SIGTERM`, logs structured output to stderr or `--log-file`).
  - `--attach`: attaches TUI to an existing daemon without spawning one.
  - `--status` / `--stop`: inspect or cleanly stop the running daemon (killing active subprocess trees and flushing Postgres before returning).
  - `--demo`: standalone in-process TUI with zero DB/daemon/token setup.
- **Quit UX (`quit.go`):** Pressing `q` opens the **Leave reviewer-bot** modal offering **Detach TUI** (`d`/`1`, keeping the daemon and all active reviews running) or **Stop daemon & kill active tasks** (`x`/`2`, calling `Shutdown(killRunning: true)`). Pressing `ctrl+c` safely detaches without killing running reviews.
- **Native macOS notifications (`notify/`, `daemon/notify.go`):** Dispatched asynchronously by the daemon over `osascript` (`display notification ...` using AppleScript `on run argv` so untrusted PR titles or errors are never interpolated as AppleScript syntax) with Focus / Do Not Disturb respect. Fires on bot questions (`Ping`), review completions (`Glass`), non-killed failures (`Basso`), crash recovery, and initial GitHub poll outages. Controlled via `NOTIFICATIONS=on|silent|off` in `.env` and live-togglable via `m` (`set_notifications` RPC + `notifications_changed` broadcast).
- **Crash & lost-run recovery (`store/migrations/00002_daemon_lifecycle.sql`, `store.ReconcileStaleRuns`):**
  - Postgres persists `daemon_instances` (`daemon_id`, `pid`, `proc_start_time`, `socket_path`, `config_hash`, heartbeats, `stopped_at`) and tracks live `review_runs` lifecycle transitions (`pending`, `running`, `success`, `error`, `lost`) plus the OS subprocess `(pid, pgid, proc_start_time)` captured via `loop.ProcessStartedEvent` and `task.ProcessStartTime`.
  - When a fresh daemon boots after an earlier daemon crashed or the machine rebooted (strictly after acquiring the PostgreSQL advisory lock), `ReconcileStaleRuns` marks stale `pending`/`running` rows as `lost` (`store.ErrLostRun`), verifies any recorded `(pid, proc_start_time)` via `task.KillVerifiedProcessTree` (immune to PID recycling) to terminate surviving orphaned subprocesses, and reports recovered lost runs to the TUI on attach.

### Configuration, Persistence & TUI (`config.go`, `store/`, `main.go`, `tui.go`, `history.go`)

- All seven core environment variables are **required** (loaded once in `main` via `godotenv` + `os.Getenv`); startup crashes immediately via `stderrLogger.Fatal` naming every missing or invalid variable, probes PostgreSQL + runs embedded `goose` migrations + loads saved history, and runs a `gh` CLI preflight (`gh auth status --active --hostname github.com` + `gh api repos/<owner>/<repo> --silent`) to verify GitHub CLI access before launching the TUI:
  - `DATABASE_URL` — PostgreSQL connection URL (`postgres://` or `postgresql://`)
  - `GITHUB_TOKEN` — GitHub PAT (read only from env)
  - `GITHUB_REPOS` — comma-separated `owner/repo` list to watch
  - `POLL_INTERVAL_SECONDS` — GitHub polling interval in seconds
  - `MAX_CONCURRENCY` — maximum concurrent running tasks (a task with two prompts runs two processes)
  - `TASK_TIMEOUT_SECONDS` — execution timeout in seconds for each run
  - `CLAUDE_PROMPT_FILE` — path to the prompt markdown file read by the AI runners (copy `prompts/review.example.md` to a local gitignored file such as `prompts/claude.md`)
- Optional `CLAUDE_PROMPT_FILE_2` — a second prompt file. Every task then runs both prompts at once, each on a separately picked model.
- Optional model weight overrides (default `2`, `1`, `1`; set any to `0` to disable that model; setting all three to `0` fails fast on startup):
  - `AGY_WEIGHT` — relative weight for `AgyRunner` (`gemini-4-neon-xhigh`)
  - `CLAUDE_WEIGHT` — relative weight for `ClaudeRunner` (`claude-opus-5-5`)
  - `CODEX_WEIGHT` — relative weight for `CodexRunner` (`gpt-6.3-astra`)
- Bubble Tea v2 alt-screen TUI. `main.go` builds a `session` (config, `trigger.Poller`, `loop.WeightedRouter`, prompts) and runs it; `--demo` builds the same `session` from made-up pull requests and runners (`demo.go`).
- Optional `THEME` picks the starting color theme. The `t` key switches themes while running.
- **PostgreSQL store (`store/`):** Uses `pgx/v5` (`pgxpool`), typed `sqlc` queries (`just sqlc` from `store/sqlc.yaml` and `store/queries/history.sql`, with native Go overrides and a `depguard` rule forbidding `pgtype`), and embedded runtime `goose/v3` migrations (`store/migrations/*.sql`). `store.Open` pings Postgres, probes `SELECT 1`, applies pending migrations, and verifies `review_tasks` / `review_runs` are queryable before returning. Completed tasks upsert atomically in a transaction; startup reloads all saved tasks (`prompt.Saved` + `loop.RestoreRun` / `loop.RestoreTask`) and seeds `loop.Config.InitialNextID` above the highest stored ID. Tested against real PostgreSQL 18 via `testcontainers-go/modules/postgres`.
- One `screen` is up at a time: the dashboard, the PR picker (`p`), the Bot Questions inbox (`i`), the Kill Running Tasks pane (`x`), the Wipe Review History pane (`d`), or the sky (`z`). All of them are drawn from the clock on every tick, so there is no animation state. `theme.go` holds the palettes and color helpers, `effects.go` the text effects, `sky.go` a pixel canvas with everything that can be in the sky, `scene.go` what goes there right now, `dashboard.go` the layout, header and panel frame, `tasks.go` the Reviews panel, `pulse.go` the output pulse of each run, `activity.go` the feed, `models.go` the per-model stats, `picker.go` the PR picker, `questions.go` the Bot Questions inbox, `kill.go` the Kill Running Tasks pane, and `history.go` the Wipe Review History pane.
- It redraws every 80 ms while something is moving and every 200 ms when idle. The sky's background always keeps the idle pace, because every changed cell has to be written to the terminal.
- Fades sink into the terminal's own background color, which the TUI asks for at startup.
- Reviews are grouped as running, queued, then finished. A finished task folds into one row and glows for two seconds; failed runs keep their error. GitHub errors show in a banner until a check succeeds.
- Pull request titles and authors come from GitHub, so `PullRequest.WithTitle` and `PullRequest.WithAuthor` turn control characters into spaces before they reach the terminal. Each task row shows its author's badge, and a finished row shows when the task started, on a 12-hour clock.
- Interactive PR picker (`p`): lists all pull requests (`state=all`, descending PR number) via `Poller.ListPage` without mutating poller state, paginating as you scroll down, optimistically prefetching and caching the next page when moving downward into the final 3% of loaded rows (minimum 2 rows), showing an inline loading/retry state if the bottom is reached before the fetch finishes, optionally choosing all configured prompts or any subset (`tab` preset cycle / `1`–`9` toggle), and submitting selected PRs on `enter` into `Loop.EnqueueWithPrompts` so the normal FIFO queue, `MAX_CONCURRENCY` cap, and active idempotency deduplication apply.

### Ephemeral Trailing Output per Running Task

- Each run in progress maintains a fixed 5-line (`loop.MaxTrailingOutputLines`) mutex-guarded ring buffer with ANSI stripping and non-blocking coalesced notifications (`atomic.Bool` dirty flag + buffered channel), so child process stdout pipes never backpressure on TUI rendering.
- `task.lineWriter` splits stdout on `\n`, caps per-line memory at 128 KiB, and discards oversized line tails straight to `\n` so large tool outputs can never stall a child process.
- The TUI renders up to 5 dim, width-truncated trailing lines beneath each run in progress and clears them when that run ends. When the panel is short, runs share the rows left after every running task's own rows.

### Cloud Linux Server & Credential-Injecting Mirror Proxy (`githubapp/`, `workspace/`, `proxy/`, `notify/slack.go`, `deploy/`)

- **GitHub App authentication (`githubapp/`):** Pure-stdlib RS256 JWT signing (PKCS#1 and PKCS#8 PEM keys) minting and caching 1-hour installation access tokens with 5-minute refresh skew and startup repository preflight, wired into `trigger.Poller` (`Config.TokenProvider`), `workspace.Manager`, and `proxy.Server` (with legacy `GITHUB_TOKEN` fallback preserved).
- **Daemon-managed bare git mirrors & isolated per-run worktrees (`workspace/`):** Maintains bare git mirrors under `REPOS_DIR`, injects ephemeral GitHub App tokens via `GIT_CONFIG_COUNT=1` env variables during `clone`/`fetch` (never written to `.git/config` or process argv), checks out a detached worktree per run at `refs/pull/<pr>/head` with `refs/remotes/origin/*` fetched, removes the worktree and per-run ref on completion/cancellation, and sweeps orphaned worktrees on daemon boot.
- **Loopback mirror API proxy (`proxy/`):** Listens strictly on `127.0.0.1:0` with crypto-random constant-time per-run bearer tokens (`REVIEW_BOT_PROXY_URL`, `REVIEW_BOT_PROXY_TOKEN`) issued by `daemon.WrapRouter` and revoked immediately when a run ends:
  - `/github/...`: injects GitHub App token, restricts `GET`/`HEAD` to the active repo, restricts `POST` to posting reviews/comments on the active PR number, blocks `"event": "APPROVE"`, and rejects `PUT`/`PATCH`/`DELETE` and path traversal.
  - `/linear/graphql`: supports `LINEAR_API_KEY` or Linear OAuth `client_credentials` (`LINEAR_CLIENT_ID` + `LINEAR_CLIENT_SECRET`), lexing GraphQL documents (`proxy/graphql.go`) to reject `mutation`/`subscription`/smuggled operations while allowing quoted strings containing `"mutation"`.
  - `/slack/<method>` & `/slack-file`: allowlists strictly read-only Slack Web API methods (`search.messages/files/all`, `conversations.*`, `files.*`, `canvases.sections.lookup`, `pins.list`, `reactions.get`, `users.*`), blocks/filters `im` and `mpim` DMs by default (`SLACK_ALLOW_DMS=false`), and confines `/slack-file` strictly to `https://files.slack.com/...` with redirects disabled.
- **Strict subprocess isolation & MCP opt-out (`task/command.go`, `task/claude.go`):** Replaces raw `os.Environ()` inheritance with an explicit allowlist so daemon secrets (`DATABASE_URL`, `GITHUB_*`, `LINEAR_*`, `SLACK_*`) never leak into child CLIs; `DISABLE_MCP=true` (default) appends `--strict-mcp-config` to `ClaudeRunner`.
- **Slack notifications & systemd deployment (`notify/slack.go`, `notify/multi.go`, `deploy/reviewer-bot.service`, `docs/CLOUD_SETUP.md`):** Posts daemon notifications to `SLACK_NOTIFY_CHANNEL` using `SLACK_BOT_TOKEN` (`chat.postMessage`) and ships a hardened `systemd` unit reading `/etc/reviewer-bot/env`.
