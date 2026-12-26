package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	secrets "github.com/rcliao/shell-secrets"
)

type Config struct {
	Telegram  TelegramConfig  `json:"telegram"`
	Discord   DiscordConfig   `json:"discord"`
	Claude    ClaudeConfig    `json:"claude"`
	Store     StoreConfig     `json:"store"`
	Daemon    DaemonConfig    `json:"daemon"`
	Memory    MemoryConfig    `json:"memory"`
	Planner   PlannerConfig   `json:"planner"`
	Scheduler SchedulerConfig `json:"scheduler"`
	Reload    ReloadConfig    `json:"reload"`
	Google    GoogleConfig    `json:"google"`
	Secrets   SecretsConfig   `json:"secrets"`
	Tunnel    TunnelConfig    `json:"tunnel"`
	Browser   BrowserConfig   `json:"browser"`
	PM        PMConfig        `json:"pm"`
	Skills    SkillsConfig    `json:"skills"`
	Agent     AgentIdentity   `json:"agent"`
	Agents    AgentsConfig    `json:"agents"`
	Notion    NotionConfig    `json:"notion"`
	Review    ReviewConfig    `json:"review"`
	Route     RouteConfig     `json:"route"`
	Events    EventsConfig    `json:"events"`
	Apps      AppsConfig      `json:"apps"`
}

// AppsConfig turns on agent-hosted apps (docs/DESIGN-AGENT-APPS.md): the
// agent publishes static apps to the apps host, which serves them behind the
// family login. Real emails, hostnames and the token live here, in the
// agent's config, never in the repo.
type AppsConfig struct {
	Enabled bool `json:"enabled"`
	// Hostname is the public host people open apps on (apps.example.com).
	Hostname string `json:"hostname"`
	// AdminURL is the address the daemon publishes through: the host's own
	// address, with no login in front (https://apps-host.example.workers.dev).
	AdminURL string `json:"admin_url"`
	// Agent is this agent's name on the host; its apps live under /<agent>/.
	Agent string `json:"agent"`
	// AdminToken is this agent's secret on the host.
	AdminToken string `json:"admin_token"`
	// People maps a login email (or a service token's name) to the person
	// label apps see.
	People map[string]string `json:"people"`
	// EventQuietSec and EventMaxWaitSec tune how page events are batched
	// into agent turns. Defaults 120 and 600.
	EventQuietSec   int `json:"event_quiet_sec"`
	EventMaxWaitSec int `json:"event_max_wait_sec"`
	// PollSec is how often the host is asked for new page events. Default 20.
	PollSec int `json:"poll_sec"`
}

// EventsConfig: external events as infrastructure
// (docs/DESIGN-HEARTBEAT-AGENDA-EVENTS.md). Off by default.
type EventsConfig struct {
	// Spool turns on ingestion of <agent dir>/events/inbox/*.json at each
	// heartbeat. Producers (cron scripts) write there.
	Spool bool `json:"spool"`
}

// RouteConfig tunes the message router (docs/DESIGN-ROUTER-AND-SUGGESTIONS.md,
// R0: shadow only).
type RouteConfig struct {
	// StickyThreshold: below this confidence a switch away from the thread's
	// previous lane stays in the previous lane. 0 = default 0.6.
	StickyThreshold float64 `json:"sticky_threshold"`
	// JudgeModel labels messages for scoring (shell route judge). Default Opus.
	JudgeModel string `json:"judge_model"`
	// JevModel is the TypeSafe Jev version every Jev caller asks (shadow
	// router, lanes, A2A gate, replay). "" = decide.DefaultModel. Use a
	// versioned id (jev-1.13.0), not the jev-latest alias.
	JevModel string `json:"jev_model"`
	// LaneChats turns lanes on (R1): chat id → chat whose active projects
	// are its lanes (usually itself; a test chat can borrow another's).
	// Empty = lanes off everywhere.
	LaneChats map[string]int64 `json:"lane_chats"`
	// ExcludeChats are left out of judging, reports and review evidence
	// (test chats such as the CLI lane test chat).
	ExcludeChats []int64 `json:"exclude_chats"`
}

// Excluded returns ExcludeChats as a set.
func (r RouteConfig) Excluded() map[int64]bool {
	out := map[int64]bool{}
	for _, c := range r.ExcludeChats {
		out[c] = true
	}
	return out
}

// LanesAllChats is the LaneChats key that turns lanes on for every chat,
// each with its own projects as its lanes.
const LanesAllChats = "*"

// LanesAll reports whether lanes are on for every chat.
func (r RouteConfig) LanesAll() bool {
	_, ok := r.LaneChats[LanesAllChats]
	return ok
}

// Lanes parses LaneChats; entries with a bad key (and "*") are skipped.
func (r RouteConfig) Lanes() map[int64]int64 {
	out := map[int64]int64{}
	for k, v := range r.LaneChats {
		if id, err := strconv.ParseInt(k, 10, 64); err == nil {
			out[id] = v
		}
	}
	return out
}

// Judge returns the judge model or the default.
func (r RouteConfig) Judge() string {
	if r.JudgeModel != "" {
		return r.JudgeModel
	}
	return "claude-opus-5-5"
}

// Sticky returns the sticky threshold or the default.
func (r RouteConfig) Sticky() float64 {
	if r.StickyThreshold > 0 {
		return r.StickyThreshold
	}
	return 0.6
}

// ReviewConfig drives the weekly review (docs/DESIGN-ROUTER-AND-SUGGESTIONS.md,
// S0): the agent reviews its week, changes what it can itself, and files at
// most three suggestions for the owner. It runs only when agent.owner_chat_id
// is set.
type ReviewConfig struct {
	// Disabled turns the weekly review off. Off-by-flag rather than
	// on-by-flag: the owner chat is the real switch.
	Disabled bool `json:"disabled"`
	// Cron is the cadence, in scheduler.timezone. Default Wednesday 10:30.
	Cron string `json:"cron"`
	// ChatRetroChats are the chats that get a weekly retro ending in at most
	// one suggestion posted into the chat (S1). Empty = off.
	ChatRetroChats []int64 `json:"chat_retro_chats"`
	// ChatRetroCron is the chat retro cadence. Default Sunday 19:30.
	ChatRetroCron string `json:"chat_retro_cron"`
}

// ChatRetroCadence returns the chat retro cron or the default.
func (r ReviewConfig) ChatRetroCadence() string {
	if r.ChatRetroCron != "" {
		return r.ChatRetroCron
	}
	return "30 19 * * 0"
}

// ReviewCron returns the configured cadence or the default.
func (r ReviewConfig) ReviewCron() string {
	if r.Cron != "" {
		return r.Cron
	}
	return "30 10 * * 3"
}

// NotionConfig wires the official Notion MCP server (@notionhq/notion-mcp-server)
// into the agent's generated mcp.json, giving the conversational agent a real,
// headless-safe write tool for the food-log / docs (vs. the claude.ai connector
// which only exists in interactive sessions). The integration token is resolved
// via the secret store (or env), so it never lands in config.json.
type NotionConfig struct {
	Enabled     bool     `json:"enabled"`
	TokenSecret string   `json:"token_secret"` // secret/env name holding the Notion integration token (default "NOTION_TOKEN")
	Command     string   `json:"command"`      // launcher, default "npx"
	Args        []string `json:"args"`         // default ["-y", "@notionhq/notion-mcp-server"]
	// ProjectParentPageID is the Notion page under which managed project docs
	// are mirrored as child pages (P3 Wave C; independent of Enabled, which
	// gates only the MCP server). The integration must be shared with this
	// page. Empty = page creation skipped with one WARN per project; the
	// registry and doc layer keep working.
	ProjectParentPageID string `json:"project_parent_page_id"`
}

// AgentIdentity configures a bot's identity for multi-agent group chats.
type AgentIdentity struct {
	Name                 string   `json:"name"`                  // display name (e.g. "pikamini")
	Aliases              []string `json:"aliases"`               // name variants users may use to address this agent (e.g. "pika")
	BotUsername          string   `json:"bot_username"`          // Telegram bot username without @
	BroadcastProbability float64  `json:"broadcast_probability"` // 0.0-1.0, chance to respond when not @mentioned in groups (legacy mode)
	PeerBots             []string `json:"peer_bots"`             // other bot usernames (to detect "not for me")
	SystemPrompt         string   `json:"system_prompt"`         // personality/identity prompt prepended to all messages
	GroupMode            string   `json:"group_mode"`            // "autonomous" = agent decides via [noop], "" = legacy probability
	GroupDomain          string   `json:"group_domain"`          // "practical" | "companionship" — role-based routing for general group messages (empty = both may answer)
	TranscriptPath       string   `json:"transcript_path"`       // path to shared transcript DB (default: ~/.shell/shared/transcript.db)
	TranscriptBudget     int      `json:"transcript_budget"`     // token budget for shared transcript injection (default: 2000)
	Skills               []string `json:"skills"`                // declared capabilities for task delegation (e.g. "code-review", "research")
	// OwnerChatID is where the agent's own skill changes are announced (one
	// line with the revert command). 0 = no notices; changes are still
	// committed.
	OwnerChatID int64 `json:"owner_chat_id"`
	// A2AMaxDepth caps consecutive agent→agent hops in one chain before both
	// must yield to a human. 0 = default (a2aDefaultMaxDepth). Raise it for
	// conversations the agents are meant to carry alone — a multi-item sync
	// agenda needs more hops than an incidental group exchange — but it is the
	// only thing bounding a bot-to-bot loop, so keep it as low as the use case
	// allows. Every human message resets the chain to depth 0 regardless.
	A2AMaxDepth int `json:"a2a_max_depth"`
	// A2AGateOff turns off the decision-model check on A2A hand-offs, so
	// every reply that addresses the peer hands off again (the old rule).
	A2AGateOff bool `json:"a2a_gate_off"`
}

// PeerAgent describes a peer agent for multi-agent discovery.
type PeerAgent struct {
	Name        string   `json:"name"`
	Aliases     []string `json:"aliases"` // name variants for this peer (e.g. "pika")
	BotUsername string   `json:"bot_username"`
	Skills      []string `json:"skills"`
}

// AgentsConfig controls multi-agent manifests.
type AgentsConfig struct {
	Dir string `json:"dir"` // directory containing agent manifests (default: ~/.shell/agents)
}

type SkillsConfig struct {
	Enabled bool   `json:"enabled"`
	Dir     string `json:"dir"` // override global dir (default: ~/.shell/skills)
}

type PMConfig struct {
	Enabled  bool `json:"enabled"`
	MaxProcs int  `json:"max_procs"` // max concurrent processes, default 10
	LogLines int  `json:"log_lines"` // tail lines to keep per process, default 50
}

type TunnelConfig struct {
	Enabled         bool   `json:"enabled"`
	CloudflaredBin  string `json:"cloudflared_bin"`  // path to cloudflared binary, default "cloudflared"
	MaxTunnels      int    `json:"max_tunnels"`      // max concurrent tunnels, default 5
	DefaultProtocol string `json:"default_protocol"` // "http" or "https", default "http"
}

// BrowserConfig turns on browser handoffs: the agent's live browser view
// published on the tailnet (docs/DESIGN-BROWSER-HANDOFF.md). Browser sessions
// themselves (browser --session) work without it.
type BrowserConfig struct {
	Enabled       bool   `json:"enabled"`
	TailscaleBin  string `json:"tailscale_bin"`   // default "tailscale"
	HandoffTTLMin int    `json:"handoff_ttl_min"` // default link lifetime, default 10
	MaxTTLMin     int    `json:"max_ttl_min"`     // cap on a requested lifetime, default 60
	IdleCloseMin  int    `json:"idle_close_min"`  // close a session's Chrome after this idle time, default 30; <0 never
}

type SecretsConfig struct {
	Enabled   bool   `json:"enabled"`
	StorePath string `json:"store_path"` // default: ~/.shell-secrets/secrets.enc
	// Passthrough names the secrets a Claude CLI subprocess may see in its
	// environment — the ones skill binaries read (search, image generation).
	// Everything else the store manages, and every bot token, is stripped
	// from child environments. nil = DefaultSecretPassthrough.
	Passthrough []string `json:"passthrough"`
}

// DefaultSecretPassthrough is what skill scripts and binaries under skills/
// read from their environment today. NOTION_TOKEN is here because the
// notion skill is a Bash script and the only Notion consumer the agent has
// (the Notion MCP server is off); a secret a Bash skill needs is, by
// construction, visible to the agent. Scoping applies to everything else:
// bot tokens and the Jev key never reach a child.
var DefaultSecretPassthrough = []string{"GEMINI_API_KEY", "BRAVE_SEARCH_API_KEY", "TAVILY_API_KEY", "NOTION_TOKEN"}

var globalSecretStore secrets.Store

type TelegramConfig struct {
	TokenEnv          string            `json:"token_env"`
	AllowedUsers      []int64           `json:"allowed_users"`
	DMPolicy          string            `json:"dm_policy"`           // "pairing", "allowlist", or "disabled" (default: "allowlist")
	GroupPolicy       string            `json:"group_policy"`        // "pairing", "allowlist", or "disabled" (default: "disabled")
	GroupAllowedUsers []int64           `json:"group_allowed_users"` // separate allowlist for group chats
	ReactionMap       map[string]string `json:"reaction_map"`        // emoji → action (e.g. "👍":"go", "👎":"stop")
	// UserLabels maps a Telegram user ID (as a string, since JSON object keys
	// are strings) to a display label used in the [From: ...] tag, e.g.
	// "1234": "Alex (the developer)". Lets the agent attribute group-chat
	// messages to the right person instead of guessing from first names.
	UserLabels map[string]string `json:"user_labels"`
	// UserCanonical maps a Telegram user ID to the canonical short person-id
	// used for memory provenance (readable nickname, e.g. "1234": "alex").
	// The display label stays in [From: ...]; memory writes and the
	// interlocutor boost use this id, and the daemon seeds label→canonical
	// aliases into ghost at startup so historical variants resolve too.
	UserCanonical map[string]string `json:"user_canonical"`
	// ChatScopes maps a Telegram chat ID (string key) to a readable canonical
	// scope id recorded as source_scope on memories born in that chat, e.g.
	// "-100200300": "family-chat". Unmapped chats record "chat:<id>".
	ChatScopes map[string]string `json:"chat_scopes"`
}

// DiscordConfig wires Discord as a second messaging platform (docs/DESIGN-DISCORD.md).
//
// Conversations and people are keyed by the ids Telegram already gave them, so
// the move to Discord keeps every session, memory and schedule. A Discord
// channel either takes over an existing internal chat (Chats) or gets an id
// derived from its snowflake. People are linked by hand, once (Users).
type DiscordConfig struct {
	Enabled  bool   `json:"enabled"`
	TokenEnv string `json:"token_env"` // secret/env name holding the bot token
	// Users maps a Discord user id to the person it is (discord_user.go):
	// the Telegram user id they already have, so labels, canonical names,
	// the allowlist and memory provenance carry over, or a record with a
	// label and a role. An unlinked author is not answered.
	Users map[string]DiscordUser `json:"users"`
	// Chats maps a Discord channel or thread id to the internal conversation
	// it takes over — the Telegram chat (and topic) it replaces. Both agents
	// must carry the same map.
	Chats map[string]DiscordChatLink `json:"chats"`
	// Guilds maps a Discord server id to the internal chat its channels
	// belong to. Any channel, forum, thread or post in that server that is
	// not listed in Chats becomes its own topic of that chat (thread = its
	// snowflake), so a channel created later needs no config edit.
	Guilds map[string]DiscordGuildLink `json:"guilds"`
	// ReplyButtons puts Regenerate / Remember buttons under each reply (the
	// reaction actions, made visible). Off by default.
	ReplyButtons bool `json:"reply_buttons"`
	// AnswerButtons lets the agent offer a question's options as buttons
	// (a ```choices block). Experiment; off by default.
	AnswerButtons bool `json:"answer_buttons"`
	// Steer folds a message sent while a turn runs into that turn, from
	// anyone in the conversation, instead of queueing it. Off by default.
	Steer bool `json:"steer"`
	// StopButton puts a Stop button on the placeholder of a running turn.
	// Off by default.
	StopButton bool `json:"stop_button"`
}

// DiscordGuildLink is the internal chat a Discord server's channels join.
type DiscordGuildLink struct {
	ChatID int64 `json:"chat_id"`
}

// DiscordChatLink is the internal conversation a Discord channel takes over.
type DiscordChatLink struct {
	ChatID   int64 `json:"chat_id"`
	ThreadID int64 `json:"thread_id"`
}

// UnmarshalJSON replaces (rather than merges) the ReactionMap when the user
// provides one in JSON config, so custom maps fully override the defaults.
func (t *TelegramConfig) UnmarshalJSON(data []byte) error {
	type Alias TelegramConfig
	aux := (*Alias)(t)
	hadDefaults := len(t.ReactionMap) > 0
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	// json.Unmarshal merges maps. If the user supplied a reaction_map key we
	// need to drop any leftover default entries. Detect this by checking
	// whether the raw JSON contains "reaction_map".
	if hadDefaults {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err == nil {
			if _, provided := raw["reaction_map"]; provided {
				// Re-decode only the user-supplied map.
				var userMap struct {
					ReactionMap map[string]string `json:"reaction_map"`
				}
				json.Unmarshal(data, &userMap)
				t.ReactionMap = userMap.ReactionMap
			}
		}
	}
	return nil
}

// ModelRouting allows different Claude models per task type for cost optimization.
// Empty strings fall back to ClaudeConfig.Model.
type ModelRouting struct {
	Conversation   string `json:"conversation"`    // user-facing chat
	Heartbeat      string `json:"heartbeat"`       // periodic maintenance (sonnet recommended)
	HeartbeatDeep  string `json:"heartbeat_deep"`  // deep reflection heartbeat (opus recommended)
	Compaction     string `json:"compaction"`      // session compaction
	PlannerExecute string `json:"planner_execute"` // code changes with tools
	PlannerReview  string `json:"planner_review"`  // text-only review verdict
	// TopicClassifier (cycle 66): if non-empty, enables Haiku-based topic
	// classification per turn. Empty = disabled (keyword fast-path only).
	TopicClassifier string `json:"topic_classifier"`
	// ConversationEffort sets --effort for conversation turns, bound at each
	// generation's fresh spawn (persistent procs ignore per-turn effort).
	// "low" cuts silent pre-answer thinking on simple turns (V2-H33: a
	// 4-word arithmetic answer spent 40s thinking). Empty = CLI default.
	ConversationEffort string `json:"conversation_effort"`
	// ChatModels overrides the conversation model per Telegram chat
	// (chatID string → model). Only conversation turns consult it; heartbeats,
	// compaction, the classifier and the fable keyword keep their own routing.
	// Motivation (2026-09-11): one model per agent forced the same tier onto
	// family chats (where Traditional-Chinese fidelity and tense tracking
	// matter) and the owner's DM (where scheduled research just needs to run).
	ChatModels map[string]string `json:"chat_models"`
}

type ClaudeConfig struct {
	Binary       string        `json:"binary"`
	Model        string        `json:"model"`
	ModelRouting *ModelRouting `json:"model_routing"` // per-task model overrides (nil = use default)
	Timeout      time.Duration `json:"timeout"`
	MaxSessions  int           `json:"max_sessions"`
	WorkDir      string        `json:"work_dir"`
	AllowedTools []string      `json:"allowed_tools"`
	// DisallowedTools removes tools from the session entirely. Unlike
	// allowed_tools (a permission allowlist that bypassPermissions makes moot),
	// this is the only lever that makes a built-in unreachable.
	DisallowedTools        []string          `json:"disallowed_tools"`
	ExtraArgs              []string          `json:"extra_args"`
	Env                    map[string]string `json:"env"`                       // extra environment variables for Claude CLI subprocess
	PlaygroundDir          string            `json:"playground_dir"`            // writable sandbox dir, auto-approved for Write/Edit/Bash
	SettingSources         []string          `json:"setting_sources"`           // e.g. ["user", "project"] for --setting-sources
	MaxSessionTokens       int               `json:"max_session_tokens"`        // in-place /compact when total input tokens exceed this (0 = disabled)
	RotateMaxTokens        int               `json:"rotate_max_tokens"`         // full session ROTATION (fresh system prompt: skills+identity+pinned reloaded) once total input tokens exceed this (0 = disabled). Lower = fresher/less drift, at higher cache cost.
	RotateMaxContextTokens int               `json:"rotate_max_context_tokens"` // rotate when TOTAL resumed context (input+cache-creation+cache-read) exceeds this — latency guard so long sessions don't bloat to ~1M tokens and crawl (0 = disabled)
	WriteVerifyEnforce     bool              `json:"write_verify_enforce"`      // when true, a caught write-claim confabulation triggers a bounded correction turn before delivery
	MediaGateEnforce       bool              `json:"media_gate_enforce"`        // when true, image/video artifacts are dropped on user turns that didn't ask for media (heartbeat turns always drop media regardless)
	TopicKeywordOnly       bool              `json:"topic_keyword_only"`        // when true, topic classification runs cache→keyword→sticky only, no per-turn LLM call (cycle 148: the LLM tier regressed every focus metric while adding ~8.5s latency)
	PermissionMode         string            `json:"permission_mode"`           // --permission-mode for the Claude CLI subprocess (default "bypassPermissions"). "auto" adds a safety classifier but may fall back to prompting (which hangs a headless turn).
}

// ResolveEffort returns the reasoning effort for a task type ("" = CLI default).
func (c ClaudeConfig) ResolveEffort(taskType string) string {
	if c.ModelRouting != nil && taskType == "conversation" {
		return c.ModelRouting.ConversationEffort
	}
	return ""
}

// ResolveChatModel is ResolveModel with a per-chat override: a conversation
// turn in a chat listed in model_routing.chat_models runs on that chat's
// model. Every other task type, and any chat not listed, falls through to
// ResolveModel. The override is keyed by chat only (not thread) so a chat's
// persistent process keeps one stable model across its threads.
func (c ClaudeConfig) ResolveChatModel(taskType string, chatID int64) string {
	if taskType == "conversation" && c.ModelRouting != nil {
		if m := c.ModelRouting.ChatModels[strconv.FormatInt(chatID, 10)]; m != "" {
			return m
		}
	}
	return c.ResolveModel(taskType)
}

// ResolveModel returns the model for a given task type, falling back to
// the default Model, then empty string (CLI default).
func (c ClaudeConfig) ResolveModel(taskType string) string {
	if c.ModelRouting != nil {
		var m string
		switch taskType {
		case "conversation":
			m = c.ModelRouting.Conversation
		case "heartbeat":
			m = c.ModelRouting.Heartbeat
		case "heartbeat_deep":
			m = c.ModelRouting.HeartbeatDeep
			if m == "" {
				m = c.ModelRouting.Heartbeat // fall back to regular heartbeat model
			}
		case "compaction":
			m = c.ModelRouting.Compaction
		case "topic_classifier":
			m = c.ModelRouting.TopicClassifier
		case "planner_execute":
			m = c.ModelRouting.PlannerExecute
		case "planner_review":
			m = c.ModelRouting.PlannerReview
		}
		if m != "" {
			return m
		}
	}
	return c.Model
}

// Validate returns human-readable warnings about model/session settings that are
// silently wrong or self-defeating. Non-fatal by design — surfaced at startup so
// a mis-tuned config is visible instead of failing quietly. See
// docs/MODEL-SESSION-CONFIG.md (S4, S5).
func (c ClaudeConfig) Validate() []string {
	var warnings []string

	// S5 — empty resolved model → no --model flag → the CLI silently picks its
	// own default. Conversation always runs, so an empty conversation model is
	// the dangerous case.
	if c.ResolveModel("conversation") == "" {
		warnings = append(warnings, "claude.model (conversation) resolves to empty — the CLI will silently pick its own default model; set claude.model or claude.model_routing.conversation")
	}

	// chat_models keys must be Telegram chat IDs; a typo here silently routes
	// nothing, so surface it.
	if c.ModelRouting != nil {
		for k, v := range c.ModelRouting.ChatModels {
			if _, err := strconv.ParseInt(k, 10, 64); err != nil {
				warnings = append(warnings, fmt.Sprintf("claude.model_routing.chat_models key %q is not a chat id; that entry is ignored", k))
			}
			if v == "" {
				warnings = append(warnings, fmt.Sprintf("claude.model_routing.chat_models[%s] is empty; that chat falls back to the conversation model", k))
			}
		}
	}

	// S4 — a rotation cap below the compaction cap means rotation always fires
	// first, so in-place compaction never runs. Not necessarily wrong (rotation
	// is often preferable), but the operator should know compaction is dead.
	if c.RotateMaxTokens > 0 && c.MaxSessionTokens > 0 && c.RotateMaxTokens < c.MaxSessionTokens {
		warnings = append(warnings, fmt.Sprintf("rotate_max_tokens (%d) < max_session_tokens (%d): session rotation always preempts in-place compaction, so compaction never runs", c.RotateMaxTokens, c.MaxSessionTokens))
	}

	return warnings
}

type StoreConfig struct {
	DBPath string `json:"db_path"`
	// MessageRetentionDays bounds the periodic messages-table prune. The old
	// hardcoded 7-day prune silently destroyed conversation history (V2-H25:
	// June 2026 is unrecoverable). 0/absent = default 365. Negative = never
	// prune.
	MessageRetentionDays int `json:"message_retention_days"`
}

// MessageRetention returns the prune age, defaulting to 365 days.
// A negative configured value disables pruning entirely (returns 0, false).
func (s StoreConfig) MessageRetention() (time.Duration, bool) {
	if s.MessageRetentionDays < 0 {
		return 0, false
	}
	days := s.MessageRetentionDays
	if days == 0 {
		days = 365
	}
	return time.Duration(days) * 24 * time.Hour, true
}

type DaemonConfig struct {
	PIDFile string `json:"pid_file"`
	LogFile string `json:"log_file"` // path for daemon logs (default: <agent config dir>/daemon.log). Empty = use default.
	// Outbound dedup (V2-H3): a proactive send (scheduler notify, relay, a2a,
	// prompt-schedule result) whose text matches a send to the same chat within
	// the window is suppressed — deterministic guard against duplicate
	// reminders. On by default; outbound_dedup_disabled is the kill-switch.
	OutboundDedupDisabled   bool `json:"outbound_dedup_disabled"`
	CoalesceDisabled        bool `json:"coalesce_disabled"`          // kill switch: V2-H44 queued-message coalescing
	AbsorbEnabled           bool `json:"absorb_enabled"`             // V2-H46 absorb single waiter into active turn (default off; canary per agent)
	OutboundDedupWindowMins int  `json:"outbound_dedup_window_mins"` // default 60
}

// OutboundDedupWindow returns the dedup window, defaulting to 60 minutes.
func (d DaemonConfig) OutboundDedupWindow() time.Duration {
	if d.OutboundDedupWindowMins > 0 {
		return time.Duration(d.OutboundDedupWindowMins) * time.Minute
	}
	return 60 * time.Minute
}

type Profile struct {
	AgentNS          string   `json:"agent_ns"`          // agent namespace (e.g. "agent:pikamini")
	SystemNamespaces []string `json:"system_namespaces"` // deprecated: use agent_ns + pinned memories
	SystemBudget     int      `json:"system_budget"`
	GlobalNamespaces []string `json:"global_namespaces"` // deprecated: use agent_ns + tag filtering
	GlobalBudget     int      `json:"global_budget"`
	Budget           int      `json:"budget"`
	ExchangeTTL      string   `json:"exchange_ttl"`       // "7d", "30d"
	ExchangeMaxUser  int      `json:"exchange_max_user"`  // 0 = default 200
	ExchangeMaxReply int      `json:"exchange_max_reply"` // 0 = default 300
	MemoryDirectives bool     `json:"memory_directives"`
	DirectiveNS      string   `json:"directive_ns"` // deprecated: use agent_ns + "learning" tag
}

type MemoryConfig struct {
	DBPath           string             `json:"db_path"`
	Enabled          bool               `json:"enabled"`
	Budget           int                `json:"budget"`            // token budget for context injection
	GlobalNamespaces []string           `json:"global_namespaces"` // namespace patterns for background context
	GlobalBudget     int                `json:"global_budget"`     // token budget for global context (default 500)
	SystemNamespaces []string           `json:"system_namespaces"` // always-on via --append-system-prompt (no search)
	SystemBudget     int                `json:"system_budget"`     // token cap for system prompt (default 3000)
	Profiles         map[string]Profile `json:"profiles"`          // name → profile
	ChatProfiles     map[string]string  `json:"chat_profiles"`     // chatID string → profile name
	GhostEnv         map[string]string  `json:"ghost_env"`         // extra env vars passed to ghost MCP server and hooks
}

// ChatProfileMap converts string chatID keys to int64.
func (m MemoryConfig) ChatProfileMap() map[int64]string {
	out := make(map[int64]string, len(m.ChatProfiles))
	for k, v := range m.ChatProfiles {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			continue
		}
		out[id] = v
	}
	return out
}

type SchedulerConfig struct {
	Enabled               bool   `json:"enabled"`
	Timezone              string `json:"timezone"`                // default: "UTC"
	QuietHourStart        int    `json:"quiet_hour_start"`        // hour (0-23) when quiet hours begin, default: 22
	QuietHourEnd          int    `json:"quiet_hour_end"`          // hour (0-23) when quiet hours end, default: 7
	HeartbeatInterval     string `json:"heartbeat_interval"`      // active heartbeat interval (default: "1h")
	HeartbeatIdleInterval string `json:"heartbeat_idle_interval"` // interval after noop heartbeat (default: "2h")
	DeepReflectInterval   int    `json:"deep_reflect_interval"`   // every Nth heartbeat uses deep model for reflection (default: 6)
	// ProjectSteward runs the project steward on deep beats
	// (docs/DESIGN-AGENT-LOOPS.md): "" or "off" = never; "shadow" = it files
	// next-step proposals for active projects, sent only to the owner's DM;
	// "on" = each proposal is posted in its project's own thread, where the
	// people of that project answer it.
	ProjectSteward string `json:"project_steward"`
	// StewardAuto lets the steward do low-risk steps without asking
	// (docs/DESIGN-STEWARD-AUTO.md): "" or "off" = never; "shadow" = it may
	// file them, and the owner's DM says what would have run; "on" = each
	// runs as a turn in its project's thread and reports there (needs
	// project_steward "on"; otherwise it acts as "shadow").
	StewardAuto string `json:"steward_auto"`
	// Kill switch: V2-H47 lesson-to-action block in deep heartbeats.
	// Default false = enabled (prompt-only feature, matches *_disabled pattern).
	LessonToActionDisabled bool `json:"lesson_to_action_disabled"`
	// Kill switch: durable fire queue. Default false = enabled, so scheduled
	// work survives a restart. Set true to fall back to the in-memory
	// dispatcher, which loses in-flight fires but is the long-running shape.
	// A config edit plus SIGHUP beats a code revert when something goes wrong
	// at 9pm.
	DurableQueueDisabled bool `json:"durable_queue_disabled"`
	// Telegram intake through the durable queue instead of the pending_turns
	// ledger. Deliberately an ENABLE flag rather than the *_disabled pattern
	// used above: those guard features already proven on live traffic, and
	// this one touches the path every family message takes. Default off means
	// a new agent, and any agent whose config predates this, keeps the ledger
	// it has been running on.
	//
	// The two are mutually exclusive by construction. Both would mean two
	// replay mechanisms racing over one message, which is how a restart sends
	// somebody the same answer twice.
	TelegramQueueIntake bool `json:"telegram_queue_intake"`
}

type ReloadConfig struct {
	Enabled   bool   `json:"enabled"`
	SourceDir string `json:"source_dir"` // auto-detected from go.mod if empty
	Debounce  string `json:"debounce"`   // duration string, default "500ms"
}

type GoogleConfig struct {
	APIKeyEnv string        `json:"api_key_env"` // env var name (default: "GEMINI_API_KEY")
	Model     string        `json:"model"`       // default: "gemini-3.1-flash-image-preview"
	Timeout   time.Duration `json:"timeout"`     // default: 2m
}

// MarshalJSON implements custom JSON marshaling for GoogleConfig duration fields.
func (c GoogleConfig) MarshalJSON() ([]byte, error) {
	type Alias GoogleConfig
	return json.Marshal(&struct {
		Timeout string `json:"timeout,omitempty"`
		*Alias
	}{
		Timeout: c.Timeout.String(),
		Alias:   (*Alias)(&c),
	})
}

// UnmarshalJSON implements custom JSON unmarshaling for GoogleConfig duration fields.
func (c *GoogleConfig) UnmarshalJSON(data []byte) error {
	type Alias GoogleConfig
	aux := &struct {
		Timeout string `json:"timeout"`
		*Alias
	}{
		Alias: (*Alias)(c),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.Timeout != "" {
		d, err := time.ParseDuration(aux.Timeout)
		if err != nil {
			return fmt.Errorf("parsing google timeout: %w", err)
		}
		c.Timeout = d
	}
	return nil
}

type PlannerConfig struct {
	Enabled              bool          `json:"enabled"`
	TestCmd              string        `json:"test_cmd"`               // test command (e.g. "go test ./...")
	Conventions          string        `json:"conventions"`            // inline conventions text for the reviewer
	VerifyInstructions   string        `json:"verify_instructions"`    // E2E verification commands for reviewer
	MaxRetries           int           `json:"max_retries"`            // retries per task on needs_revision
	AutoApproveThreshold int           `json:"auto_approve_threshold"` // max diff lines to auto-approve (0 = always review)
	Timeout              time.Duration `json:"timeout"`                // per-claude-invocation timeout (default 30m)
	Worktree             bool          `json:"worktree"`               // isolate plan execution in a git worktree
}

// DefaultReactionMap returns the built-in emoji→action mapping.
func DefaultReactionMap() map[string]string {
	return map[string]string{
		"👍": "go",
		"👎": "stop",
		"❌": "cancel",
		"📋": "status",
		"🔄": "regenerate",
		"📌": "remember",
		"🗑": "forget",
		"🔁": "retry",
	}
}

// ReactionAction returns the action string for the given emoji, or "" if unmapped.
func (t TelegramConfig) ReactionAction(emoji string) string {
	if t.ReactionMap == nil {
		return ""
	}
	return t.ReactionMap[emoji]
}

func DefaultConfigDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".shell")
}

func Default() Config {
	configDir := DefaultConfigDir()
	return Config{
		Telegram: TelegramConfig{
			TokenEnv:     "TELEGRAM_BOT_TOKEN",
			AllowedUsers: []int64{},
			ReactionMap:  DefaultReactionMap(),
		},
		Claude: ClaudeConfig{
			Binary:           "claude",
			Model:            "",
			Timeout:          30 * time.Minute,
			MaxSessions:      4,
			MaxSessionTokens: 200000,
			WorkDir:          "",
			AllowedTools:     []string{},
			ExtraArgs:        []string{},
		},
		Store: StoreConfig{
			DBPath: filepath.Join(configDir, "shell.db"),
		},
		Daemon: DaemonConfig{
			PIDFile: filepath.Join(configDir, "shell.pid"),
		},
		Memory: MemoryConfig{
			DBPath:           filepath.Join(configDir, "memory.db"),
			Enabled:          true,
			Budget:           2000,
			GlobalNamespaces: []string{},
			GlobalBudget:     500,
			SystemNamespaces: []string{},
			SystemBudget:     3000,
		},
		Planner: PlannerConfig{
			Enabled:              false,
			TestCmd:              "",
			MaxRetries:           2,
			AutoApproveThreshold: 80,
		},
		Scheduler: SchedulerConfig{
			Enabled:               false,
			Timezone:              "UTC",
			QuietHourStart:        22,
			QuietHourEnd:          7,
			HeartbeatInterval:     "1h",
			HeartbeatIdleInterval: "2h",
		},
		Reload: ReloadConfig{
			Enabled:   false,
			SourceDir: "",
			Debounce:  "500ms",
		},
		Google: GoogleConfig{
			APIKeyEnv: "GEMINI_API_KEY",
			Model:     "gemini-3.1-flash-image-preview",
			Timeout:   2 * time.Minute,
		},
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		return cfg, nil
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return cfg, fmt.Errorf("resolving config path: %w", err)
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("reading config %s: %w", absPath, err)
	}

	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parsing config %s: %w", absPath, err)
	}

	for _, w := range cfg.Claude.Validate() {
		slog.Warn("config: "+w, "path", absPath)
	}

	return cfg, nil
}

func (c Config) TelegramToken() string {
	if globalSecretStore != nil {
		if val, err := globalSecretStore.Get(c.Telegram.TokenEnv); err == nil {
			return val
		}
	}
	return os.Getenv(c.Telegram.TokenEnv)
}

// DiscordToken resolves the Discord bot token; "" when Discord is disabled or
// no token env is named.
func (c Config) DiscordToken() string {
	if !c.Discord.Enabled || c.Discord.TokenEnv == "" {
		return ""
	}
	if globalSecretStore != nil {
		if val, err := globalSecretStore.Get(c.Discord.TokenEnv); err == nil {
			return val
		}
	}
	return os.Getenv(c.Discord.TokenEnv)
}

func (c Config) GoogleAPIKey() string {
	if globalSecretStore != nil {
		if val, err := globalSecretStore.Get(c.Google.APIKeyEnv); err == nil {
			return val
		}
	}
	return os.Getenv(c.Google.APIKeyEnv)
}

// Secret retrieves a named secret, trying the secret store first, then env var.
func (c Config) Secret(name string) string {
	if globalSecretStore != nil {
		if val, err := globalSecretStore.Get(name); err == nil {
			return val
		}
	}
	return os.Getenv(name)
}

// OpenSecretStore initializes the encrypted secret store if enabled.
func OpenSecretStore(cfg SecretsConfig) {
	if !cfg.Enabled {
		return
	}
	store, err := secrets.NewStore(cfg.StorePath)
	if err != nil {
		slog.Warn("secrets: failed to open store, falling back to env vars", "error", err)
		return
	}
	globalSecretStore = store
	slog.Info("secrets: store opened", "path", cfg.StorePath)
}

// SecretStoreOpen reports whether the encrypted store is in use.
func SecretStoreOpen() bool { return globalSecretStore != nil }

// ManagedSecretNames lists the names the store holds (values never leave
// the store here). The process manager strips these from every child
// environment: a secret reaches the component that needs it, not the
// agent's shell. Empty when no store is open.
func ManagedSecretNames() []string {
	if globalSecretStore == nil {
		return nil
	}
	keys, err := globalSecretStore.List()
	if err != nil {
		slog.Warn("secrets: failed to list keys", "error", err)
		return nil
	}
	return keys
}

// SecretPassthrough resolves the passthrough names to values for a child
// environment. A name that resolves nowhere is simply absent.
func (c Config) SecretPassthrough() map[string]string {
	names := c.Secrets.Passthrough
	if names == nil {
		names = DefaultSecretPassthrough
	}
	out := map[string]string{}
	for _, n := range names {
		if v := c.Secret(n); v != "" {
			out[n] = v
		}
	}
	return out
}

// CloseSecretStore closes the secret store if open.
func CloseSecretStore() {
	if globalSecretStore != nil {
		globalSecretStore.Close()
		globalSecretStore = nil
	}
}

// MarshalJSON implements custom JSON marshaling for duration fields.
func (c ClaudeConfig) MarshalJSON() ([]byte, error) {
	type Alias ClaudeConfig
	return json.Marshal(&struct {
		Timeout string `json:"timeout"`
		*Alias
	}{
		Timeout: c.Timeout.String(),
		Alias:   (*Alias)(&c),
	})
}

// UnmarshalJSON implements custom JSON unmarshaling for duration fields.
func (c *ClaudeConfig) UnmarshalJSON(data []byte) error {
	type Alias ClaudeConfig
	aux := &struct {
		Timeout string `json:"timeout"`
		*Alias
	}{
		Alias: (*Alias)(c),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.Timeout != "" {
		d, err := time.ParseDuration(aux.Timeout)
		if err != nil {
			return fmt.Errorf("parsing timeout: %w", err)
		}
		c.Timeout = d
	}
	return nil
}

// MarshalJSON implements custom JSON marshaling for PlannerConfig duration fields.
func (c PlannerConfig) MarshalJSON() ([]byte, error) {
	type Alias PlannerConfig
	return json.Marshal(&struct {
		Timeout string `json:"timeout,omitempty"`
		*Alias
	}{
		Timeout: c.Timeout.String(),
		Alias:   (*Alias)(&c),
	})
}

// UnmarshalJSON implements custom JSON unmarshaling for PlannerConfig duration fields.
func (c *PlannerConfig) UnmarshalJSON(data []byte) error {
	type Alias PlannerConfig
	aux := &struct {
		Timeout string `json:"timeout"`
		*Alias
	}{
		Alias: (*Alias)(c),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.Timeout != "" {
		d, err := time.ParseDuration(aux.Timeout)
		if err != nil {
			return fmt.Errorf("parsing planner timeout: %w", err)
		}
		c.Timeout = d
	}
	return nil
}
