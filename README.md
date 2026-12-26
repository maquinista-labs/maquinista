# Maquinista

Unified agent orchestration platform. Combines Telegram bot management, pull-based task coordination via PostgreSQL, and pluggable agent runners into a single CLI.

## Repository layout

This is a monorepo of three vertical slices (ADR-0019):

| Slice | Path | Build / test |
|---|---|---|
| `maquinista-ui` | `maquinista-ui/` | `npm run lint`, `npm test`, `npm run build` (or `make ui-lint`, `make ui-build`) |
| `maquinista-router` | `maquinista-router/` | own Go module; `cd maquinista-router && go test ./...` (or `make router-test`) |
| `maquinista-agent` | repo root (`.`), `cmd/`, `internal/` | root Go module; `make test`, `make vet`, `make build` |

`maquinista-agent` is the existing root module — the import path stays
`github.com/maquinista-labs/maquinista/...`; `internal/` is not physically
moved. `make build` links only the agent; the UI is built and deployed
independently on brisakube (MAQ-89 removed the embedded serve path). Run
`make ci` for all slice gates. See [`arch/slices.md`](arch/slices.md) for the
full mapping and delivery model.

## Prerequisites

- Go 1.25+
- Docker and Docker Compose
- tmux
- [Claude Code CLI](https://docs.anthropic.com/en/docs/claude-code) (or another supported agent runner)

## Quick Start

### 1. Telegram Setup

1. Talk to [@BotFather](https://t.me/BotFather) on Telegram and create a new bot (`/newbot`). Copy the bot token.
2. Create a Telegram group, convert it to a **Supergroup**, and enable **Topics** (Settings > Topics > On).
3. Add your bot to the group and promote it to **admin** (needs permission to send/manage messages).
4. Get your **chat ID** and **user ID**:
   ```bash
   curl -s "https://api.telegram.org/bot<YOUR_TOKEN>/getUpdates" | jq '.result[-1].message'
   ```
   - `chat.id` is the group ID (negative number like `-100xxxxxxxxxx`)
   - `from.id` is your user ID

### 2. Configure Environment

Create a `.env` file in the project root:

```bash
# Required
TELEGRAM_BOT_TOKEN=123456:ABC-DEF...
ALLOWED_USERS=YOUR_USER_ID
ALLOWED_GROUPS=-100XXXXXXXXXX
DATABASE_URL=postgres://maquinista:maquinista@localhost:5434/maquinistadb?sslmode=disable

# Optional
MAQUINISTA_DIR=~/.maquinista
TMUX_SESSION_NAME=maquinista
MAQUINISTA_DEFAULT_PROJECT=myproject
# Auto-spawned default agent. `maquinista start` opens a tmux window
# running $CLAUDE_COMMAND with AGENT_ID exported, unless --no-agent is
# passed or an agent with the same id is already registered.
MAQUINISTA_DEFAULT_AGENT=maquinista
# Working directory for the default agent (defaults to $HOME).
# MAQUINISTA_DEFAULT_CWD=~/code/maquinista
# Root for throwaway pipeline trees (merge-gate clones) and the gate's
# TMPDIR/GOTMPDIR. On boxes where /tmp is a small partition, point this at
# the same large partition as the workspaces (defaults to os.TempDir()).
# MAQUINISTA_WORKSPACE_TMP_DIR=~/maquinista/tmp
# MAQUINISTA_QUEUE_TOPIC_ID=123       # topic ID for queue status notifications
# MAQUINISTA_APPROVALS_TOPIC_ID=456   # topic ID for approval requests
# Pipeline infra-error re-drive budget (reviewer/fixer/merger default 1,
# implementor/healer default 5): raise during a provider/network flap so a
# task is retried instead of stopping as an infrastructure failure.
# MAQUINISTA_INFRA_REDRIVE_CAP=2

# Pipeline bot identity (MAQ-323): when set, every machine comment the
# daemon posts on PRs (verdicts, pickup markers, merge-up failure notes,
# park fan-out) lands as this bot author instead of your human gh account.
# PIPELINE_GH_BOT_TOKEN is the bot's token (GitHub App installation token
# or a dedicated bot-account PAT); PIPELINE_GH_BOT_LOGIN is that identity's
# GitHub login, used to recognize the bot's comments on read (a bot-account
# token's comments keep REST Type="User", so the login is what makes the
# reround/verdict guards classify them as machine output). Unset = the
# daemon posts with the ambient gh auth and the body needles remain the
# only guard (MAQ-319).
# PIPELINE_GH_BOT_TOKEN=github_pat_xxx
# PIPELINE_GH_BOT_LOGIN=maquinista-pipeline
```

### 3. First-Run Sequence

On a fresh install, run these three commands in order:

```bash
make up               # start Docker dependencies (PostgreSQL)
make build            # compile the binary
./maquinista migrate  # apply database schema
./maquinista start    # start the orchestrator daemon
```

On subsequent runs only `./maquinista start` is needed (Docker and migrations persist).

To stop Docker when you're done:

```bash
make down
```

Common `start` flags:

```bash
# Override the default agent id or working dir
./maquinista start --agent otavio --agent-cwd ~/code/myproject

# Skip the auto-spawn entirely (agents must be started manually)
./maquinista start --no-agent

# Start Telegram bot + autonomous orchestrator
./maquinista start --orchestrate --orchestrate-project myproject

# Stop Maquinista (kills bot, tmux session, DB agents)
./maquinista stop

# Standalone orchestrator (no Telegram)
./maquinista orchestrate --project myproject --max-agents 3
```

## How It Works

Each Telegram **topic** maps to one **tmux window** running a Claude Code session. Send a message in a topic and Maquinista spawns an agent, forwards your text, and streams responses back.

For automated work, the **orchestrator** polls the task queue, spawns agents for ready tasks, and reconciles dead sessions. Tasks flow through: `draft` -> `ready` -> `claimed` -> `done`.

When a pipeline leg dies on infrastructure (a provider/network flap at the LLM boundary) instead of on a review verdict, the task is retried according to `MAQUINISTA_INFRA_REDRIVE_CAP` and then returned to **Backlog** as an infrastructure failure. The requeue preserves the card's live priority, floors work that already pushed a branch/PR at p2, and never writes p0 (No priority) — so a transient outage cannot turn committed work into shelfware.

## Commands

### Telegram Bot

| Command | Description |
|---------|-------------|
| `/menu` | Show command menu |
| `/c_screenshot` | Terminal screenshot |
| `/c_esc` | Send Escape to interrupt agent |
| `/c_clear` | Forward /clear to agent |
| `/p_bind` | Bind a project to this topic |
| `/p_tasks` | List tasks for bound project |
| `/p_add` | Create a new task |
| `/t_pick` | Assign a task to the agent |
| `/t_auto` | Auto-claim and work tasks |
| `/t_batch` | Work a list of tasks in order |
| `/t_pickw` | Pick task in isolated worktree |
| `/t_merge` | Merge a branch |
| `/observe` | Observe an agent from this topic |

### CLI

```
maquinista start          Start Telegram bot daemon
maquinista stop           Stop Maquinista and clean up resources
maquinista orchestrate    Run autonomous orchestrator loop
maquinista run            Spawn agents in tmux
maquinista spawn <name>   Spawn a single named agent
maquinista status         Table view of all tasks
maquinista tree           Dependency tree with status symbols
maquinista add            Create a task
maquinista show <id>      Print task spec + context
maquinista spec sync      Sync spec files to database
maquinista spec validate  Validate spec files
maquinista migrate        Run database migrations
maquinista agents         Show running agents
maquinista logs <agent>   Capture agent's tmux output
maquinista kill <agent>   Kill agent and release tasks
maquinista merge          Process merge queue
maquinista attach         Attach to tmux session
maquinista search <q>     Full-text search across task context
maquinista prompt auto    Generate auto-mode prompt
maquinista prompt single  Generate single-task prompt
maquinista artifact publish <file>  Publish a self-contained HTML artifact
maquinista artifact list             List this agent's published artifacts
maquinista artifact show <id>        Show one artifact (artifact/v1 JSON)
```

### Agent Scripts

These are available in agent tmux sessions via `$PATH`:

| Script | Description |
|--------|-------------|
| `maquinista-claim` | Claim next ready task from queue |
| `maquinista-done <id> "<summary>"` | Run tests, mark task done |
| `maquinista-pick <id>` | Claim a specific task by ID |
| `maquinista-observe <id> "<note>"` | Record an observation |
| `maquinista-handoff <id> "<note>"` | Record handoff before long operations |

## Task Specs

Define tasks as markdown files with YAML frontmatter:

```markdown
---
id: my-task
title: "Implement feature X"
priority: 8
depends_on:
  - setup-task
test_cmd: "go test ./..."
requires_approval: false
---
Detailed specification goes here.
```

Sync to database:

```bash
maquinista spec sync --dir .specs/ --project myproject --release
```

## Agent Runners

Maquinista supports pluggable agent runners via the `--runner` flag:

| Runner | Description |
|--------|-------------|
| `pi` | pi coding agent (`@mariozechner/pi-coding-agent`), JSONL session store — **default** |
| `claude` | Claude Code CLI (fallback when `pi` is not installed) |
| `opencode` | OpenCode CLI |
| `openclaude` | Claude Code via an OpenAI-compatible proxy |
| `custom` | Arbitrary binary with Go template commands |

`MAQUINISTA_DEFAULT_RUNNER` unset means `pi`. At startup the configured runner
is resolved against what is actually installed: an unknown name — or `pi` on a
box without the binary — falls back along `pi` → `claude` → `opencode` →
`openclaude` and logs the substitution. Setting the variable explicitly pins
that runner; no substitution happens.

```bash
maquinista run --runner opencode --agents 2
maquinista orchestrate --project myproject --runner claude
```

### Pi

[Pi](https://github.com/badlogic/pi-mono/tree/main/packages/coding-agent) is a
minimal, multi-provider coding agent CLI by Mario Zechner. Install it:

    npm install -g @mariozechner/pi-coding-agent

pi is the default runner — nothing to set. To pin it explicitly (and pin the
runner on installs where the binary is missing):

    export MAQUINISTA_DEFAULT_RUNNER=pi

Runner-level defaults (instance config and per-spawn options win over these):

    export MAQUINISTA_PI_MODEL="openrouter/qwen/qwen3-coder"   # bare names get MAQUINISTA_PI_PROVIDER
    export MAQUINISTA_PI_PROVIDER="openrouter"                 # only sent for bare (unprefixed) models
    export MAQUINISTA_PI_THINKING="high"                       # off|minimal|low|medium|high|xhigh

Or per-spawn: `/agent_spawn foo pi`. Model / provider / thinking level are
passed as runner flags (`--provider`, `--model`, `--thinking`) via spawn
options; pi itself reads `PI_KEY` / provider key env vars (`OPENROUTER_API_KEY`,
…), `PI_CODING_AGENT_DIR` (session-root pin) and `PI_OFFLINE`.

Pi has **no permission bypass flag** — run maquinista inside your existing
sandbox (container, bwrap, or trusted dev shell).

## Project Structure

```
cmd/maquinista/          CLI entry point and all subcommands
internal/
  agent/            Agent lifecycle (spawn, kill, heartbeat)
  bot/              Telegram bot handlers and UI
  bridge/           CLI bridge for task operations
  config/           Configuration loading
  db/               PostgreSQL queries and migrations
  git/              Git operations (worktrees, merge)
  listener/         PostgreSQL NOTIFY event listener
  monitor/          Session output monitor
  orchestrator/     Autonomous task orchestrator
  prompt/           Prompt generation for agents
  queue/            Telegram message queue (flood control)
  render/           Output rendering
  runner/           Pluggable agent runner interface
  spec/             Task spec file parser and sync
  state/            Persistent state management
  tmux/             tmux session/window management
  tui/              Terminal UI components
scripts/            Agent shell scripts (maquinista-claim, maquinista-done, etc.)
docker/             Docker Compose for PostgreSQL
```
