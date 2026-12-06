# Spike: background jobs as a first-class thing

2026-12-05. Spike only: no code changed. Follows
`docs/RESEARCH-CLAUDE-INTEGRATION.md`. CLI: Claude Code 2.1.337.

## Question

Agents run long work by starting their own `claude -p` in the background, and
the "done" message is sometimes lost. What should shell own so a long job
always reports back to the chat it came from?

## Summary

The lost messages have one cause: agents start their jobs with `shell_pm`, and
a process started by `shell_pm` gets the daemon's environment, which has no
bridge socket path and no chat id. The job's last step, `shell-relay`, falls
back to a socket path that does not exist and exits.

The smallest fix is in `shell_pm`: give started processes the agent's chat
environment, and let a start ask for a turn in the originating chat when the
process exits. A dedicated job tool and native background subagents are both
workable next steps; neither is needed to stop the loss.

## What agents do today

From the two agents' session transcripts on 2026-12-05 (seven jobs):

1. Write a brief to a file (`JOB-<time>.md` or `prompt.md`).
2. Write a `run.sh` that runs `claude -p "<brief>" --model <large model>` with
   either `--dangerously-skip-permissions` or `--permission-mode acceptEdits`
   plus an allow list, then calls `shell-relay --chat-id … --thread-id …` with
   a result file, or a fallback "my job stopped" line.
3. Start it with `shell_pm(action="start", command="./run.sh")`.
4. Reply to the chat that the job is running, and poll `status.txt` on later
   turns.

Two of these jobs ended with `bridge socket unreachable (sandbox?):
~/.shell/bridge.sock — nothing was done`. The work finished; the message did
not arrive, and the agent found it only when the owner wrote again.

## Why the message is lost

- `shell-relay`, `shell-remember` and `shell-task` use
  `SOCK="${SHELL_BRIDGE_SOCK:-$HOME/.shell/bridge.sock}"` (line 5 of each
  script). The real sockets are `~/.shell/agents/<agent>/bridge.sock`
  (`internal/daemon/daemon.go:225`).
- `SHELL_BRIDGE_SOCK`, `SHELL_CHAT_ID` and `SHELL_MESSAGE_THREAD_ID` are set
  only on Claude child processes (`internal/process/manager.go:363-379`).
- `shell_pm` runs `sh -c` with no `cmd.Env`, so its children inherit the
  daemon's environment (`../shell-pm/internal/pm/pm.go:185-190`), where those
  variables are absent.

Other weak points in the hand-rolled pattern:

- Nothing in shell knows the job exists. `shell_pm` records an exit code in
  memory only, and its `OnExit` hook is never set on the RPC path
  (`pm.go:31,72,542-551`).
- The job's cost and tokens reach no ledger: the inner `claude -p` writes text
  output to a log file.
- Permission mode and model are whatever the agent typed. One agent's jobs ran
  with `--dangerously-skip-permissions` on the largest model.
- No prompt text tells agents how to run a long job
  (`internal/bridge/prompt.go:28` covers servers only).

## What shell already has

- A durable queue with leases, retries, `not_before`, `expires_at` and
  idempotency keys (`internal/store/tasks.go:26-79`,
  `internal/scheduler/queue.go:274-375`), and a `message.turn` kind with a sink
  that posts to a chat and thread (`internal/daemon/telegramqueue.go:180-185`).
- A pipeline for turns nobody asked for
  (`internal/bridge/followup.go:22-75`): noop suppression, artifacts,
  transcript, delivery.
- A `job_runs` ledger pattern (`internal/store/jobruns.go`).

Not usable as is: the delegation store (60-minute TTL, results are not pushed
to chat, `docs/TASKS.md:60-80`); external events (read only by the heartbeat
agenda, no thread routing).

## Test: native background subagent in a headless session

One `claude -p` stream-json session, small model, `Agent` allowed, about
$0.008. The model started a background subagent and ended its turn at once.
The stream then carried, with stdin left open:

```
system/background_tasks_changed   {"tasks":[{task_id, task_type:"local_agent", description, start_time}]}
system/task_started               {task_id, is_backgrounded:true, spawn_depth:1}
result success                    "STARTED"            <- the turn the user asked for
system/task_progress              {description, usage:{total_tokens, tool_uses}, last_tool_name}
system/task_updated               {patch:{status:"completed"}}
system/task_notification          {status:"completed", output_file}
system/background_tasks_changed   {"tasks":[]}
system/init, assistant, result    <- a turn the CLI started itself, with the outcome
```

So it works, and `background_tasks_changed` gives shell an exact list of what
is still running. Two things to note:

- The CLI started **two** turns of its own: one when the subagent first
  returned ("not finished yet") and one at the real end. Each would be pushed
  to the chat as a follow-up today.
- Shell's idle timer does not know about background tasks. Between turns
  nothing is "busy", so the process is killed 10 minutes after the last
  message and the task dies with it (`internal/process/persistent.go:354-368`).
  A daemon restart kills it too.

`Agent` was disallowed on 2026-09-05, the day of the incident where a
background subagent's notification shifted every reply one message behind
(commit `50b6a4e`). The reader pump added then is what makes the stream above
safe to consume now. No doc records the reason for the disallow; this is
inferred from the config backup name and the date.

## Options

| | A. Fix `shell_pm` | B. Job tool | C. Native subagents |
|---|---|---|---|
| What | pm children get the agent's socket, chat and thread; `notify_on_exit` queues a turn in the originating chat with exit code and log tail | `shell_job(start, brief, dir)`: shell builds the `claude -p` call, tracks it in a ledger, queues the result turn | Allow `Agent`; idle timer treats a non-empty task list as busy |
| Fixes today's loss | yes | yes | n/a (different path) |
| Survives daemon restart | no: shutdown stops every managed process | yes, if the job row is durable | no |
| Cost and tokens recorded | no | yes | yes (in the parent's result) |
| Model and permissions under shell's control | no | yes | inherits the chat session's |
| Size | small, two repos (`shell`, `shell-pm`) | medium | small in shell, but changes what every chat session can do |

## Recommendation

1. **Do A now.** It makes the pattern agents already use reliable, and it is
   also right for servers (a crashed page server would tell the chat).
   Include the default socket fix: skills should resolve the socket from
   `SHELL_AGENT_HOME` when `SHELL_BRIDGE_SOCK` is unset, and say which path
   they tried.
2. **Then B, as a thin layer on A.** The value is the ledger (what ran, how
   long, what it cost), a fixed permission mode, and a budget
   (`--max-budget-usd`). Add one paragraph of prompt guidance so agents use it
   in place of a hand-written `run.sh`.
3. **Leave C off for now.** Its jobs die with the session process, and the
   extra self-started turn is noise in a family chat. Worth revisiting for
   short parallel research inside one turn. Independent of that, the idle
   timer should honour `background_tasks_changed`, because a backgrounded Bash
   command has the same problem today.

## Proposed interface (A)

```
shell_pm(action="start", name, command, dir,
         notify_on_exit=true)        # new, default false
```

- Started process environment gains `SHELL_BRIDGE_SOCK`, `SHELL_CHAT_ID`,
  `SHELL_MESSAGE_THREAD_ID`, `SHELL_AGENT_HOME`, taken from the calling
  session.
- On exit with `notify_on_exit`, shell enqueues a `message.turn` for the
  originating chat and thread: "process `<name>` exited with code N after
  T; last lines: …". The agent writes the message the person sees, so the
  voice stays the agent's. The queue's retry and idempotency key make delivery
  at-least-once and deduplicated.

## Done when (for A)

- A `shell_pm` job started from a thread posts its completion in that thread
  with the daemon sandbox on, shown by a test and one live run.
- Killing the bridge socket path variable no longer loses a relay: the script
  finds the agent socket or fails naming the path it tried.
- `shell tool-usage` or the job ledger shows the run.

## Open questions

1. Should the exit turn run on the chat's persistent session (keeps context,
   costs a turn) or be a plain notification with the job's own result file?
2. pm state is in memory. Is losing the job list on restart acceptable for A,
   or does the exit hook need a durable row from the start?
3. Should jobs be capped per agent (count, budget per day)?

## Built (option A)

Shipped on branch `pm-notify`; see `docs/ARCHITECTURE.md`, Background jobs.
Where it differs from the proposal above:

- **No change to the `shell-pm` module.** The chat variables are set by wrapping
  the command in `exec env … sh -c`; the module's existing `OnExit` hook does the rest.
- **A synthetic turn, not a `message.turn` queue task.** Same path as the
  browser handoff resume. It waits out a busy session for 50 minutes and falls
  back to a plain line, which covers what the queue's retry was wanted for.
- **Restart.** Shutdown stops managed processes, so "survives restart" was
  wrong above. A small file of running notify jobs lets the next start tell
  each chat its job did not finish.
- **No `SHELL_AGENT_HOME`, no socket search in the skill scripts.** With two
  agents on one machine a script cannot know which socket is its own. The
  scripts now say that `SHELL_BRIDGE_SOCK` is unset and what to do.
- **No ledger entry.** That is option B.

Open question 1 is answered as "a turn on the chat's session". With lanes on,
the turn runs in the real thread's session, which may not be the lane session
that started the job; the prompt carries the command and output for that
reason.
