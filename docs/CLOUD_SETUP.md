# Cloud Linux Server Deployment Guide (`cloud-server` branch)

This branch adds everything needed to run `reviewer-bot` continuously on a headless Linux box without your personal GitHub account and without any CLI/harness MCP servers.

## How It Works

```text
               ┌───────────────────────────────────────────────────────┐
               │              reviewer-bot --daemon (Go)               │
               │                                                       │
               │  • Reads secrets from /etc/reviewer-bot/env (0600)    │
               │  • Polls GitHub via GitHub App installation tokens    │
               │  • Manages bare git mirrors + per-run worktrees       │
               │  • Serves loopback mirror API on 127.0.0.1:<port>     │
               │  • Sends review alerts to Slack (chat.postMessage)    │
               └──────────────┬─────────────────────────┬──────────────┘
                              │                         │
                 Sanitized env│ (NO DB/GH/Linear/Slack  │ Loopback HTTP +
                 + worktree   │  secrets inherited!)    │ ephemeral per-run
                 as cwd       ▼                         │ Bearer token
               ┌────────────────────────────────────────┴──────────────┐
               │         claude -p ... --strict-mcp-config             │
               │  • Runs inside $REVIEW_BOT_WORKTREE                   │
               │  • Calls $REVIEW_BOT_PROXY_URL/github/...             │
               │  • Calls $REVIEW_BOT_PROXY_URL/linear/graphql         │
               │  • Calls $REVIEW_BOT_PROXY_URL/slack/<method>         │
               │  • Token revoked & worktree deleted the instant run   │
               │    finishes, times out, or is killed                  │
               └───────────────────────────────────────────────────────┘
```

### Security Boundaries Enforced in Go

1. **Subprocess secret isolation:** Child CLIs receive only an explicit allowlist of OS/toolchain/AI-provider variables (such as `PATH`, `HOME`, `ANTHROPIC_API_KEY`) plus `REVIEW_BOT_REPO`, `REVIEW_BOT_PR_NUMBER`, `REVIEW_BOT_WORKTREE`, `REVIEW_BOT_PROXY_URL`, and `REVIEW_BOT_PROXY_TOKEN`. They **never** inherit `DATABASE_URL`, `GITHUB_*`, `LINEAR_*`, or `SLACK_*`.
2. **Per-run scoped GitHub mirror (`/github/...`):** Injects a short-lived GitHub App token; allows `GET`/`HEAD` only inside the active run's repository, allows `POST` only to post reviews/comments on the active PR number, blocks `"event": "APPROVE"`, and blocks `PUT`/`PATCH`/`DELETE` and path traversal.
3. **Read-only Linear mirror (`/linear/graphql`):** Lexes every GraphQL query (handling strings, block strings, comments, and nested braces) and rejects any `mutation`, `subscription`, or smuggled second operation.
4. **Read-only Slack mirror (`/slack/<method>` + `/slack-file`):** Allowlists 17 read-only methods (search, channels, history, replies, files, canvases, pins, reactions, users), blocks DMs/group DMs (`D*` and `mpim` `G*` channels) and filters DM hits out of search results by default (`SLACK_ALLOW_DMS=false`), and restricts `/slack-file` strictly to `https://files.slack.com/...` with redirects disabled.
5. **No MCP:** `DISABLE_MCP=true` (default) passes `--strict-mcp-config` to Claude Code so ambient MCP configurations are completely ignored.

---

## Step 1: Create the External App Credentials

### A. GitHub App (replaces your personal GitHub account)

1. Go to **GitHub → Settings → Developer settings → GitHub Apps → New GitHub App** (or your Organization's Developer Settings).
2. Name it (e.g. `acme-pr-reviewer`), set any homepage URL, and **uncheck** Webhook → Active (the daemon polls).
3. Under **Repository permissions**, grant only:
   - **Contents:** Read-only (for bare git mirror clone/fetch)
   - **Pull requests:** Read & write (for polling PRs and posting comment reviews)
   - **Metadata:** Read-only (auto-selected)
   - Optional: **Issues:** Read-only (if you want the agent to inspect referenced GitHub issues)
   - Optional: **Checks / Commit statuses:** Read-only (if you want the agent to inspect CI results)
4. Click **Create GitHub App**, note the **App ID**, and click **Generate a private key** (downloads a `.pem` file).
5. Click **Install App** in the left sidebar, install it on the repositories you want reviewed, and grab the **Installation ID** from the resulting URL:
   `https://github.com/organizations/<org>/settings/installations/<INSTALLATION_ID>`

### B. Linear (optional, read-only)

- **Option 1 (simplest):** Linear → **Settings → Security & access → Personal API keys** → create a key (`LINEAR_API_KEY`). The proxy enforces read-only GraphQL in Go.
- **Option 2 (app identity):** Linear → **Settings → API → OAuth Applications** → create an OAuth app with Client Credentials (`actor=app`) and set `LINEAR_CLIENT_ID` + `LINEAR_CLIENT_SECRET`.

### C. Internal Slack App (optional, search + read + notifications)

1. Go to **https://api.slack.com/apps → Create New App → From scratch** inside your single workspace (do **not** distribute it publicly; single-workspace internal apps are exempt from Slack's public Marketplace Tier 1 history throttle).
2. Under **OAuth & Permissions → User Token Scopes** (produces `xoxp-...` for `SLACK_USER_TOKEN` — required by Slack for `search.messages` / `search.files`):
   - `search:read`
   - `channels:read`, `channels:history`
   - `groups:read`, `groups:history` (for private channels you belong to)
   - `files:read`
   - `canvases:read`
   - `pins:read`, `reactions:read`
   - `users:read`, `users:read.email`
   - *(Do **not** add `im:*` or `mpim:*` scopes unless you explicitly want DMs readable.)*
3. Under **OAuth & Permissions → Bot Token Scopes** (produces `xoxb-...` for `SLACK_BOT_TOKEN`):
   - `chat:write` (for posting review alerts to `SLACK_NOTIFY_CHANNEL`)
4. Click **Install to Workspace**, copy both tokens, and invite the bot into your alerts channel (`/invite @<bot-name>`). Grab the channel ID from the channel's **About** tab (e.g. `C0123456789`).

---

## Step 2: Provision the Linux Server (Ubuntu 24.04 / Debian 12)

### 1. Install system packages, PostgreSQL, Go, and Claude Code CLI

```bash
sudo apt-get update
sudo apt-get install -y git curl jq ca-certificates postgresql postgresql-contrib

# Install Node.js 22 LTS + Claude Code CLI globally
curl -fsSL https://deb.nodesource.com/setup_22.x | sudo -E bash -
sudo apt-get install -y nodejs
sudo npm install -g @anthropic-ai/claude-code
claude --version
```

*(Install Go 1.27+ on the server if building there, or cross-compile from your Mac with `GOOS=linux GOARCH=amd64 go build -o reviewer-bot .` and `scp` the binary to `/usr/local/bin/reviewer-bot`.)*

### 2. Create the PostgreSQL database & dedicated service user

```bash
# Create PostgreSQL role + database (pick a strong password)
sudo -u postgres psql <<'SQL'
CREATE ROLE reviewer_bot WITH LOGIN PASSWORD 'REPLACE_WITH_STRONG_PASSWORD';
CREATE DATABASE reviewer_bot OWNER reviewer_bot;
SQL

# Create a non-root Linux system user for the daemon
sudo useradd --system --create-home --home-dir /home/reviewer-bot --shell /usr/sbin/nologin reviewer-bot

# Create config and state directories
sudo install -d -o root -g reviewer-bot -m 0750 /etc/reviewer-bot /etc/reviewer-bot/prompts
sudo install -d -o reviewer-bot -g reviewer-bot -m 0700 /var/lib/reviewer-bot /var/lib/reviewer-bot/repos
```

### 3. Build & install the `reviewer-bot` binary from `cloud-server`

From your local machine (or directly on the server):

```bash
git clone -b cloud-server https://github.com/nguyenbry/reviewer-bot.git
cd reviewer-bot
GOOS=linux GOARCH=amd64 go build -o reviewer-bot .
# Copy binary and systemd unit to the server:
# scp reviewer-bot deploy/reviewer-bot.service prompts/review.cloud.example.md <server>:/tmp/
```

On the server:

```bash
sudo install -o root -g root -m 0755 /tmp/reviewer-bot /usr/local/bin/reviewer-bot
sudo install -o root -g root -m 0644 /tmp/reviewer-bot.service /etc/systemd/system/reviewer-bot.service
sudo install -o root -g reviewer-bot -m 0640 /tmp/review.cloud.example.md /etc/reviewer-bot/prompts/review.md
```

---

## Step 3: Place Your Secrets & Environment Variables

All environment variables live in **`/etc/reviewer-bot/env`** (never inside a git checkout or worktree), and your GitHub App private key lives at **`/etc/reviewer-bot/github-app.pem`**:

```bash
# 1. Copy your downloaded GitHub App .pem key into place
sudo install -o root -g reviewer-bot -m 0640 /tmp/your-app.private-key.pem /etc/reviewer-bot/github-app.pem
rm -f /tmp/your-app.private-key.pem

# 2. Create /etc/reviewer-bot/env (readable only by root and the reviewer-bot group)
sudo tee /etc/reviewer-bot/env >/dev/null <<'EOF'
DATABASE_URL=postgres://reviewer_bot:REPLACE_WITH_STRONG_PASSWORD@127.0.0.1:5432/reviewer_bot?sslmode=disable

GITHUB_APP_ID=123456
GITHUB_APP_INSTALLATION_ID=98765432
GITHUB_APP_PRIVATE_KEY_PATH=/etc/reviewer-bot/github-app.pem
GITHUB_REPOS=your-org/your-repo
REPOS_DIR=/var/lib/reviewer-bot/repos

POLL_INTERVAL_SECONDS=30
MAX_CONCURRENCY=4
TASK_TIMEOUT_SECONDS=600
CLAUDE_PROMPT_FILE=/etc/reviewer-bot/prompts/review.md

# Claude-only weights (agy and codex remain supported whenever you raise their weights)
AGY_WEIGHT=0
CLAUDE_WEIGHT=1
CODEX_WEIGHT=0

ANTHROPIC_API_KEY=sk-ant-REPLACE_ME
DISABLE_MCP=true

# Optional: Linear read-only mirror
# LINEAR_API_KEY=lin_api_REPLACE_ME

# Optional: Slack read-only mirror + daemon alert notifications
# SLACK_USER_TOKEN=xoxp-REPLACE_ME
# SLACK_BOT_TOKEN=xoxb-REPLACE_ME
# SLACK_NOTIFY_CHANNEL=C0123456789
SLACK_ALLOW_DMS=false

NOTIFICATIONS=on
EOF

sudo chown root:reviewer-bot /etc/reviewer-bot/env
sudo chmod 0640 /etc/reviewer-bot/env
```

Edit `/etc/reviewer-bot/prompts/review.md` to add your team's review guidelines (it is re-read fresh on every run — no daemon restart needed when editing prompts!).

---

## Step 4: Start, Verify & Operate

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now reviewer-bot

# Watch startup preflight, mirror proxy URL, and live poll logs
sudo journalctl -u reviewer-bot -f
```

You should see:
- Database connection & embedded migrations succeed
- GitHub App preflight succeed for every configured repo
- `local mirror api proxy listening` logged with `github_auth=github-app` and `disable_mcp=true`
- `daemon listening` on `/run/reviewer-bot/daemon.sock`

### Checking Status or Attaching the TUI over SSH

Because the daemon runs under the `reviewer-bot` user with a `0600` Unix socket at `/run/reviewer-bot/daemon.sock`, run status/attach commands as that user with the same env file:

```bash
# Quick status check
sudo -u reviewer-bot bash -c 'set -a && source /etc/reviewer-bot/env && set +a && /usr/local/bin/reviewer-bot --status --socket /run/reviewer-bot/daemon.sock'

# Attach the live interactive TUI (press q -> d to detach without stopping the daemon)
sudo -u reviewer-bot bash -c 'set -a && source /etc/reviewer-bot/env && set +a && /usr/local/bin/reviewer-bot --attach --socket /run/reviewer-bot/daemon.sock'
```

### Upgrading the Binary

```bash
sudo install -o root -g root -m 0755 /tmp/reviewer-bot /usr/local/bin/reviewer-bot
sudo systemctl restart reviewer-bot
```
