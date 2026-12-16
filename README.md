# reviewer-bot

A local Go terminal UI (TUI) that watches GitHub repositories for pull requests becoming ready for review, queues them with bounded concurrency, and dispatches reviews across your installed AI CLIs (`agy`, `claude`, `codex`) with live trailing output and pretty logs.

```text
 ✦ reviewer-bot                                          1 running  0 queued  1 ok  1 err
 1 repo · 2/4 gemini-4-neon-xhigh · 1/4 claude-opus-5-5 · 1/4 gpt-6.3-astra · max 4 · 10m0s
╭─ Tasks ───────────────────────────────────────────────────────────── 1 running · 3 total ─╮
│  ✓ SUCCESS   owner/repo#712   ✦ gemini-4-neon-xhigh                                1m14s  │
│  ⠋ RUNNING   owner/repo#714   ◈ gpt-6.3-astra                                      18.2s  │
│     ├─ session started (gpt-6.3-astra)                                                    │
│     ├─ cmd: gh pr view 714 --json files,headRefOid                                        │
│     └─ thinking...                                                                        │
│  ✗ ERROR     owner/repo#713   ◆ claude-opus-5-5   exit status 1: rate limited       4.1s  │
╰───────────────────────────────────────────────────────────────────────────────────────────╯
╭─ Logs ────────────────────────────────────────────────────────────────────────── 9 lines ─╮
│ 10:36:01 INFO  reviewer-bot: polled github eligible=1                                     │
│ 10:36:01 INFO  reviewer-bot: task started id=3 pr=owner/repo#714 model=gpt-6.3-astra      │
│ 10:36:01 ERROR reviewer-bot: task failed id=2 pr=owner/repo#713 model=claude-opus-5-5 ... │
╰───────────────────────────────────────────────────────────────────────────────────────────╯
 p  pick PRs   q  quit                                                            ⠋ 1 active
```

## Features

- **GitHub PR readiness trigger** — baselines open PRs on startup, then queues newly opened non-draft PRs and draft → ready transitions using conditional `ETag` (`304 Not Modified`) polling.
- **Multi-CLI weighted routing** — supports `agy` (`gemini-4-neon-xhigh`), `claude` (`claude-opus-5-5`, `xhigh`), and `codex` (`gpt-6.3-astra`, `xhigh`) behind a single `loop.Runner` interface.
- **Startup preflight & auto re-proportionalization** — concurrently checks which configured CLIs are available on `PATH` (crashing if zero are available, re-proportionalizing weights via GCD for the remaining CLIs) and verifies `gh` authentication + repository access before opening the TUI.
- **Bounded concurrency, dedup & timeout kills** — in-memory FIFO queue with active idempotency deduplication, Unix process-group (`setpgid`) `SIGKILL` cleanup on timeout or quit, 5-line ephemeral trailing progress tail per running task, and 4 KiB bounded stderr capture.
- **Optional second prompt** — set `CLAUDE_PROMPT_FILE_2` to review every pull request with two prompts at once, each on its own randomly picked model.
- **Interactive PR picker (`p`)** — fetches the latest 20 open PRs so you can multi-select and manually queue reviews at any time.

## Supported CLIs

| CLI | Model | Invocation mode (`RunningInString`) | Default weight |
| --- | --- | --- | --- |
| `agy` | `gemini-4-neon-xhigh` | `agy -p` | `2` (`AGY_WEIGHT`) |
| `claude` | `claude-opus-5-5` (`xhigh`) | `claude -p` | `1` (`CLAUDE_WEIGHT`) |
| `codex` | `gpt-6.3-astra` (`xhigh`) | `codex exec` | `1` (`CODEX_WEIGHT`) |

At least one configured CLI must be installed and runnable (`<cli> --version`), and [`gh`](https://cli.github.com/) must be authenticated for `github.com` with access to every repo in `GITHUB_REPOS`.

Each run reads your prompt file fresh from disk and prefixes it with:

```text
The PR number is <PR>. You're running in the `<mode>` mode. <prompt file contents>
```

Write `{{repo}}` in the prompt file wherever you need the repository name. Each run replaces it with the pull request's `owner/repo`, so one prompt file works for every repository in `GITHUB_REPOS`.

### Two prompts per pull request

Set `CLAUDE_PROMPT_FILE_2` to run a second prompt file alongside the first. Each task then shows both runs nested under it:

```text
 ⠋ RUNNING   owner/repo#714                                                           42s
    ├─  ⠋ RUNNING   claude.md     ✦ gemini-4-neon-xhigh                               42s
    │      └─ cmd: gh pr diff 714
    └─  ✓ SUCCESS   claude-2.md   ◈ gpt-6.3-astra                                   31.4s
```

- The model is picked separately for each run with the same weights, so both runs can land on the same model.
- `MAX_CONCURRENCY` counts tasks, not runs. A limit of 3 allows up to 6 review processes.
- `TASK_TIMEOUT_SECONDS` applies to each run.
- If one run fails, the other keeps going. The task ends when both finish, and it is marked as failed if either run failed.

Both runs work on the same pull request at the same time, so have each prompt ask for a uniquely named worktree and branch.

## Setup

1. **Copy the example env and prompt files** (both `.env` and custom `prompts/*.md` files are gitignored):

   ```bash
   cp .env.example .env
   cp prompts/review.example.md prompts/claude.md
   ```

2. **Configure `.env`** (all six core variables are required; startup fails fast naming any missing or invalid value):

   ```dotenv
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
   ```

3. **Customize `prompts/claude.md`** with your review instructions. Keep `{{repo}}` where the repository name belongs. To signal an unrecoverable review failure on a zero exit code, instruct the model to begin its final response with `ERROR: <reason>`.

4. **Run:**

   ```bash
   just run
   # or
   go run .
   ```

## Keybindings

### Dashboard
- `p` — open the interactive **Pick Pull Requests** view (latest 20 open PRs)
- `q` / `ctrl+c` — quit and kill any running task process groups

### PR Picker
- `↑` / `↓` or `k` / `j` — move cursor
- `space` — toggle selection on the highlighted PR
- `a` — toggle select all / none
- `r` — refresh open PRs from GitHub
- `enter` — enqueue selected PRs (or the highlighted PR if none are checked)
- `esc` / `q` — return to the dashboard

## Development

```bash
just fmt     # go fix + goimports + gci + gofumpt
just verify  # build, vet, golangci-lint (incl. custom ruleguard rules), go fix -diff, go test
just test -race ./...
```

See [docs/GOAL.md](docs/GOAL.md) for architecture and package details.

## License

[MIT](LICENSE)
