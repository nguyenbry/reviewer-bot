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
- **`AgyRunner` (weight 2, `agy -p`):** Reads the editable prompt message from `CLAUDE_PROMPT_FILE` (e.g. `prompts/review.example.md`) fresh on every run and invokes:
  ```text
  agy -p "The PR number is <pr-number>. You're running in the `agy -p` mode. <message>" --dangerously-skip-permissions --model gemini-4-neon-xhigh --output-format stream-json
  ```
  Connects stdin directly to `os.DevNull`, streams stdout NDJSON (`init`, `step_update`, `result`) through an O(1)-memory `lineWriter` that condenses events into concise progress lines while dropping oversized payloads, captures a bounded 4 KiB stderr snippet, and fails on non-`SUCCESS` results or `ERROR:` prefixed responses.
- **`ClaudeRunner` (weight 1, `claude -p`):** Reads the same editable prompt message from `CLAUDE_PROMPT_FILE` fresh on every run and invokes:
  ```text
  claude -p --dangerously-skip-permissions --model claude-opus-5-5 --effort xhigh --output-format stream-json --verbose "The PR number is <pr-number>. You're running in the `claude -p` mode. <message>"
  ```
  Connects stdin directly to `os.DevNull`, streams stdout NDJSON through an O(1)-memory `lineWriter` that condenses events into concise progress lines (session start, thinking, tool calls, text, final result) while dropping oversized/raw tool results, and captures a bounded 4 KiB stderr snippet plus any `is_error: true` stream result or `ERROR:` prefixed response so failures report their actual reason in the TUI.
- **`CodexRunner` (weight 1, `codex exec`):** Reads the same editable prompt message from `CLAUDE_PROMPT_FILE` fresh on every run and invokes:
  ```text
  codex exec --dangerously-bypass-approvals-and-sandbox --ephemeral --skip-git-repo-check --model gpt-6.3-astra -c model_reasoning_effort="xhigh" --json "The PR number is <pr-number>. You're running in the `codex exec` mode. <message>"
  ```
  Connects stdin directly to `os.DevNull`, streams stdout JSONL (`thread.started`, `item.started`, `item.completed`, `turn.completed`, `turn.failed`) through `lineWriter` into concise progress lines, captures bounded 4 KiB stderr, and fails on `turn.failed` or an `ERROR:` prefixed final `agent_message`.
- **Timeout & process-group kill:** Shared `runProcess` sets `SysProcAttr{Setpgid: true}`, a `cmd.Cancel` sending `SIGKILL` to `-pid`, and `cmd.WaitDelay` so exceeding `TASK_TIMEOUT_SECONDS` or quitting the TUI kills the entire subprocess tree cleanly.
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

### Configuration & TUI (`config.go`, `main.go`, `tui.go`)

- All six environment variables are **required** (loaded once in `main` via `godotenv` + `os.Getenv`); startup crashes immediately via `stderrLogger.Fatal` naming every missing or invalid variable, and runs a `gh` CLI preflight (`gh auth status --active --hostname github.com` + `gh api repos/<owner>/<repo> --silent`) to verify GitHub CLI access before launching the TUI:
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
- One `screen` is up at a time: the dashboard, the PR picker, or the sky. All of them are drawn from the clock on every tick, so there is no animation state. `theme.go` holds the palettes and color helpers, `effects.go` the text effects, `sky.go` a pixel canvas with everything that can be in the sky, `scene.go` what goes there right now, `dashboard.go` the layout, header and panel frame, `tasks.go` the Reviews panel, `pulse.go` the output pulse of each run, `activity.go` the feed, `models.go` the per-model stats, and `picker.go` the PR picker.
- It redraws every 80 ms while something is moving and every 200 ms when idle. The sky's background always keeps the idle pace, because every changed cell has to be written to the terminal.
- Fades sink into the terminal's own background color, which the TUI asks for at startup.
- Reviews are grouped as running, queued, then finished. A finished task folds into one row and glows for two seconds; failed runs keep their error. GitHub errors show in a banner until a check succeeds.
- Pull request titles and authors come from GitHub, so `PullRequest.WithTitle` and `PullRequest.WithAuthor` turn control characters into spaces before they reach the terminal. Each task row shows its author's badge, and a finished row shows when the task started, on a 12-hour clock.
- Interactive PR picker (`p`): fetches the latest 20 open PRs across watched repos via `Poller.ListRecent` without mutating poller state, lets you multi-select with `space` (or `a` for all/none), and submits the selection on `enter` into `Loop.Enqueue` so the normal FIFO queue, `MAX_CONCURRENCY` cap, and active idempotency deduplication apply.

### Ephemeral Trailing Output per Running Task

- Each run in progress maintains a fixed 5-line (`loop.MaxTrailingOutputLines`) mutex-guarded ring buffer with ANSI stripping and non-blocking coalesced notifications (`atomic.Bool` dirty flag + buffered channel), so child process stdout pipes never backpressure on TUI rendering.
- `task.lineWriter` splits stdout on `\n`, caps per-line memory at 128 KiB, and discards oversized line tails straight to `\n` so large tool outputs can never stall a child process.
- The TUI renders up to 5 dim, width-truncated trailing lines beneath each run in progress and clears them when that run ends. When the panel is short, runs share the rows left after every running task's own rows.
