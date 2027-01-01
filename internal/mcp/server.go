// Package mcp implements an MCP server that exposes bridge capabilities
// (process manager, tunnel) as first-class tools over stdio transport.
// Claude CLI connects to this server directly — no Bash scripts or RPC needed.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// serverInstructions is injected into every agent's context, so it must cover
// EVERY tool this server exposes. It previously described only shell_pm and
// shell_tunnel — the two developer-facing tools — while omitting shell_schedule
// and shell_relay entirely, which are the two that do the day-to-day work.
//
// The omission showed up in the usage ledger: over 14 days one agent called
// shell_schedule three times, all writes, and never once list or describe. An
// agent that is not told a tool can be READ does not read it, so a schedule
// that silently never fired stayed invisible. Hence the explicit "verify after
// creating" line — the read half is the part that gets skipped.
const serverInstructions = `Shell bridge tools. Each is the ONLY correct way to do its job.

shell_schedule — every time-based reminder or recurring job. Use it instead of
any scheduling built into this session: those are tied to a conversation and do
not survive it, while these are durable and fire even when nobody is chatting.
After creating one, VERIFY it with action=describe id=N — a bad expression or a
paused row is otherwise invisible until the reminder never arrives. action=list
shows what is live; action=queue shows whether fires are running, replayed after
a restart, or dropped as stale.

shell_relay — send a message or photo to a chat. Omit chat_id to reply in the
current chat, which is the safe default. Sending somewhere else needs both
chat_id and cross_chat=true, so a message never leaves this conversation by
accident.

shell_suggestion — the suggestion loop with your owner. In your weekly
review, file each change you want a human to make with action=create (title,
the evidence it rests on, one concrete change); it reaches the owner when the
review ends. In the owner's chat, when the owner answers one ("accept 12",
"decline 12 because …"), record it with action=decide in their words. A
chat retro files one for a chat with for_chat=<id>; when someone in that chat
answers it (you will see an "[Open suggestion #N to this chat]" line), record
it there the same way.
action=list shows what is open and what was decided.

shell_lane — when the message you are answering clearly belongs to one of this
chat's projects, or clearly to none ("general"), and that differs from how
the conversation was framed to you, say so with shell_lane(lane=…). It only
measures the message router; nothing about your turn changes. Most turns
need no call.

shell_event — external events (an email, a calendar change) that reached
your heartbeat agenda. After acting on one, mark it done; if it needs
nothing, mark it ignore. action=list shows the open ones.

shell_pm — start, stop, list and inspect background processes.
CRITICAL: NEVER run long-running processes (servers, watchers) directly via
Bash — they die with the turn. Always use shell_pm.
For a long job that ends by itself (a build, a batch, a long agent run),
start it with notify_on_exit=true: when it exits you get a turn in this chat
with its exit code and last output lines, and you tell the chat the outcome
then. Have the job write its result to a file; do not make the job message
the chat itself, and do not poll it. Leave notify_on_exit off for servers.
A daemon restart ends every process. For one that should always run (a sync,
a watcher), start it with keep_running=true: the next daemon starts it again,
until you stop or remove it.
A started process can reach the bridge (shell-relay and the other skill
scripts work inside it).

shell_tunnel — expose a local port to the internet via a Cloudflare quick tunnel.

shell_browser — put your browser tab in front of a person in this chat,
whenever you judge that helps: a step only they can do (captcha, "approve on
your phone", a login, a payment), something you found and want them to see or
choose from, a form or cart for them to check and finish, or "I've gone as far
as I can, take a look". Drive the page first with the browser skill using a
named session (browser --session <name> <url> …), then call
shell_browser(action="handoff", session=<name>, reason=<what they'll see or
should do>, message=<what to post, in the chat's language>). The link is posted
to this chat; end your turn and do not drive that session until a "[Browser
handoff #N …]" message says they tapped Done (with any note they wrote) or the
link expired — then decide what follows. action="watch" shares a view-only
link while you keep working. Links work only on the family's Tailscale
devices.

Typical web app workflow:
1. Write app files
2. shell_pm start → starts server in background
3. shell_tunnel start → exposes via public URL`

// appsInstructions is added when this agent hosts apps (SHELL_APPS=1, set by
// the daemon in the MCP config when "apps" is enabled and complete). It comes
// last so that it overrides the quick-tunnel workflow above.
const appsInstructions = `
shell_app — publish a web app for the family at a stable link that opens only
after their login and stays up when this machine is off. Write a folder:
  app.json          {"name": "trip", "static": "site"}
  site/index.html   plus any other files (css, js, images)
then shell_app(action="deploy", dir=<absolute folder>) returns the link. An
app is static files only: there is no server of your own, and "backend" in
app.json is refused. Pages get what a server would give them from built-in
calls, with relative URLs (the app lives under /<agent>/<name>/):
  GET  _shell/whoami                    {"user": …} — who is viewing, from the login
  GET/PUT/DELETE _shell/data/<key>      shared JSON storage; PUT body is the JSON value
  GET  _shell/data?prefix=<p>           list stored items
  POST _shell/event {"kind","text"}     tell you something happened
  WebSocket _shell/room/<id>?max=2      live messages to the others in the room
                                        (games, cursors); nothing is stored
Send Content-Type: application/json on PUT and POST. After events you get one
"[App … events …]" turn in the chat that deployed the app, batched over a
couple of minutes. You can read and write the same storage with
shell_app(action="data_list" | "data_get" | "data_put" | "data_delete"), so a
page can show content you update without a redeploy. The published page is a
copy: after editing files, deploy again. Dotfiles are never published.

A shell_tunnel link is PUBLIC (anyone who has it can open it) and changes on
every restart, so it suits a throwaway demo, not a page the family uses.
For a page the family will use, this replaces the workflow above: write the
app folder with app.json, then shell_app deploy. Keep shell_pm + shell_tunnel
for a throwaway public demo or for something that needs its own server.`

// appsEnabled asks the daemon whether agent-hosted apps are on for this
// agent. Asked once, over the socket: the answer must not depend on the
// environment the CLI hands this process, which carries the chat variables
// every other tool needs.
func (c *rpcClient) appsEnabled(ctx context.Context) bool {
	c.appsOnce.Do(func() {
		_, err := c.call(ctx, "/app", map[string]any{"action": "list"})
		c.appsOn = err == nil
	})
	return c.appsOn
}

func instructions(apps bool) string {
	if apps {
		return serverInstructions + "\n" + appsInstructions
	}
	return serverInstructions
}

// Serve starts the MCP server on stdio, blocking until the connection closes.
// sockPath is the bridge RPC Unix socket used for PM and tunnel operations.
func Serve(ctx context.Context, sockPath string) error {
	client := &rpcClient{sockPath: sockPath}
	server := gomcp.NewServer(&gomcp.Implementation{
		Name:    "shell",
		Version: "1.0.0",
	}, &gomcp.ServerOptions{
		Instructions: instructions(client.appsEnabled(ctx)),
	})

	registerTools(server, client)

	transport := &gomcp.StdioTransport{}
	return server.Run(ctx, transport)
}

// rpcClient makes HTTP requests to the bridge RPC server over a Unix socket.
type rpcClient struct {
	sockPath string

	appsOnce sync.Once
	appsOn   bool
}

func (c *rpcClient) call(ctx context.Context, endpoint string, body any) (map[string]any, error) {
	return c.callWithin(ctx, endpoint, body, 60*time.Second)
}

// callWithin is call with its own time limit, for the few calls that can
// take longer than a minute.
func (c *rpcClient) callWithin(ctx context.Context, endpoint string, body any, limit time.Duration) (map[string]any, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", c.sockPath)
			},
		},
		Timeout: limit,
	}

	resp, err := httpClient.Post("http://bridge"+endpoint, "application/json", bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("rpc call %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if errMsg, ok := result["error"].(string); ok {
		return nil, fmt.Errorf("%s", errMsg)
	}
	return result, nil
}

func registerTools(server *gomcp.Server, client *rpcClient) {
	// shell_pm — process manager
	server.AddTool(&gomcp.Tool{
		Name:        "shell_pm",
		Description: "Manage background processes. ALWAYS use this instead of running servers/watchers directly via Bash.",
		InputSchema: schema([]string{"action"}, map[string]map[string]any{
			"action":         prop("string", "Action: start, stop, list, logs, remove"),
			"name":           prop("string", "Process name (required for start/stop/logs/remove)"),
			"command":        prop("string", "Shell command to run (required for start)"),
			"dir":            prop("string", "Working directory (optional, for start)"),
			"notify_on_exit": prop("boolean", "For start: when the process exits, give you a turn in this chat with its exit code and last output lines. Use for jobs that finish; leave off for servers."),
			"keep_running":   prop("boolean", "For start: start the process again after a daemon restart, until you stop or remove it. For a sync, watcher or server that should always run; not together with notify_on_exit."),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action  string `json:"action"`
			Name    string `json:"name"`
			Command string `json:"command"`
			Dir     string `json:"dir"`
			Notify  bool   `json:"notify_on_exit"`
			Keep    bool   `json:"keep_running"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		if p.Action == "" {
			p.Action = "list"
		}

		// The calling session's chat and thread: a started process gets
		// them in its environment, and notify_on_exit reports there.
		thread, _ := strconv.ParseInt(os.Getenv("SHELL_MESSAGE_THREAD_ID"), 10, 64)
		result, err := client.call(ctx, "/pm", map[string]any{
			"action":            p.Action,
			"name":              p.Name,
			"command":           p.Command,
			"dir":               p.Dir,
			"chat_id":           currentChatID(),
			"message_thread_id": thread,
			"notify_on_exit":    p.Notify,
			"keep_running":      p.Keep,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(fmt.Sprintf("%v", result["result"])), nil
	})

	// shell_app — apps hosted behind the family login
	if client.appsEnabled(context.Background()) {
		registerAppTool(server, client)
	}

	// shell_tunnel — HTTP tunnels
	server.AddTool(&gomcp.Tool{
		Name:        "shell_tunnel",
		Description: "Expose local ports to the internet via Cloudflare quick tunnels.",
		InputSchema: schema([]string{"action"}, map[string]map[string]any{
			"action":   prop("string", "Action: start, stop, list"),
			"port":     prop("string", "Local port to expose (required for start/stop)"),
			"protocol": prop("string", "Protocol: http (default) or https"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action   string `json:"action"`
			Port     string `json:"port"`
			Protocol string `json:"protocol"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		if p.Action == "" {
			p.Action = "start"
		}

		result, err := client.call(ctx, "/tunnel", map[string]any{
			"action":   p.Action,
			"port":     p.Port,
			"protocol": p.Protocol,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(fmt.Sprintf("%v", result["result"])), nil
	})

	// shell_schedule — create and manage schedules as a first-class tool.
	//
	// Previously reachable only through a Bash skill script, which gave the
	// agent no way to check whether its own schedule ever ran: a bad
	// expression or an auto-paused row stayed invisible until a human noticed
	// the reminder never arrived. describe closes that loop.
	server.AddTool(&gomcp.Tool{
		Name: "shell_schedule",
		Description: "Create, inspect and cancel scheduled reminders and jobs. " +
			"action=create needs message plus either at (one-shot) or cron. " +
			"action=list shows live schedules; action=describe id=N shows a schedule's next runs AND its recent run history — use it to confirm a schedule you created actually fires. " +
			"action=cancel id=N disables one; action=trigger id=N runs it on the next tick. " +
			"action=queue shows the durable execution queue behind all schedules — whether fires are waiting, running, replayed after a restart, or dropped as stale. " +
			"A GOAL schedule (create with goal, done_criteria, project and cron) runs one step of the goal per fire in the project's thread until it is done or max_runs is used; each step reports with action=progress id=N evidence=… notes=…, and action=done id=N evidence=… asks a judge to close it. " +
			"Creating the same schedule twice returns the existing one rather than a duplicate.",
		InputSchema: schema([]string{}, map[string]map[string]any{
			"action":        prop("string", "create (default), list, describe, cancel, trigger, queue, progress, done"),
			"id":            prop("integer", "Schedule id — required for describe, cancel, trigger"),
			"message":       prop("string", "What to say or do when it fires (required for create)"),
			"at":            prop("string", "One-shot time, e.g. '2026-08-01 09:00', '21:00' (next occurrence) or '+30m' (from now) (create)"),
			"cron":          prop("string", "Cron expression for a recurring schedule (create)"),
			"mode":          prop("string", "notify = send the message verbatim; prompt = run it as a turn. Default notify."),
			"tz":            prop("string", "Timezone override; defaults to the agent's configured zone"),
			"chat_id":       idProp("Target chat; omit for the current chat. 0 with mode=prompt is a silent job for yourself: the turn runs and nothing is delivered."),
			"all":           prop("boolean", "list: include disabled and paused schedules"),
			"goal":          prop("string", "create: what this schedule works toward (makes it a goal schedule; needs done_criteria, project, cron)"),
			"done_criteria": prop("string", "create with goal: the check that says the goal is reached"),
			"project":       prop("string", "create with goal: the project's slug; steps run in its thread"),
			"max_runs":      prop("integer", "create with goal: stop after this many steps (default 10, at most 60)"),
			"evidence":      prop("string", "progress: what you did and found this step; done: the proof that the done check is met"),
			"notes":         prop("string", "progress: replaces the goal's notes — everything the next step needs"),
			"lessons":       prop("string", "done, or progress on a goal's last run: up to 3 lessons, one per line, kept for the project's later goals"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action       string  `json:"action"`
			ID           int64   `json:"id"`
			Message      string  `json:"message"`
			At           string  `json:"at"`
			Cron         string  `json:"cron"`
			Mode         string  `json:"mode"`
			TZ           string  `json:"tz"`
			ChatID       chatArg `json:"chat_id"`
			All          bool    `json:"all"`
			Goal         string  `json:"goal"`
			DoneCriteria string  `json:"done_criteria"`
			Project      string  `json:"project"`
			MaxRuns      int     `json:"max_runs"`
			Evidence     string  `json:"evidence"`
			Notes        string  `json:"notes"`
			Lessons      string  `json:"lessons"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		if p.Action == "" {
			p.Action = "create"
		}
		chatID := p.ChatID.scheduleTarget(p.Action, p.Mode, currentChatID())

		if p.Action == "create" {
			schedType := "cron"
			if p.Cron == "" {
				schedType = "once"
			}
			result, err := client.call(ctx, "/schedule", map[string]any{
				"chat_id":       chatID,
				"type":          schedType,
				"at":            p.At,
				"cron":          p.Cron,
				"message":       p.Message,
				"mode":          p.Mode,
				"tz":            p.TZ,
				"goal":          p.Goal,
				"done_criteria": p.DoneCriteria,
				"project":       p.Project,
				"max_runs":      p.MaxRuns,
			})
			if err != nil {
				return errResult(err.Error()), nil
			}
			return textResult(jsonText(result)), nil
		}

		result, err := client.call(ctx, "/schedules", map[string]any{
			"action":   p.Action,
			"id":       p.ID,
			"chat_id":  chatID,
			"all":      p.All,
			"evidence": p.Evidence,
			"notes":    p.Notes,
			"lessons":  p.Lessons,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(jsonText(result)), nil
	})

	// shell_suggestion — the agent side of the suggestion loop (S0). Filing
	// is a tool call, not text in a reply: the call is the proof it happened.
	server.AddTool(&gomcp.Tool{
		Name: "shell_suggestion",
		Description: "File, list, withdraw or record decisions on suggestions to your owner. " +
			"action=create needs title, evidence (what you saw) and change (one concrete change). " +
			"action=list shows open and accepted suggestions (all=true for every one). " +
			"action=decide id=N status=accepted|declined|done note=… records the OWNER's answer, and only works in the owner's chat. " +
			"action=withdraw id=N takes back your own open suggestion.",
		InputSchema: schema([]string{}, map[string]map[string]any{
			"action":   prop("string", "create (default), list, decide, withdraw"),
			"id":       prop("integer", "Suggestion id — decide, withdraw"),
			"title":    prop("string", "Short title (create)"),
			"evidence": prop("string", "What you observed that makes this worth changing (create)"),
			"change":   prop("string", "The one concrete change you are asking for (create)"),
			"status":   prop("string", "decide: accepted, declined or done"),
			"note":     prop("string", "The owner's reason, in their words (decide), or yours (withdraw)"),
			"all":      prop("boolean", "list: include decided suggestions"),
			"for_chat": idProp("create: address the suggestion to this chat (weekly chat retro) instead of your owner."),
			"source":   prop("string", "create: \"steward\" when filing a project-steward proposal on a deep heartbeat; omit otherwise"),
			"project":  prop("string", "create with source=steward: the project's slug (required)"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action   string `json:"action"`
			ID       int64  `json:"id"`
			Title    string `json:"title"`
			Evidence string `json:"evidence"`
			Change   string `json:"change"`
			Status   string `json:"status"`
			Note     string `json:"note"`
			All      bool   `json:"all"`
			ForChat  idArg  `json:"for_chat"`
			Source   string `json:"source"`
			Project  string `json:"project"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		if p.Action == "" {
			p.Action = "create"
		}
		result, err := client.call(ctx, "/suggestion", map[string]any{
			"source": p.Source,
			"action": p.Action, "chat_id": currentChatID(), "id": p.ID, "title": p.Title,
			"evidence": p.Evidence, "change": p.Change, "status": p.Status, "note": p.Note, "all": p.All,
			"for_chat": p.ForChat, "project": p.Project,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(jsonText(result)), nil
	})

	// shell_event — mark external events handled (heartbeat agenda).
	server.AddTool(&gomcp.Tool{
		Name:        "shell_event",
		Description: "External events from your heartbeat agenda. action=list shows open events; action=done id=N note=… after you acted on one; action=ignore id=N note=… when it needs nothing.",
		InputSchema: schema([]string{}, map[string]map[string]any{
			"action": prop("string", "list (default), done, ignore"),
			"id":     prop("integer", "Event id (done, ignore)"),
			"note":   prop("string", "What you did, or why it needs nothing"),
			"all":    prop("boolean", "list: include done and ignored"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action string `json:"action"`
			ID     int64  `json:"id"`
			Note   string `json:"note"`
			All    bool   `json:"all"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		result, err := client.call(ctx, "/event", map[string]any{"action": p.Action, "id": p.ID, "note": p.Note, "all": p.All})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(jsonText(result)), nil
	})

	// shell_lane — the agent's label for the message it is answering (R0).
	server.AddTool(&gomcp.Tool{
		Name: "shell_lane",
		Description: "Label which lane the message you are answering belongs to: one of this chat's active project slugs, or general. " +
			"Only measures the message router; your turn is not changed. Use it when the right lane is clear and differs from how the message was framed.",
		InputSchema: schema([]string{"lane"}, map[string]map[string]any{
			"lane": prop("string", "A project slug of this chat, or general"),
			"note": prop("string", "Optional: why"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Lane string `json:"lane"`
			Note string `json:"note"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		thread, _ := strconv.ParseInt(os.Getenv("SHELL_MESSAGE_THREAD_ID"), 10, 64)
		result, err := client.call(ctx, "/lane", map[string]any{
			"chat_id": currentChatID(), "thread_id": thread, "lane": p.Lane, "note": p.Note,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(jsonText(result)), nil
	})

	// shell_browser — hand the agent's browser tab to a person / let them watch
	server.AddTool(&gomcp.Tool{
		Name: "shell_browser",
		Description: "Put your browser session's tab in front of a person in this chat — for a step only they can do, to show what you found, to let them check and finish, or when you've gone as far as you can — or share a view-only live link. " +
			"Requires a session you have been driving with `browser --session <name>`. Posts the link to the current chat. " +
			"After action=handoff, end your turn; you get a \"[Browser handoff #N …]\" message when they tap Done or the link expires.",
		InputSchema: schema([]string{"action"}, map[string]map[string]any{
			"action":  prop("string", "handoff (person drives, then you resume), watch (view only, you keep driving), status, cancel"),
			"session": prop("string", "The --session name you have been driving (handoff/watch)"),
			"reason":  prop("string", "What they will see or should do, shown on the page, e.g. 'Three options under $300 — pick one' or 'Tick the captcha and press Continue'"),
			"message": prop("string", "Text posted to the chat with the link, written in the chat's language. Optional."),
			"ttl_min": prop("integer", "Minutes the link stays open (default 10, max 60)"),
			"id":      prop("integer", "Handoff id (status/cancel)"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action  string `json:"action"`
			Session string `json:"session"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
			TTLMin  int    `json:"ttl_min"`
			ID      int64  `json:"id"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		chat := currentChatID()
		if (p.Action == "handoff" || p.Action == "watch") && chat == 0 {
			return errResult("shell_browser needs a chat to post the link in; this turn has none"), nil
		}
		thread, _ := strconv.ParseInt(os.Getenv("SHELL_MESSAGE_THREAD_ID"), 10, 64)
		result, err := client.call(ctx, "/browser", map[string]any{
			"action": p.Action, "session": p.Session, "reason": p.Reason, "message": p.Message,
			"ttl_min": p.TTLMin, "id": p.ID, "chat_id": chat, "thread_id": thread,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(fmt.Sprintf("%v", result["result"])), nil
	})

	// shell_relay — send messages/photos to other Telegram chats/topics
	server.AddTool(&gomcp.Tool{
		Name:        "shell_relay",
		Description: "Send a message or photo to a Telegram chat. Omit chat_id to send to the CURRENT chat (the one this conversation is happening in) — this is the safe default. Sending to a DIFFERENT chat requires both chat_id and cross_chat=true. Optional message_thread_id routes the reply into a specific forum topic (0 = main chat).",
		InputSchema: schema([]string{}, map[string]map[string]any{
			"chat_id":           idProp("Target chat ID. Omit to send to the current chat."),
			"cross_chat":        prop("boolean", "Required (true) when chat_id is a different chat than the current one. Acknowledges the message is intentionally leaving this conversation."),
			"message_thread_id": idProp("Forum topic or Discord thread ID (0 = main chat). Optional."),
			"message":           prop("string", "Text message or photo caption"),
			"image_path":        prop("string", "Path to image file to send as photo (optional)"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			ChatID          idArg  `json:"chat_id"`
			CrossChat       bool   `json:"cross_chat"`
			MessageThreadID idArg  `json:"message_thread_id"`
			Message         string `json:"message"`
			ImagePath       string `json:"image_path"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		// SHELL_CHAT_ID is the chat this Claude subprocess is serving
		// (0 / unset for heartbeat and system turns, which have no
		// current chat and must always target explicitly).
		currentChat, _ := strconv.ParseInt(os.Getenv("SHELL_CHAT_ID"), 10, 64)
		if p.ChatID == 0 {
			if currentChat == 0 {
				return errResult("chat_id is required (no current chat in this context)"), nil
			}
			p.ChatID = idArg(currentChat)
		} else if currentChat != 0 && int64(p.ChatID) != currentChat && !p.CrossChat {
			return errResult(fmt.Sprintf("chat_id %d differs from the current chat %d — pass cross_chat=true if this is intentional, or omit chat_id to reply here", p.ChatID, currentChat)), nil
		}
		if p.Message == "" && p.ImagePath == "" {
			return errResult("message or image_path is required"), nil
		}

		result, err := client.call(ctx, "/relay", map[string]any{
			"chat_id":           p.ChatID,
			"message_thread_id": p.MessageThreadID,
			"message":           p.Message,
			"image_path":        p.ImagePath,
		})
		if err != nil {
			return errResult(err.Error()), nil
		}
		msgType := "text"
		if t, ok := result["type"].(string); ok {
			msgType = t
		}
		if p.MessageThreadID != 0 {
			return textResult(fmt.Sprintf("Relayed %s to chat %d topic %d", msgType, p.ChatID, p.MessageThreadID)), nil
		}
		return textResult(fmt.Sprintf("Relayed %s to chat %d", msgType, p.ChatID)), nil
	})
}

// --- Helpers ---

func schema(required []string, props map[string]map[string]any) map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

func prop(typ, desc string) map[string]any {
	return map[string]any{"type": typ, "description": desc}
}

func unmarshalArgs(req *gomcp.CallToolRequest, v any) error {
	b, err := json.Marshal(req.Params.Arguments)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func textResult(text string) *gomcp.CallToolResult {
	return &gomcp.CallToolResult{
		Content: []gomcp.Content{&gomcp.TextContent{Text: text}},
	}
}

func errResult(msg string) *gomcp.CallToolResult {
	return &gomcp.CallToolResult{
		Content: []gomcp.Content{&gomcp.TextContent{Text: "error: " + msg}},
		IsError: true,
	}
}

// currentChatID is the chat this Claude subprocess is serving, exported into
// its environment by the daemon. Schedules default to it so an agent never has
// to guess a chat id — guessing is how a reminder ends up in the wrong chat.
func currentChatID() int64 {
	id, _ := strconv.ParseInt(os.Getenv("SHELL_CHAT_ID"), 10, 64)
	return id
}

// jsonText renders an RPC result as indented JSON. Schedule replies are
// structured (next runs, run history) and flattening them with %v turns them
// into an unreadable map dump.
func jsonText(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}

// registerAppTool adds shell_app (agent-hosted apps, docs/DESIGN-AGENT-APPS.md).
func registerAppTool(server *gomcp.Server, client *rpcClient) {
	server.AddTool(&gomcp.Tool{
		Name: "shell_app",
		Description: "Publish a static web app for the family at a stable link that opens only after their login and stays up when this machine is off. " +
			"deploy uploads the folder that holds app.json; pages use built-in calls for who is viewing, shared storage and telling you what happened. " +
			"When someone acts on a page that posts events you get an \"[App … events …]\" turn in the chat that deployed it. " +
			"A turn without a chat (chat 0) can update a published app, which keeps its chat; a new app needs a chat.",
		InputSchema: schema([]string{"action"}, map[string]map[string]any{
			"action": prop("string", "deploy (publish or update, needs dir), list, stop (take offline, keep everything), start, remove (delete the published app, its stored data and unreported events; local files stay), data_list, data_get, data_put, data_delete (the app's shared storage)"),
			"dir":    prop("string", "Absolute path of the folder that holds app.json (deploy)"),
			"name":   prop("string", "App name (everything but deploy and list)"),
			"key":    prop("string", "Storage key (data_get/data_put/data_delete), or a key prefix (data_list, optional)"),
			"value":  prop("string", "The value to store, as JSON text (data_put)"),
		}),
	}, func(ctx context.Context, req *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		var p struct {
			Action string `json:"action"`
			Dir    string `json:"dir"`
			Name   string `json:"name"`
			Key    string `json:"key"`
			Value  string `json:"value"`
		}
		if err := unmarshalArgs(req, &p); err != nil {
			return errResult(err.Error()), nil
		}
		chat := currentChatID()
		thread, _ := strconv.ParseInt(os.Getenv("SHELL_MESSAGE_THREAD_ID"), 10, 64)
		// A deploy uploads files; a large app on a slow link takes minutes.
		limit := 60 * time.Second
		if p.Action == "deploy" {
			limit = 15 * time.Minute
		}
		result, err := client.callWithin(ctx, "/app", map[string]any{
			"action": p.Action, "dir": p.Dir, "name": p.Name, "key": p.Key, "value": p.Value, "chat_id": chat, "thread_id": thread,
		}, limit)
		if err != nil {
			return errResult(err.Error()), nil
		}
		return textResult(fmt.Sprintf("%v", result["result"])), nil
	})
}
