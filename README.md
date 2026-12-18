# reviewer-bot

A local Go terminal UI (TUI) that watches GitHub repositories for pull requests becoming ready for review, queues them with bounded concurrency, and dispatches reviews across your installed AI CLIs (`agy`, `claude`, `codex`) with a live, animated dashboard.

![A review in progress above finished ones, each showing who opened it and when its review started](docs/dashboard.png)

See it for yourself with made-up pull requests. No tokens, CLIs or setup needed:

```bash
go run . --demo
```

## Features

- **Cloud Linux server mode (`docs/CLOUD_SETUP.md`)** — authenticates with a **GitHub App** (`GITHUB_APP_ID`, `GITHUB_APP_INSTALLATION_ID`, `GITHUB_APP_PRIVATE_KEY_PATH`) instead of a personal account, manages bare git mirrors and isolated per-run detached worktrees (`REPOS_DIR`) with startup orphan cleanup, isolates subprocess environment variables so daemon secrets (`DATABASE_URL`, `GITHUB_*`, `LINEAR_*`, `SLACK_*`) never leak into CLI subprocesses, disables ambient MCP servers in Claude (`DISABLE_MCP=true` → `--strict-mcp-config`), serves a loopback-only credential-injecting mirror API (`proxy/`) for scoped GitHub reads/PR reviews, read-only Linear GraphQL, and read-only DM-filtered Slack Web API + file downloads, and delivers review alerts to Slack (`SLACK_BOT_TOKEN` + `SLACK_NOTIFY_CHANNEL`).
- **GitHub PR readiness trigger** — baselines open PRs on startup, then queues newly opened non-draft PRs and draft → ready transitions using conditional `ETag` (`304 Not Modified`) polling.
- **Multi-CLI weighted routing** — supports `agy` (`gemini-4-neon-xhigh`), `claude` (`claude-opus-5-5`, `xhigh`), and `codex` (`gpt-6.3-astra`, `xhigh`) behind a single `loop.Runner` interface.
- **Startup preflight & auto re-proportionalization** — concurrently checks which configured CLIs are available on `PATH` (crashing if zero are available, re-proportionalizing weights via GCD for the remaining CLIs) and verifies `gh` authentication + repository access before opening the TUI.
- **Bounded concurrency, dedup & granular process-tree kills (`x`)** — in-memory FIFO queue with active idempotency deduplication, full Unix process-tree (`SIGSTOP` + rescan + `SIGKILL` across `setpgid`/`setsid` descendants) cleanup on timeout, daemon stop, or manual kill (`x` lets you kill either an entire PR task or an individual running prompt run without disturbing sibling runs on the same PR), 5-line ephemeral trailing progress tail per running task, and 4 KiB bounded stderr capture.
- **Optional second prompt** — set `CLAUDE_PROMPT_FILE_2` to review every pull request with two prompts at once, each on its own randomly picked model.
- **Night sky and color themes (`z`, `t`)** — every running review is a lantern that bursts into a firework when it succeeds, in six color themes.
- **Interactive bot questions & approvals (`i`)** — `agy` (`agy acp --stdio`) and `claude` (`--input-format stream-json --permission-prompts host`) can pause mid-run to ask questions or request command approval (such as posting a GitHub review under a sandboxed Workspace admin policy). Pending requests appear as an amber waiting banner/chip on the dashboard; press `i` to approve/deny (`y`/`n`), choose numbered options (`1`–`9`), or type a custom reply (`c`).
- **Interactive PR picker (`p`)** — lists all PRs (open, draft, merged, closed) in descending PR-number order, paginating seamlessly as you press `↓` with optimistic next-page prefetching near the bottom of the list. When multiple prompts are configured, lets you choose all prompts (default) or any individual prompt (`tab` to cycle presets, `1`–`9` to toggle).
- **Background daemon + reattachable TUI** — separates the long-lived backend (`daemon/`) from the Bubble Tea TUI frontend over a local Unix domain socket. Running `go run .` attaches to an existing daemon (restoring running tasks, trailing output, and pending `i` questions) or auto-starts one detached. Press `q` to either **detach** (`d`, keeping reviews and polling running) or **stop & kill** (`x`). If a daemon crashes or your machine reboots, Postgres tracks live run state + verified `(pid, proc_start_time)` so startup safely terminates any orphaned subprocesses and marks interrupted runs clearly as `lost`.
- **Native macOS notifications (`m`)** — the daemon dispatches native Notification Center alerts with subtle system sounds (respecting Focus / Do Not Disturb) when a bot needs interactive input (`Ping`), a review finishes (`Glass`), a review fails (`Basso`, skipping user-initiated kills), lost runs are recovered after a crash, or GitHub polling enters an outage — even while the TUI is detached. Configure `NOTIFICATIONS=on|silent|off` in `.env` or press `m` in the TUI to cycle live.
- **PostgreSQL history & wipe pane (`d`)** — requires `DATABASE_URL` at startup, probes connectivity, runs embedded `goose` migrations automatically before opening the TUI, persists daemon registrations and live review lifecycles via `pgx/v5` + `sqlc` so the **Reviews**, **Models**, and **Sky** views repopulate across restarts, and provides a multi-select **Wipe Review History** pane (`d`) for bookkeeping cleanup.

## Supported CLIs

| CLI | Model | Invocation mode (`RunningInString`) | Default weight |
| --- | --- | --- | --- |
| `agy` | `gemini-4-neon-xhigh` | `agy acp` | `2` (`AGY_WEIGHT`) |
| `claude` | `claude-opus-5-5` (`xhigh`) | `claude -p` | `1` (`CLAUDE_WEIGHT`) |
| `codex` | `gpt-6.3-astra` (`xhigh`) | `codex exec` | `1` (`CODEX_WEIGHT`) |

At least one configured CLI must be installed and runnable (`<cli> --version`), and [`gh`](https://cli.github.com/) must be authenticated for `github.com` with access to every repo in `GITHUB_REPOS`.

Each run reads your prompt file fresh from disk and prefixes it with:

```text
The PR number is <PR>. You're running in the `<mode>` mode. <prompt file contents>
```

Write `{{repo}}` and `{{pr}}` in the prompt file wherever you need the repository slug or pull request number. Each run replaces them with the pull request's `owner/repo` and integer number, so one prompt file works for every repository in `GITHUB_REPOS`.

### Two prompts per pull request

Set `CLAUDE_PROMPT_FILE_2` to run a second prompt file alongside the first. Each task then shows both runs nested under it:

```text
 ⠹ #714  Retry the upload when the token expires         ━━━━━╸────────────     42s
   ├─ ⠼ ✦ gemini-4-neon-xhigh  claude.md
   │     gh pr diff 714
   ╰─ ✓ ◈ gpt-6.3-astra        claude-2.md                                      31s
```

- The model is picked separately for each run with the same weights, so both runs can land on the same model.
- `MAX_CONCURRENCY` counts tasks, not runs. A limit of 3 allows up to 6 review processes.
- `TASK_TIMEOUT_SECONDS` applies to each run.
- If one run fails, the other keeps going. The task ends when both finish, and it is marked as failed if either run failed.

Both runs work on the same pull request at the same time, so have each prompt ask for a uniquely named worktree and branch.

## Setup

> **Deploying on a headless Linux server?** Follow the full zero-to-running guide in [docs/CLOUD_SETUP.md](docs/CLOUD_SETUP.md) (GitHub App, loopback mirror API proxy for GitHub/Linear/Slack, managed bare git worktrees, Slack alerts, and `deploy/reviewer-bot.service` systemd unit).

1. **Copy the example env and prompt files** (both `.env` and custom `prompts/*.md` files are gitignored):

   ```bash
   cp .env.example .env
   cp prompts/review.cloud.example.md prompts/claude.md
   ```

2. **Configure `.env`** (all seven core variables are required; startup probes Postgres, runs embedded goose migrations, and fails fast naming any missing or invalid value):

   ```dotenv
   DATABASE_URL=postgres://postgres:postgres@127.0.0.1:5432/reviewer_bot?sslmode=disable
   GITHUB_TOKEN=ghp_replace_with_your_token
   GITHUB_REPOS=owner/repo
   POLL_INTERVAL_SECONDS=30
   MAX_CONCURRENCY=4
   TASK_TIMEOUT_SECONDS=600
   CLAUDE_PROMPT_FILE=prompts/claude.md

   # Optional second prompt, run alongside the first for every pull request.
   # CLAUDE_PROMPT_FILE_2=prompts/claude-2.md

   # Optional relative model weights (0 disables a model; defaults to 2:1:1).
   # AGY_WEIGHT=2
   # CLAUDE_WEIGHT=1
   # CODEX_WEIGHT=1

   # Optional color theme (defaults to aurora).
   # THEME=ember

   # Optional macOS desktop notifications: on (default), silent, or off.
   # NOTIFICATIONS=on
   ```

3. **Customize `prompts/claude.md`** with your review instructions. Keep `{{repo}}` where the repository name belongs. To signal an unrecoverable review failure on a zero exit code, instruct the model to begin its final response with `ERROR: <reason>`.

4. **Run:**

   ```bash
   just run                 # attach to the running daemon, or start it detached and attach
   # or
   go run .                 # default: auto-start detached daemon + attach TUI
   go run . --daemon        # run the headless backend daemon in the foreground
   go run . --attach        # attach TUI to an already-running daemon (error if none)
   go run . --status        # print live daemon PID, uptime, repos, and task counts
   go run . --stop          # stop the running daemon and kill any active review tasks
   ```

## The dashboard

![The idle screen, waiting for pull requests](docs/idle.png)

- **Reviews** lists running tasks first, then queued ones, then finished ones with the latest on top. Finished tasks fold into one row, and failed runs keep their error. The bar shows how much of `TASK_TIMEOUT_SECONDS` is used.
- Every pull request shows who opened it, with a badge in that person's own color. A finished review also shows the time it started, such as `3:42 PM`, next to how long ago it finished.
- **Activity** is a short feed of what just happened.
- **Models** shows each model's share of the picks, its results, and its average time. It appears when the terminal is at least 124 columns wide.
- Each running CLI has a **pulse** on the right: how much it printed over the last 27 seconds. When it prints nothing for that long, the pulse turns into `quiet 45s`, so a stuck CLI is easy to spot.
- Borders glow green or red for two seconds when a review finishes.
- Pull request numbers are links in terminals that support them, and terminals with their own progress bar show how much of the timeout the oldest review has used.

### The sky

![The sky screen, with a lantern for each running review](docs/sky.png)

Press `z` to fill the terminal with a night sky and a clock, for a second monitor. The same sky fills any room the dashboard has left.

- Every running CLI is a lantern in its model's color, with its pull request number below. It brightens when the CLI prints something.
- When a run succeeds, its lantern bursts into a firework and leaves a star behind. When a run fails, it burns out and falls.
- The moon shows tonight's real phase.

### Themes

Press `t` to switch between `aurora`, `ember`, `ocean`, `forest`, `sakura` and `moonlight`. Set `THEME` in `.env` to start with one. Status and model colors stay the same in every theme.

The colors are made for a dark terminal with 24-bit color.

## Keybindings

### Dashboard
- `p` — open the interactive **Pick Pull Requests** view (all PRs, descending by PR number, paginated)
- `i` — open the **Bot Questions** inbox to approve pending tool requests or answer bot questions
- `x` — open the **Kill Running Tasks** pane to select and terminate individual running tasks (and their subprocess trees)
- `d` — open the **Wipe Review History** pane to select and delete saved review rows
- `m` — cycle macOS desktop notifications (`on` → `silent` → `off`), synced live to the daemon
- `z` — show the sky; press it again (or `esc`) to come back
- `t` — switch to the next theme, here or on the sky screen
- `q` — open the **Leave reviewer-bot** modal (`d` to detach and keep the daemon/reviews running, `x` to stop the daemon and kill running task trees, `esc` to cancel)
- `ctrl+c` — detach the TUI immediately without stopping the background daemon

### Leave Modal (`q`)
- `d` / `1` — detach the TUI while keeping the daemon, GitHub poller, and active reviews running
- `x` / `2` — stop the daemon, terminate all active review process trees, flush Postgres, and exit
- `↑` / `↓` or `k` / `j` + `enter` — choose an action
- `esc` / `q` — stay attached and return to the dashboard

### Bot Questions
- `↑` / `↓` or `k` / `j` — choose an option
- `1`–`9` — immediately select a numbered option
- `y` / `n` — quick-allow or quick-deny permission prompts
- `c` — type a custom free-text reply (for open questions)
- `tab` / `shift+tab` — switch between multiple waiting bots
- `enter` — submit highlighted option or typed reply
- `esc` / `q` — return to the dashboard (leaving pending questions queued)

### Kill Running Tasks
- `↑` / `↓` or `k` / `j` — move across running PR tasks and (for multi-prompt PRs) their individual running prompt runs
- `space` — toggle selection on the highlighted PR task (all its running runs) or individual run
- `a` — toggle select all / none
- `enter` / `x` / `backspace` — kill selected target(s) (or the highlighted task / single run if none are checked)
- `esc` / `q` — return to the dashboard

### PR Picker
- `↑` / `↓` or `k` / `j` — move cursor
- `space` — toggle selection on the highlighted PR
- `a` — toggle select all / none
- `tab` — cycle prompt selection (all prompts → prompt 1 → prompt 2 → …) when multiple prompts are configured
- `1`–`9` — toggle individual configured prompts on/off (at least one remains selected)
- `r` — refresh open PRs from GitHub
- `enter` — enqueue selected PRs (or the highlighted PR if none are checked) with the selected prompt(s)
- `esc` / `q` — return to the dashboard

### Wipe Review History
- `↑` / `↓` or `k` / `j` — move cursor
- `space` — toggle selection on the highlighted saved review
- `a` — toggle select all / none
- `enter` / `x` / `backspace` — delete selected rows (or the highlighted row if none are checked)
- `esc` / `q` — return to the dashboard

## Development

```bash
just demo    # the dashboard with made-up reviews (no Postgres or tokens needed)
just sqlc    # regenerate typed Postgres queries in store/sqlc/ from store/migrations and store/queries
just fmt     # go fix + goimports + gci + gofumpt
just verify  # sqlc, build, vet, golangci-lint (incl. custom ruleguard rules), go fix -diff, go test
just test -race ./...
```

See [docs/GOAL.md](docs/GOAL.md) for architecture and package details.

## License

[MIT](LICENSE)
