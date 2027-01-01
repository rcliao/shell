# Shell Architecture

Telegram Bot ↔ Claude Code CLI bridge. One Claude Code session per Telegram chat, persisted in SQLite. Sessions survive daemon restarts.

## System Layers

```
┌─────────────────────────────────────────────────┐
│  Telegram (transport)                           │
│  long-poll, reactions, photos, albums, commands │
├─────────────────────────────────────────────────┤
│  Bridge (routing)                               │
│  memory injection, artifact parsing, callbacks  │
├──────────┬──────────┬───────────────────────────┤
│ Process  │ Planner  │  Scheduler                │
│ sessions │ execute→ │  cron, once,              │
│ streaming│ test→    │  heartbeat,               │
│ resume   │ review   │  quiet hours              │
├──────────┴──────────┴───────────────────────────┤
│  MCP Server        │  RPC Server                │
│  shell_pm,         │  /pm, /tunnel, /relay,     │
│  shell_tunnel,     │  /schedule, /memory, /task │
│  shell_relay,      │  /browser (Unix socket)    │
│  shell_browser     │                            │
├────────────────────┴────────────────────────────┤
│  Store (SQLite)     │  Memory (ghost)           │
│  sessions, messages │  semantic search,         │
│  message_map,       │  namespaces, tiers,       │
│  schedules, tasks   │  exchange logging         │
├─────────────────────┴───────────────────────────┤
│  Utilities                                      │
│  tunnel, pm, worktree, skills                   │
└─────────────────────────────────────────────────┘
```

## Package Map

| Package | Path | Purpose |
|---------|------|---------|
| **main** | `cmd/shell/main.go` | Cobra CLI: daemon, send, status, session, pairing, restart, stop, init, search, mcp |
| **bridge** | `internal/bridge/` | Core routing: Telegram ↔ Claude. Command handling, reaction routing, artifact parsing |
| **process** | `internal/process/` | Claude CLI subprocess lifecycle. Agent interface, session management, streaming |
| **mcp** | `internal/mcp/` | MCP stdio server exposing `shell_pm`, `shell_tunnel`, `shell_relay` as native Claude tools |
| **rpc** | `internal/rpc/` | HTTP-over-Unix-socket RPC server for skill scripts and MCP server |
| **discord** | `internal/discord/` | Discord gateway bot: inbound turns (auth via linked Telegram ids, group addressing, attachments (all of a message's downloaded in parallel, archived in order), streaming edits, 2,000-char chunking, status reactions, text commands, reaction feedback) and the daemon `outbound` surface. Discord ids ↔ internal (chat, thread) ids (`address.go`) |
| **progress** | `internal/progress/` | Per-agent progress voice for the placeholder while a turn runs (`progress-phrases.json`), shared by Telegram and Discord |
| **telegram** | `internal/telegram/` | Bot wrapper, handlers, policy-based auth, pairing, rate limiting, allowlist, photo/PDF download, MarkdownV2 formatting |
| **store** | `internal/store/` | SQLite persistence: sessions, messages, message_map, schedules, tasks |
| **config** | `internal/config/` | JSON config from `~/.shell/config.json` with all feature flags |
| **daemon** | `internal/daemon/` | Initialization chain, PID file, signal handling, component wiring |
| **memory** | `internal/memory/` | Semantic memory via ghost library. Namespaces, profiles, exchange logging |
| **browserhandoff** | `internal/browserhandoff/` | Browser handoffs: live view of an agent's browser session on the tailnet, link posted to the chat, agent resumed on Done/expiry (see Browser handoffs) |
| **planner** | `internal/planner/` | Plan execution: execute → test → review → decide (done/retry/blocked) |
| **project** | `internal/project/` | First-class projects: per-project git doc, Notion render + block map, comment/edit ingestion, adoption, doc budget |
| **decide** | `internal/decide/` | Typed decisions from a decision model (TypeSafe Jev): choice + probabilities, 0–1 beliefs. Shadow router records answers per turn, never acts |
| **scheduler** | `internal/scheduler/` | Cron/one-shot/heartbeat scheduler with quiet hours and noop suppression |
| **skill** | `internal/skill/` | Skill registry: loads `~/.shell/skills/` and generates system prompt |
| **search** | `internal/search/` | Web search cascade: Brave → Tavily → DuckDuckGo |
| **worktree** | `internal/worktree/` | Git worktree isolation for plan execution |
| **reload** | `internal/reload/` | Live reload: watch .go files → rebuild → syscall.Exec |

## Data Flow

```
User (Telegram)
  │ text / photo / reaction / command
  ▼
Telegram Bot (long-poll)
  │ auth check → bridge.HandleMessageStreaming()
  ▼
Bridge
  │ inject memory context + system prompt + skill instructions
  │ inject current time, sender identity
  │ convert ImageInfo/PDFInfo → process.ImageAttachment/PDFAttachment
  ▼
Process Manager
  │ AgentRequest → CLI subprocess (--mcp-config for MCP tools)
  │ parse stream events → onUpdate callback → live Telegram edits
  │ Claude calls MCP tools (shell_pm, shell_tunnel, shell_relay) directly
  │ Claude calls skill scripts via Bash for schedule/remember/task
  ▼
Bridge (response processing — processResponse())
  ├─ [artifact type="image"]   → read file → collect Photo (skill output)
  ├─ [noop]                    → drop the whole reply; a long answer to a
  │                              person is logged and put on the agenda
  │
  │ log exchange to store + memory
  │ return AgentResponse{Text, Photos}
  ▼
Telegram Bot
  │ send Photos → SendPhoto
  │ send Text → edit/chunk + MarkdownV2
  ▼
User (Telegram)
```

## Tool System (Three Layers)

### MCP Tools (first-class, bridge-internal)

Claude CLI connects to `shell mcp` as a stdio MCP server. These tools are called
natively through the MCP protocol — no Bash intermediary.

```
Claude CLI ──MCP stdio──► shell mcp ──HTTP──► bridge RPC (Unix socket)
                                              │
  shell_pm     → POST /pm     → pmMgr.Start/Stop/List (start: chat env for the child; notify_on_exit → exit turn; keep_running → started again after a restart)
  shell_tunnel → POST /tunnel → tunnelMgr.Start/Stop/List
  shell_relay  → POST /relay  → bot.SendText/SendPhoto + bridge session
  shell_browser → POST /browser → browserMgr.Open/Cancel/Status (when "browser.enabled")
```

MCP tools are auto-approved via `--allowedTools mcp__shell-bridge__shell_*`.
Config written to `~/.shell/mcp.json` by daemon, passed via `--mcp-config`.

### RPC Server (Unix socket API)

HTTP server on `~/.shell/bridge.sock` for skill scripts and MCP server:

| Endpoint | Purpose |
|----------|---------|
| `POST /pm` | Process manager operations |
| `POST /tunnel` | Tunnel operations |
| `POST /relay` | Relay messages (routes through bridge for context). A send the chat platform rejects answers 502 with `error`; it is not logged to the session or kept in the outbound dedup ledger, so it can be retried |
| `POST /schedule` | Create schedules |
| `POST /memory` | Store memories |
| `POST /task` | Complete tasks |
| `POST /browser` | Browser handoff / live view (`handoff`, `watch`, `status`, `cancel`) |

### Skill Scripts (Bash wrappers)

Loaded from `~/.shell/skills/` and `.agent/skills/`. Each has `SKILL.md` (frontmatter)
and `scripts/` directory. Claude calls them via Bash tool, they call RPC via curl.

## Layer Interfaces

Each layer boundary has typed inputs and outputs. No plain-text encoding crosses a boundary.

### Telegram → Bridge

```go
// Input
HandleMessageStreaming(
    ctx        context.Context,
    chatID     int64,
    userMsg    string,
    senderName string,              // "heartbeat", "scheduler", "relay", "" for user
    images     []bridge.ImageInfo,  // {Path, Width, Height, Size}
    pdfs       []bridge.PDFInfo,    // {Path, Size}
    onUpdate   process.StreamFunc,  // func(delta string)
)

// Output
bridge.AgentResponse {
    Text   string   // final text, artifacts stripped
    Photos []Photo  // collected images {Data []byte, Caption string}
}
```

### Bridge → Process

```go
// Input
Agent.Send(
    ctx      context.Context,
    req      process.AgentRequest,  // {ChatID, SessionID, Text, Images, PDFs, SystemPrompt}
    onUpdate process.StreamFunc,    // nil for no streaming
)

// Output
process.SendResult {
    Text      string      // raw Claude response
    SessionID string      // Claude session ID for future --resume
    ToolCalls []ToolCall   // tool invocations observed
}
```

### Process → Claude CLI

Bidirectional protocol via stdin/stdout JSON:
```
claude -p --input-format stream-json --output-format stream-json \
    --permission-mode bypassPermissions --mcp-config ~/.shell/mcp.json \
    [--setting-sources "user,project"]

stdin (SDK → CLI):
  1. {"type":"control_request", "request":{"subtype":"initialize"}}
  2. {"type":"user", "message":{"role":"user", "content":"..."}}
  3. {"type":"control_response", ...}  (in response to CLI permission checks)

stdout (CLI → SDK):
  - system/init → session_id
  - stream_event → text deltas (onUpdate callback)
  - assistant → tool_use blocks (ToolCall extraction)
  - control_request → auto-allow (can_use_tool)
  - result → final text, terminates the turn
  - user (non tool_result) → a turn the CLI started itself (e.g. a background
    Agent subagent's <task-notification>); logged as a turn boundary
```

The parser keeps every assistant text block (`SendResult.Text`) and the same
text split at tool_use boundaries (`SendResult.TextSegments`). What a person
receives is decided in the bridge (`reply_text.go`): a short segment (≤160
bytes, and shorter than what follows it) that precedes a tool call is an
aside — "Let me check the schedule first", or the agent reciting a self-check
— and is dropped from replies bound for a real chat and logged; long pre-tool
prose, a short answer followed by "Memory saved", and anything after the last
tool call stay. Journal turns (heartbeats, anything on the system chat) keep
the full narrative. The destination decides, not the sender: a prompt-mode
schedule is system-initiated but replies into a real chat, so it is filtered.
Before this (2026-09-17) 2.8% of replies opened with such an aside. A turn
that used tools but produced no text is summarised ("✓ Bash ×2") only for
journal turns; a real chat gets the normal empty-reply handling instead.

Persistent processes (one per chat/thread) are read by a dedicated reader
goroutine and a turn pump, never by the sender: a turn the CLI produces on
its own between messages (a background subagent finishing after the agent
already replied) is parsed as a whole and handed to
`Bridge.HandleUnsolicitedTurn`, which runs the normal response pipeline with
source `followup` and pushes it to the chat as a follow-up message. Before
this (2026-09-05) such a turn sat in the pipe and the next user message
consumed it as its answer, shifting every reply one message behind. A send
whose caller context ends mid-turn returns `ErrTurnAbandoned`; the process is
kept, no fallback subprocess is spawned, and the late result also arrives as a
follow-up. The exception is a process that send spawned itself: it lives under
the caller's context, so it dies with it: the send drops and reaps it, waits
for its stdout to close, and returns `ErrTurnKilled` — unless a reply still
reached the chat on the way out (a result racing the cancel, or one flushed on
SIGTERM), in which case it stays `ErrTurnAbandoned`.

A persistent process is closed after 10 minutes idle (`idleTimeout`). The
timer's callback decides under the dispatch lock (`idleFire`): a turn in flight
(a bridge send waiting, or any turn streaming) or a lookup within the last 10
minutes re-arms it instead, up to `maxTurnBusy` (45m) busy, after which a
wedged turn is killed. A lookup (`markUsed`) reuses the process unless the
callback already chose to kill it. Before this (2026-11-06) the timer was reset
only when a message arrived, so a turn still working at spawn+10m was killed
and the person got no reply.

When the persistent send fails, the turn falls back to spawn-per-message (logged
at Warn with the reason) and keeps the persistent path's budget: the request's
own timeout if it set one, else the longer of `maxTurnBusy` and
`claude.timeout`. A fallback that uses its whole budget fails; it is not retried
as a fresh session.

A user message preempts a running system turn (heartbeat, scheduled prompt) in
the same chat/thread by cancelling it with cause `bridge.ErrPreempted`. When
the preempted turn was killed or never started, the bridge returns an error
wrapping `ErrPreempted`, and the scheduler retries it under its normal retry
policy ("preempted" is on the retryable list). A preempted turn that is still
running (`ErrTurnAbandoned`) is not retried: it follows up by itself. A
preempted heartbeat is never retried: the next beat covers it. Before this
(2026-10-04) a scheduled prompt preempted mid-turn was recorded `turn_failed`
and lost (the 9/30 diary).

The CLI reports an expired login or a reached usage limit as a normal reply, not
an error. `cliErrorNotice` recognises the text and the turn returns
`AgentResponse.Failure` (`bridge.ErrLoginExpired`, `bridge.ErrUsageLimit`;
`internal/bridge/cli_outage.go`). A person who writes gets a notice each time.
A scheduled prompt or heartbeat is recorded `turn_failed` and is not retried,
and scheduled prompts post at most one notice per chat until a turn succeeds. A
login failure also sends the owner chat one message, from the daemon without a
model turn; the mark is in the `kv` table (`login_outage_notified`), so it
survives a restart, and a successful turn clears it. Each agent sends its own.

A graceful restart (SIGHUP) drains first, up to 15 minutes
(`internal/bridge/drain.go`). It waits for running turns, then for their replies
to be posted. Code that runs a turn and sends the reply itself holds the restart
across both with `Bridge.HoldRestart`: the chat handlers, the scheduler's jobs
(through `Scheduler.SetRestartHold`, until the run's ledger row is closed),
follow-ups, and app, process and browser notices. The message ledger is a second
check, for messages nothing is holding; it only looks back 5 minutes from when a
message arrived. Before the holds (2026-12-26) a reply that took longer than that
to write could be dropped by a restart.

A turn still running after the 15 minutes is cut. `Manager.KillAll` stops every
process and refuses new ones, so the cut turn ends with
`process.ErrShuttingDown` instead of starting again in a process nobody owns.
The chat handler replaces the placeholder with a short notice and leaves the
message open in the ledger, and the next daemon replays it. While a turn runs,
`Bridge.KeepPendingTurn` keeps that ledger record from expiring. Messages with
media are not in the ledger; their notice asks for the message again. Agent
hand-offs, and messages folded into a running turn, are still not replayed.

Environment variables set on Claude subprocess:
- `SHELL_CHAT_ID` — current Telegram chat ID
- `SHELL_BRIDGE_SOCK` — path to RPC Unix socket

## Messaging platforms (Telegram, Discord)

Design: `docs/DESIGN-DISCORD.md`; setup: `docs/DISCORD-SETUP.md`.

Internal conversation ids stay Telegram-shaped `(chat_id, thread_id)` int64 pairs; every table, session,
memory namespace, schedule and lane keys on them. Discord maps onto them in `internal/discord/address.go`:

- **Linked** (`discord.chats` in config): a Discord channel/thread takes over an existing internal
  conversation — the Telegram chat it replaces — so history carries over. `discord.users` maps a Discord
  user to the person's Telegram user id; labels, canonical ids, the allowlist and the rate limiter apply
  unchanged.
- **People and roles** (`internal/config/discord_user.go`, `internal/discord/roles.go`): a `discord.users`
  value is either that bare Telegram id (an owner, as before) or a record `{"id", "label", "role"}`. With no
  `id` the person's Discord id is their stable id, so someone with no Telegram account can be linked; the
  owner's link admits them, since no Telegram allowlist knows them. Roles are `owner` and `member`. A member
  may chat, steer, stop, answer a question and regenerate, but not run the owner-only commands (`/new`, `/pm`,
  `/tunnel`, `/agent`, `/personality`, `/skills`, `/heartbeat`), typed or as slash commands. A record with no role, or an
  unknown one, is a member; a bare 0, or a record with an unknown field, links nobody. `shell discord link <discord id> [--id N] [--label L] [--role owner|member]` writes the
  entry into every agent's config (backup beside each file); a restart applies it.
- **Server-joined** (`discord.guilds`): in a mapped server, any unlinked channel, forum, thread or post
  becomes `(server's chat, +own snowflake)` — a topic of the family chat, with no config edit.
- **Derived** (unlinked, unmapped server): DM channel → `+snowflake`, guild channel → `−snowflake` (keeps "negative =
  group"), thread → `+thread_snowflake` inside its parent's chat. Snowflakes are ≥ 10^17, Telegram ids
  < 10^16, so the ranges never meet; negative thread ids stay reserved for lanes.

Outbound: the daemon's `outbound` is a `routedOutbound{telegram, discord}` when Discord is enabled. Each
send picks Discord when the chat is linked or in the derived range, else Telegram, so reminders, relays,
heartbeats, the project home and replays follow a conversation to whichever platform it lives on.
Inbound: `discord.Handler` runs turns through `bridge.HandleMessageStreamingEvents` like the Telegram
handler, sharing the pending-turn ledger and message map (Discord message ids are global snowflakes and fit
`int`). Bot-authored Discord messages are ignored (v1 loop guard).

Fellow agents on Discord (`internal/discord/peers.go`): config knows a peer by name and bot username, not by
its Discord user id. Each daemon writes its own id to `<shared>/discord-bots/<bot username>.id` when its
gateway connects, and reads the others' from there (cached 30 s). Nothing is linked by hand, and another agent
joins by starting. The directory is used three ways:
- `@Peer` in an agent's text becomes a real mention. It is never added to the message's allowed pings.
- A mention of a bot makes this agent stay out only when that bot is a fellow agent. A music or utility bot
  does not. Until every configured peer has announced itself, any bot mention still counts.
- A replied-to message from a peer is quoted as "<name> (a fellow agent)"; from any other bot, "(a bot)".

Steer and stop (`internal/discord/steer.go`), each behind a config switch that is off by default:
- **Steer** (`discord.steer`): a text message that arrives while a turn runs in the same conversation is folded
  into that turn (`bridge.InjectFollowUp`) instead of waiting for a turn of its own. Anyone linked may steer,
  not only whoever started the turn. It is refused, and the message waits as before, when the turn is younger
  than 20 s, when its reply has started, when the message carries media, or when the runtime says no (no tool
  running, one message already folded in). The steering message is marked 📨.
- **Stop** (`discord.stop_button`): the placeholder carries a Stop button. A press by a linked person calls
  `bridge.InterruptTurn`, which sends the CLI its `interrupt` control request. The turn ends through its normal
  result, marked `StopCancelled`; the session is kept. The reply keeps what was written and ends with
  "⏹ Stopped by <name>." A stopped turn is never retried and hands nothing to a peer. A press on an older
  placeholder stops nothing.
- Both act only on a turn the runtime has taken (`process.TurnStarted`). While the handler waits behind a busy
  session (a scheduled or peer turn), nothing of this person's is running, and Stop and steer are refused.
  Whether a turn was stopped is read from its result (`AgentResponse.Stopped`), never from the button press.
- The bridge records which session each conversation's running turn is in (`activeTurnKeys`), because a lane's
  turn runs in the lane's session, not the conversation's.

Reply delivery: a reply is only recorded answered once it has landed.
- Live Discord turn: the final edit of the placeholder is retried (2s, 5s, 10s). If it still fails, the reply
  goes out as a new message (retried 5s, 15s, 30s, 60s). If that fails too, the turn is abandoned back to the
  queue for its one replay instead of being completed.
- Replayed turn: `telegramSink.Finish` sends through `outbound.SendReply` with the same 5s–60s retries and
  returns the error, so an undelivered replay ends `failed`, not `done`.
- Dedup: `SendReply` skips the outbound dedup. Dedup records a text before sending it, so it would judge a
  retry of a failed reply a duplicate and report it delivered.
- Dead connections: the Discord REST client (`restClient`) sends HTTP/2 health pings, so a connection that died
  in a network blip is replaced within about 25s rather than timing out every send until restart.

### Waiting for a busy session

One session runs one turn at a time. What happens to a message that finds its
session busy:

| Who | Waits | Looks |
|---|---|---|
| A person (`bridge/sessionwait.go`) | up to 50 min | every second, one free look |
| Peer message, task event (`daemon/turnwait.go`) | up to 50 min | every 5 s, two free looks in a row |
| Scheduled prompt (`scheduler/sessiongate.go`) | up to 50 min, in the queue | every 5 to 10 s, two free looks 5 s apart |

So a person goes first. A person does not wait for a heartbeat or a scheduled
prompt: those are cancelled (`ErrPreempted`) and the prompt runs again later.
The person's wait sits inside the turn, after the lane is chosen and before the
message is logged, so a message is logged once however long it waits. The
placeholder says that a job is running and the message is next. After 50
minutes the person is asked to send it again and the ledger row is closed, so a
replay cannot answer it a second time.

A scheduled prompt does not wait in a worker: its lease would hold up every
other fire of that chat, plain reminders too. A busy session puts it back in the
queue (`PutBackTask`: ready again in 5 s, no attempt spent, expiry moved out).
Heartbeats do not wait.

On shutdown a waiting text message stays in the ledger and a waiting scheduled
prompt is already in the queue; the next daemon runs both.

## Background jobs (`shell_pm` exit reports)

An agent runs long work as a process under `shell_pm`. Two things make such a
job report back to the chat it came from (`internal/rpc/pm.go`,
`internal/daemon/pmnotify.go`):

1. **Chat environment.** The MCP tool sends the calling session's chat and
   thread with every `/pm` call. A started process gets `SHELL_BRIDGE_SOCK`,
   `SHELL_CHAT_ID` and `SHELL_MESSAGE_THREAD_ID`, the same variables a Claude
   child gets, so skill scripts work inside it. The process manager has no
   per-process environment, so the command is wrapped as
   `exec env VAR=… sh -c '<command>'`; `exec` keeps the process chain the same,
   so a stop still kills the job itself.
2. **`notify_on_exit`.** With `shell_pm(action="start", …,
   notify_on_exit=true)` the agent gets a turn when the process exits: a
   synthetic turn (`[Background process "name" exited: …]`, sender `pm-exit`)
   in the chat and real thread that started it, carrying the exit code, the
   run time and the last 20 output lines. The agent writes what the chat
   reads; a `[noop]` reply posts nothing.

Delivery rules:

- A busy session is waited out for up to 50 minutes. If the turn still cannot
  run, or fails, the chat gets one plain line with the process name and exit
  status. An exit is never silent.
- A process the agent stops with `shell_pm stop` is not reported.
- A daemon restart ends every managed process and no turn can run during
  shutdown. Each running `notify_on_exit` process has a row in
  `<agent home>/pm-watch.json`; rows left at the next start are reported as
  `[Background process "name" did not finish: the shell daemon restarted …]`.
- When a process exits, its row becomes a pending report that holds the exit
  turn, and is removed only after the turn is delivered. A restart while the
  turn waits on a busy session delivers it at the next start.

**`keep_running`** (`internal/rpc/pmkeep.go`) is for a process that should
always run, such as a sync. Its name, command, directory and chat have a row in
`<agent home>/pm-keep.json`, and the next daemon starts it again.

- One try per daemon start. A process that cannot start is logged and keeps its
  row. A crash while the daemon runs is not restarted.
- `stop` and `remove` delete the row; a new start under the name replaces it.
- A daemon that was killed leaves its processes alive. The row holds the pid and
  the process start time, so the next start ends that run first and two never
  run at once. As with `stop`, only the process itself is ended: a command that
  makes `sh` fork (`a; b`) can leave a child.
- It cannot be combined with `notify_on_exit`.

Not covered: the job's cost is in no ledger, and the list of other processes is
still in memory (`docs/SPIKE-BACKGROUND-JOBS.md`, option B).

## Agent-hosted apps (`shell_app`)

An agent publishes a small static web app for the family at a link that never
changes, opens only after a login, and stays up when this machine is off
(`cloud/apps-host`, `internal/apps`, `internal/daemon/apps.go`,
`internal/rpc/app.go`; design in `docs/DESIGN-AGENT-APPS.md`, owner setup in
`docs/APPS-SETUP.md`). Off unless `"apps"` is enabled and complete in the
agent's config.

```
person → Cloudflare login → apps host (a Worker)  https://apps.example.com/<agent>/<app>/…
                              ├─ /<agent>/<app>/_shell/…   whoami, shared data, events (D1),
                              │                            rooms: live messages (a Durable Object)
                              └─ /<agent>/<app>/…          the app's files (KV)
daemon → apps host            /_admin/<agent>/…  with the agent's token: publish, read data, fetch events
```

- **Apps host.** One Worker for every agent. For each page request it
  validates the login token (signature, issuer, application tag, expiry),
  maps the email to a person from the list the agent's daemon sent, and
  checks the app's viewers; only then does it serve. A write that another
  site started is refused (`Sec-Fetch-Site`/`Origin`). It holds the files,
  the shared data and the events not yet fetched.
- **App folder.** `app.json` names the app, its `static` folder and optional
  `viewers`. `shell_app(action="deploy", dir=…)` uploads the files that are
  new or changed, deletes the ones that are gone, and records the app in the
  `apps` table with the chat and real thread it came from. A turn without a chat can
  update a published app, which keeps its chat and thread; a new app needs a
  chat. There is no backend process: `backend` in `app.json` is refused. Symlinks are refused
  and dotfiles left out at upload.
- **Nothing listens here.** The daemon only makes outbound requests, so
  there is no tunnel to keep alive and a restart changes nothing a visitor
  sees.
- **Platform calls** under `/<agent>/<app>/_shell/`: `whoami`, shared
  key/value `data`, and `event`. The agent reads and writes the same data
  with `shell_app(action="data_…")`.
- **Events.** The daemon asks the host for new events every 20 seconds,
  writes each as a row in `app_events` (one row per event id), and only then
  tells the host to drop them. They are reported as one turn per app per
  quiet period (2 minutes, at most 10 after the first), sender `app-event`,
  in the app's chat and thread. The turn follows the job-exit rules above;
  rows are marked delivered only after it. What people do while the daemon
  is down waits on the host.

Not covered: versions of an app, a server of the app's own, and isolation
between apps (all apps share one browser origin).

## Browser handoffs

Design: `docs/DESIGN-BROWSER-HANDOFF.md`. Lets an agent hand its browser tab to
a person (captcha, approval, login) or let them watch, without VNC: only the
tab is streamed, never the desktop.

1. The agent drives a **browser session** with the browser skill:
   `browser --session <name> …` (shell-browser `session` package). Chrome
   (a real window) is started detached with a loopback debug port under
   `<agent dir>/browser-sessions/<name>/` and stays open between runs; `-` as
   the URL means "stay on the current page". The daemon puts that root in the
   child env as `SHELL_BROWSER_SESSIONS`, so the two agents never share a
   Chrome profile.
2. Whenever it judges a person should see or act on the tab (a step only they
   can do, a find to look at, a cart to check, "I've gone as far as I can"),
   the agent calls `shell_browser(action="handoff",
   session, reason, message)` → `POST /browser` → `browserhandoff.Manager.Open`:
   a `browser_handoffs` row, a shell-browser `liveview` (CDP screencast frames
   over SSE, taps/typing/navigation replayed through `Input.*`, address bar
   gated by the browser domain policy) on `127.0.0.1:<random>`, published with
   `tailscale serve --set-path /h/<token>` (tailnet only, never funnel), the
   agent's message + a link button posted to the chat/thread, and a hold
   (`lock.json`) that makes the skill exit 3 while the person drives.
3. Done on the page (with an optional note) or the TTL (default 10 min) → the view is closed, the path
   unpublished, the hold released, and a synthetic turn
   (`[Browser handoff #N done …]`, sender `browser-handoff`) is run in the same
   chat/thread with its reply delivered like an A2A turn.
4. `action="watch"`: view-only, no hold, no resume. A daemon restart keeps open
   rows and their paths; `Recover` re-serves them on the same link (or ends
   them as expired). Idle sessions' Chrome is closed after `idle_close_min`.

## Agent-to-agent hand-offs (A2A)

In a group, when one agent's reply addresses the other (an @mention, the name followed by `,` `:` `?` `!` `—`,
or the name opening a question), `bridge.maybeEnqueueA2A` publishes a turn for the peer through the shared task
store. The chain is bounded by `agent.a2a_max_depth` (default 3; the family agents run 10 for agent-sync agendas),
and every human message resets it.

Naming the peer is not the same as asking it something. So each candidate hand-off goes through a Jev check
(`a2aNeedsReply`, 2 s timeout, ~150 ms typical): does the reply ask the peer a question, ask it to reply with
something now, or pass the turn — or does it only acknowledge, agree, thank, settle who does what, or ask the
family? Only "needs a reply" (p ≥ 0.5) hands off. When Jev is unavailable, the first hop after a person spoke
hands off and deeper hops stop. Every decision logs `a2a: gate`. Off switch: `agent.a2a_gate_off`.

The event carries the sender's bot username (`from_bot`). On Discord the receiving daemon posts its answer as
a Discord reply to the sender's newest message in that channel from the last 15 minutes
(`discord.Bot.SendPeerReply`, through the optional `peerReplier` capability of the outbound). When no such
message is found, or the event came from a daemon without the field, the answer is an ordinary message.
Agents are named in prompts as "a peer", never "the other agent", so the wording holds for more than two.

## Security & Access Control

Multi-layered auth inspired by OpenClaw's pairing model. Fail-closed by default.

### DM Policy (`dm_policy` in config)

| Policy | Behavior |
|--------|----------|
| `allowlist` (default) | Only config `allowed_users` + dynamic allowlist |
| `pairing` | Unknown senders get an 8-char code; admin approves via CLI |
| `disabled` | All DMs denied (except config users) |

### Group Policy (`group_policy` in config)

| Policy | Behavior |
|--------|----------|
| `disabled` (default) | All group messages denied (except config users) |
| `allowlist` | Only `group_allowed_users` + dynamic allowlist |
| `pairing` | Unknown group senders get a pairing code; admin approves via CLI |

### Auth Decision Flow

```
Incoming message
  │
  ├─ Config user (allowed_users)? → ALLOW
  │
  ├─ Group message?
  │   ├─ group_policy=disabled → DENY
  │   ├─ In group_allowed_users? → ALLOW
  │   ├─ In dynamic allowlist? → ALLOW
  │   ├─ Rate limited? → SILENT DROP
  │   ├─ group_policy=pairing → PAIRING (send code)
  │   └─ → DENY
  │
  └─ DM message?
      ├─ dm_policy=disabled → DENY
      ├─ In dynamic allowlist? → ALLOW
      ├─ Rate limited? → SILENT DROP
      ├─ dm_policy=pairing → PAIRING (send code)
      └─ dm_policy=allowlist → DENY
```

### Pairing Flow

1. Unknown user messages bot → receives 8-char code (crypto-random, no ambiguous chars)
2. Admin runs `shell pairing approve <CODE>` → user added to `~/.shell/allowlist.json`
3. User's next message is authorized via dynamic allowlist
4. Codes expire after 10 minutes; max 20 pending requests

### Rate Limiting

In-memory sliding window: 5 attempts per 60 seconds per sender. Only applies to denied/pairing users. Rate-limited messages are silently dropped.

## Agent Interface

```go
type Agent interface {
    Send(ctx context.Context, req AgentRequest, onUpdate StreamFunc) (SendResult, error)
    Get(chatID int64) (*Session, bool)
    Register(sess *Session)
    Kill(chatID int64)
    KillAll()
    ActiveCount() int
    ListSessions() []Session
}

type AgentRequest struct {
    ChatID       int64
    SessionID    string            // claude session ID for --resume
    Text         string            // user message text
    Images       []ImageAttachment // {Path, Width, Height, Size}
    PDFs         []PDFAttachment   // {Path, Size}
    SystemPrompt string
}

type SendResult struct {
    Text      string
    SessionID string
    ToolCalls []ToolCall // tool calls observed
}
```

The process manager implements this interface using the bidirectional stdin/stdout JSON protocol.
Auto-retry on resume failure: falls back to fresh session.

## SQLite Schema

| Table | Key Columns | Purpose |
|-------|-------------|---------|
| `sessions` | chat_id, claude_session_id, status, created_at, updated_at | One session per chat |
| `messages` | session_id, role, content | Full conversation log |
| `message_map` | telegram_msg_id → session_id, user_content, bot_content | Reaction routing |
| `schedules` | chat_id, type, cron_expr, message, mode, next_run_at, enabled | Cron/once/heartbeat |
| `tasks` | chat_id, description, status, created_at | Background task queue |
| `browser_handoffs` | session, mode, chat_id, thread_id, path, link, status, expires_at, final_url, ended_by, note | Browser handoffs / live views (open → done/expired/cancelled/failed) |

## File Paths

| Path | Purpose |
|------|---------|
| `~/.shell/config.json` | Main configuration |
| `~/.shell/shell.db` | SQLite database |
| `~/.shell/shell.pid` | Daemon PID file |
| `~/.shell/mcp.json` | MCP config (auto-generated) |
| `~/.shell/bridge.sock` | RPC Unix socket |
| `~/.shell/pairing.json` | Pending pairing requests |
| `~/.shell/allowlist.json` | Approved users |
| `~/.shell/worktrees/` | Git worktree checkouts |
| `~/.shell/skills/` | Installed skills |

## Skills in the prompt

Skills are `SKILL.md` files in `~/.shell/skills/` (shared, installed from
`skills/`) and `~/.shell/agents/<agent>/skills/` (the agent's own). Tiers:
`core` (always full), `hot` (pre-loaded), `lazy` (one catalog line; the
agent reads the file on demand). A hot skill contributes only its
`<!-- hot -->` … `<!-- /hot -->` rules section when it has one, plus a
pointer to the full file. Hot skills are packed into `skill.HotTierBudget`
(3,200 tokens, estimated per rune class) with the agent's own skills first;
one that does not fit renders as a catalog line that says "hot, NOT loaded"
and is logged at startup and on reload (`skills: hot skills over the prompt
budget`). `status: draft` caps a skill to lazy until it graduates.

**Self-authored skills.** Each deep heartbeat carries a skill retrospective
(`bridge.buildSkillRetroBlock`): per skill, runs, failures, `SKILL.md` reads
and last use over 30 days, from the `tool_uses` log (`store.SkillUsage`), the
hot skills that are not loaded, and the agent's `playground/` drafts. The
agent may draft into `skills/playground/<name>/` (never loaded), graduate a
draft, change tiers or retire a skill. After every heartbeat the bridge
commits any change under the agent's own skills dir to the git repo holding
it (`~/.shell`), author = the agent, reloads skills, and sends one line with
the revert command to `agent.owner_chat_id` (0 = commit silently).
`USAGE.jsonl` changes alone never commit. No approval step: notify + revert.
`shell skills report [--days N] [--agent A]` shows, per agent, each skill's
owner, tier, whether it reaches the prompt, real usage, playground drafts and
the agent's self-authored commit count.

### Lanes (R1)

In a chat listed in `route.lane_chats` (off by default; `{"*": 0}` = every
chat, except a project's own forum topic and the system chat), each real turn is
routed **before** its session is chosen, by Jev with the v2 question and a
1.5 s timeout; on a timeout or error the thread keeps its previous lane.
- A **project lane** gets its own Claude session, on a negative "session
  thread" allocated in `lane_sessions`, and that project's scoped
  `[Project]` block.
- The **general lane** keeps the chat's existing session.

The turn keeps two thread ids. The session thread is used for the process
key, session row, rotation, prefix hash and compaction. The real thread is
used for delivery, transcript, message maps and the shadow. Acted-on
decisions are logged with `source = lane`.

For continuity, a lane turn gets the thread's messages that its session
missed from the thread's other sessions. The message map records the
answering session, so reactions and regenerate follow the lane. `/new`
resets the thread's lanes too.

## Idle rotation and cache warm-up

Every 10 minutes the daemon rotates idle sessions that are due (flag, age or
day boundary). A warm-up turn follows only if the session finished an
interactive or scheduler turn in the last hour; heartbeats and earlier
warm-ups do not count. The check reads `usage`, because warm-up prompts are
also stored as user messages. A session left cold pays for its cache write on
its next message. After a restart, sessions with a real turn in the last two
hours are warmed.

## Heartbeat agenda and external events

Before each heartbeat the daemon builds an **agenda**
(`bridge.HeartbeatAgenda`) from:
- new real messages since the last beat, per chat (message-id watermark);
- the agent's own schedules the scheduler auto-paused;
- tools that failed 3+ times in 24 h;
- active projects with an open 待決定 and no human message in their own thread
  (or Notion activity) for 3 days, each at most every 3 days and only from
  the doc's owner;
- pending delegated tasks;
- new **events**.

An empty agenda on a non-deep beat takes no turn. The housekeeping still
runs (the agent's skill commit, memory reflect), and the empty reply counts
as a no-op, so the idle backoff applies. Otherwise the agenda is appended to
the beat, and deep beats always run.

Events are normalized and deduplicated in `events`, keyed by source and
dedup id, with a one-line summary and a reference. With `events.spool` on
(off by default), each heartbeat ingests
`<agent dir>/events/inbox/*.json`, written by external producers such as a
cron script, and moves each file to `done/` or `rejected/`. The agent marks
events `done` or `ignored` with `shell_event`. `shell events list|inject`
tests the path without a producer. The bridge adds one itself:
`bridge/dropped_reply`, when a turn answered a person at length and also said
`[noop]`, so the answer was not sent (`internal/bridge/dropped_reply.go`).
Design: `docs/DESIGN-HEARTBEAT-AGENDA-EVENTS.md`.

## Weekly review and suggestions

Once a week (`review.cron`, default Wednesday 10:30), each agent that has
`agent.owner_chat_id` set runs a review. It is an `agent.review` event on the
durable queue (`internal/daemon/review.go`), with a schedule registered by
dedup key `agent:review`.

The daemon builds an evidence pack for the agent's last 7 days:
- OwnerEval counts.
- Reactions, which are logged to `feedback_events` whatever command they also
  trigger.
- Skill usage.
- The agent's suggestions: open ones, and ones decided this week together with
  the owner's words.
- Its older `loop:proposals` headlines.
- Its project steward proposals filed this week, counted by outcome and
  listed with who answered and their words (`stewardEvidence`), and its goal
  schedules that are open or moved this week, with runs used and judged
  claims and their cost (`goalEvidence`). The prompt asks it to remember
  which kinds of asks the family takes up.
- Its last reflections.
- How its messages were routed to lanes, and the messages it re-labelled.
  It can fix routing itself with `project set-instructions`.

It then runs one system turn. The agent changes what it can itself and files
at most three suggestions with the `shell_suggestion` tool (a table in its
`shell.db`). The daemon sends the owner the agent's summary and the new
suggestions.

The owner answers in plain words in their DM. That chat's agent records the
answer with `shell_suggestion(action=decide)`, which is refused from any other
chat. The owner can also use `shell suggestions decide`. `shell suggestions
review-now` runs the review on the next tick. Design:
`docs/DESIGN-ROUTER-AND-SUGGESTIONS.md` (S0).

## Message router (R0: shadow)

`internal/route` decides a message's **lane**: one of the chat's active
projects, or `general`. The sticky rule (`route.sticky_threshold`, default
0.6) keeps an unsure switch in the thread's previous lane. There are two
backends:
- **jev**: the typed-decision model. Live, it reuses the Jev shadow's
  `which_project` answer through `decide.Shadow.OnWhichProject`, so there is
  no second call.
- **keyword**: a local baseline built from project title words.

Every real turn in a chat with projects logs one `route_decisions` row per
backend (`source = live`, with the Telegram message id). Nothing on the turn
path reads these rows yet.

Scoring:
- `shell route replay` re-routes the last N days of real user messages (from
  the agent's own `messages`), in thread order (`source = replay`).
- `shell route judge` labels those messages with a stronger model through the
  Claude CLI (`route.judge_model`).
- `shell route label` records the owner's override.
- The `shell_lane` tool lets the agent label the message it is answering.

Labels go in `route_labels`, keyed by chat, thread and text hash; no text is
stored. `shell route report` scores each backend against the strongest label,
next to the always-general baseline. Design:
`docs/DESIGN-ROUTER-AND-SUGGESTIONS.md` (R0).

### Weekly chat retro (S1)

For each chat in `review.chat_retro_chats`, weekly (`review.chat_retro_cron`,
default Sunday 19:30), there is an `agent.chat_retro` event. The agent reads
its week in that chat, grouped by lane, in a system turn; its retro is never
posted. It may file one suggestion `for_chat` (`audience = chat:<id>`),
written in the chat's language. The harness posts it into the chat's main
thread, and extras are withdrawn.

While the suggestion is open, that chat's turns carry an
`[Open suggestion #N …]` line. The agent records the family's answer with
`shell_suggestion(decide)`, which is allowed in that chat, with
`decided_by = chat`. The owner review delivers only `owner` suggestions.

## Shadow Router

When the `TYPESAFE_API_KEY` secret resolves (secret store, then
environment), every real user turn and peer relay — not heartbeats,
prewarm or scheduler turns — is also shown — after
its context is built, on its own goroutine with a 5 s deadline, fail-open —
to a decision model with a few typed questions: which active project is
this about (choice over slugs + `none`), on peer-agent turns whether to reply
at all, and whether the message holds an open question or a decision. The
state sent is the message text (clipped to 2,000 runes) and where it was
said; never the transcript or memory. Answers land in `router_decisions`
beside the facts needed to score them (the project whose own thread this
was, whether it was a peer turn, and the Telegram message id so each answer
can be checked against the words it judged). Nothing reads those rows on the
turn path.
Pass criteria and the verdict schedule: plan § P3.7.

## Progress Voice

While a turn runs, the placeholder message ticks every 2 s. Its wording comes
from `<workspace>/progress-phrases.json`, a file each agent owns and may
rewrite in its own voice (the environment prompt says so). The handler loads
it with an mtime check every 30 s, validates each phrase to one short plain
line, and falls back to built-in defaults per slot. Tool names map to
families (search / browse / memory / file / shell / default) so the screen
never shows a raw tool name. The voice lives in `internal/progress` and is
shared by both platforms: Telegram and Discord read the same file, so an agent
sounds the same on either. On Discord one goroutine owns every placeholder
edit (progress ticks, then streamed text), so a late tick cannot overwrite the
reply.

## Reaction System

Emoji reactions on Telegram messages route to actions via `config.reaction_map`:

| Emoji | Action | Behavior |
|-------|--------|----------|
| 👍 | go | Approve plan / unblock |
| 👎 | stop | Reject plan / stop blocked task |
| ❌ | cancel | Cancel active plan |
| 📋 | status | Show session info |
| 🔄 | regenerate | Re-invoke Claude on original exchange |
| 📌 | remember | Store bot response to memory |
| 🗑 | forget | Delete exchange from log |
| 🔁 | retry | Retry blocked plan task |

Reactions work via `message_map` which links each Telegram message ID back to the original user/bot exchange and session.

## Planner Loop

```
/plan "goal"
  │
  ▼ Claude drafts plan (markdown task list)
  │
  ▼ User reacts 👍 (go) or 👎 (stop)
  │
  ▼ For each task:
  │   ├─ Create worktree branch (if enabled)
  │   ├─ Execute (Claude runs task)
  │   ├─ Test (run test_cmd)
  │   ├─ Review (Claude reviews diff + test output)
  │   └─ Verdict:
  │       ├─ done → next task
  │       ├─ needs_revision → retry (up to max_retries)
  │       └─ needs_human → block, await user reaction
  │
  ▼ Merge worktree → notify completion
```

Plan states: `idle` → `drafting` → `executing` → `done` (or `blocked` → resume).

Multi-repo support: tasks can target different repos, each with its own worktree.

## Tasks Between Agents

`~/.shell/shared/tasks.db` (`internal/transcript/taskstore.go`) holds tasks one
agent gives another, or itself, plus the events that announce them. An agent
runs `shell-task create --to <who>`; `POST /task` resolves `<who>` (`self`, a
bot username, a name or an alias, any case) to a bot username
(`config.ResolveAgent`), stores the task and publishes `task.created`. The
recipient's daemon polls events by its own bot username and starts a turn. A
name that matches no known agent gets a 400 listing the valid ones and stores
nothing, because no daemon would ever pick that event up.

Task turns run in the system session, and a message one agent addresses to
another (A2A) runs in the session of its chat and thread. Both events are
consumed when they are read, so nobody sends them again. If the session is
busy, the turn waits for it, up to 50 minutes (`internal/daemon/turnwait.go`).
It starts only when the session was free on two looks in a row, five seconds
apart, so a person's message that is already queued goes first. After a wait of two minutes or more, the
prompt says how old the message is. A restart ends the wait at once. A turn
that never ran stays visible in the heartbeat agenda: a task as a pending task,
a peer message as a `bridge/peer_message_missed` event.

Giving a task to a peer, completing it and failing it each post one line to the
task's chat. `agent.ops_threads` (chat id to thread id, in each agent's own
config) sends those lines to that chat's operations thread; a chat not listed
gets them in its main thread.

A task can also be open to any agent (`shell-task post`, stored with an empty
recipient). Open tasks send no event: they show in each agent's heartbeat
agenda and in `shell-task board`. `claim` gives one to the claimer, `release`
puts it back. A task an agent has had for longer than its TTL is shown as
overdue; nothing fails it. See `docs/DESIGN-TASK-BOARD.md`.

## Heartbeat System

Periodic check-ins routed through Claude with full context:

1. Scheduler fires every N minutes (`/heartbeat 30m "Check inbox"`)
2. Bridge enriches with: recent exchanges, heartbeat insights, pending tasks, memory
3. Claude responds with awareness of conversation state
4. `[noop]` suppresses output when nothing to report
5. Claude uses `scripts/shell-remember --action heartbeat-learning` for insights
6. Claude uses `scripts/shell-task complete --id N` for task completion
7. Memory reflection runs after each heartbeat cycle

Every beat is an ephemeral turn: a fresh CLI spawn with no `--resume`. The
enrichment carries all the context a beat needs, and resuming the system
chat's session only replayed its growing history after the cache had lapsed
(~88k cache-creation tokens per hourly beat for a `[noop]`, vs ~30k cold).
The enrichment lists recent history once per chat, not once per session
row (a forum group has one session per thread).

Every Nth beat (`scheduler.deep_reflect_interval`) is a **deep reflection**
beat on the `heartbeat_deep` model. It carries extra context and is journaled
to the `reflections` table:

- **Pinned memory audit.** Two cuts, in order of consequence: the
  *system-prompt cut* (operating pins that did not fit `memory.system_budget`
  this generation — packed newest-created-first by `packOperatingPins`, the
  same helper the composed prompt uses, exposed via `SystemPromptPinCut`) and
  the *retrieval cut* (what `ghost_context` can surface under its
  importance-ranked sub-budget). The system-prompt half has no minimum: one
  dropped pin is a rule the agent lacks on conversation turns. The beat's first
  job is to shrink the pin set (merge / trim / unpin) until nothing is dropped.
- **Journal contract.** A deep beat with nothing to send writes `[noop]` on the
  first line, then a short journal. The bridge blanks any response containing
  `[noop]` before delivery, so the journal is recorded but never reaches a chat.
- The skill-inventory retro block is not injected: its usage meter is only
  written by the `run-skill` wrapper, which the agent bypasses.

**Project steward** (`scheduler.project_steward`: `"on"` or `"shadow"`, off by
default; design `docs/DESIGN-AGENT-LOOPS.md`, step 1). A deep beat also lists
the active projects whose doc this agent owns, with each project's 目標, its
open 待決定 count and top items, its language, and when a person last wrote in
its thread, and the proposals it filed there in the last 30 days with how
each ended ("asked 3 days ago (no answer): …"). The instructions also list
what the agent can do alone once the family says yes, prefer do and goal
over ask, add a self-check before filing, and cap `change` at 200
characters (`bridge.DefaultStewardOptions`, the winner of the offline eval
in `docs/DESIGN-STEWARD-EVAL.md`). The agent files up to two next-step
proposals with
`shell_suggestion(source="steward", project=<slug>)`: `change` is what the
family reads (at most two short sentences in the project's language, ending
in a yes/no question), and `evidence` (starting DO, ASK or GOAL) stays in the
ledger. The server holds two caps: two waiting per beat, and one open
proposal per project. Right after the beat the daemon sends them. In `"on"`
mode each goes into its own project's thread (suggestion audience
`chat:<id>` plus `thread_id`) and is logged to that thread's session. That
thread's turns then carry an open-suggestion line, so anyone there can answer
it; the agent records the answer and, on a yes, starts the step in that turn.
In `"shadow"` mode they go to the owner's DM as one digest. Owner-only rows
never hold a project: in `"on"` mode the listing names them as unseen by the
family, and filing a thread proposal for that project withdraws them. The
weekly chat retro ignores steward rows.

**Steward auto** (`scheduler.steward_auto`: `"on"` or `"shadow"`, off by
default; design `docs/DESIGN-STEWARD-AUTO.md`). The steward may file a
low-risk step as `AUTO` (evidence's first word): free, private, undoable,
one sitting, and nothing the family declined. Such a step is done and
reported, not asked about. The RPC refuses auto when it is off, within 30
days of a declined steward proposal in the project, or when the project
already had one in the last 7 days. With auto `"on"` (and the steward
`"on"`), the daemon enqueues `project.event{steward.auto}`. That turn runs
the step in the project's thread, posts what it did with one yes/no next
step, and closes the row done by `auto`; `[noop]` withdraws it. Otherwise
the owner's digest says "would do without asking" and the row is withdrawn
by `shadow`. The weekly review counts auto rows apart from the family's
answers.

Quiet hours (default 10 PM–7 AM) suppress heartbeat firing.

## Scheduler

Three schedule types:
- **cron** — recurring (5-field cron or aliases: @hourly, @daily, etc.)
- **once** — fire-and-forget at a specific time
- **heartbeat** — periodic check-in with enriched context

Three modes:
- **notify** — plain message sent to chat
- **prompt** — routed through Claude for reasoning. With `chat_id` 0 it is a
  silent job an agent schedules for itself: the turn runs in the system chat and
  nothing is delivered. A notify needs a chat, and one without is auto-paused
- **event** — not bound to chat delivery: the fire enqueues its payload on the
  task queue and is done; a consumer owns everything downstream (projects use
  this for research passes and the Notion poll)

1-minute tick loop checks `GetDueSchedules()` and fires matching entries.

**Missed fires** (`internal/scheduler/replay.go`, durable queue only). After the
daemon or the machine was down, only the latest missed occurrence of a schedule
is considered, and it runs only before its deadline:

| Schedule | Still runs until |
|----------|------------------|
| one-shot, or cron rarer than daily | 24h after it was due |
| daily cron (smallest gap between coming runs is one day) | end of that local day |
| more frequent cron | 1h after it was due |
| heartbeat | its own interval (unchanged) |

No deadline is shorter than 1h. A replay that would post to a chat waits for
quiet hours to end, and a daily job is not held into the next day. A late notify
message ends with when it was due; a late prompt job is told the same. Past the
deadline the run is recorded as `dropped_missed`, `last_run_at` is left alone,
and `agent.owner_chat_id` gets one line listing what was dropped. Pausing and
resuming a schedule replays nothing.

**Goal schedules** (design `docs/DESIGN-AGENT-LOOPS.md`, step 2). A schedule
row can carry a goal: `goal`, `done_criteria`, `goal_notes`, `goal_project`,
`max_runs`, `goal_runs` and `goal_status` (open, done, impossible, expired or
cancelled). `shell_schedule(create, goal, done_criteria, project, cron,
max_runs?)` makes one. It is an event-mode cron schedule with an explicit
dedup key `goal:<slug>:<hash>`, so asking for the same goal twice returns the
running schedule. Creation is refused if any fire in the next 8 days lands in
quiet hours (the scheduler's zone), because each step posts in a family thread. Each fire
(`project.event` / `goal.due`) runs one step as a project turn in the
project's thread. The prompt carries the goal, the done check, the notes and
the last report. The step reports with `shell_schedule(progress, id,
evidence, notes)`: the evidence goes into a `job_runs` row (trigger_context
`goal`, verdict `progress`) that is not counted as a fire, and the notes
replace the goal's notes for the next fire. The step that believes the done check is met calls `shell_schedule(done, id,
evidence)` instead. The **DoneJudge** (`internal/judge`) is a separate
`claude -p --model sonnet --output-format json` call. It runs with no tools
(`--tools ""`, and Bash, Write and Edit named as disallowed), no MCP servers,
a scratch working directory and the process manager's child environment, and
it reads only the goal, the criteria and the evidence. Met closes the goal as
done, and impossible closes it as impossible; both disable the schedule.
Anything else counts as not met: empty evidence, a timeout (45 s, inside the
MCP client's 60 s limit), unparseable output or an unknown verdict. Not met
returns its reason to the agent and the goal keeps running. Each ruling is a
`job_runs` row with its verdict, reason, evidence and `judge_cost_usd`, and
each call that reaches the model adds a `usage` row with source `judge`.
After three judge failures in a row, the reply tells the agent to alert the
owner. A run is counted only after its turn has run, so a failed turn that
the queue retries does not use one up. A goal that uses its `max_runs`
closes as expired, its schedule is disabled with paused_reason
`goal_expired`, and one line goes to the thread. `cancel` closes the goal as
cancelled. The steward listing shows each project's running goals. A
steward GOAL proposal, once answered yes, tells the agent to create one.
**Goal lessons** (step 4, LessonStore, `internal/memory/lessons.go`). The
call that closes a goal can carry `lessons`: up to 3 lines. That call is
either a `done` the judge closes, or the `progress` of the last run before
expiry. They are written to ghost in the agent namespace of the project's
chat as `procedural` memories, tagged `lesson`, the project's ghost tag and
`goal:<id>`, plus `locked` so ghost's reflect never merges or decays them
away. A lesson the project already has is skipped. Lessons sent while the
goal stays open are dropped, except on its last run (a not-met `done` there
still keeps them, since the goal expires next). Each goal fire lists the project's 5 newest
lessons in its prompt. They are fetched by tag, because per-turn recall is
keyed on the latest message and would not find them.

## Projects

A **project** binds a living document, a chat (or forum topic), a research
schedule and a memory tag into one named unit. Design, decisions and phases:
`docs/PLAN-PROJECT-WORKSPACE.md`.

**Who does what.** The family talks in Telegram. The agent owns the doc:
it writes through the project skill (`doc-write` over RPC), each write is a
commit in the project's own git repo (`workspace/projects/<slug>/`), and the
commit hash is the receipt. A render task mirrors the new rev to a Notion
page, touching only the sections whose hash changed (the `block_map` records
section → block ids). A new page is created under its area's page when the
project has an area whose page exists, else under `notion.project_parent_page_id`,
so the Notion tree reads root → area → project. A weekly **event** schedule fires one bounded research
pass per project; the consumer runs the turn and delivers a ≤3-line delta to
the project's chat. One shared poll job lists comments on every mapped block
and turns each unanswered human thread into an event; the agent fixes the doc
and replies in the thread.

**Two kinds of Notion binding.**

| | Rendered page | Adopted page |
|---|---|---|
| Made by | the renderer | a human |
| `block_map` | sections → blocks, with hashes | `adopted: true`, top-level block ids |
| Comments → events → in-thread reply | yes | yes |
| Rendered / reconciled | yes | **never** — the renderer speaks only headings, bullets and paragraphs and would erase tables and checkboxes |
| Page edit | reconciled into the doc as a human-edit commit | counts as human activity; block list re-read |
| Bound with | `project create` (skill) | `shell project adopt <slug> <url>` |

**Focus: what a turn sees.** In a project's own thread — a group forum topic
whose id is the project's `message_thread_id` — the turn gets a scoped
`[Project]` block: that project alone, plus the 決定 (decisions), 待決定
(open questions) and 現況 (checked facts) sections quoted from its doc, each
cut at 1500 characters with a note to read the doc. An over-long 決定 is not
cut from the end: `bridge.CutDecisions` keeps the undated text at its top and
then whole dated entries, newest first whatever order the doc uses, and says
how many were left out; undated text longer than the cap is itself cut and
leaves no room for entries. The post summary below uses the same rule. The thread id decides; nothing
is classified. Anywhere else the turn gets the chat-wide `[Projects]` list.
Two projects claiming one thread is ambiguous and falls back to the list.

**Areas** (`docs/DESIGN-PROJECT-AREAS.md`). An area is a project row with
`kind = area`: an umbrella for one recurring kind of work (travel, home,
school). Its projects name it in `area`, carry a `stage` (shown as a Discord
forum tag), and get their own place from `project create --area <slug>
--place auto`. The area's `place_ref` (`discord:<forum id>` or `telegram`)
picks where: the RPC calls `rpc.Places`, which the daemon implements over
the platform bots (`daemon/places.go`: Discord forum posts, Telegram forum
topics) and binds the new thread as the project's `message_thread_id`.
Archiving a project in an area closes its place. An area's own `[Project]`
block adds a guide line and an index of its projects with their threads; a
project in an area points at the area's doc for shared constraints.

Agents make areas themselves (part 2 of the design). `create --kind area
--place new` finds or creates the area's text channel and forum in the
chat's Discord server by name (`Places.EnsureAreaPlaces`), so the second
agent that runs it reuses the first agent's channels and registers its own
row. **The post is the shared record** between the per-agent registries:
`--place auto` joins an open post with the same title (`FindThread`), and
`project join --thread <post>` registers an agent's own row for another
agent's post (`ThreadInfo`: title, forum, tag). A turn in a Discord thread
that is none of the agent's projects gets a one-line join hint.
**One record per post** (`internal/project/record.go`, `internal/rpc/records.go`;
`docs/DESIGN-PROJECT-AREAS.md` part 5): title, emoji, stage and status live in
`<shared root>/project-records/<thread>.json`, written under a lock every agent
shares. An agent's own change publishes the field it changed; a person's rename,
tag change, close, reopen or delete of a post reaches it through Discord thread
events (`internal/discord/threads.go`); each agent's row is refreshed from it
after an event and before a turn in the thread, and an agent with no row for a
recorded post gets one without `project join`.
**Task threads** (part 6): `project thread` opens a thread under a first
message in a text channel (`discord.Bot.OpenTaskThread`), an ordinary topic
with its own session; `project create … --from-thread` promotes it to a post
(link back, pointer forward, thread closed). A quiet project with a record is
listed in the weekly review for one agent, once (`project.ClaimEndAsk`). The weekly
review lists the agent's areas and its active projects that have no area,
so it can propose homes; a new area needs a person's yes, a post does not.

**One doc per post** (part 3). A project with its own Discord place (a post, or an area's channel) keeps its doc in one git repo both agents share: `~/.shell/shared/projects/post-<thread>/`, beside the shared transcript. Each agent's `workspace/projects/<slug>` is a symlink to it.
- `project.LinkShared` runs at create, move and join, and for every such project at daemon startup. The first agent moves its doc there and becomes the owner. A later agent's own content is kept as `notes-<agent>.md`, and its turn block asks it to fold that in.
- Writes cannot lose each other's updates. Every read the agent sees (doc-read, the research and comment prompts) records the rev (`NoteSeen`). doc-write takes a lock both daemons share and refuses a shared doc that moved since (409: "doc-read again").
- Only the owner runs research and keeps the post summary. When it cannot edit a post's first message, it keeps a pinned summary message of its own (`summary.json`).
- One Notion page per shared doc (`docs/DESIGN-PROJECT-WIKI.md`). The page's state lives beside the doc in `notion.json` (page id, block map, `rendered_rev`, watermark, handled threads), not in either agent's row; every row's `export_ref` is set to that page id. `project.BindingStore` routes these fields for the Notion code, and the owner seeds `notion.json` from its row the first time. Any agent's write renders to the page under `.notion.lock`, waiting out the other daemon's render (`project.NotionLockWait`, longer than one render; the task queue retries with no backoff, so failing fast would burn every attempt). Only a render that reached Notion moves `rendered_rev`. Only the owner polls the page, and its poll queues a render when `rendered_rev` is behind the doc's head, under a fresh key when the render for head failed for good. A page edit is folded into a shared doc only while `rendered_rev` is the head.
- Ownership moves with `project take <slug>` (skill, RPC) or `shell project take <slug> --config <agent>`, run by the agent taking over. It writes that agent's research flag into `owner`, so `claimOwner` keeps it there, and it is refused when the current owner runs research and the taker does not.

**Doc health, deadlines, and measuring context** (part 4).
- doc-write refuses content that isn't a doc (`project.CheckDocShape`): a JSON envelope, doc-read's header line, or an unconfirmed cut of 75% or more (`--confirm-shrink`).
- When a doc becomes shared and this agent has notes, a one-time `notes.fold` project event runs a quiet turn in the post's session to fold them in. While the notes file exists it is asked again whenever the doc is linked, including at every daemon start.
- Open questions may end with `(by YYYY-MM-DD)`. The heartbeat agenda lists those due within 7 days, or overdue, at most every 3 days per item, and only to the doc's owner.
- `shell steward eval --config <agent config>` renders the steward prompt for each owned project per variant (`--variants base,a,b,c,d`; d adds the auto kind), has the agent's model write one proposal, checks its format in code and has a judge grade it (new / agent_led / useful / concrete / grounded / low_risk). `--baseline` grades the filed proposals instead. It works on a copy of shell.db, stops at `--budget`, and writes every cell to `~/.shell/steward-eval/<ts>-<agent>/cells.jsonl`.
- `shell project eval` samples replies in project posts and has the route judge grade each against the doc as it stood then (used / ignored / contradicted / reasked / na).

**Keeping places current.**
- A project post's first message is its **live summary**. `project.OpenerText` renders it from the doc (目標, 決定, 待決定, stage, date), and it is edited in place after every doc write: the doc-write RPC, a stage change, and a human edit reconciled from Notion (`project.RefreshOpener` → `Places.UpdateOpener`). Only the bot that opened the post can edit it.
- The pinned 📋 home becomes a **board grouped by area** once a chat has an area. Each area row links its channel, and each project row shows its stage and ❓N (open questions) and links its post. Projects with no area are listed last.
- Focus. A lane-routed message about a project that has a post asks the agent to leave ONE line in the post, and only when something was settled (`postNoteLine`, sent via `shell_relay` with the post's thread). The per-turn project line also asks for `project stage` when the project moves to its next step. The weekly review lists projects in an area with no human activity for 3+ weeks (`staleEvidence`), to ask keep, pause or archive, and never to archive unasked. "Last touched" is `store.LastHumanTouch`: the latest of a Notion edit, a person's message in the project's post, and a lane-routed message. `shell project report [--days N]` prints, per area, each project's messages in its post vs routed from elsewhere, doc commits, stage and last touch. The weekly check reads it.
- An area's research pass uses its own prompt, `project.AreaResearchPrompt`. It folds lessons from finished projects into the area doc, and checks that each active project in the area is moving.

**Needs you.** The pinned 📋 list marks each active project with `❓N`, the
number of open items under its doc's 待決定 section — bulleted or numbered,
not checked off, not struck through.

**Rules the write and poll paths enforce.**
- *Doc budget (24 KB) and log cap (8 KB).* The research prompt states size vs
  budget; `doc-write` refuses an agent write that leaves the doc, or its
  更新紀錄 section, over budget **and** larger than before. Shrinking is always
  accepted; human edits are never refused. 決定 is never cut.
- *Poll backoff.* A project with human activity, research, or creation in the
  last 7 days is swept every 30-minute tick; a quiet one every 6 hours
  (`notion_polled_at`, written without touching `updated_at`).
- *Stagger.* Research schedules register at minute `10 + (id mod 5) × 10`,
  never on the hour.
- *Lifecycle.* `active | paused | archived`. Archiving is an owner action,
  never automatic; it disables the research schedule and removes the project
  from the poll set, the pinned list and the agent's [Project] block.

## Memory

Powered by the `ghost` library for semantic memory:

- **Namespaces**: `shell:chat:CHAT_ID`, `shell:chat:CHAT_ID:heartbeat`
- **System namespaces**: always-on context (identity, ltm tiers)
- **Global namespaces**: cross-chat background context
- **Profiles**: per-chat config for budgets and namespaces

Key operations:
- `InjectContext()` — prepend relevant memories to user message
- `SystemPrompt()` — load always-on namespaces
- `LogExchange()` — store conversation for future recall
- `RunReflect()` — promote/decay/prune memories post-heartbeat

## Secrets

Design and evidence: `docs/DESIGN-SECRETS.md`. Secrets live in the
`shell-secrets` store (age-encrypted file, local identity file, no OS
keychain) and resolve through `config.Secret(name)`: store first, then the
environment. Config refers to secrets by **name** (`telegram.token_env`, `discord.token_env`,
`notion.token_secret`); values are read at startup and handed to the
component that needs them — the Telegram client in-process, the Notion
token into the Notion MCP server's env only, the Jev key to the decider.

A Claude CLI child never inherits them. `process.Manager.childEnv` strips
every store-managed name, every configured reference and anything ending in
`_BOT_TOKEN` from the child environment, then adds `secrets.passthrough`
(default: what skill scripts read — `GEMINI_API_KEY`, `BRAVE_SEARCH_API_KEY`,
`TAVILY_API_KEY`, and `NOTION_TOKEN`, since the notion skill is a Bash
script) with their values. The planner's subprocesses use the same policy.
The lists are computed at daemon start; `claude.env` names bypass stripping
by operator choice. Exported
variables would otherwise survive every in-place restart, so stripping is
active on each spawn rather than a one-time omission. `shell secrets doctor`
reports each reference's source and the child-env policy without printing a
value; `shell-secrets doctor` covers the store itself.

## Configuration

`~/.shell/config.json` — all features are opt-in via flags:

```json
{
  "telegram": { "token_env", "allowed_users", "reaction_map" },
  "discord": { "enabled", "token_env", "users", "chats", "guilds", "steer", "stop_button" },
  "claude": { "binary", "model", "model_routing": { "conversation", "heartbeat", "heartbeat_deep", "compaction", "chat_models": { "<chat_id>": "<model>" } }, "timeout", "max_sessions", "work_dir", "allowed_tools", "disallowed_tools", "setting_sources" },
  "store": { "db_path" },
  "memory": { "enabled", "db_path", "budget", "profiles", "chat_profiles" },
  "planner": { "enabled", "test_cmd", "conventions", "max_retries", "worktree" },
  "scheduler": { "enabled", "timezone", "quiet_hour_start", "quiet_hour_end" },
  "tunnel": { "enabled", "cloudflared_bin", "max_tunnels" },
  "browser": { "enabled", "tailscale_bin", "handoff_ttl_min", "max_ttl_min", "idle_close_min" },
  "pm": { "enabled", "max_procs", "log_lines" },
  "reload": { "enabled", "source_dir", "debounce" },
  "secrets": { "enabled", "store_path" }
}
```

## Daemon Initialization

`daemon.New(config)` wires everything in order:

1. Open secret store (if enabled)
2. Export secrets to env for child processes
3. Open SQLite store
4. Load skills from `~/.shell/skills/` and `.agent/skills/`
5. Merge allowed-tools (config + skills + MCP auto-approve)
6. Write MCP config to `~/.shell/mcp.json`
7. Create process manager (with MCP config path + bridge socket path)
8. Initialize memory store (if enabled)
9. Initialize planner (if enabled)
10. Initialize tunnel manager (if enabled)
11. Initialize process manager (if enabled)
12. Create bridge with all components
13. Create Telegram bot
14. Wire async callbacks (notifier, cron parser)
15. Create RPC server for skill scripts + MCP
16. Initialize scheduler (if enabled)
17. Start reload watcher (if enabled)

`daemon.Run(ctx)` starts RPC server + Telegram long-poll + scheduler tick loop.

## CLI Commands

| Command | Description |
|---------|-------------|
| `shell init` | Create config dir and default config |
| `shell daemon [--watch]` | Start bot daemon (--watch for live reload) |
| `shell restart` | Send SIGHUP to running daemon |
| `shell stop` | Send SIGTERM to running daemon |
| `shell send "msg"` | One-shot test without Telegram |
| `shell status` | Show active sessions |
| `shell session list\|kill` | Session management |
| `shell search "query"` | Web search from CLI |
| `shell mcp` | MCP stdio server (spawned by Claude CLI) |
| `shell project list\|show\|archive\|bind\|adopt` | Owner ops on the project registry (`--config` selects the agent) |
