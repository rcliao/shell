---
name: shell-pm
description: Manage background processes (start, stop, list, logs)
usage: scripts/shell-pm <start|stop|list|logs|remove> [--name N] [--cmd CMD] [--dir D] [--notify-on-exit | --keep-running]
allowed-tools: Bash
---

# Process Manager

Manage background processes like web servers and watchers. **CRITICAL:** NEVER run long-running processes directly via Bash — always use this skill.

## Usage

```bash
# Start a process
scripts/shell-pm start --name myserver --cmd "node server.js" --dir /path/to/app

# Start a job that finishes, and get a turn in this chat when it exits
scripts/shell-pm start --name build --cmd "./run.sh" --dir /path/to/job --notify-on-exit

# Start a process that should always run: the next daemon starts it again
scripts/shell-pm start --name sync --cmd "./sync --every 5" --dir /path/to/tool --keep-running

# List all processes
scripts/shell-pm list

# View process logs
scripts/shell-pm logs --name myserver

# Stop a process
scripts/shell-pm stop --name myserver

# Remove a stopped process
scripts/shell-pm remove --name myserver
```

## Long jobs

For a job that ends by itself, add `--notify-on-exit`. When it exits you get a
turn in the chat that started it, with the exit code and last output lines;
tell the chat the outcome then. Have the job write its result to a file. Do
not make the job message the chat itself, and do not poll it. If the daemon
restarts while the job runs, you get a turn saying it did not finish.

A started process has `SHELL_BRIDGE_SOCK`, `SHELL_CHAT_ID` and
`SHELL_MESSAGE_THREAD_ID` set, so skill scripts work inside it.

## Processes that should always run

A daemon restart ends every process. With `--keep-running` the next daemon
starts it again with the same command and directory, until you `stop` or
`remove` it. It gets one try per daemon start, and a crash in between is not
restarted. `list` names these processes in its last line. A new start under
the same name replaces the old one. It cannot be combined with
`--notify-on-exit`.

## Web app workflow

1. Write app files
2. `scripts/shell-pm start --name web --cmd "node server.js" --dir /path/to/app`
3. Use tunnel skill to expose via public URL
