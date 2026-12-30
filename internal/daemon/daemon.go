package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/rcliao/shell/internal/decide"
	"github.com/rcliao/shell/internal/discord"
	"github.com/rcliao/shell/internal/event"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	pm "github.com/rcliao/shell-pm"
	tunnel "github.com/rcliao/shell-tunnel"
	"github.com/rcliao/shell/internal/apps"
	"github.com/rcliao/shell/internal/bench"
	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/browserhandoff"
	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/memory"
	"github.com/rcliao/shell/internal/planner"
	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/progress"
	"github.com/rcliao/shell/internal/project"
	"github.com/rcliao/shell/internal/reload"
	"github.com/rcliao/shell/internal/route"
	"github.com/rcliao/shell/internal/rpc"
	"github.com/rcliao/shell/internal/scheduler"
	"github.com/rcliao/shell/internal/skill"
	"github.com/rcliao/shell/internal/store"
	"github.com/rcliao/shell/internal/telegram"
	"github.com/rcliao/shell/internal/tool"
	"github.com/rcliao/shell/internal/transcript"
)

type Daemon struct {
	cfg       config.Config
	bot       outbound
	bridge    *bridge.Bridge
	proc      *process.Manager
	store     *store.Store
	memory    *memory.Memory       // nil if disabled
	reloader  *reload.Watcher      // nil if disabled
	scheduler *scheduler.Scheduler // nil if disabled
	tunnelMgr *tunnel.Manager      // nil if disabled
	pmMgr     *pm.Manager          // nil if disabled
	rpcServer *rpc.Server          // nil if no RPC endpoints

	// browser is nil when browser handoffs are disabled. browserIdle closes
	// a browser session's Chrome after this long unused (0 = never).
	browser *browserhandoff.Manager
	// apps is nil when agent-hosted apps are disabled or misconfigured.
	apps        *apps.Manager
	browserIdle time.Duration

	// pollCancel stops the Telegram long-poller. Handlers are detached from
	// this context by turnContext (internal/telegram/bot.go); without that,
	// cancelling here also cancelled the Telegram calls of turns already in
	// flight, so a deploy left the owner looking at "Thinking..." forever.
	// Set by Run, used by Drain for graceful SIGHUP restarts.
	pollCancel context.CancelFunc
	// restartPending is set by Drain: cancelling the poller makes Run return,
	// and main must NOT exit on that return — the SIGHUP goroutine is about
	// to exec. Without this flag the two paths race and the daemon can die
	// instead of restarting (pika was down 90min on 7/14 from exactly this).
	restartPending atomic.Bool
	// waits holds peer messages and tasks until their session is free. Drain
	// and Shutdown end the waits, so they never hold up a restart.
	waits *turnWaiter
}

// RestartPending reports whether a drain-restart is in progress, meaning a
// Run() return is expected and the process must wait for the exec.
func (d *Daemon) RestartPending() bool { return d.restartPending.Load() }

// busyRetryDelays paces synthetic-turn retries when the target session is
// mid-turn (V2-H16): an a2a hand-off or scheduler prompt that collides with a
// human turn must wait its turn, not vanish (7/12: a2a turn dropped on
// "session busy").
var busyRetryDelays = []time.Duration{30 * time.Second, 60 * time.Second, 120 * time.Second}

// busySleep pauses between busy retries; overridable in tests.
var busySleep = time.Sleep

// syntheticTurn runs a bridge turn for a non-human caller, retrying through
// busy-session collisions on a short backoff. After the delays are exhausted
// the last error is returned — the caller is expected to log it loudly.
func syntheticTurn(ctx context.Context, br *bridge.Bridge, chatID, threadID int64, msg, sender string) (bridge.AgentResponse, error) {
	return retryBusySend(chatID, sender, func() (bridge.AgentResponse, error) {
		return br.HandleMessageStreaming(ctx, chatID, threadID, msg, sender, nil, nil, nil)
	})
}

// retryBusySend is the retry loop behind syntheticTurn, split out for testing.
func retryBusySend(chatID int64, sender string, run func() (bridge.AgentResponse, error)) (bridge.AgentResponse, error) {
	resp, err := run()
	for _, delay := range busyRetryDelays {
		if err == nil || !errors.Is(err, process.ErrSessionBusy) {
			return resp, err
		}
		slog.Info("synthetic turn hit busy session, retrying", "chat_id", chatID, "sender", sender, "delay", delay)
		busySleep(delay)
		resp, err = run()
	}
	return resp, err
}

// runTaskTurn runs the turn for a task event once the system session is free,
// unless the task is already closed. Another session (a chat turn, a heartbeat)
// often closes it between the event and the turn, so the status is read again
// right before the turn. A failed lookup runs the turn.
func runTaskTurn(w *turnWaiter, taskID string, busy func() bool, get func(string) (*transcript.Task, error), run func(waited time.Duration) (bridge.AgentResponse, error)) error {
	closed := func() bool {
		t, err := get(taskID)
		if err != nil || t == nil {
			return false
		}
		switch t.Status {
		case transcript.TaskCompleted, transcript.TaskFailed, transcript.TaskCanceled:
			slog.Info("scheduler: task already closed, no turn", "task_id", taskID, "status", t.Status)
			return true
		}
		return false
	}
	_, err := w.run(process.SessionKey{ChatID: bridge.SystemChatID}, "scheduler", busy, func(waited time.Duration) (bridge.AgentResponse, error) {
		if closed() {
			return bridge.AgentResponse{}, nil
		}
		return run(waited)
	})
	return err
}

func New(cfg config.Config) (*Daemon, error) {
	// Open encrypted secret store (if enabled) before anything reads tokens.
	config.OpenSecretStore(cfg.Secrets)

	// Open store
	st, err := store.Open(cfg.Store.DBPath)
	if err != nil {
		return nil, err
	}

	// Ensure playground directory exists if configured.
	if cfg.Claude.PlaygroundDir != "" {
		if err := os.MkdirAll(cfg.Claude.PlaygroundDir, 0755); err != nil {
			slog.Warn("playground: failed to create dir", "path", cfg.Claude.PlaygroundDir, "error", err)
		} else {
			slog.Info("playground initialized", "path", cfg.Claude.PlaygroundDir)
		}
	}

	// Compute per-agent directory early (used for skills, socket, MCP, etc.).
	pidDir := filepath.Dir(cfg.Daemon.PIDFile)
	if pidDir == "" {
		pidDir = config.DefaultConfigDir()
	}
	agentSkillsDir := filepath.Join(pidDir, "skills")

	// Load skills if enabled.
	var skillRegistry *skill.Registry
	if cfg.Skills.Enabled {
		var allSkills []*skill.Skill

		// Global skills: ~/.shell/skills/
		globalDir := cfg.Skills.Dir
		if globalDir == "" {
			globalDir = filepath.Join(config.DefaultConfigDir(), "skills")
		}
		if s, err := skill.LoadDir(globalDir); err == nil {
			allSkills = append(allSkills, s...)
		}

		// Project skills: <workdir>/.agent/skills/
		if cfg.Claude.WorkDir != "" {
			agentDir := filepath.Join(cfg.Claude.WorkDir, ".agent", "skills")
			if s, err := skill.LoadDir(agentDir); err == nil {
				allSkills = append(allSkills, s...)
			}
		}

		// Per-agent skills: ~/.shell/agents/<name>/skills/
		// Derived from PID file directory (e.g. ~/.shell/agents/umbreonmini/skills/)
		agentSkillsDir := filepath.Join(pidDir, "skills")

		// Install/refresh the run-skill wrapper that agents use to invoke
		// their own skills with USAGE.jsonl logging. Safe on every startup.
		if err := skill.EnsureRunSkillWrapper(agentSkillsDir); err != nil {
			slog.Warn("run-skill wrapper install failed", "dir", agentSkillsDir, "error", err)
		}

		if s, err := skill.LoadDir(agentSkillsDir); err == nil {
			allSkills = append(allSkills, skill.MarkOwn(s)...)
			if len(s) > 0 {
				slog.Info("agent skills loaded", "dir", agentSkillsDir, "count", len(s))
			}
		}

		if len(allSkills) > 0 {
			skillRegistry = skill.NewRegistry(allSkills)
			slog.Info("skills loaded", "count", len(allSkills))
			if d := skillRegistry.Demoted(); len(d) > 0 {
				slog.Warn("skills: hot skills over the prompt budget, rendered as catalog lines only", "demoted", d, "budget_tokens", skill.HotTierBudget)
			}
		}
	}

	// Build unified tool registry from all sources.
	toolReg := tool.NewRegistry()

	// Register MCP tools (first-class, bridge-internal).
	toolReg.Register(tool.Tool{Name: "shell_pm", Description: "Process manager", Kind: tool.KindMCP, AllowedTools: []string{"mcp__shell-bridge__shell_pm"}})
	toolReg.Register(tool.Tool{Name: "shell_tunnel", Description: "HTTP tunnels", Kind: tool.KindMCP, AllowedTools: []string{"mcp__shell-bridge__shell_tunnel"}})
	toolReg.Register(tool.Tool{Name: "shell_relay", Description: "Message relay", Kind: tool.KindMCP, AllowedTools: []string{"mcp__shell-bridge__shell_relay"}})
	toolReg.Register(tool.Tool{Name: "shell_schedule", Description: "Schedules: create, describe, cancel", Kind: tool.KindMCP, AllowedTools: []string{"mcp__shell-bridge__shell_schedule"}})
	if cfg.Apps.Enabled && checkAppsConfig(cfg.Apps) == nil {
		toolReg.Register(tool.Tool{Name: "shell_app", Description: "Apps hosted behind the family login", Kind: tool.KindMCP, AllowedTools: []string{"mcp__shell-bridge__shell_app"}})
	}
	if cfg.Browser.Enabled {
		toolReg.Register(tool.Tool{Name: "shell_browser", Description: "Browser handoff / live view", Kind: tool.KindMCP, AllowedTools: []string{"mcp__shell-bridge__shell_browser"}})
	}

	// Register skill scripts.
	if skillRegistry != nil {
		for _, s := range skillRegistry.All() {
			toolReg.Register(tool.Tool{Name: s.Name, Description: s.Description, Kind: tool.KindSkill, AllowedTools: s.AllowedTools})
		}
	}

	// Merge all allowed-tools.
	allowedTools := cfg.Claude.AllowedTools
	allowedTools = append(allowedTools, toolReg.AllowedTools()...)

	// Skill authoring perimeter: agents can Write inside their playground and
	// per-agent skills dir, and invoke skills via the run-skill wrapper.
	// Scoped narrowly so a buggy skill can't touch the wider filesystem.
	if cfg.Skills.Enabled {
		if cfg.Claude.PlaygroundDir != "" {
			allowedTools = append(allowedTools,
				"Write("+cfg.Claude.PlaygroundDir+"/**)",
				"Edit("+cfg.Claude.PlaygroundDir+"/**)",
				"Bash(cd "+cfg.Claude.PlaygroundDir+":*)")
		}
		allowedTools = append(allowedTools,
			"Write("+agentSkillsDir+"/**)",
			"Edit("+agentSkillsDir+"/**)",
			"Bash("+agentSkillsDir+"/run-skill:*)")
	}

	// Derive per-agent socket and MCP config paths from PID file directory.
	bridgeSockPath := filepath.Join(pidDir, "bridge.sock")
	shellBinary, _ := os.Executable()
	mcpConfigPath := filepath.Join(pidDir, "mcp.json")
	mcpServers := map[string]any{
		"shell-bridge": map[string]any{
			"type":    "stdio",
			"command": shellBinary,
			"args":    []string{"mcp"},
		},
	}
	// Add ghost MCP server with per-agent env vars so each agent
	// uses its own ghost namespace and database.
	agentNS := resolveAgentNS(cfg)
	if agentNS != "" {
		ghostEnv := map[string]string{
			"GHOST_NS": agentNS,
		}
		if cfg.Memory.DBPath != "" {
			ghostEnv["GHOST_DB"] = cfg.Memory.DBPath
		}
		for k, v := range cfg.Memory.GhostEnv {
			ghostEnv[k] = v
		}
		ghostBin, err := exec.LookPath("ghost")
		if err != nil {
			ghostBin = "ghost" // fallback; will fail at runtime if not found
		}
		mcpServers["ghost"] = map[string]any{
			"type":    "stdio",
			"command": ghostBin,
			"args":    []string{"mcp-serve"},
			"env":     ghostEnv,
		}
	}
	// Add the Notion MCP server when enabled and a token resolves. This gives
	// the conversational agent a real, headless-safe write tool so memo claims
	// can be backed by an actual Notion write (see write-hygiene verification).
	if cfg.Notion.Enabled {
		tokenName := cfg.Notion.TokenSecret
		if tokenName == "" {
			tokenName = "NOTION_TOKEN"
		}
		token := cfg.Secret(tokenName)
		if token == "" {
			slog.Warn("notion mcp enabled but token is empty; skipping notion server",
				"secret", tokenName)
		} else {
			command := cfg.Notion.Command
			if command == "" {
				command = "npx"
			}
			args := cfg.Notion.Args
			if len(args) == 0 {
				args = []string{"-y", "@notionhq/notion-mcp-server"}
			}
			mcpServers["notion"] = map[string]any{
				"type":    "stdio",
				"command": command,
				"args":    args,
				// Set both env shapes for cross-version compatibility:
				// newer servers read NOTION_TOKEN, older ones OPENAPI_MCP_HEADERS.
				"env": map[string]string{
					"NOTION_TOKEN":        token,
					"OPENAPI_MCP_HEADERS": fmt.Sprintf(`{"Authorization":"Bearer %s","Notion-Version":"2022-06-28"}`, token),
				},
			}
			slog.Info("notion mcp server enabled", "command", command)
		}
	}
	mcpConfig := map[string]any{
		"mcpServers": mcpServers,
	}
	if mcpData, err := json.MarshalIndent(mcpConfig, "", "  "); err == nil {
		os.WriteFile(mcpConfigPath, mcpData, 0600) // carries the Notion token when that server is enabled
	}

	// Generate per-agent Claude settings with agent-scoped hooks.
	// This ensures hooks use the correct ghost namespace and database
	// for each agent, preventing cross-contamination between agents.
	agentSettingsPath := filepath.Join(pidDir, "settings.json")
	if agentNS != "" {
		if settings := generateAgentSettings(agentNS, cfg.Memory.DBPath, cfg.Memory.GhostEnv); settings != nil {
			if data, err := json.MarshalIndent(settings, "", "  "); err == nil {
				os.WriteFile(agentSettingsPath, data, 0600)
				slog.Info("agent settings generated", "path", agentSettingsPath, "ns", agentNS)
			}
		}
	}

	// Create process manager
	// Secrets reach the component that needs them, never the agent's shell:
	// strip every store-managed name and every configured token reference
	// from child environments; pass through only the skill-binary keys.
	notionSecret := cfg.Notion.TokenSecret
	if notionSecret == "" {
		notionSecret = "NOTION_TOKEN"
	}
	stripEnv := append(config.ManagedSecretNames(), cfg.Telegram.TokenEnv, notionSecret, decide.KeyName)
	if cfg.Discord.TokenEnv != "" {
		stripEnv = append(stripEnv, cfg.Discord.TokenEnv)
	}
	passEnv := cfg.SecretPassthrough()

	// Browser sessions (browser --session) live per agent: Chrome locks its
	// profile dir, so two agents must never share one. The skill reads the
	// root from SHELL_BROWSER_SESSIONS; the handoff manager uses the same dir.
	browserSessionsDir := filepath.Join(pidDir, "browser-sessions")
	childEnv := make(map[string]string, len(cfg.Claude.Env)+1)
	for k, v := range cfg.Claude.Env {
		childEnv[k] = v
	}
	childEnv["SHELL_BROWSER_SESSIONS"] = browserSessionsDir
	slog.Info("secrets: child env policy", "strip", len(stripEnv), "passthrough", sortedKeys(passEnv))

	proc := process.NewManager(process.ManagerConfig{
		Binary:          cfg.Claude.Binary,
		Model:           cfg.Claude.Model,
		Timeout:         cfg.Claude.Timeout,
		MaxSessions:     cfg.Claude.MaxSessions,
		WorkDir:         cfg.Claude.WorkDir,
		AllowedTools:    allowedTools,
		DisallowedTools: cfg.Claude.DisallowedTools,
		ExtraArgs:       cfg.Claude.ExtraArgs,
		Env:             childEnv,
		StripEnv:        stripEnv,
		PassEnv:         passEnv,
		SettingSources:  cfg.Claude.SettingSources,
		BridgeSockPath:  bridgeSockPath,
		MCPConfigPath:   mcpConfigPath,
		SettingsPath:    agentSettingsPath,
		AgentNS:         agentNS,
		GhostDB:         cfg.Memory.DBPath,
		BotUsername:     cfg.Agent.BotUsername,
		PermissionMode:  cfg.Claude.PermissionMode,
	})

	// Legacy: inject shell:capabilities into system namespaces for profiles without AgentNS.
	// Profiles with AgentNS use pinned memories instead (capabilities are seeded as pinned).
	if cfg.Scheduler.Enabled {
		capNS := "shell:capabilities"
		if !containsStr(cfg.Memory.SystemNamespaces, capNS) {
			cfg.Memory.SystemNamespaces = append(cfg.Memory.SystemNamespaces, capNS)
		}
		for name, p := range cfg.Memory.Profiles {
			if p.AgentNS == "" && !containsStr(p.SystemNamespaces, capNS) {
				p.SystemNamespaces = append(p.SystemNamespaces, capNS)
				cfg.Memory.Profiles[name] = p
			}
		}
	}

	// Initialize memory store if enabled
	var mem *memory.Memory
	if cfg.Memory.Enabled {
		// Convert config profiles to memory ProfileConfig
		profiles := make(map[string]memory.ProfileConfig, len(cfg.Memory.Profiles))
		for name, p := range cfg.Memory.Profiles {
			profiles[name] = memory.ProfileConfig{
				AgentNS:          p.AgentNS,
				SystemNamespaces: p.SystemNamespaces,
				SystemBudget:     p.SystemBudget,
				GlobalNamespaces: p.GlobalNamespaces,
				GlobalBudget:     p.GlobalBudget,
				Budget:           p.Budget,
				ExchangeTTL:      p.ExchangeTTL,
				ExchangeMaxUser:  p.ExchangeMaxUser,
				ExchangeMaxReply: p.ExchangeMaxReply,
				MemoryDirectives: p.MemoryDirectives,
				DirectiveNS:      p.DirectiveNS,
			}
		}
		chatProfiles := cfg.Memory.ChatProfileMap()

		// Apply ghost_env to the daemon process BEFORE opening the embedded
		// store: ghost reads its tuning knobs (GHOST_RERANKER, GHOST_MIN_SCORE,
		// GHOST_RERANK_*) from the environment at store-open and query time.
		// Without this, ghost_env only reached the ghost MCP subprocess and the
		// in-process retrieval path (context injection) ran FTS-only defaults.
		for k, v := range cfg.Memory.GhostEnv {
			if err := os.Setenv(k, v); err != nil {
				slog.Warn("ghost_env: failed to set", "key", k, "error", err)
			}
		}

		mem, err = memory.New(cfg.Memory.DBPath, cfg.Memory.Budget, cfg.Memory.GlobalNamespaces, cfg.Memory.GlobalBudget, cfg.Memory.SystemNamespaces, cfg.Memory.SystemBudget, profiles, chatProfiles)
		if err != nil {
			st.Close()
			return nil, fmt.Errorf("init memory store: %w", err)
		}

		// Source identity: map display labels to canonical person-ids and
		// seed the alias table, so provenance converges on one readable id
		// per person (source-identity-design.md).
		if len(cfg.Telegram.UserCanonical) > 0 {
			byLabel := map[string]string{}
			for id, canon := range cfg.Telegram.UserCanonical {
				if label := cfg.Telegram.UserLabels[id]; label != "" && canon != "" {
					byLabel[label] = canon
				}
			}
			mem.SetSourceIdentity(context.Background(), byLabel)
			slog.Info("source identity seeded", "users", len(byLabel))
		}
		if len(cfg.Telegram.ChatScopes) > 0 {
			byChat := map[int64]string{}
			for id, scope := range cfg.Telegram.ChatScopes {
				if cid, err := strconv.ParseInt(id, 10, 64); err == nil && scope != "" {
					byChat[cid] = scope
				}
			}
			mem.SetSourceScopes(byChat)
			slog.Info("source scopes configured", "chats", len(byChat))
		}
		slog.Info("memory store initialized",
			"db", cfg.Memory.DBPath,
			"budget", cfg.Memory.Budget,
			"global_namespaces", cfg.Memory.GlobalNamespaces,
			"global_budget", cfg.Memory.GlobalBudget,
			"system_namespaces", cfg.Memory.SystemNamespaces,
			"system_budget", cfg.Memory.SystemBudget,
			"profiles", len(profiles),
			"chat_profiles", len(chatProfiles),
		)
		// Embedder warm-up (V2-H33): the ONNX embedding (and reranker) models
		// lazy-load on first query, so every daemon restart made the next
		// family message pay ~8s of model loading (observed three times on
		// 7/13). A throwaway query at boot moves that cost to startup, off
		// anyone's turn. Async — boot isn't blocked.
		go func() {
			start := time.Now()
			mem.InjectContext(context.Background(), 0, "warmup", "")
			slog.Info("memory embedder warmed", "secs", int(time.Since(start).Seconds()))
		}()
	}

	// Initialize planner if enabled
	var pl *planner.Planner
	if cfg.Planner.Enabled {
		pl = planner.New(planner.Config{
			ClaudeBinary:         cfg.Claude.Binary,
			Model:                cfg.Claude.Model,
			ExecuteModel:         cfg.Claude.ResolveModel("planner_execute"),
			ReviewModel:          cfg.Claude.ResolveModel("planner_review"),
			WorkDir:              cfg.Claude.WorkDir,
			TestCmd:              cfg.Planner.TestCmd,
			Conventions:          cfg.Planner.Conventions,
			VerifyInstructions:   cfg.Planner.VerifyInstructions,
			MaxRetries:           cfg.Planner.MaxRetries,
			Timeout:              cfg.Planner.Timeout, // 0 → planner defaults to 30m
			AutoApproveThreshold: cfg.Planner.AutoApproveThreshold,
			ChildEnv:             proc.ChildEnv,
		})
		slog.Info("planner initialized", "test_cmd", cfg.Planner.TestCmd, "max_retries", cfg.Planner.MaxRetries)
	}

	// Initialize tunnel manager if enabled.
	var tunnelMgr *tunnel.Manager
	if cfg.Tunnel.Enabled {
		tunnelMgr = tunnel.NewManager(tunnel.Config{
			Enabled:         true,
			CloudflaredBin:  cfg.Tunnel.CloudflaredBin,
			MaxTunnels:      cfg.Tunnel.MaxTunnels,
			DefaultProtocol: cfg.Tunnel.DefaultProtocol,
		})
		slog.Info("tunnel manager initialized")
	}

	// Initialize process manager if enabled.
	var pmMgr *pm.Manager
	if cfg.PM.Enabled {
		pmMgr = pm.NewManager(pm.Config{
			Enabled:  true,
			MaxProcs: cfg.PM.MaxProcs,
			LogLines: cfg.PM.LogLines,
		})
		slog.Info("process manager initialized")
	}

	br := bridge.New(proc, st, mem, pl, cfg.Planner.Worktree, cfg.Claude.WorkDir, cfg.Telegram.ReactionMap, tunnelMgr, pmMgr, skillRegistry)
	br.SetClaudeConfig(cfg.Claude)
	// Turns the CLI starts on its own inside a persistent process (background
	// subagent completions) are delivered as follow-up messages instead of
	// being read as the next user message's answer.
	proc.SetUnsolicitedHandler(br.HandleUnsolicitedTurn)

	// Track skill directories for hot reload.
	var skillDirs []string
	globalSkillDir := cfg.Skills.Dir
	if globalSkillDir == "" {
		globalSkillDir = filepath.Join(config.DefaultConfigDir(), "skills")
	}
	skillDirs = append(skillDirs, globalSkillDir)
	if cfg.Claude.WorkDir != "" {
		skillDirs = append(skillDirs, filepath.Join(cfg.Claude.WorkDir, ".agent", "skills"))
	}
	skillDirs = append(skillDirs, agentSkillsDir)
	br.SetSkillDirs(skillDirs)
	agentName := cfg.Agent.Name
	if agentName == "" {
		agentName = filepath.Base(filepath.Dir(agentSkillsDir))
	}
	br.SetOwnerChat(cfg.Agent.OwnerChatID, agentName)

	// Environment facts for the system prompt: the per-agent home and a
	// persistent workspace. Created here so the prompt never advertises a
	// directory that doesn't exist.
	agentHome := filepath.Dir(agentSkillsDir)
	workspaceDir := filepath.Join(agentHome, "workspace")
	if err := os.MkdirAll(workspaceDir, 0755); err != nil {
		slog.Warn("workspace dir create failed", "dir", workspaceDir, "error", err)
		workspaceDir = ""
	}
	br.SetEnvironment(agentHome, workspaceDir)

	// Discord renders mentions and local-time timestamps; tell the agent
	// before the prompt fingerprint is taken, so turning Discord on rotates
	// sessions onto the note once. The mention names are the family's
	// canonical ids, resolved to Discord users through the manual links.
	var discordMentions *discord.Mentions
	// Set once the RPC server exists; thread events before that are dropped
	// (the gateway is not connected yet).
	var onThread func(discord.ThreadEvent)
	var discordPeers *discord.Peers
	if cfg.Discord.Enabled {
		byName := map[string]string{}
		for dcID, u := range cfg.Discord.Users {
			if canon := cfg.Telegram.UserCanonical[strconv.FormatInt(u.ID, 10)]; u.ID != 0 && canon != "" {
				byName[canon] = dcID
			}
		}
		discordMentions = discord.NewMentions(byName)
		// Fellow agents: each bot announces its Discord id in a directory
		// beside the shared transcript, so a hand-off can be shown as a
		// mention and answered as a reply with nothing configured by hand.
		var peerInfo []discord.PeerInfo
		named := map[string]bool{}
		for _, p := range discoverPeerAgents(cfg.Agent.PeerBots) {
			peerInfo = append(peerInfo, discord.PeerInfo{Name: p.Name, BotUsername: p.BotUsername, Aliases: p.Aliases})
			named[strings.ToLower(p.BotUsername)] = true
		}
		// A configured peer whose own config could not be read is still a
		// peer: listed by bot username, it keeps a mention of it meaning
		// "not for me" instead of silently becoming "just some bot".
		for _, b := range cfg.Agent.PeerBots {
			if !named[strings.ToLower(b)] {
				peerInfo = append(peerInfo, discord.PeerInfo{BotUsername: b})
			}
		}
		discordPeers = discord.NewPeers(filepath.Join(sharedRootFor(cfg), "discord-bots"), cfg.Agent.BotUsername, peerInfo)
		br.SetPlatformNote(discord.PlatformNote(discordMentions.Names(), discordPeers.Names(), cfg.Discord.AnswerButtons))
	}

	// Configure in-place compaction by token count.
	if cfg.Claude.MaxSessionTokens > 0 {
		br.SetMaxSessionTokens(cfg.Claude.MaxSessionTokens)
		slog.Info("session compaction enabled", "max_tokens", cfg.Claude.MaxSessionTokens)
	}
	// Configure token-based full rotation (fresh system-prompt rebuild).
	if cfg.Claude.RotateMaxContextTokens > 0 {
		br.SetRotateMaxContextTokens(cfg.Claude.RotateMaxContextTokens)
		slog.Info("session context-rotation (latency guard) enabled", "rotate_max_context_tokens", cfg.Claude.RotateMaxContextTokens)
	}
	if cfg.Claude.RotateMaxTokens > 0 {
		br.SetRotateMaxTokens(cfg.Claude.RotateMaxTokens)
		slog.Info("session token-rotation enabled", "rotate_max_tokens", cfg.Claude.RotateMaxTokens)
	}

	// Create auth with policy engine
	configDir := config.DefaultConfigDir()
	allowlistStore := telegram.NewAllowlistStore(filepath.Join(configDir, "allowlist.json"))
	pairingMgr := telegram.NewPairingManager(allowlistStore, filepath.Join(configDir, "pairing.json"), 10*time.Minute)
	limiter := telegram.NewRateLimiter(5, 60*time.Second)

	auth := telegram.NewAuth(telegram.AuthOptions{
		DMPolicy:          telegram.DMPolicy(cfg.Telegram.DMPolicy),
		GroupPolicy:       telegram.GroupPolicy(cfg.Telegram.GroupPolicy),
		ConfigUsers:       cfg.Telegram.AllowedUsers,
		GroupAllowedUsers: cfg.Telegram.GroupAllowedUsers,
		AllowlistStore:    allowlistStore,
		Pairing:           pairingMgr,
		Limiter:           limiter,
	})

	// Set agent identity prompt on bridge.
	if cfg.Agent.SystemPrompt != "" {
		br.SetAgentIdentity(cfg.Agent.SystemPrompt)
	}

	// Discover peer agents (needed for both transcript and name-based routing).
	var peers []config.PeerAgent
	if len(cfg.Agent.PeerBots) > 0 {
		peers = discoverPeerAgents(cfg.Agent.PeerBots)
	}

	// Open shared transcript for multi-agent group awareness.
	if cfg.Agent.GroupMode == "autonomous" && len(cfg.Agent.PeerBots) > 0 {
		transcriptPath := cfg.Agent.TranscriptPath
		if transcriptPath == "" {
			transcriptPath = filepath.Join(config.DefaultConfigDir(), "shared", "transcript.db")
		}
		if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o755); err != nil {
			slog.Warn("failed to create transcript directory", "error", err)
		} else if ts, err := transcript.Open(transcriptPath); err != nil {
			slog.Warn("failed to open transcript store", "error", err)
		} else {
			budget := cfg.Agent.TranscriptBudget
			if budget <= 0 {
				budget = 2000
			}
			br.SetTranscript(ts, cfg.Agent.BotUsername, budget)
			slog.Info("shared transcript enabled", "path", transcriptPath, "budget", budget)
		}

		br.SetAgentName(cfg.Agent.Name)
		if cfg.Agent.A2AMaxDepth > 0 {
			br.SetA2AMaxDepth(cfg.Agent.A2AMaxDepth)
			slog.Info("a2a depth cap overridden", "max_depth", cfg.Agent.A2AMaxDepth)
		}
		if len(peers) > 0 {
			br.SetPeerAgents(peers)
			for _, p := range peers {
				slog.Info("peer agent discovered", "name", p.Name, "bot", p.BotUsername, "skills", p.Skills)
			}
		}
	}

	// Now that identity, skills, and group context are wired, detect whether the
	// static system prompt changed since last run (new binary / prompt edit) and,
	// if so, flag active sessions to rotate onto it — so prompt changes propagate
	// without a manual `shell rotate`. See internal/bridge/prompt_fingerprint.go.
	br.ReconcilePromptFingerprint()

	// Open shared task store for task decomposition and delegation.
	var taskStore *transcript.TaskStore
	{
		taskStorePath := filepath.Join(config.DefaultConfigDir(), "shared", "tasks.db")
		if err := os.MkdirAll(filepath.Dir(taskStorePath), 0o755); err != nil {
			slog.Warn("failed to create task store directory", "error", err)
		} else if ts, err := transcript.OpenTaskStore(taskStorePath); err != nil {
			slog.Warn("failed to open task store", "error", err)
		} else {
			taskStore = ts
			br.SetTaskStore(ts)
			slog.Info("shared task store enabled", "path", taskStorePath)
		}
	}

	// Create telegram bot with agent identity for group chat routing.
	token := cfg.TelegramToken()

	// Collect peer aliases from discovered peer agents for name-based routing.
	var peerAliases []string
	for _, p := range peers {
		peerAliases = append(peerAliases, strings.ToLower(p.Name))
		for _, a := range p.Aliases {
			peerAliases = append(peerAliases, strings.ToLower(a))
		}
	}

	agentCfg := telegram.AgentConfig{
		BotUsername:          cfg.Agent.BotUsername,
		Aliases:              cfg.Agent.Aliases,
		BroadcastProbability: cfg.Agent.BroadcastProbability,
		PeerBots:             cfg.Agent.PeerBots,
		PeerAliases:          peerAliases,
		GroupMode:            cfg.Agent.GroupMode,
		GroupDomain:          cfg.Agent.GroupDomain,
		CoalesceDisabled:     cfg.Daemon.CoalesceDisabled,
		AbsorbEnabled:        cfg.Daemon.AbsorbEnabled,
		UserLabels:           parseUserLabels(cfg.Telegram.UserLabels),
	}
	// No token means no Telegram, which is now a supported way to run rather
	// than a startup failure: a headless agent reachable only through the CLI
	// transport. That is what makes a disposable test agent possible without
	// registering a bot or touching the family's chats.
	var bot outbound = headlessOutbound{}
	var places daemonPlaces
	if token == "" {
		slog.Info("no telegram token — running headless (CLI transport only)")
	} else if other, clash := tokenOwnedByAnotherAgent(cfg, token); clash {
		// Two daemons polling getUpdates with one token do not share the
		// stream: Telegram hands each update to whichever poller asks first,
		// and the loser never sees it. On 2026-08-06 a test agent inherited a
		// real agent's token by omitting token_env — config.Default() supplies
		// TELEGRAM_BOT_TOKEN — and silently consumed four of the family's
		// messages, rejecting them while the real agent waited.
		//
		// Refuse to start rather than steal. A misconfigured agent that does
		// not run is recoverable; one that quietly eats messages is not.
		st.Close()
		if mem != nil {
			mem.Close()
		}
		return nil, fmt.Errorf("telegram token env %q is already used by agent %q — "+
			"two daemons polling one token silently drop each other's messages; "+
			"set a distinct telegram.token_env (or leave it unset for a headless agent)",
			cfg.Telegram.TokenEnv, other)
	} else {
		tgBot, err := telegram.NewBot(token, auth, br, agentCfg)
		if err != nil {
			st.Close()
			if mem != nil {
				mem.Close()
			}
			return nil, err
		}
		if workspaceDir != "" {
			tgBot.SetProgressPhrasesPath(filepath.Join(workspaceDir, progress.PhrasesFile))
		}
		bot = tgBot
		places.tg = tgBot
	}

	// Discord (docs/DESIGN-DISCORD.md): a second platform beside Telegram.
	// Linked channels take over their Telegram chat's internal id, so every
	// send for that chat now goes to Discord; unlinked Telegram chats are
	// untouched. People are linked by hand in discord.users and then pass the
	// same allowlist and rate limit as on Telegram.
	if dtoken := cfg.DiscordToken(); dtoken != "" {
		if other, clash := discordTokenOwnedByAnotherAgent(cfg, dtoken); clash {
			st.Close()
			if mem != nil {
				mem.Close()
			}
			return nil, fmt.Errorf("discord token env %q is already used by agent %q — "+
				"two gateway sessions on one token would both answer every message; "+
				"give each agent its own Discord bot", cfg.Discord.TokenEnv, other)
		}
		addr := discord.NewAddresses(cfg.Discord)
		userLabels := parseUserLabels(cfg.Telegram.UserLabels)
		phrases := ""
		if workspaceDir != "" {
			phrases = filepath.Join(workspaceDir, progress.PhrasesFile)
		}
		dc, err := discord.NewBot(dtoken, discord.Options{
			ProgressPhrasesPath: phrases,
			Mentions:            discordMentions,
			Peers:               discordPeers,
			ReplyButtons:        cfg.Discord.ReplyButtons,
			Steer:               cfg.Discord.Steer,
			OnThread: func(ev discord.ThreadEvent) {
				if onThread != nil {
					onThread(ev)
				}
			},
			StopButton:    cfg.Discord.StopButton,
			AnswerButtons: cfg.Discord.AnswerButtons,
			Addresses:     addr,
			Bridge:        br,
			Agent: discord.AgentConfig{
				Aliases:              append([]string(nil), cfg.Agent.Aliases...),
				PeerAliases:          append([]string(nil), peerAliases...),
				GroupMode:            cfg.Agent.GroupMode,
				BroadcastProbability: cfg.Agent.BroadcastProbability,
				UserLabels:           userLabels,
			},
			Authorize: func(userID, chatID int64, isGroup bool) bool {
				if addr.Native(userID) {
					// Linked by Discord id alone: no Telegram allowlist
					// knows them, and the owner's link is the admission.
					return true
				}
				return auth.Check(telegram.SenderInfo{UserID: userID, ChatID: chatID, IsGroup: isGroup}) == telegram.AuthAllowed
			},
		})
		if err != nil {
			st.Close()
			if mem != nil {
				mem.Close()
			}
			return nil, err
		}
		bot = routedOutbound{telegram: bot, discord: dc}
		places.dc = dc
		chats, users, guilds := addr.Counts()
		slog.Info("discord: enabled", "linked_chats", chats, "linked_users", users, "linked_guilds", guilds)
	} else if cfg.Discord.Enabled {
		slog.Warn("discord: enabled but no token found", "token_env", cfg.Discord.TokenEnv)
	}

	// Wire transport: plan progress, relay photos → Telegram
	tgTransport := &telegramTransport{bot: bot}
	br.SetTransport(tgTransport)

	// Pinned 📋 Projects home (P2): edited in place via chat_pins, refreshed
	// on project create/status/doc-write (RPC callback below), on research
	// turn completion (project.event consumer), and by /projects.
	// Shadow router (P3.7): observes every user turn with a decision model,
	// records, never acts. Silent when no TYPESAFE_API_KEY is present.
	br.SetRouteStickyThreshold(cfg.Route.Sticky())
	if cfg.Events.Spool && cfg.Daemon.PIDFile != "" {
		spool := event.SpoolDir(filepath.Dir(cfg.Daemon.PIDFile))
		br.SetEventsSpool(spool)
		slog.Info("events: spool ingestion on", "dir", spool)
	}
	if lanes := cfg.Route.Lanes(); len(lanes) > 0 || cfg.Route.LanesAll() {
		// R1: lanes pick the session in these chats only. Jev v2 is the
		// router; without a key every message stays in general (safe).
		var backend route.Backend
		if jev := decide.NewJev(func() string { return cfg.Secret(decide.KeyName) }); jev.Enabled() {
			backend = route.Jev{D: jev, Variant: "v2"}
		}
		br.SetLanes(lanes, backend)
		br.SetLanesAll(cfg.Route.LanesAll())
		slog.Info("lanes: enabled", "chats", len(lanes), "all_chats", cfg.Route.LanesAll(), "router", backend != nil)
	}
	if jev := decide.NewJev(func() string { return cfg.Secret(decide.KeyName) }); jev.Enabled() && !cfg.Agent.A2AGateOff {
		// Each A2A hand-off must need a reply, not just name the peer.
		br.SetA2AGate(jev)
		slog.Info("a2a gate: enabled", "backend", "jev")
	}
	if jev := decide.NewJev(func() string { return cfg.Secret(decide.KeyName) }); jev.Enabled() {
		br.SetRouterShadow(decide.NewShadow(jev, st))
		slog.Info("router shadow: enabled", "backend", "jev")
	}

	projectHome := project.NewHome(st, tgTransport)
	projectHome.SetWorkspace(workspaceDir) // enables the ❓ needs-you count
	br.SetProjectHome(projectHome)

	// Outbound dedup guard (V2-H3): suppress a proactive send whose text
	// matches a send to the same chat within the window. Ledger rows (including
	// suppressed ones) land in outbound_sends for measurement.
	if !cfg.Daemon.OutboundDedupDisabled {
		window := cfg.Daemon.OutboundDedupWindow()
		bot.SetOutboundDedup(func(chatID, threadID int64, text string) bool {
			hash := store.OutboundTextHash(text)
			if hash == "" {
				return false // too short to dedup safely
			}
			seen, err := st.SeenOutboundSince(chatID, threadID, hash, time.Now().Add(-window))
			if err != nil {
				slog.Warn("outbound dedup: ledger check failed", "error", err)
				return false
			}
			if err := st.RecordOutboundSend(chatID, threadID, "sendtext", hash, seen); err != nil {
				slog.Warn("outbound dedup: ledger write failed", "error", err)
			}
			if seen {
				slog.Warn("outbound dedup: suppressed duplicate proactive send",
					"chat_id", chatID, "thread_id", threadID, "hash", hash[:12], "window", window)
			}
			return seen
		})
	}

	// Register cron parser for bridge schedule commands.
	bridge.SetCronParser(func(expr string) (interface{ Next(time.Time) time.Time }, error) {
		return scheduler.ParseCron(expr)
	})

	// Create RPC server for skill scripts.
	// Projects with their own Discord place share one doc between the agents
	// (part 3); this migrates older ones and is a no-op after.
	linkSharedDocs(st, sharedRootFor(cfg), workspaceDir, cfg.Agent.Name)
	// Browser handoffs: the agent's browser tab, live, on the tailnet.
	var browserMgr *browserhandoff.Manager
	if cfg.Browser.Enabled {
		browserMgr = newBrowserHandoffs(cfg.Browser, agentName, browserSessionsDir, st, bot, br)
		slog.Info("browser handoffs: enabled", "sessions", browserSessionsDir)
	}

	// Agent-hosted apps: published to the apps host; nothing listens here.
	var appsMgr *apps.Manager
	if cfg.Apps.Enabled {
		if appsMgr = newAppsManager(cfg.Apps, st, bot, br); appsMgr != nil {
			slog.Info("apps: enabled", "hostname", cfg.Apps.Hostname, "agent", cfg.Apps.Agent)
		}
	}

	rpcSrv := rpc.New(rpc.Config{
		SocketPath: bridgeSockPath,
		PMMgr:      pmMgr,
		TunnelMgr:  tunnelMgr,
		BrowserMgr: browserMgr,
		AppsMgr:    appsMgr,
		ResumeTurn: newPMExitResume(bot, br),
		Store:      st,
		Memory:     mem,
		Notify: func(chatID, threadID int64, msg string) error {
			return sendChecked(bot, st, chatID, threadID, msg)
		},
		SendPhoto: func(chatID, threadID int64, data []byte, caption string) error {
			return bot.SendPhoto(chatID, threadID, data, caption)
		},
		ContextManifest: func(ctx context.Context, chatID int64) (any, string) {
			parts, full := br.ContextManifest(ctx, chatID)
			return parts, full
		},
		// KillSession reaps live subprocesses inside THIS daemon's manager.
		// threadID -1 means every thread of the chat.
		KillSession: func(chatID, threadID int64) int {
			if threadID >= 0 {
				proc.Kill(process.SessionKey{ChatID: chatID, ThreadID: threadID})
				return 1
			}
			return proc.KillChat(chatID)
		},
		RelayToBridge: func(ctx context.Context, chatID, threadID int64, message string) error {
			return relayToChat(bot, st, chatID, threadID, message)
		},
		CronParse: func(expr string) (interface{ Next(time.Time) time.Time }, error) {
			return scheduler.ParseCron(expr)
		},
		SkillsReload: func() (int, error) {
			return br.ReloadSkills()
		},
		SkillsLoad: func(name string) (string, error) {
			reg := br.GetSkillRegistry()
			if reg == nil {
				return "", fmt.Errorf("no skills loaded")
			}
			return reg.FullPrompt(name)
		},
		Timezone:    cfg.Scheduler.Timezone,
		TaskStore:   taskStore,
		BotUsername: cfg.Agent.BotUsername,
		Agents:      taskAgents(cfg.Agent, peers),
		// Same workspace the bridge advertises in the system prompt — project
		// doc repos live under <workspace>/projects/<slug>/.
		WorkspaceDir:       workspaceDir,
		ProjectHomeRefresh: projectHome.Refresh,
		Places:             places,
		SharedRoot:         sharedRootFor(cfg),
		AgentName:          cfg.Agent.Name,
		OpsThreads:         cfg.Agent.OpsThreads,
		OwnerChatID:        cfg.Agent.OwnerChatID,
		StewardInThreads:   cfg.Scheduler.ProjectSteward == bridge.StewardInThreads,
		StewardAuto:        cfg.Scheduler.StewardAuto,
		QuietHourStart:     cfg.Scheduler.QuietHourStart,
		QuietHourEnd:       cfg.Scheduler.QuietHourEnd,
		GoalJudge:          goalJudge(st, proc.ChildEnv),
	})
	// The shared project record (docs/DESIGN-PROJECT-AREAS.md, part 5): posts
	// from before it get a record, a turn in a post refreshes this agent's
	// row from it, and what people do to a post in Discord reaches it.
	rpcSrv.SeedRecords()
	br.SetThreadSync(rpcSrv.SyncThread)
	onThread = func(ev discord.ThreadEvent) {
		forum := ""
		if ev.ForumID != "" {
			forum = "discord:" + ev.ForumID
		}
		rpcSrv.ThreadEvent(rpc.ThreadEvent{
			Kind: ev.Kind, ChatID: ev.ChatID, ThreadID: ev.ThreadID, Forum: forum,
			Title: ev.Title, Tags: ev.Tags, Archived: ev.Archived,
			TitleChanged: ev.TitleChanged, TagsChanged: ev.TagsChanged, ArchiveChanged: ev.ArchiveChanged,
			AutoArchived: ev.AutoArchived, ByAgent: ev.ByAgent,
		})
	}

	// Initialize scheduler if enabled.
	//
	// When it is NOT enabled the agent still needs queue workers: message
	// intake, agent tasks and everything else on the queue are independent of
	// scheduling, and without a worker they queue forever. See the headless
	// branch after this block.
	var sched *scheduler.Scheduler
	waits := newTurnWaiter()
	if cfg.Scheduler.Enabled {
		adapter := scheduler.NewStoreAdapter(st)
		// Scheduler callbacks operate on main-thread sessions (thread_id = 0).
		// Per-topic scheduling is not supported today — schedule entries target
		// chat_id only. If we ever need topic-targeted schedules, extend the
		// scheduler adapter + store.Schedule to carry thread_id.
		onNotify := func(chatID int64, msg string) {
			if bridge.IsSystemChat(chatID) {
				slog.Debug("system chat: skipping telegram send", "len", len(msg))
				return
			}
			bot.SendText(chatID, 0, msg)
		}
		onPrompt := func(ctx context.Context, chatID int64, msg string) error {
			// Route through bridge as if user sent it. The session gate below
			// waits out a busy session (V2-H16). The error is
			// returned (not just logged) so the job_runs ledger can record a
			// failed spawn/turn — the whole point of the fire ledger.
			release, ok := waits.take(process.SessionKey{ChatID: chatID})
			if !ok {
				return scheduler.ErrSessionInUse
			}
			defer release()
			resp, err := br.HandleMessageStreaming(ctx, chatID, 0, msg, "scheduler", nil, nil, nil)
			if errors.Is(err, process.ErrSessionBusy) {
				return scheduler.ErrSessionInUse // taken during the prework
			}
			if err != nil {
				slog.Error("scheduler prompt failed", "chat_id", chatID, "error", err)
				return err
			}
			if bridge.IsSystemChat(chatID) {
				return resp.Failure
			}
			for _, photo := range resp.Photos {
				bot.SendPhoto(chatID, 0, photo.Data, photo.Caption)
			}
			// A prompt-mode schedule whose default is silence ([noop], or a
			// turn that ended on a tool call) yields empty text. Telegram
			// rejects an empty message, so skip it instead of logging a
			// nightly "message text is empty" error.
			if strings.TrimSpace(resp.Text) == "" {
				slog.Info("scheduler prompt produced no text, nothing to send", "chat_id", chatID, "photos", len(resp.Photos))
				return resp.Failure
			}
			bot.SendText(chatID, 0, resp.Text)
			// The text may be the notice for a login or usage-limit failure:
			// it is sent, and the run is still recorded as failed.
			return resp.Failure
		}
		sched = scheduler.New(adapter, onNotify, onPrompt, cfg.Scheduler.Timezone)
		sched.SetSessionGate(func(ctx context.Context, chatID int64) bool {
			return waits.freeForPrompt(ctx, process.SessionKey{ChatID: chatID}, func() bool { return br.SessionBusy(chatID, 0) })
		}, turnWaitPoll, turnWaitMax)
		sched.SetRestartHold(br.HoldRestart)
		sched.SetQuietHours(cfg.Scheduler.QuietHourStart, cfg.Scheduler.QuietHourEnd)
		sched.SetOwnerChat(cfg.Agent.OwnerChatID)
		sched.SetHeartbeatPrompt(func(ctx context.Context, chatID int64, msg string) (string, error) {
			// The agenda (docs/DESIGN-HEARTBEAT-AGENDA-EVENTS.md): what needs
			// the agent now. Nothing, and not a deep beat: no turn at all —
			// an empty reply is a noop, so the idle backoff applies. Deep
			// beats keep their reflection cadence and carry the agenda too.
			agenda := br.HeartbeatAgenda(ctx)
			// Deep beats (reflection) and check-in beats (the agent's own
			// proactive outreach, every 4th) always run.
			mustRun := strings.HasPrefix(msg, "[Heartbeat:deep]") || strings.Contains(msg, "[Check-in:")
			if agenda.Empty() && !mustRun {
				slog.Info("heartbeat: agenda empty, skipped", "chat_id", chatID)
				br.CommitAgenda(agenda)
				br.HeartbeatSkipped(ctx, chatID) // housekeeping still runs
				return "", nil
			}
			if block := agenda.Render(); block != "" {
				msg += "\n\n" + block
				slog.Info("heartbeat: agenda", "chat_id", chatID, "items", len(agenda.Items))
			}
			resp, err := br.HandleMessageStreaming(ctx, chatID, 0, msg, "heartbeat", nil, nil, nil)
			if err != nil {
				return "", err // agenda not committed: the next beat sees it again
			}
			if resp.Failure != nil {
				return "", resp.Failure // same: the beat never ran
			}
			br.CommitAgenda(agenda)
			// Project steward: send this beat's proposals to their project
			// threads ("on") or the owner ("shadow").
			if strings.HasPrefix(msg, "[Heartbeat:deep]") && br.StewardOn() {
				autoOn := br.StewardMode() == bridge.StewardInThreads && cfg.Scheduler.StewardAuto == bridge.StewardInThreads
				n, err := deliverSteward(st, agentName, cfg.Agent.OwnerChatID, autoOn, func(chatID, threadID int64, text string) error {
					return tgTransport.NotifyButtons(chatID, threadID, text, nil)
				}, func(s store.Suggestion) error {
					p, err := st.GetProjectBySlug(s.Project)
					if err != nil || p == nil {
						return fmt.Errorf("no project %q: %v", s.Project, err)
					}
					_, err = project.EnqueueStewardAuto(st, *p, s.ID, time.Now())
					return err
				})
				if err != nil {
					slog.Warn("steward: delivery failed", "error", err)
				}
				if n > 0 {
					slog.Info("steward: proposals sent", "count", n, "mode", br.StewardMode())
				}
			}
			if !bridge.IsSystemChat(chatID) {
				for _, photo := range resp.Photos {
					bot.SendPhoto(chatID, 0, photo.Data, photo.Caption)
				}
			}
			return resp.Text, nil
		})
		// Configure adaptive heartbeat: back off to idle interval after noop.
		if cfg.Scheduler.HeartbeatIdleInterval != "" {
			if d, err := time.ParseDuration(cfg.Scheduler.HeartbeatIdleInterval); err == nil && d > 0 {
				sched.SetIdleInterval(d)
			}
		}
		// Configure deep reflection interval (every Nth heartbeat uses stronger model).
		if cfg.Scheduler.DeepReflectInterval > 0 {
			sched.SetDeepReflectInterval(cfg.Scheduler.DeepReflectInterval)
		}

		// Durable execution: fires become queued tasks that survive a restart.
		//
		// The owner must change on every boot, because that is how a reclaim
		// distinguishes "my lease" from "a lease held by a process that no
		// longer exists". PID alone is NOT enough: the SIGHUP restart path
		// execs in place and keeps the same PID, so a start timestamp is what
		// actually makes this unique across restarts.
		if !cfg.Scheduler.DurableQueueDisabled {
			owner := fmt.Sprintf("boot-%d-%d", os.Getpid(), time.Now().UnixNano())
			sched.SetQueue(adapter, owner)
			// Message intake. Registers the CLI transport and the runner that
			// executes a turn against the live agent — see clichat.go.
			wireMessageTurns(sched, br, st)
			// Telegram as a second producer of the same kind. Only the ledger
			// and the replay move; the handler still runs turns inline. See
			// telegramqueue.go.
			// Both halves or neither: a ledger with no sink would record turns
			// it has no way to replay, and only discover that at the moment it
			// tried. A headless agent has no Telegram to take intake from
			// anyway.
			if cfg.Scheduler.TelegramQueueIntake && bot != nil {
				br.SetTurnLedger(&queueTurnLedger{store: st, owner: owner})
				wireTelegramQueue(sched, bot.SendReply)
				slog.Info("telegram intake: durable queue", "owner", owner)
			} else if cfg.Scheduler.TelegramQueueIntake {
				slog.Info("telegram intake: queue requested but no telegram; keeping ledger")
			}
		}

		// Wire task polling if task store is available.
		if taskStore != nil {
			botUser := cfg.Agent.BotUsername
			sched.SetTaskPoll(
				// Poll: consume events.
				func() []string {
					// Reading an event consumes it. While the daemon drains
					// no new turn starts, so leave it for the next one.
					if waits.isStopped() {
						return nil
					}
					events, err := taskStore.ConsumeEvents(botUser)
					if err != nil {
						slog.Error("scheduler: failed to consume events", "error", err)
						return nil
					}
					var payloads []string
					for _, e := range events {
						if e.EventType == "task.created" {
							payloads = append(payloads, e.Payload)
						}
						// A2A: a peer addressed us in a group. Run a turn on that
						// group and post our reply there (bounded by depth via the
						// marker). Fire async so the poll isn't blocked.
						if e.EventType == bridge.A2AEventType {
							var p bridge.A2APayload
							if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
								slog.Warn("a2a: bad payload", "error", err)
								continue
							}
							slog.Info("a2a: received peer turn", "from", p.From, "chat_id", p.ChatID, "depth", p.Depth)
							go func(pl bridge.A2APayload) {
								defer br.HoldRestart()()
								prompt := bridge.A2ADeliveryPrompt(pl.From, pl.Depth, pl.Text)
								// The event is consumed, so nobody sends this
								// again: wait for a busy session (V2-H16).
								resp, err := waits.run(process.SessionKey{ChatID: pl.ChatID, ThreadID: pl.ThreadID}, pl.From,
									func() bool { return br.SessionBusy(pl.ChatID, pl.ThreadID) },
									func(waited time.Duration) (bridge.AgentResponse, error) {
										return br.HandleMessageStreaming(context.Background(), pl.ChatID, pl.ThreadID, prompt+waitedNote(waited), pl.From, nil, nil, nil)
									})
								if errors.Is(err, process.ErrSessionBusy) || errors.Is(err, errTurnWaitStopped) {
									notePeerMessageLost(st, pl, err)
								}
								if err != nil {
									slog.Error("a2a: turn failed", "chat_id", pl.ChatID, "thread_id", pl.ThreadID, "error", err)
									return
								}
								// [noop] / empty → the peer chose not to reply; end the chain silently.
								if strings.TrimSpace(resp.Text) == "" {
									return
								}
								for _, photo := range resp.Photos {
									bot.SendPhoto(pl.ChatID, pl.ThreadID, photo.Data, photo.Caption)
								}
								// On Discord the answer is a reply to the message
								// that addressed us, so the family sees the link.
								if pr, ok := bot.(peerReplier); ok && pl.FromBot != "" {
									if err := pr.SendPeerReply(pl.ChatID, pl.ThreadID, resp.Text, pl.FromBot); err != nil {
										slog.Error("a2a: reply not delivered", "chat_id", pl.ChatID, "error", err)
									}
									return
								}
								bot.SendText(pl.ChatID, pl.ThreadID, resp.Text)
							}(p)
						}
						// task.completed and task.failed are informational —
						// the originating agent sees them in next heartbeat context.
						if e.EventType == "task.completed" || e.EventType == "task.failed" {
							slog.Info("scheduler: task event received", "type", e.EventType, "payload_len", len(e.Payload))
						}
					}
					return payloads
				},
				// Process: fire a Claude session in the task's originating chat context.
				func(payload string) {
					// Parse the task event payload to extract task details.
					var data struct {
						TaskID      string `json:"task_id"`
						ChatID      int64  `json:"chat_id"`
						FromAgent   string `json:"from_agent"`
						Description string `json:"description"`
						GoalID      string `json:"goal_id"`
					}
					if err := json.Unmarshal([]byte(payload), &data); err != nil {
						slog.Error("scheduler: failed to parse task event", "error", err)
						return
					}

					// Build task prompt for a fresh Claude session.
					taskPrompt := fmt.Sprintf("[Task] id=%s", data.TaskID)
					if data.GoalID != "" {
						taskPrompt += fmt.Sprintf(" goal=%s", data.GoalID)
					}
					if data.FromAgent != "" && data.FromAgent != botUser {
						taskPrompt += fmt.Sprintf(" from=%s", data.FromAgent)
					}
					taskPrompt += fmt.Sprintf("\n%s", data.Description)

					// Look up full task for context field.
					if t, err := taskStore.GetTask(data.TaskID); err == nil && t != nil && t.Context != "" {
						taskPrompt += fmt.Sprintf("\n\nContext: %s", t.Context)
					}

					taskPrompt += "\n\nProcess this task. When done: scripts/shell-task complete --id " + data.TaskID + " --result \"your findings\""
					taskPrompt += "\nIf you cannot complete it: scripts/shell-task fail --id " + data.TaskID + " --reason \"why\""
					if data.ChatID != 0 {
						taskPrompt += fmt.Sprintf("\n\nOriginating chat: %d (use shell-relay if you need to send results there)", data.ChatID)
					}

					// Always process tasks in SystemChat (agent's inner monologue) to avoid
					// preemption by user messages in the originating chat session.
					slog.Info("scheduler: firing task prompt", "task_id", data.TaskID, "system_chat", bridge.SystemChatID)
					err := runTaskTurn(waits, data.TaskID,
						func() bool { return br.SessionBusy(bridge.SystemChatID, 0) },
						taskStore.GetTask,
						func(waited time.Duration) (bridge.AgentResponse, error) {
							return br.HandleMessageStreaming(context.Background(), bridge.SystemChatID, 0, taskPrompt+waitedNote(waited), "scheduler", nil, nil, nil)
						})
					if err != nil {
						// The task stays open and is on the heartbeat agenda.
						slog.Error("scheduler: task turn failed", "task_id", data.TaskID, "error", err)
					}
				},
			)
			slog.Info("scheduler: task polling enabled", "agent", botUser)
		}

		br.SetSchedulerConfig(true, cfg.Scheduler.Timezone)
		if cfg.Scheduler.HeartbeatInterval != "" {
			br.SetHeartbeatInterval(cfg.Scheduler.HeartbeatInterval)
		}
		br.SetLessonToActionDisabled(cfg.Scheduler.LessonToActionDisabled)
		br.SetProjectSteward(cfg.Scheduler.ProjectSteward)
		br.SetStewardAuto(cfg.Scheduler.StewardAuto)
		slog.Info("scheduler initialized",
			"timezone", cfg.Scheduler.Timezone,
			"quiet_hours", fmt.Sprintf("%d:00-%d:00", cfg.Scheduler.QuietHourStart, cfg.Scheduler.QuietHourEnd),
			"heartbeat_interval", cfg.Scheduler.HeartbeatInterval,
			"heartbeat_idle_interval", cfg.Scheduler.HeartbeatIdleInterval,
		)
	}

	// Always set timezone on bridge so the agent knows current time,
	// even when the scheduler is disabled.
	if !cfg.Scheduler.Enabled && cfg.Scheduler.Timezone != "" {
		br.SetTimezone(cfg.Scheduler.Timezone)
	}

	// Queue workers WITHOUT the schedule tick. The queue is infrastructure that
	// scheduled fires happen to use, not a scheduler component: message intake
	// and agent tasks need a worker whether or not anything is scheduled. An
	// agent with scheduling off previously had a queue nobody drained, so CLI
	// messages sat queued forever.
	if !cfg.Scheduler.Enabled && !cfg.Scheduler.DurableQueueDisabled {
		sched = scheduler.New(scheduler.NewStoreAdapter(st), nil, nil, cfg.Scheduler.Timezone)
		sched.SetRestartHold(br.HoldRestart)
		owner := fmt.Sprintf("boot-%d-%d", os.Getpid(), time.Now().UnixNano())
		sched.SetQueue(scheduler.NewStoreAdapter(st), owner)
		wireMessageTurns(sched, br, st)
		slog.Info("queue workers enabled without scheduler", "owner", owner)
	}

	// project.event consumer (P2). Registered UNCONDITIONALLY whenever a
	// queue worker can lease tasks — an unregistered kind fails loudly, so a
	// project schedule firing before this ran would burn its attempts on a
	// wiring bug. See projectevents.go for why delivery bypasses onPrompt.
	if sched != nil {
		// ONE Notion client shared by the renderer, the poller, and the
		// comment consumer, so every Notion call serializes under the same
		// global pacing. The token resolves through cfg.Secret (store, then
		// environment) at call time; unconfigured = WARN + no-op.
		notionTokenName := cfg.Notion.TokenSecret
		if notionTokenName == "" {
			notionTokenName = "NOTION_TOKEN"
		}
		notionClient := project.NewNotionClient(func() string { return cfg.Secret(notionTokenName) })
		wireProjectEvents(sched, projectResearchDeps{
			store:        st,
			workspaceDir: workspaceDir,
			stewardAutoOn: cfg.Scheduler.ProjectSteward == bridge.StewardInThreads &&
				cfg.Scheduler.StewardAuto == bridge.StewardInThreads,
			runTurn: func(ctx context.Context, chatID, threadID int64, prompt string) (string, error) {
				resp, err := syntheticTurn(ctx, br, chatID, threadID, prompt, bridge.ProjectTurnSender)
				if err != nil {
					return "", err
				}
				return resp.Text, nil
			},
			deliver: func(chatID, threadID int64, text string, buttons []bridge.LinkButton) {
				// Fire-and-forget like Notify; the bot already logs failures.
				_ = tgTransport.NotifyButtons(chatID, threadID, text, buttons)
			},
			refreshHome:  projectHome.Refresh,
			goalLessons:  goalLessonRecall(mem),
			updateOpener: places,
			agentName:    cfg.Agent.Name,
			notion:       notionClient,
			notionID:     &notionIdentity{},
		})
		// project.render consumer (P3 Wave C): doc writes enqueue renders; this
		// worker mirrors the canonical doc to Notion via the block-map renderer.
		wireProjectRender(sched, projectRenderDeps{
			store:        st,
			workspaceDir: workspaceDir,
			agentName:    cfg.Agent.Name,
			renderer:     project.NewRenderer(notionClient, cfg.Notion.ProjectParentPageID),
		})
		// Notion comment loop (P3 Wave D): the ONE global poll schedule that
		// produces notion.* events. Registered only when the schedule tick
		// runs — without it the cron would sit inert.
		if cfg.Scheduler.Enabled {
			registerNotionPollSchedule(st, cfg.Scheduler.Timezone)
		}

		// Weekly review (S0): suggestions to the owner. Handler always
		// registered (an unregistered kind fails at lease time); the
		// schedule is enabled only with an owner chat to deliver to.
		reviewAgent := cfg.Agent.Name
		if reviewAgent == "" {
			reviewAgent = filepath.Base(filepath.Dir(cfg.Daemon.PIDFile))
		}
		wireReview(sched, reviewDeps{
			store:       st,
			agentName:   reviewAgent,
			sharedRoot:  sharedRootFor(cfg),
			ownerChatID: cfg.Agent.OwnerChatID,
			ownerEval: func(since, until time.Time) string {
				r, err := bench.OwnerEval(cfg.Store.DBPath, reviewAgent, since, until)
				if err != nil {
					return ""
				}
				return bench.FormatOwnerEval(r)
			},
			proposals: func(ctx context.Context) []string {
				if mem == nil {
					return nil
				}
				h, _ := mem.NamespaceHeadlines(ctx, "loop:proposals", 40, 110)
				return h
			},
			runTurn: func(ctx context.Context, prompt string) (string, error) {
				resp, err := syntheticTurn(ctx, br, 0, 0, prompt, reviewSender)
				if err != nil {
					return "", err
				}
				return resp.Text, nil
			},
			// NotifyButtons (no buttons) because it returns the send error;
			// Notify swallows it.
			notify: func(chatID int64, text string) error { return tgTransport.NotifyButtons(chatID, 0, text, nil) },
			judge: func(ctx context.Context, since time.Time) error {
				_, _, err := route.RunJudge(ctx, st, cfg.Route.Judge(), since, false, cfg.Route.Excluded(),
					func(ctx context.Context, model, prompt string) (string, error) {
						return route.ClaudeCLI(ctx, model, prompt, 5*time.Minute)
					})
				return err
			},
			exclude: cfg.Route.Excluded(),
		})
		if cfg.Scheduler.Enabled {
			registerReviewSchedule(st, cfg.Review.ReviewCron(), cfg.Scheduler.Timezone,
				!cfg.Review.Disabled && cfg.Agent.OwnerChatID != 0)
		}

		// Weekly chat retro (S1): at most one suggestion posted into each
		// configured chat.
		wireChatRetro(sched, chatRetroDeps{
			store:     st,
			agentName: reviewAgent,
			chats:     cfg.Review.ChatRetroChats,
			runTurn: func(ctx context.Context, chatID int64, prompt string) (string, error) {
				// One system session per chat: never share a session across
				// chats, or one chat's week would shape another's suggestion.
				resp, err := syntheticTurn(ctx, br, 0, chatRetroThread(chatID), prompt, reviewSender)
				if err != nil {
					return "", err
				}
				return resp.Text, nil
			},
			notify: func(chatID int64, text string) error { return tgTransport.NotifyButtons(chatID, 0, text, nil) },
			judge: func(ctx context.Context, since time.Time) error {
				_, _, err := route.RunJudge(ctx, st, cfg.Route.Judge(), since, false, cfg.Route.Excluded(),
					func(ctx context.Context, model, prompt string) (string, error) {
						return route.ClaudeCLI(ctx, model, prompt, 5*time.Minute)
					})
				return err
			},
			exclude: cfg.Route.Excluded(),
		})
		if cfg.Scheduler.Enabled {
			registerChatRetroSchedule(st, cfg.Review.ChatRetroCadence(), cfg.Scheduler.Timezone,
				!cfg.Review.Disabled && len(cfg.Review.ChatRetroChats) > 0)
		}
	}

	d := &Daemon{
		cfg:       cfg,
		bot:       bot,
		bridge:    br,
		proc:      proc,
		store:     st,
		memory:    mem,
		scheduler: sched,
		waits:     waits,
		tunnelMgr: tunnelMgr,
		pmMgr:     pmMgr,
		rpcServer: rpcSrv,
		browser:   browserMgr,
		apps:      appsMgr,
		browserIdle: func() time.Duration {
			if cfg.Browser.IdleCloseMin < 0 {
				return 0
			}
			if cfg.Browser.IdleCloseMin == 0 {
				return 30 * time.Minute
			}
			return time.Duration(cfg.Browser.IdleCloseMin) * time.Minute
		}(),
	}

	// Resolve source directory for reload and self-restart.
	sourceDir := cfg.Reload.SourceDir
	if sourceDir == "" {
		exe, err := os.Executable()
		if err == nil {
			sourceDir, err = reload.FindSourceDir(filepath.Dir(exe))
		}
		if err != nil {
			slog.Debug("could not auto-detect source dir", "error", err)
		}
	}

	// Initialize live reloader if enabled.
	if cfg.Reload.Enabled && sourceDir != "" {
		debounce := 500 * time.Millisecond
		if cfg.Reload.Debounce != "" {
			if parsed, err := time.ParseDuration(cfg.Reload.Debounce); err == nil {
				debounce = parsed
			}
		}
		rw, err := reload.New(reload.Config{
			SourceDir:  sourceDir,
			Debounce:   debounce,
			OnShutdown: d.Shutdown,
		})
		if err != nil {
			slog.Warn("reload: failed to create watcher", "error", err)
		} else {
			d.reloader = rw
			slog.Info("reload: live reload enabled", "source_dir", sourceDir, "debounce", debounce)
		}
	}

	// Wire self-restart: when a plan modifies shell source, rebuild and restart.
	if sourceDir != "" {
		binaryPath, _ := os.Executable()
		br.SetSelfRestart(sourceDir, func() {
			slog.Info("self-restart: rebuilding shell...")
			if err := reload.RebuildAndRestart(binaryPath, "./cmd/shell", d.Shutdown); err != nil {
				slog.Error("self-restart: failed", "error", err)
			}
		})
		slog.Info("self-restart enabled", "source_dir", sourceDir)
	}

	return d, nil
}

// discoverPeerAgents reads peer agent config files to discover their skills.
// parseUserLabels converts the config's string-keyed user_labels map (JSON
// object keys are strings) to the int64-keyed map the Telegram handler uses.
// Malformed keys are skipped with a warning rather than failing startup.
func parseUserLabels(labels map[string]string) map[int64]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[int64]string, len(labels))
	for k, v := range labels {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			slog.Warn("config: skipping malformed user_labels key", "key", k)
			continue
		}
		out[id] = v
	}
	return out
}

func discoverPeerAgents(peerBots []string) []config.PeerAgent {
	agentsDir := filepath.Join(config.DefaultConfigDir(), "agents")
	var peers []config.PeerAgent

	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return nil
	}

	// Build a set of peer bot usernames (lowercased) for matching.
	peerSet := make(map[string]bool, len(peerBots))
	for _, p := range peerBots {
		peerSet[strings.ToLower(p)] = true
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		cfgPath := filepath.Join(agentsDir, entry.Name(), "config.json")
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			continue
		}
		var peerCfg config.Config
		if err := json.Unmarshal(data, &peerCfg); err != nil {
			continue
		}
		if !peerSet[strings.ToLower(peerCfg.Agent.BotUsername)] {
			continue
		}
		peers = append(peers, config.PeerAgent{
			Name:        peerCfg.Agent.Name,
			Aliases:     peerCfg.Agent.Aliases,
			BotUsername: peerCfg.Agent.BotUsername,
			Skills:      peerCfg.Agent.Skills,
		})
	}
	return peers
}

// taskAgents lists who a task can be sent to: this agent, its discovered
// peers, and any configured peer whose config file could not be read, which
// is then known by its bot username only.
func taskAgents(self config.AgentIdentity, peers []config.PeerAgent) []config.PeerAgent {
	agents := append([]config.PeerAgent{{Name: self.Name, Aliases: self.Aliases, BotUsername: self.BotUsername}}, peers...)
	for _, bot := range self.PeerBots {
		if !slices.ContainsFunc(agents, func(a config.PeerAgent) bool { return strings.EqualFold(a.BotUsername, bot) }) {
			agents = append(agents, config.PeerAgent{BotUsername: bot})
		}
	}
	return agents
}

// Run starts the daemon and blocks until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	// Cycle 75: refuse to start when an existing daemon is already running.
	// Prevents the orphan-daemon storm we hit during cycle 73-74 manual
	// restarts (3 pikamini daemons all polling Telegram simultaneously).
	if err := checkExistingDaemon(d.cfg.Daemon.PIDFile); err != nil {
		return err
	}

	// Write PID file
	if err := writePID(d.cfg.Daemon.PIDFile); err != nil {
		slog.Warn("failed to write PID file", "path", d.cfg.Daemon.PIDFile, "error", err)
	}

	// Start RPC server for skill scripts.
	if d.rpcServer != nil {
		go func() {
			if err := d.rpcServer.Start(); err != nil {
				slog.Error("rpc server stopped", "error", err)
			}
		}()
	}

	// Browser handoffs: re-serve links that were open before a restart (or
	// expire them), and close browser windows nobody has used in a while.
	if d.browser != nil {
		go d.browser.Recover(ctx)
		if d.browserIdle > 0 {
			go d.browser.RunReaper(ctx, 5*time.Minute, d.browserIdle)
		}
	}

	// Start live reloader if enabled.
	if d.reloader != nil {
		go func() {
			if err := d.reloader.Run(ctx.Done()); err != nil {
				slog.Error("reload: watcher stopped", "error", err)
			}
		}()
	}

	// Start scheduler if enabled — register as a pm-managed process.
	if d.scheduler != nil {
		// Close out runs that were in flight when the previous process died.
		// A row still marked 'running' cannot be running — its owner is gone —
		// and left alone it reads as healthy forever.
		if n, err := d.store.ReapRunningJobRuns(); err != nil {
			slog.Warn("scheduler: failed to reap interrupted job runs", "error", err)
		} else if n > 0 {
			slog.Warn("scheduler: reaped job runs interrupted by restart", "count", n)
		}
		if d.pmMgr != nil {
			sched := d.scheduler
			d.pmMgr.StartFunc(ctx, "scheduler", func(fctx context.Context) error {
				sched.Run(fctx)
				return nil
			}, "cron/heartbeat scheduler", pm.WithTags(map[string]string{"type": "system"}), pm.WithRestart(pm.RestartAlways))
		} else {
			go d.scheduler.Run(ctx)
		}
	} else if d.scheduler != nil {
		// Queue-only: workers, no tick.
		go d.scheduler.RunWorkers(ctx)
	}

	// Start stale session cleanup ticker — register as pm-managed if available.
	if d.pmMgr != nil {
		d.pmMgr.StartFunc(ctx, "cleanup", func(fctx context.Context) error {
			d.cleanupLoop(fctx)
			return nil
		}, "stale session cleanup", pm.WithTags(map[string]string{"type": "system"}), pm.WithRestart(pm.RestartAlways))
	} else {
		go d.cleanupLoop(ctx)
	}

	// Restore active sessions from store
	d.restoreSessions()

	// shell_pm notify_on_exit reports the previous daemon did not deliver:
	// jobs its shutdown ended, and exit turns still waiting. After the
	// restore, which replaces session objects.
	if d.rpcServer != nil {
		d.rpcServer.ReportInterruptedPM()
		// In the background: ending a process a killed daemon left behind
		// can take some seconds.
		go d.rpcServer.RestartKeptPM()
	}

	// Agent-hosted apps: report page events the previous daemon left
	// unreported and start asking the host for new ones. After the restore
	// for the same reason as above.
	if d.apps != nil {
		d.apps.Recover()
	}

	// Ensure default heartbeats for existing sessions
	d.bridge.EnsureDefaultHeartbeats()

	slog.Info("daemon starting",
		"allowed_users", len(d.cfg.Telegram.AllowedUsers),
		"max_sessions", d.cfg.Claude.MaxSessions,
		"timeout", d.cfg.Claude.Timeout,
		"memory_enabled", d.cfg.Memory.Enabled,
	)

	// Replay turns a previous deploy killed mid-processing (V2-H30): rows
	// still done=0 in the ledger are user messages whose "Thinking..."
	// placeholder is stranded. Answer them now; replies arrive as fresh
	// messages. Runs after the bot begins polling.
	//
	// Skipped entirely when the queue owns intake: those turns are tasks now,
	// and the reclaim path replays them. Running both would answer one message
	// twice.
	if !d.cfg.Scheduler.TelegramQueueIntake {
		go d.replayUnfinishedTurns(ctx)
	}

	// Start bot (blocks until ctx is cancelled). The poller gets its own
	// cancellable context so Drain can stop new updates independently of
	// process shutdown; un-fetched updates redeliver after restart.
	pollCtx, pollCancel := context.WithCancel(ctx)
	d.pollCancel = pollCancel
	d.bot.Start(pollCtx)
	return nil
}

// replayUnfinishedTurns re-runs user messages a restart killed before they
// were answered (max 30 min old). Serialized: one at a time, oldest first.
func (d *Daemon) replayUnfinishedTurns(ctx context.Context) {
	time.Sleep(5 * time.Second) // let the poller and prewarms settle
	turns, err := d.store.ListUnfinishedTurns(30 * time.Minute)
	if err != nil {
		slog.Warn("replay: list unfinished turns failed", "error", err)
		return
	}
	if len(turns) == 0 {
		return
	}
	slog.Info("replay: answering turns lost to the last restart", "count", len(turns))
	for _, t := range turns {
		if ctx.Err() != nil {
			return
		}
		// Truthful outage awareness: agents confabulate explanations for
		// downtime they cannot perceive ("我沒有真的失聯", invented routing
		// theories — both on 7/14). Tell the model plainly that this message
		// is a replay after an outage so its apology/explanation is honest.
		replayMsg := t.Text + "\n\n[system note: the daemon was briefly offline and this message is being answered late via automatic replay. If your absence comes up, say honestly that you were down for a bit and are catching up — do not invent routing or connection theories.]"
		var resp bridge.AgentResponse
		var herr error
		for attempt := 0; attempt < 4; attempt++ {
			resp, herr = d.bridge.HandleMessageStreaming(context.WithoutCancel(ctx),
				t.ChatID, t.ThreadID, replayMsg, t.SenderName, nil, nil,
				func(chunk string) {})
			// Post-boot prewarms hold the session lock for ~10-30s; a busy
			// session means try again, not give up until the next restart.
			if herr == nil || !strings.Contains(herr.Error(), "busy") {
				break
			}
			slog.Info("replay: session busy, retrying", "chat_id", t.ChatID, "attempt", attempt+1)
			time.Sleep(30 * time.Second)
		}
		if herr != nil {
			slog.Warn("replay: turn failed", "chat_id", t.ChatID, "telegram_msg_id", t.TelegramMsgID, "error", herr)
			continue
		}
		if resp.Text != "" {
			d.bot.SendText(t.ChatID, t.ThreadID, resp.Text)
		}
		if cerr := d.store.CompletePendingTurn(t.ChatID, t.TelegramMsgID); cerr != nil {
			slog.Warn("replay: complete failed", "chat_id", t.ChatID, "error", cerr)
		}
		slog.Info("replay: turn answered", "chat_id", t.ChatID, "telegram_msg_id", t.TelegramMsgID)
	}
}

// Drain prepares for a graceful restart: stop fetching new Telegram updates,
// then wait (bounded) for in-flight turns to finish so a deploy never kills a
// reply mid-generation. Messages not yet fetched from Telegram are redelivered
// by the long-poll offset after the new daemon starts.
func (d *Daemon) Drain(timeout time.Duration) {
	d.restartPending.Store(true)
	d.waits.stop()
	active := d.bridge.ActiveTurns()
	slog.Info("drain: stopping poller before restart", "active_turns", active, "timeout", timeout)
	if d.pollCancel != nil {
		d.pollCancel()
	}
	start := time.Now()
	if d.bridge.WaitIdle(timeout) {
		slog.Info("drain: idle, safe to restart", "waited_ms", time.Since(start).Milliseconds())
	}
}

// cutOffNoticeWait bounds the wait for cut-off turns to post their notice.
const cutOffNoticeWait = 5 * time.Second

// Shutdown gracefully stops all components.
func (d *Daemon) Shutdown() {
	slog.Info("daemon shutting down")
	d.waits.stop()
	if d.rpcServer != nil {
		d.rpcServer.Stop()
	}
	if d.pmMgr != nil {
		d.pmMgr.StopAll()
	}
	if d.tunnelMgr != nil {
		d.tunnelMgr.StopAll()
	}
	if d.apps != nil {
		// Unreported events stay as rows for the next start.
		d.apps.Shutdown()
	}
	if d.browser != nil {
		// Leaves open handoffs and their tailnet paths in place; the next
		// daemon's Recover re-serves them at the same link.
		d.browser.Shutdown()
	}
	d.proc.KillAll()
	// Turns cut off just now still have to say so in their chat.
	if !d.bridge.WaitReleased(cutOffNoticeWait) {
		slog.Warn("shutdown: some turns were still open")
	}
	d.store.Close()
	if d.memory != nil {
		d.memory.Close()
	}
	config.CloseSecretStore()
	removePID(d.cfg.Daemon.PIDFile)
	slog.Info("daemon stopped")
}

func (d *Daemon) restoreSessions() {
	sessions, err := d.store.ListActiveSessions()
	if err != nil {
		slog.Warn("failed to restore sessions", "error", err)
		return
	}
	for _, sess := range sessions {
		procSess := &process.Session{
			ID:                fmt.Sprintf("%d", sess.ID),
			ChatID:            sess.ChatID,
			MessageThreadID:   sess.MessageThreadID,
			ProviderSessionID: sess.ProviderSessionID,
			Status:            process.StatusActive,
			HasHistory:        true,
			CreatedAt:         sess.CreatedAt,
			UpdatedAt:         sess.UpdatedAt,
		}
		d.proc.Register(procSess)
	}
	if len(sessions) > 0 {
		slog.Info("restored sessions from store", "count", len(sessions))
	}
}

func (d *Daemon) cleanupLoop(ctx context.Context) {
	sessionTicker := time.NewTicker(10 * time.Minute)
	defer sessionTicker.Stop()
	dbTicker := time.NewTicker(6 * time.Hour)
	defer dbTicker.Stop()
	// Eager rotation + cache pre-warm (V2-H33): pay the rotation/cache bill in
	// the background on idle sessions so the owner's next message never does.
	prewarmTicker := time.NewTicker(10 * time.Minute)
	defer prewarmTicker.Stop()
	// Post-boot warm: a restart killed every persistent proc; re-warm the
	// actively-used sessions now instead of taxing the next family message.
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Second):
			d.bridge.WarmActiveSessionsAfterBoot(ctx)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-prewarmTicker.C:
			d.bridge.PrewarmDueSessions(ctx, 10*time.Minute)
		case <-sessionTicker.C:
			if err := d.bridge.CleanupStaleSessions(1 * time.Hour); err != nil {
				slog.Warn("stale session cleanup failed", "error", err)
			}
			// Dead-man's-switch (V3-T1): WARN when a schedule's last SUCCESSFUL
			// run is older than interval x 2. Rides the existing maintenance
			// ticker rather than adding a goroutine.
			if d.scheduler != nil && d.store != nil {
				if checks, err := scheduler.NewStoreAdapter(d.store).SilenceChecks(); err != nil {
					slog.Warn("dead-man's-switch: failed to load schedules", "error", err)
				} else if n := scheduler.LogSilentSchedules(checks, time.Now().UTC()); n > 0 {
					slog.Warn("dead-man's-switch: silent schedules detected", "count", n)
				}
			}
		case <-dbTicker.C:
			// V2-H25: retention is config-driven (default 365d, negative =
			// never) — the old hardcoded 7-day prune destroyed family history.
			if retention, ok := d.cfg.Store.MessageRetention(); ok {
				if n, err := d.store.CleanupOldMessages(retention); err != nil {
					slog.Warn("message cleanup failed", "error", err)
				} else if n > 0 {
					slog.Info("cleaned up old messages", "deleted", n, "retention", retention)
				}
			}
			if n, err := d.store.CleanupCompletedTasks(3 * 24 * time.Hour); err != nil {
				slog.Warn("task cleanup failed", "error", err)
			} else if n > 0 {
				slog.Info("cleaned up completed tasks", "deleted", n)
			}
			if n, err := d.store.CleanupDisabledSchedules(); err != nil {
				slog.Warn("schedule cleanup failed", "error", err)
			} else if n > 0 {
				slog.Info("cleaned up disabled one-shot schedules", "deleted", n)
			}
		}
	}
}

// checkExistingDaemon errors out when the PID file points to a live process
// that looks like another shell daemon. Idempotent — a stale pidfile (no
// such pid) or a pid pointing to an unrelated process is treated as OK
// (we just overwrite). Cycle 75 — adds safety against duplicate startup.
func checkExistingDaemon(pidFile string) error {
	if pidFile == "" {
		return nil
	}
	pid, err := ReadPID(pidFile)
	if err != nil {
		return nil // no pidfile or unreadable → fine to start
	}
	// FindProcess always succeeds on Unix; use Signal(0) for liveness check.
	proc, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		// process is gone (stale pidfile) → OK to start
		return nil
	}
	// pid is alive. Is it actually a shell daemon? Check /proc-equivalent via ps.
	out, _ := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	cmd := strings.TrimSpace(string(out))
	if !strings.Contains(cmd, "shell daemon") {
		// pid is alive but unrelated (pid recycled). Safe to overwrite.
		return nil
	}
	return fmt.Errorf("shell daemon already running (pid %d, command %q); stop it first with `shell stop` or `kill %d`",
		pid, cmd, pid)
}

// writePID writes the current process ID to the given path.
func writePID(path string) error {
	if path == "" {
		return nil
	}
	return os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0644)
}

// removePID removes the PID file at the given path.
func removePID(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("failed to remove PID file", "path", path, "error", err)
	}
}

// ReadPID reads a PID from the given file path.
func ReadPID(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

// containsStr checks if a string slice contains a given value.
func containsStr(ss []string, v string) bool {
	for _, s := range ss {
		if s == v {
			return true
		}
	}
	return false
}

// telegramTransport implements bridge.Transport for Telegram.
type telegramTransport struct {
	bot outbound
}

func (t *telegramTransport) Notify(chatID, threadID int64, msg string) {
	t.bot.SendText(chatID, threadID, msg)
}

func (t *telegramTransport) SendPhoto(chatID, threadID int64, data []byte, caption string) {
	t.bot.SendPhoto(chatID, threadID, data, caption)
}

func (t *telegramTransport) SendVideo(chatID, threadID int64, data []byte, caption string) {
	t.bot.SendVideo(chatID, threadID, data, caption)
}

func (t *telegramTransport) SendDocument(chatID, threadID int64, path, caption string) error {
	return t.bot.SendDocument(chatID, threadID, path, caption)
}

func (t *telegramTransport) SendMessageID(chatID, threadID int64, text string) (int, error) {
	return t.bot.SendMessageID(chatID, threadID, text)
}

func (t *telegramTransport) EditMessage(chatID int64, messageID int, text string) error {
	return t.bot.EditMessage(chatID, messageID, text)
}

func (t *telegramTransport) NotifyButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) error {
	return t.bot.SendTextButtons(chatID, threadID, text, buttons)
}

func (t *telegramTransport) SendMessageIDButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) (int, error) {
	return t.bot.SendMessageIDButtons(chatID, threadID, text, buttons)
}

func (t *telegramTransport) EditMessageButtons(chatID int64, messageID int, text string, buttons []bridge.LinkButton) error {
	return t.bot.EditMessageButtons(chatID, messageID, text, buttons)
}

func (t *telegramTransport) PinMessage(chatID int64, messageID int, silent bool) error {
	return t.bot.PinMessage(chatID, messageID, silent)
}

func (t *telegramTransport) UnpinMessage(chatID int64, messageID int) error {
	return t.bot.UnpinMessage(chatID, messageID)
}

// resolveAgentNS returns the first AgentNS found in config profiles, or "" for legacy mode.
func resolveAgentNS(cfg config.Config) string {
	for _, p := range cfg.Memory.Profiles {
		if p.AgentNS != "" {
			return p.AgentNS
		}
	}
	return ""
}

// generateAgentSettings creates a Claude settings map with agent-scoped hooks.
// It reads the global ~/.claude/settings.json, extracts hooks, and wraps each
// hook command with GHOST_NS and GHOST_DB env vars for the specific agent.
// Returns nil if the global settings cannot be read or have no hooks.
func generateAgentSettings(agentNS, dbPath string, ghostEnv map[string]string) map[string]any {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	globalSettingsPath := filepath.Join(homeDir, ".claude", "settings.json")
	data, err := os.ReadFile(globalSettingsPath)
	if err != nil {
		return nil
	}

	var globalSettings map[string]any
	if err := json.Unmarshal(data, &globalSettings); err != nil {
		return nil
	}

	hooksRaw, ok := globalSettings["hooks"]
	if !ok {
		return nil
	}
	hooks, ok := hooksRaw.(map[string]any)
	if !ok {
		return nil
	}

	// Build env prefix for hook commands.
	envPrefix := fmt.Sprintf("GHOST_NS=%s", agentNS)
	if dbPath != "" {
		envPrefix += fmt.Sprintf(" GHOST_DB=%s", dbPath)
	}
	for k, v := range ghostEnv {
		envPrefix += fmt.Sprintf(" %s=%s", k, v)
	}

	// Retrieval hooks (SessionStart, UserPromptSubmit) are redundant for shell
	// agents because the bridge already injects memory context via memory.InjectContext()
	// and memory.SystemPrompt(). Only keep Stop (learning extraction) and non-retrieval hooks.
	skipEvents := map[string]bool{
		"SessionStart":     true,
		"UserPromptSubmit": true,
	}

	// Walk the hooks structure and wrap each command with the env prefix.
	agentHooks := make(map[string]any, len(hooks))
	for eventName, eventRaw := range hooks {
		if skipEvents[eventName] {
			agentHooks[eventName] = []any{} // empty array disables the event
			continue
		}
		eventList, ok := eventRaw.([]any)
		if !ok {
			continue
		}
		var agentEventList []any
		for _, groupRaw := range eventList {
			group, ok := groupRaw.(map[string]any)
			if !ok {
				continue
			}
			hookListRaw, ok := group["hooks"]
			if !ok {
				continue
			}
			hookList, ok := hookListRaw.([]any)
			if !ok {
				continue
			}
			var agentHookList []any
			for _, hookRaw := range hookList {
				hook, ok := hookRaw.(map[string]any)
				if !ok {
					continue
				}
				cmd, ok := hook["command"].(string)
				if !ok {
					continue
				}
				// Only wrap ghost-related hooks.
				if !strings.Contains(cmd, "ghost") {
					agentHookList = append(agentHookList, hook)
					continue
				}
				agentHook := make(map[string]any, len(hook))
				for k, v := range hook {
					agentHook[k] = v
				}
				agentHook["command"] = envPrefix + " " + cmd
				agentHookList = append(agentHookList, agentHook)
			}
			agentEventList = append(agentEventList, map[string]any{
				"hooks": agentHookList,
			})
		}
		agentHooks[eventName] = agentEventList
	}

	settings := map[string]any{
		"hooks": agentHooks,
		// Structural tool enforcement: the claude.ai Notion CONNECTOR tools
		// are banned for agents — the local skills/notion scripts do the same
		// job in seconds vs 95-100s of connector round-trips. The pinned
		// behavioral rule kept losing to habit (agents ToolSearch-loaded the
		// connector 25+ times on 7/14, incl. a 100s lunch-memo turn); a
		// permissions deny makes the rule physical instead of aspirational.
		"permissions": map[string]any{
			"deny": []string{"mcp__claude_ai_Notion__*"},
		},
	}
	if sb := agentSandbox(globalSettings["sandbox"], homeDir); sb != nil {
		settings["sandbox"] = sb
	}
	return settings
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
