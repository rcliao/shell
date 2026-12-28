---
name: shell-task
description: Create, complete, and manage tasks (self-decomposition and agent delegation)
usage: "~/.shell/skills/shell-task/scripts/shell-task create --to self --description \"research X\""
allowed-tools: Bash
core: true
tier: core
---

**Canonical invocation:** the script lives at the ABSOLUTE path
`~/.shell/skills/shell-task/scripts/shell-task` — works from any cwd; never
guess repo-relative paths or probe with ls/head.

# Task Management

Create, delegate, and complete tasks. Use for:
- **Self-decomposition**: Break complex requests into smaller steps
- **Agent delegation**: Ask a peer agent to verify, review, or handle something
- **Background work**: Queue tasks for later processing

## Commands

```bash
# Create a self-task (you'll process it yourself)
~/.shell/skills/shell-task/scripts/shell-task create --to self --description "step 1: research medication interactions"

# Delegate to a peer agent
~/.shell/skills/shell-task/scripts/shell-task create --to umbreon_mini_bot --description "verify this health advice" --context "I told the user ibuprofen is safe with Flonase"

# Create with a goal ID (links related tasks)
~/.shell/skills/shell-task/scripts/shell-task create --to self --description "step 2: summarize findings" --goal abc123

# Complete a task with result
~/.shell/skills/shell-task/scripts/shell-task complete --id abc123def4 --result "ibuprofen is safe with Flonase, no interactions"

# Mark a task as failed
~/.shell/skills/shell-task/scripts/shell-task fail --id abc123def4 --reason "could not verify, source unavailable"

# List your pending tasks
~/.shell/skills/shell-task/scripts/shell-task list

# Check a specific task's status
~/.shell/skills/shell-task/scripts/shell-task status --id abc123def4
```

## The board: tasks open to any agent

One owner per job. Work that either agent could do goes on the board instead
of to a named agent; whoever claims it does it.

```bash
~/.shell/skills/shell-task/scripts/shell-task post --description "what is needed" --context "what is known so far"
~/.shell/skills/shell-task/scripts/shell-task board                       # open tasks, and who holds the rest
~/.shell/skills/shell-task/scripts/shell-task claim --id <id>             # prints the full task; fails with "taken by <agent>" if someone has it
~/.shell/skills/shell-task/scripts/shell-task complete --id <id> --result "..."
~/.shell/skills/shell-task/scripts/shell-task release --id <id> --reason "why, and how far you got"
```

- Claim before you start, and don't start if the claim fails.
- Before starting something you were not asked to do by name, look at the board.
- `release` also passes back a task that was sent straight to you.
- Posting wakes nobody: open tasks show up in each agent's next heartbeat, then once a day. For
  work that must start now, use `create --to <agent>`.
- Nothing is posted in any chat, and a posted task has no chat attached. If the
  result belongs in a chat, say which one in `--context`.
- To withdraw an open task: `fail --id <id> --reason "..."`.

## Options

- `--to <agent|self>` — target agent: bot username, name or alias in any case, or "self" for yourself. An unknown name is an error that lists the valid ones, and no task is created
- `--description "..."` — what needs to be done (required for create)
- `--context "..."` — brief context to help the target agent understand (optional)
- `--goal <id>` — link to a parent goal/task for traceability (optional)
- `--id <hex>` — task ID (required for complete/fail/status)
- `--result "..."` — task result (required for complete)
- `--reason "..."` — why (required for fail and release)
- `--chat <id>` — override chat ID (use when running from heartbeat where SHELL_CHAT_ID=0)

## When to Use

Before diving into a complex request, consider:
1. Should I break this into subtasks? → `create --to self`
2. Would a peer agent add value (verification, different perspective)? → `create --to <peer>`
3. Can I handle it in one step? → Just do it, no task needed

Don't over-decompose simple requests. Tasks are for multi-step or collaborative work.

## TTL: a task you have had too long is shown as overdue

A task sent to you or claimed by you counts as overdue once its TTL has passed
(default **60 minutes**, set with `--ttl <minutes>`). The board, your pending
list and your heartbeat agenda say so. Nothing is ever failed automatically:
finish it, `release` it, or `fail` it with a reason. Claiming a task starts
its clock, and an open task on the board is never overdue.

Tasks are for work being done now, not a timer: nothing wakes you when one is
due. For "check again tomorrow", "in N hours", or any real wait, use the
shell-schedule skill.
