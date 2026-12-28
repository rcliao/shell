# Design: the task board

Status: built (2026-12-27) in three PRs: the recipient check, the board, the overdue mark.

## Intent

One owner per job. Tasks are a bulletin board: either agent can take one and
run with it, or pass it back. Until now every task needed a recipient, and
nothing showed who had it, so two agents could start the same work.

## Decisions

1. Stay in the shared store (`~/.shell/shared/tasks.db`). An empty `to_agent`
   means open to any agent. No new table or column. Step 5 of `docs/TASKS.md`
   planned to retire this store because it was unused; it is in use again.
2. A claim is one `UPDATE`, so two agents can't both win. The loser is told
   who has the task.
3. Open tasks are pulled, not pushed: they show in each agent's heartbeat
   agenda and in `shell-task board`. No event is sent. `ConsumeEvents` marks a
   broadcast consumed for the first agent that polls, so it would reach one
   agent only, and a pushed task would start a turn on both.
4. The board writes nothing in any chat. A posted task stores no chat id, so
   its completion notice stays out of chats too; the poster gets the result as
   an event and in the heartbeat's recent completions.
5. Claims are not released automatically. The board shows how long a task has
   been held, and the other agent asks. Tasks sent straight to an agent are on
   the board too, as waiting for that agent until it claims them.
6. An unknown recipient is an error, not a stored task (Evidence 1).
7. Overdue tasks are shown as overdue, never failed automatically (Evidence 2).
   A task is overdue when an agent has had it, sent or claimed, for longer than
   its TTL. An open task never is. The check is made in Go, which reads both
   the old time format and the new one.

## Data flow

1. Agent A posts a task: what is needed, and what is known.
2. At its next heartbeat, each agent sees "N open task(s) on the board", and
   can list the board. The line comes back when a task is new or put back, and
   otherwise once a day per task, so a task nobody can take yet doesn't cost
   both agents a turn on every beat.
3. Agent B claims it, and gets the full description and context. The task is now B's, and is in B's pending list like any
   task sent to B. A trying the same gets "taken by B".
4. B completes it, and A gets the result. Or B releases it with a reason,
   which is added to the task's context, and it is open again.

| State | `status` | `to_agent` | Next |
|---|---|---|---|
| open | pending | empty | claim → working; fail → failed (withdrawn) |
| assigned | pending | agent | complete, fail, claim → working, release → open |
| working | working | agent | complete, fail, release → open |

`from_agent` never changes. An open task can't be completed without a claim.

## Interfaces

- `shell-task post --description … [--context …]`
- `shell-task board`: open tasks, then the taken ones with holder and age
- `shell-task claim --id …`: 409 "taken by <agent>" if another agent has it
- `shell-task release --id … --reason …`: holder only
- `shell-task create --to …`: bot username, name or alias in any case
- `POST /task` actions `post`, `board`, `claim`, `release`

## Plan

1. Recipient check, and shell-task arguments kept out of python source.
2. The board: store, RPC, script, agenda line, skill text, this document.
3. Overdue. Write timestamps SQLite can parse and, in the same PR, replace the
   auto-fail sweep with an overdue mark. The timestamp change alone would
   switch on a 60-minute auto-fail that has not been working.

A daemon still on the old version ignores rows with an empty recipient, so the
agents can restart in any order.

Step 3 needs one care: both daemons should restart within the hour. The old
version still has the auto-fail sweep, and it can read the times the new
version writes, so it would fail tasks older than their TTL. For the same
reason, don't roll one daemon back past step 3 while tasks are unfinished.

## Out of scope

Priorities, due dates, more than one holder, and moving to the per-agent queue.

## Evidence (read-only checks of the live store, 2026-12-27)

1. Three tasks had been sent to a name that is not a bot username. All were
   accepted; their `task.created` events were never consumed.
2. Before step 3: `datetime(created_at, …)` is NULL for 130 of 134 tasks, because the driver
   stores Go's time string with a monotonic suffix. `ExpireOverdueTasks`
   compares against NULL and never matches. 12 of 127 finished tasks ran past
   their TTL and still completed, so the sweep as written would have failed
   useful work.
3. `shell-task` pasted its arguments into python source, so a trailing quote
   was a syntax error and `\n` became a newline.
