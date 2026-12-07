# Review: Discord with several people and several bots, compared with Claude Tag

Status: reviewed with the owner 2026-12-06. No code changed. Decisions are recorded below; the build order at
the end needs a yes before any code.

- [x] Discord code and docs read
- [x] Claude Tag docs read (16 of about 80 pages; three spot-checked by hand)
- [x] Usage numbers pulled from both agents' stores and logs
- [x] Gaps listed with file:line
- [x] Owner decisions recorded (see Owner decisions)
- [x] Project and thread implementation reviewed (see Projects and threads)
- [ ] Owner confirms the build order

## Summary

Shell on Discord today is a two-bot, two-person setup that works. The numbers show one thing that will not
scale: **almost every group message gets a full turn, and a reply, from both bots.** With a third person or a
third bot that becomes noise and cost. Claude Tag solves the same problem the opposite way: for an untagged
message, doing nothing is the usual outcome, and the channel's own session decides before any working session
starts.

Claude Tag has **no multi-bot story** in the pages read. It is one identity per Slack workspace. It is a useful
model for many people sharing one agent, not for several agents sharing a room. For that part, shell's own
agent-to-agent design is ahead, and the improvements come from Discord itself.

The three changes worth making first:

1. ~~A cheap "should I speak" gate before the turn.~~ Dropped by the owner: two replies are wanted, to compare.
2. People who are not tied to a Telegram id, with a role per person (backlog B14, extended).
3. Peer names as real Discord mentions, and peer lists that do not assume exactly two bots.

## Evidence

Last 30 days unless stated. Sources: each agent's `shell.db` (`message_map`), the shared transcript, and
`daemon.stderr.log` (since 2026-07-15).

| Measure | Value |
|---|---|
| People writing in group channels | 2 |
| Human group messages on Discord | 915 |
| Human messages each agent delivered a reply to | 839 and 857 (92% and 94%) |
| Messages **both** agents replied to | 790 (86%) |
| Of those 790: named neither agent / one / both | 765 / 13 / 12 |
| Agent messages posted in groups | 1,872 (about 2 per human message) |
| Autonomous `[noop]` (bot chose silence), since July | 53 and 55 |
| Group turns that waited more than 1 s for the conversation lock | 37 and 33 (about 4%) |
| Group turns that waited more than 30 s | 2 and 3 |
| Mean group turn length | 25 s and 26 s |
| Agent-to-agent hand-offs sent, since July | 111 and 84; depth cap never reached |
| Messages from unlinked users, access denials | 0 |
| Shadow `should_reply` on peer turns, all time: silent / reply | 36 / 11 and 63 / 15, about 160 ms each |

Reading:
- Both bots answer nearly everything, and 97% of the doubly-answered messages (765 of 790) named neither of
  them. The prompt tells them to `[noop]` unless they add value (`internal/bridge/bridge.go:581`), and they
  almost never do. "Named" was tested as an alias appearing in the stored message text, so a Discord reply to a
  bot with no name in it counts as "neither".
- Queueing behind another turn is rare with two people. It gets more likely with every person and bot added,
  so it is the second thing to break, not the first.
- The shadow router already answers "reply or stay silent" for peer turns in about 160 ms. Its agreement with
  what the agent then did was not scored here; the pass bar in `docs/PLAN-PROJECT-WORKSPACE.md` (P3.7) is 90%.
- Not confirmed: how many of the 1,872 agent messages are scheduled or agent-to-agent rather than direct
  replies. The transcript does not mark the difference.

## How shell works today

A family member writes in a server channel. Discord delivers the message to each agent's bot. Each agent is its
own daemon with its own bot token, store and Claude session.

1. Each handler drops bot and webhook messages (`internal/discord/handler.go:129`).
2. It resolves the author through `discord.users`, a hand-written map from Discord id to Telegram id
   (`handler.go:137`, `internal/config/config.go:315`). An unlinked author is ignored.
3. It records the message in the shared transcript, then decides whether to answer: a mention of this bot, a
   reply to it, a name prefix, or autonomous mode, which is on for both agents (`handler.go:480-508`).
4. It takes a lock per conversation (`handler.go:215`), posts a "Thinking…" placeholder (`handler.go:226`) and
   runs the turn in the session for (chat, thread). Everyone in the channel shares that session. The message
   carries a `[From: name]` tag.
5. The reply replaces the placeholder. A `[noop]` deletes it.
6. If the reply addresses the other agent, the bridge publishes an event to the shared task store
   (`internal/bridge/a2a.go:106`). The other daemon polls, runs a turn and posts with `SendText`
   (`internal/daemon/daemon.go:1087-1125`). The bots never read each other's Discord messages.

## How Claude Tag works

Source: `claude.com/docs/claude-tag/` (`users/when-claude-responds`, `concepts/how-it-works`,
`concepts/agent-identity`, `users/memory`, `admins/restrict-access`, `concepts/personal-connectors`).

| Topic | Claude Tag | Shell on Discord |
|---|---|---|
| Trigger | A mention guarantees a reply. Untagged channel messages are read, and "nothing" is the usual outcome. Three modes per channel: respond automatically, only when mentioned, always awake (the third from the research summary, not checked by hand) | Mention, reply, name prefix. In autonomous mode every message runs a full turn |
| Deciding to speak | A channel-level session triages each message, then starts a working session only when needed | The full agent session decides, after its context is built and a placeholder is posted |
| Learning when to speak | Channel memory records whether people act on unprompted replies, and it replies less where they are ignored. Members can say "remember for this channel: answer X without a tag" | Fixed prompt text |
| Session unit | One session per thread. A separate session for the channel's top level | One session per (chat, thread) per agent. A channel's top level is one long session |
| Second person in a thread | Can steer without a mention. The thread belongs to everyone in it | Same, in autonomous mode |
| Mid-task message | The running session reads new replies and folds them in | Waits for the lock, then runs as a new turn. Absorb exists on Telegram only |
| Stop | Stop button on the working indicator. Posts who stopped it | None for a running turn. Reaction actions work only on a delivered reply (`handler.go:393`) |
| Progress | Checklist edited in place | Streaming edits and a progress voice |
| Whose access | Channel work runs under service accounts set per channel. A person's own connectors are used only for that person's request, after they approve. Other people's messages are information, not instructions | Tools are allowed or removed per agent (`config.go:405-409`), not per person or channel. Every linked person gets the same |
| Who may invoke | Organization or role restriction, DM switch, channel patterns | Manual links plus the allowlist |
| Memory | Per channel, shared, not organized by person | One namespace per agent. Each memory is tagged with the chat it came from and the person who said it |
| Other bots | Read as context. Answered only when the bot's message mentions Claude (never in shared channels) | Ignored on Discord. Peers talk through the task store, bounded by depth and a "needs a reply" check |
| Several agents | Not found in the pages read | Two agents, shared transcript, hand-offs |
| Cost control | Spend limit per channel (from the research summary, not checked by hand) | None per channel |

Not documented in the pages read: how much thread history a session gets, whether speakers are labelled in the
model's context, and any loop guard beyond "bots must mention Claude".

## Gaps

"New" means not already in `docs/DISCORD-PARITY.md`.

### Several people

| # | Gap | Where | Status |
|---|---|---|---|
| U1 | Every message runs a full turn on every bot, and the bots almost never stay silent. Each also posts a placeholder first, so a bot that does stay silent still flashes a message | `handler.go:503`, `handler.go:226`, `bridge.go:581` | New |
| U2 | A person can only be linked through a Telegram id. Nobody new can join once Telegram is off | `config.go:315`, `internal/discord/address.go:102` | B14 |
| U3 | No roles. `HandleCommand` has no per-person check, and typed commands reach all of them, operator ones included (`/pm`, `/tunnel`, `/reload`, `/reset`). Any linked person can reset the shared session with `/new`, regenerate someone else's exchange, or answer a question that was put to someone else. The first tap on a choice button wins | `handler.go:375`, `internal/bridge/commands.go:16`, `handler.go:393`, `internal/discord/choices.go:125` | New |
| U4 | A message sent while a turn runs waits, then starts a separate turn. It cannot steer the running one, and nobody can stop it | `handler.go:215` | Absorb is in the parity list; stop is new |
| U5 | A channel's top level is one session for all subjects and all people. Lanes route by subject, but two people on two subjects still queue behind one lock | `handler.go:215` | New |
| U6 | Linking a person or a channel means editing both agents' configs identically and restarting | `docs/DESIGN-DISCORD.md` | Listed as "CLI" out of scope |

### Several bots

| # | Gap | Where | Status |
|---|---|---|---|
| M1 | When one agent names the other, the name is plain text. The reader cannot see that a hand-off happened, and the reply arrives after the peer's next poll (interval not checked) with no link to what it answers | `daemon.go:1108-1123`, `internal/discord/mentions.go` | New |
| M2 | A mention of any bot makes this bot stay out, including a music or utility bot that is not a peer | `handler.go:489` | New |
| M3 | Code and prompt assume exactly one peer: "(the other agent)", "your peer", one flat alias list. A reply to any bot is described as the peer | `handler.go:467`, `bridge.go:571-590`, `daemon.go:660` | New |
| M4 | Who answers is decided separately by each bot, with no shared view. With two bots the result is "both". With three it would be "all three" | `handler.go:480-508` | New. Domain routing exists and is off by owner decision |
| M5 | Both bots register the same nine slash commands, so each appears twice in the menu. `/new` resets only the bot that was picked | `internal/discord/slash.go:57` | New, minor |
| M6 | The peer-exchange limits from the Telegram handler are not ported | `internal/telegram/handler.go:1045` | Parity list. Not needed while bot messages are ignored |

Not a gap: bots ignoring each other's Discord messages. That is the owner's "blind until observed" decision, and
the task-store path is more controllable than Discord delivery. Claude Tag is close to it: it reads other
bots as context and answers one only when that bot mentions it.

## Proposal

Ranked by value for the numbers above. Each is its own pass.

**P1. Decide before the turn (U1, M4).** A small typed decision runs before the placeholder and before the
session is touched. It answers one question about this agent only: "would I add something here?" It never
decides which agent answers and never waits for the peer, so "blind until observed" holds. It sees the message,
who wrote it and the last few transcript lines. A mention, a reply or a name prefix skips the gate. Add a
per-channel mode (`auto`, `mention`, `always`) so a busy channel can be set to mentions only.

- *This is not new work under a new name.* It is the gating step that P3.7 deferred ("noop suppressing the
  Opus turn is its own later change"), widened from peer turns to human messages. The shadow `should_reply`
  rows are the place to score it first.
- *Nobody answers.* Two independent gates can both say "silent". Tie-break without coordination: each channel
  has one default responder in config, and that agent answers when its gate says silent and the message is a
  question. The Telegram domain routing used the same rule (ambiguous messages are answered).
- *Why this when domain routing is off.* Domain routing decided which agent a subject belongs to. This only
  lets an agent stay quiet, which the prompt already asks for and the agents do not do.
- *Needs an owner call, twice.* `docs/DESIGN-ROUTER-AND-SUGGESTIONS.md` records "`should_reply` stays
  shadow-only", and `docs/BACKLOG.md` item 5 says routing stays off while the agents are blind until observed.
  Also, the family may like both agents answering. If so, a mentions-only mode per channel is the smaller
  change and the gate can wait for a third bot.

**P2. People and roles (U2, U3, U6).** Replace `discord.users` values with a person record: stable id, label,
role (`owner`, `member`, `guest`). Existing Telegram ids stay valid as the stable id, so nothing migrates.
Roles gate session-wide commands and regenerate. A choice button may be answered by the person the question
was put to, or by anyone when it was put to the room. Add `shell discord link` so linking does not need two
config edits. Pairing stays out, as decided.

**P3. Visible hand-offs and N peers (M1, M2, M3).** Give each peer a Discord user id in config. Render a peer's
name as a real mention. Make the peer's reply a Discord reply to the message that addressed it. Treat a bot
mention as "leave it to a peer" only when the id is a configured peer. Change the prompt and labels from "the
other agent" to the peer's name.

**P4. Steer and stop (U4).** Port absorb from Telegram so a follow-up from anyone joins the running turn. Add a
Stop button on the placeholder that interrupts the turn and posts who stopped it.

**P5. A thread per task (U5).** When a top-level request will be long, the bot opens a Discord thread under it
and works there. The channel stays readable and two people's tasks stop sharing a lock. This overlaps with
project areas, so it should be designed with `docs/DESIGN-PROJECT-AREAS.md`, not beside it.

Not proposed:
- Per-person credentials in the Claude Tag style. Shell's agents act on the owner's machine for a family, and
  roles in P2 cover the real risk.
- Letting bots trigger each other from Discord messages. It reverses an owner decision and adds a loop risk for
  no gain over the task store.
- A per-channel spend limit. Worth copying only if guests are admitted.

## Owner decisions (2026-12-06)

| Proposal | Decision |
|---|---|
| P1 silence gate | **Dropped.** Two replies to one message are wanted: the family compares them and picks the better one. `should_reply` stays shadow-only. U1 and M4 are not gaps |
| P2 people and roles | Yes. Today the agents know who people are mostly through memory; the link and the role should live in shell |
| P3 visible hand-offs, N peers | Yes |
| P4 steer and stop | Yes |
| P5 threads | Yes, through projects. Reviewed below |

## Projects and threads

### What is built

Source: `docs/DESIGN-PROJECT-AREAS.md` parts 1 to 4, `internal/project`, `internal/discord/places.go`,
`internal/bridge/project_hook.go`.

- An **area** (travel, home) is a project row with `kind = area`, bound to a text channel, with a forum beside it.
- A **project** in an area is one forum post. The post's id is the project's `message_thread_id`. A turn in the
  post gets that project's block with no routing call.
- **Stage** is shown as the post's forum tag. Archiving the project closes the post.
- **One doc per post**, in a git repo both agents share, with a stale-write check, one owner for research and
  the summary, and deadlines on the agenda.
- An agent in a post it has no row for is told by a prompt hint to run `project join`.

### Evidence

Last 30 days, counts only, from both agents' `projects` tables and the shared transcript.

| Measure | Value |
|---|---|
| Human group messages: main channel / threads with no project / project posts / area channels | 424 / 266 / 221 / 4 |
| Areas, per agent | 5 and 6 |
| Active projects, per agent | 13 and 8 |
| Threads that carry a project or area row | 24 |
| Of those, registered by both agents / by one only | 12 / 12 |
| Active projects whose post had no human message in 30 days | 3 |
| Archived projects whose post was still written in | 1 |
| Posts where the two agents hold a different status | 1 |

Reading:
- Posts work when they are used, but 46% of messages are still in the main channel and 29% in ordinary topic
  channels. A long task that starts in the main channel stays there.
- Half the project threads are known to one agent only. The doc is shared; the row (status, stage, title, area)
  is not.
- Nothing closes a project. The "staleness ask" was deferred to plan P4 and never built.

### Gaps

| # | Gap | Where |
|---|---|---|
| T1 | Shell does not hear thread events. The bot handles only ready, message, reaction and interaction. When a person renames, re-tags, closes, reopens or deletes a post, or Discord auto-archives it, no project row changes | `internal/discord/bot.go:115-132` |
| T2 | Each agent keeps its own project row. Joining depends on the agent acting on a prompt hint, and status or stage set by one agent never reaches the other | `internal/bridge/project_hook.go:367`, `internal/store/projects.go` |
| T3 | A long request in the main channel has nowhere to go. An agent can open a forum post for a project, but not a plain thread under a message | `internal/discord/places.go:28` |
| T4 | No end of life. Nothing asks whether a quiet project is finished, and a closed post that someone writes in reopens on Discord while the row stays archived | `docs/PLAN-PROJECT-WORKSPACE.md` (P3.5, staleness ask) |

### Proposal

**T-A. The post is the record for the row, not only the doc.** Put the shared fields (title, area, stage,
status) in a small file beside the shared doc in `~/.shell/shared/projects/post-<thread>/`, written under the
existing doc lock. Each agent's row becomes a copy that is refreshed from it. An agent that meets a post with a
record and no row gets its row made by shell, with no `project join` step for the agent to remember. This is
the part of plan P4 (shared registry) that the numbers ask for, without merging the two databases. Per-agent
fields (lane, research schedule, Notion page) stay in the row.

**T-B. Listen to Discord.** Handle thread create, update and delete. A rename updates the title. A tag change
by a person updates the stage. A close or delete marks the record archived, and a reopen marks it active. A
new post made by a person in an area's forum gets a record at once. People can then manage projects with
Discord's own controls, and the agents follow.

**T-C. Task threads.** An agent can open a thread under a message (`shell_thread` tool or a `project` skill
verb): on request ("take this to a thread"), or offered when a main-channel turn runs long. The thread is an
ordinary topic with its own session. If it is still alive after a few days, the agent offers to make it a
project. Discord cannot move a thread into a forum, so promoting means: create the post with a summary and a
link back, then close the thread.

**T-D. End of life, asked once.** The weekly review lists active projects whose post has been quiet for 30
days. The owner agent asks once in the post: finished, paused or still going. The answer sets status and tag.
No project is ever closed without an answer, as decided in the plan.

Not proposed: nesting threads (Discord cannot), moving people's messages, merging the agents' memories or
databases, and channels created without a yes.

## Build order

Each line is one pull request with its own tests. `make build`, `go test ./...` and `make verify-no-pii` green
for each. Docs (`ARCHITECTURE.md`, the design doc touched) change in the same pull request.

| # | Pull request | Covers | Done when |
|---|---|---|---|
| 1 ✅ | Hand-offs and N peers (branch `discord-handoffs`) | M1, M2, M3 | A peer's name renders as a mention; the peer's answer is a Discord reply to that message; a mention of a non-peer bot no longer silences the agent; no "the other agent" wording left. Handler and daemon tests |
| 2 ✅ | Steer and stop (branch `discord-steer-stop`; switches `discord.steer`, `discord.stop_button`) | U4 | A follow-up during a turn joins it (port of Telegram absorb); a Stop button on the placeholder interrupts the turn and posts who stopped it. Handler tests with the fake API |
| 3 ✅ | People and roles (branch `discord-roles`; two roles, owner and member; choice buttons and regenerate stay open to members) | U2, U3, U6 | `discord.users` accepts a person record with a role; old numeric values still load; operator commands, `/new` and regenerate check the role; a choice button checks who was asked; `shell discord link` writes both agents' configs. Config and handler tests |
| 4 ✅ | Shared project record and thread events (branch `discord-project-record`; `docs/DESIGN-PROJECT-AREAS.md` part 5) | T-A, T-B | Record file written and read under the doc lock; rows refresh from it; thread create, update and delete handled. Tests: second agent gets a row with no join; rename, re-tag, close and reopen reach both rows |
| 5 ✅ | Task threads and end of life (branch `discord-task-threads`; `docs/DESIGN-PROJECT-AREAS.md` part 6) | T-C, T-D | An agent can open a thread under a message and promote it to a post; the weekly review lists quiet projects and one ask sets the status |

Out of scope: the silence gate, Telegram changes beyond keeping it working, per-person credentials, spend
limits, and letting bots trigger each other from Discord messages.

Order: 1 and 2 are small and touch only the Discord handler. 3 changes config shape, so it goes alone. 4 comes
before 5 because task threads and the staleness ask both write the shared record.
