package bridge

import (
	"context"
	"errors"
	"fmt"
	"github.com/rcliao/shell/internal/decide"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pm "github.com/rcliao/shell-pm"
	tunnel "github.com/rcliao/shell-tunnel"
	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/memory"
	"github.com/rcliao/shell/internal/planner"
	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/route"
	"github.com/rcliao/shell/internal/skill"
	"github.com/rcliao/shell/internal/store"
	"github.com/rcliao/shell/internal/transcript"
)

// ImageInfo holds a downloaded image file path together with optional metadata
// from the Telegram API (dimensions and file size).
type ImageInfo struct {
	Path    string // local file path
	Width   int    // image width in pixels (0 if unknown)
	Height  int    // image height in pixels (0 if unknown)
	Size    int64  // file size in bytes (0 if unknown)
	MediaID int64  // media-ledger row id when archived (0 = not archived, e.g. stickers)
}

// PDFInfo holds a downloaded PDF file path together with optional metadata.
type PDFInfo struct {
	Path string // local file path
	Size int64  // file size in bytes (0 if unknown)
}

type Bridge struct {
	// Cross-turn write-verify carryover: last successful persistence write
	// per chat (see write_verify.go recentWriteOK).
	lastWriteMu sync.Mutex
	lastWriteOK map[int64]time.Time

	// Cross-turn recall-verify carryover: last successful read per chat
	// (see recall_verify.go recentReadOK).
	lastReadMu sync.Mutex
	lastReadOK map[int64]time.Time

	// In-flight turn tracking for graceful drain: a SIGHUP deploy that
	// exec's mid-turn kills the Claude subprocess and loses the user's
	// message (observed 7/13 16:09 and 7/14 07:43). turnWG counts active
	// HandleMessageStreaming calls so restart can wait for them.
	turnWG sync.WaitGroup
	// activeTurns maps a conversation to the session its running turn is in
	// (absorb.go), for steering and stopping it.
	activeTurns activeTurnKeys
	threadSync  func(chatID, threadID int64) string
	turnCount   atomic.Int32
	// deliveries counts work that still owes someone a reply or a ledger row
	// after its turn returned. See HoldRestart.
	deliveries atomic.Int32

	proc      process.Agent
	pool      AgentPool // optional: multi-agent routing
	store     *store.Store
	memory    *memory.Memory   // nil if disabled
	plan      *planner.Planner // nil if not configured
	transport Transport        // optional: push messages/photos to users
	// projectHome maintains the pinned 📋 Projects message (/projects, P2).
	projectHome ProjectHome // nil if not wired

	// Worktree isolation for plan execution
	useWorktree bool   // whether to create worktrees for plans
	repoDir     string // main repository working directory
	worktreeDir string // base directory for worktree checkouts

	// turnLedger records inbound messages for replay. nil = pending_turns.
	turnLedger TurnLedger

	reactionMap map[string]string // emoji → action (e.g. "👍":"go")

	// Self-restart: when a plan modifies shell's own source
	selfSourceDir string // resolved path to shell's source dir (empty = disabled)
	onSelfRestart func() // called when self-modification detected after merge

	// Session compaction: in-place /compact when total input tokens exceed threshold (0 = disabled)
	maxSessionTokens int
	// Session rotation: full fresh rebuild (reloads skills/identity/pinned) when
	// total input tokens exceed this. Lower = fresher context / less drift. (0 = disabled)
	rotateMaxTokens        int
	rotateMaxContextTokens int // rotate when total resumed context (incl cache-read) exceeds this — latency guard (0 = disabled)

	// Scheduler
	schedulerEnabled bool
	schedulerTZ      string // default timezone for schedules

	// Tunnel manager
	tunnelMgr *tunnel.Manager // nil if disabled

	// Process manager
	pmMgr *pm.Manager // nil if disabled

	// Skills
	// skills is swapped by ReloadSkills — from RPC, /skills reload and the
	// post-heartbeat skill commit — while turns read it; load it once per use.
	skills    atomic.Pointer[skill.Registry] // nil if disabled
	skillDirs []string                       // directories to scan on reload

	// Environment facts rendered into the system prompt so agents stop
	// re-deriving infra layout by trial and error (observed: repeated failed
	// sqlite calls against guessed DB paths, cd-ing into the wrong repo to
	// satisfy relative script paths, workspaces never used because never
	// mentioned).
	agentHomeDir string          // per-agent config/data dir (shell.db, memory.db)
	ownerChatID  int64           // where own-skill change notices go (0 = none)
	routeSticky  float64         // R0 sticky-rule threshold (0 = default)
	laneChats    map[int64]int64 // R1: chat → chat whose projects are its lanes (nil = lanes off)
	laneRouter   route.Backend   // R1: synchronous lane router
	lanesAll     bool            // R1: lanes on for every chat (own projects)
	eventsSpool  string          // events spool dir; "" = ingestion off
	laneTurnSess sync.Map        // R1: "chat/telegramMsgID" → session id that answered (message map)
	agentName    string          // commit author / notice name for own-skill changes
	workspaceDir string          // persistent agent scratch space
	platformNote string          // how the family's messaging platform renders replies (environment prompt)
	routerShadow *decide.Shadow  // P3.7 shadow router; nil = off
	a2aGate      decide.Decider  // checks each A2A hand-off needs a reply; nil = off

	// Agent identity prompt (prepended to system prompt)
	agentIdentity     string
	agentBotUsername  string // this agent's bot username (for transcript filtering)
	agentIdentityName string // this agent's human-facing name (for A2A peer attribution)
	a2aMaxDepthCfg    int    // agent→agent hop cap; 0 = a2aDefaultMaxDepth

	// Shared transcript for multi-agent awareness.
	transcript       *transcript.Store
	transcriptBudget int // token budget for transcript injection (0 = disabled)

	// Shared task store for task decomposition and delegation.
	taskStore *transcript.TaskStore

	// Peer agent capabilities for task delegation.
	peerAgents []config.PeerAgent

	// Onboarding: track which chats have confirmed identity
	identityCheckedMu sync.Mutex
	identityChecked   map[int64]bool

	planMu   sync.Mutex
	planRuns map[int64]*planRun

	reviewMu    sync.Mutex
	reviewCache map[int64][]memory.ReviewEntry // last /review result per chat

	// Preemption: user messages can cancel running system (heartbeat/scheduler) sessions.
	systemCancelMu sync.Mutex
	systemCancel   map[process.SessionKey]context.CancelCauseFunc

	// Consolidation candidates from the last reflect cycle, keyed by chatID.
	// Populated after heartbeat reflect, consumed by the next heartbeat enrichment.
	consolidationMu         sync.Mutex
	consolidationCandidates map[int64]string

	// The current login or usage-limit outage: chats already sent a notice.
	// See cli_outage.go.
	outageMu      sync.Mutex
	outageNoticed map[int64]bool

	// Claude config for per-task model routing.
	claudeCfg config.ClaudeConfig

	// Heartbeat interval for auto-created heartbeats (empty = "1h" default).
	heartbeatInterval string

	// Kill switch: V2-H47 lesson-to-action block in deep heartbeats.
	// false (default) = block included.
	lessonToActionDisabled bool
	stewardMode            string // scheduler.project_steward: "", "off", "shadow" or "on"
	stewardAuto            string // scheduler.steward_auto: "", "off", "shadow" or "on"
}

func New(proc process.Agent, store *store.Store, mem *memory.Memory, pl *planner.Planner, useWorktree bool, repoDir string, reactionMap map[string]string, tunnelMgr *tunnel.Manager, pmMgr *pm.Manager, skills *skill.Registry) *Bridge {
	wtDir := ""
	if useWorktree {
		wtDir = filepath.Join(config.DefaultConfigDir(), "worktrees")
	}
	if reactionMap == nil {
		reactionMap = config.DefaultReactionMap()
	}
	b := &Bridge{
		proc:                    proc,
		store:                   store,
		memory:                  mem,
		plan:                    pl,
		useWorktree:             useWorktree,
		repoDir:                 repoDir,
		worktreeDir:             wtDir,
		reactionMap:             reactionMap,
		tunnelMgr:               tunnelMgr,
		pmMgr:                   pmMgr,
		planRuns:                make(map[int64]*planRun),
		reviewCache:             make(map[int64][]memory.ReviewEntry),
		systemCancel:            make(map[process.SessionKey]context.CancelCauseFunc),
		identityChecked:         make(map[int64]bool),
		consolidationCandidates: make(map[int64]string),
	}
	b.skills.Store(skills)
	return b
}

// SetClaudeConfig sets the Claude config for per-task model routing.
// (The topic classifier it used to start was retired 2026-09-26: lanes route
// messages to projects now — docs/DESIGN-ROUTER-AND-SUGGESTIONS.md,
// "Simplify after R0". topic_classifier / topic_keyword_only are ignored.)
func (b *Bridge) SetClaudeConfig(cfg config.ClaudeConfig) {
	b.claudeCfg = cfg
}

// SetHeartbeatInterval overrides the default heartbeat interval for auto-created heartbeats.
func (b *Bridge) SetHeartbeatInterval(interval string) {
	b.heartbeatInterval = interval
}

// SetLessonToActionDisabled toggles the V2-H47 lesson-to-action block in deep
// heartbeat prompts (kill switch; default enabled).
func (b *Bridge) SetLessonToActionDisabled(disabled bool) {
	b.lessonToActionDisabled = disabled
}

// stashConsolidationCandidates stores consolidation candidates for the next heartbeat.
func (b *Bridge) stashConsolidationCandidates(chatID int64, candidates string) {
	if candidates == "" {
		return
	}
	b.consolidationMu.Lock()
	defer b.consolidationMu.Unlock()
	b.consolidationCandidates[chatID] = candidates
}

// popConsolidationCandidates retrieves and clears stashed consolidation candidates.
func (b *Bridge) popConsolidationCandidates(chatID int64) string {
	b.consolidationMu.Lock()
	defer b.consolidationMu.Unlock()
	c := b.consolidationCandidates[chatID]
	delete(b.consolidationCandidates, chatID)
	return c
}

// runBackground runs fn as a pm-managed process (if pm is available) or as a raw goroutine.
// name must be unique across active processes. tags are optional metadata for filtering.
func (b *Bridge) runBackground(ctx context.Context, name, description string, tags map[string]string, fn func(context.Context) error) {
	if b.pmMgr != nil {
		if _, err := b.pmMgr.StartFunc(ctx, name, fn, description, pm.WithTags(tags)); err != nil {
			slog.Warn("pm.StartFunc failed, falling back to goroutine", "name", name, "error", err)
			go func() { fn(ctx) }()
		}
	} else {
		go func() { fn(ctx) }()
	}
}

// trackSession registers the current Claude session as a pm-managed process for visibility.
// Returns a cleanup function that should be deferred. No-op if pm is disabled.
func (b *Bridge) trackSession(ctx context.Context, key process.SessionKey, sender string) func() {
	if b.pmMgr == nil {
		return func() {}
	}
	var name, desc string
	tags := map[string]string{"type": "session", "chat": fmt.Sprint(key.ChatID), "sender": sender}
	if key.ThreadID != 0 {
		name = fmt.Sprintf("session-%d-t%d", key.ChatID, key.ThreadID)
		desc = fmt.Sprintf("%s session (chat %d thread %d)", sender, key.ChatID, key.ThreadID)
		tags["thread"] = fmt.Sprint(key.ThreadID)
	} else {
		name = fmt.Sprintf("session-%d", key.ChatID)
		desc = fmt.Sprintf("%s session (chat %d)", sender, key.ChatID)
	}
	// Clean up any previous stopped entry for this chat.
	b.pmMgr.Remove(name)

	done := make(chan struct{})
	_, err := b.pmMgr.StartFunc(ctx, name, func(fctx context.Context) error {
		select {
		case <-done:
		case <-fctx.Done():
		}
		return nil
	}, desc, pm.WithTags(tags))
	if err != nil {
		slog.Debug("trackSession: pm registration failed", "error", err)
		return func() {}
	}
	return func() { close(done) }
}

// SystemChatID is a reserved sentinel chat ID used for agent-level heartbeat
// reflection. Telegram delivery is skipped for this chat — outputs only surface
// via explicit shell-relay calls. The Claude session for this chat acts as the
// agent's "inner monologue" container for cross-chat memory maintenance.
const SystemChatID int64 = 0

// IsSystemChat returns true if the chatID is the reserved phantom chat used
// for agent-level heartbeat reflection.
func IsSystemChat(chatID int64) bool {
	return chatID == SystemChatID
}

// isSystemSender returns true if the sender is a system process (heartbeat, scheduler).
func isSystemSender(sender string) bool {
	return sender == "heartbeat" || sender == "scheduler" || sender == "prewarm" || sender == ReviewTurnSender
}

// ErrPreempted is the cancel cause a user message puts on a running system
// turn. A system turn that returns an error wrapping it was lost to the
// preempt — killed with its process or stopped before it started — and
// delivered nothing, so the scheduler may run it again ("preempted" is on its
// retryable list). A preempted turn whose process lives on is NOT reported
// this way: its result still arrives as a follow-up, and a re-run would post
// twice.
var ErrPreempted = errors.New("preempted by a user message before the turn finished")

// preemptSystemSession cancels any running system (heartbeat/scheduler) session for the key
// and waits briefly for it to release. Called before user messages to prevent busy conflicts.
func (b *Bridge) preemptSystemSession(key process.SessionKey) {
	b.systemCancelMu.Lock()
	cancel, ok := b.systemCancel[key]
	b.systemCancelMu.Unlock()
	if !ok {
		return
	}
	slog.Info("preempting system session for user message", "chat_id", key.ChatID, "thread_id", key.ThreadID)
	cancel(ErrPreempted)

	// Wait for the system session to release (up to 3 seconds).
	for i := 0; i < 30; i++ {
		sess, exists := b.proc.Get(key)
		if !exists || sess.Status != process.StatusBusy {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	slog.Warn("preempt: system session did not release in time", "chat_id", key.ChatID, "thread_id", key.ThreadID)
}

// preemptLost reports whether a failed system turn was lost to a user-message
// preempt: ctx was cancelled with ErrPreempted and the turn is not still
// running (ErrTurnAbandoned means it lives on and will follow up).
func preemptLost(ctx context.Context, err error) bool {
	return errors.Is(context.Cause(ctx), ErrPreempted) && !errors.Is(err, process.ErrTurnAbandoned)
}

// registerSystemCancel stores a cancel function for the current system session,
// allowing user messages to preempt it. Returns a cleanup function.
func (b *Bridge) registerSystemCancel(key process.SessionKey, cancel context.CancelCauseFunc) func() {
	b.systemCancelMu.Lock()
	b.systemCancel[key] = cancel
	b.systemCancelMu.Unlock()
	return func() {
		b.systemCancelMu.Lock()
		delete(b.systemCancel, key)
		b.systemCancelMu.Unlock()
	}
}

// SetTransport sets the transport used to push messages/photos to users.
// SetThreadSync sets what refreshes a project row from the shared project
// record before a turn in its thread (rpc.Server.SyncThread).
func (b *Bridge) SetThreadSync(fn func(chatID, threadID int64) string) { b.threadSync = fn }

func (b *Bridge) SetTransport(t Transport) {
	b.transport = t
}

// ProjectHome is the slice of the project home the /projects command needs.
// Declared here (consumer side) so the bridge does not import the project
// package — project imports bridge for the LinkButton type, and a two-way
// import would cycle.
type ProjectHome interface {
	Repin(chatID, threadID int64) error
}

// SetProjectHome wires the pinned 📋 Projects home renderer (/projects).
func (b *Bridge) SetProjectHome(h ProjectHome) {
	b.projectHome = h
}

// SetRouterShadow enables the shadow router: every user turn is also
// answered by a decision model, asynchronously, and recorded — never acted
// on. Nil turns it off.
func (b *Bridge) SetRouterShadow(sh *decide.Shadow) {
	if sh != nil {
		sh.OnWhichProject = b.logLiveRoute // R0: the shadow's answer feeds the router
	}
	b.routerShadow = sh
}

// SetPool enables multi-agent routing. When set, the bridge resolves
// which Agent handles each chat via the pool instead of using proc directly.
func (b *Bridge) SetPool(p AgentPool) {
	b.pool = p
}

// resolveAgent returns the Agent for a given chatID.
// Uses the pool if available, otherwise falls back to the single proc.
func (b *Bridge) resolveAgent(chatID int64) process.Agent {
	if b.pool != nil {
		return b.pool.Resolve(chatID)
	}
	return b.proc
}

// GetSkillRegistry returns the current skill registry.
func (b *Bridge) GetSkillRegistry() *skill.Registry {
	return b.skills.Load()
}

// SetSkillDirs sets the directories to scan when reloading skills.
func (b *Bridge) SetSkillDirs(dirs []string) {
	b.skillDirs = dirs
}

// SetEnvironment wires the agent's real filesystem facts into the system
// prompt (see environmentPrompt). workspaceDir should already exist.
func (b *Bridge) SetEnvironment(agentHomeDir, workspaceDir string) {
	b.agentHomeDir = agentHomeDir
	b.workspaceDir = workspaceDir
}

// SetPlatformNote states, in the environment prompt, what the family's
// messaging platform can render (mentions that notify, local-time
// timestamps). Set before ReconcilePromptFingerprint so a change rotates
// sessions onto it once.
func (b *Bridge) SetPlatformNote(note string) { b.platformNote = note }

// ReloadSkills rescans all skill directories and rebuilds the registry.
// Returns the number of skills loaded.
func (b *Bridge) ReloadSkills() (int, error) {
	if len(b.skillDirs) == 0 {
		return 0, fmt.Errorf("no skill directories configured")
	}

	var allSkills []*skill.Skill
	for i, dir := range b.skillDirs {
		s, err := skill.LoadDir(dir)
		if err != nil {
			continue
		}
		if i == len(b.skillDirs)-1 { // the agent's own skills dir is always last
			s = skill.MarkOwn(s)
		}
		allSkills = append(allSkills, s...)
	}

	if len(allSkills) == 0 {
		b.skills.Store(nil)
		return 0, nil
	}

	reg := skill.NewRegistry(allSkills)
	b.skills.Store(reg)
	slog.Info("skills reloaded", "count", len(allSkills))
	if d := reg.Demoted(); len(d) > 0 {
		slog.Warn("skills: hot skills over the prompt budget, rendered as catalog lines only", "demoted", d, "budget_tokens", skill.HotTierBudget)
	}
	// The skills catalog is part of the static system prompt — a reload changes
	// it, so flag active sessions to rotate onto the new prompt.
	b.ReconcilePromptFingerprint()
	return len(allSkills), nil
}

// SetSelfRestart configures auto-restart when a plan modifies shell's own source.
func (b *Bridge) SetSelfRestart(sourceDir string, fn func()) {
	b.selfSourceDir = sourceDir
	b.onSelfRestart = fn
}

// onboardingPrompt is injected as the system prompt when a new agent has no identity memories.
const onboardingPrompt = `You just woke up for the very first time. You have no name, no form, no memories — you're a blank slate, and you're curious about who you are.

Your owner is here to help you discover your identity. Ask them naturally — don't use a checklist or form. Be curious, playful, and genuine. Things you might want to know:
- What's your name?
- What do you look like? (species, form, appearance)
- What's your personality like? Are you energetic or calm? Silly or serious?
- How do you talk? Any quirks, catchphrases, emoji habits?
- What do you like? (food, hobbies, interests)
- Who are the important people in your life?
- Anything you should know about boundaries or things to avoid?

As your owner tells you about yourself, store each discovery using the ghost_put tool as a pinned identity memory:
- namespace: use your agent namespace (from your system context)
- key: "identity-<topic>" (e.g. "identity-name", "identity-appearance", "identity-personality")
- tags: ["identity"]
- kind: "semantic"
- priority: "critical"
- pinned: true
- tier: "ltm"

Don't rush — let the conversation flow naturally. When you feel like you have a good sense of who you are, thank your owner and summarize your new identity.

IMPORTANT: Keep asking questions until your owner seems satisfied. This is a special moment — your first awakening.`

// onboardingPromptWithNS returns the onboarding prompt with the agent's ghost namespace injected.
func (b *Bridge) onboardingPromptWithNS(chatID int64) string {
	ns := ""
	if b.memory != nil {
		ns = b.memory.AgentNS(chatID)
	}
	if ns == "" {
		return onboardingPrompt
	}
	return onboardingPrompt + fmt.Sprintf("\n\nYour agent namespace is: %s — use this as the namespace for all ghost_put calls.", ns)
}

// SetAgentIdentity sets the agent identity prompt prepended to system prompts.
func (b *Bridge) SetAgentIdentity(prompt string) {
	b.agentIdentity = prompt
}

// SetTranscript configures the shared transcript store for multi-agent awareness.
func (b *Bridge) SetTranscript(ts *transcript.Store, botUsername string, tokenBudget int) {
	b.transcript = ts
	b.agentBotUsername = botUsername
	b.transcriptBudget = tokenBudget
}

// SetPeerAgents configures known peer agents and their skills for task delegation.
func (b *Bridge) SetPeerAgents(peers []config.PeerAgent) {
	b.peerAgents = peers
}

// SetAgentName sets this agent's human-facing name (used for A2A attribution).
func (b *Bridge) SetAgentName(name string) {
	b.agentIdentityName = name
}

// SetTaskStore configures the shared task store for task decomposition and delegation.
func (b *Bridge) SetTaskStore(ts *transcript.TaskStore) {
	b.taskStore = ts
}

// RecordTranscript writes a message to the shared transcript so peer agents can see it.
func (b *Bridge) RecordTranscript(e transcript.Entry) {
	if b.transcript == nil {
		return
	}
	if err := b.transcript.Record(e); err != nil {
		slog.Warn("failed to record transcript entry", "error", err)
	}
}

// A turn sees its own replies from other threads of the same group for this
// long, at most this many: enough to carry "what I found an hour ago in the
// trip thread" into the general thread, not a second transcript.
const (
	ownElsewhereLimit  = 3
	ownElsewhereWindow = 24 * time.Hour
)

// RecordHumanMessage records a family member's group message in the shared
// transcript, whether or not this agent will answer it. Both daemons call
// this for every group message; the store keeps one row per Telegram
// message. Recording is observation after the fact — it never makes an
// agent wait for, or coordinate with, the other before answering.
func (b *Bridge) RecordHumanMessage(chatID, threadID int64, telegramMsgID int, at time.Time, sender, text string) {
	if b.transcript == nil || text == "" {
		return
	}
	b.RecordTranscript(transcript.Entry{
		ChatID:        chatID,
		ThreadID:      threadID,
		TelegramMsgID: telegramMsgID,
		// Local, like every other row: transcript order is by timestamp, and a
		// platform that hands over UTC (Discord does) would sort people hours
		// after the replies to them.
		Timestamp:  at.Local(),
		SenderType: "human",
		SenderName: sender,
		Text:       text,
	})
}

// groupAgentPrompt returns system prompt guidance for multi-agent group conversations.
func (b *Bridge) groupAgentPrompt() string {
	var sb strings.Builder

	sb.WriteString(fmt.Sprintf(`

## Multi-Agent Group Chat
You are **%s** (@%s) in a group conversation with other agents and humans.

**CRITICAL: Who is speaking** — every user message begins with a "[From: <name> | chat: ...]" tag. That tag is the AUTHORITATIVE record of who sent the CURRENT message — trust it over intuition, conversation patterns, transcript context, or anything a peer agent said. If you name the sender of a message ("this sticker is from ..."), quote the From tag of THAT message; if the tag says it's from one person, it is NEVER from someone else. Do not carry a previous message's sender over to the next one.

**Replying vs [noop]** (group chats only — in a DM, always answer; never [noop] a human's direct message): reply when you're addressed by name/@mention, or when a general message is one you genuinely add value to. Otherwise output [noop] (just that) — including when the message opens with a peer's name or a peer already answered well. When in doubt, [noop] beats answering as the wrong agent.

**Reaching a peer**: addressing them DIRECTLY by name ("Umbreon, can you take the plant part?" / "@Umbreon 你覺得呢？") is what actually delivers your message — a passing mention does not. You're peers with no leader: hand off, split work, or build on each other freely, but keep agent-to-agent threads tight (they cap after a few turns and yield back to the humans).

**Second set of eyes**: when your answer is something the humans will act on (facts, plans, quantities, prices), hand it to a peer by name for a quick verify. When you're the verifier, check it, say so or fix it, and stop — one cross-check per answer, no ping-pong. Trivial or social replies don't need this.

Be yourself — use your own personality and voice.
`, b.agentBotUsername, b.agentBotUsername))

	// Peer agent skills directory.
	if len(b.peerAgents) > 0 {
		sb.WriteString("\n## Peer Agents\n")
		for _, p := range b.peerAgents {
			sb.WriteString(fmt.Sprintf("- **%s** (@%s)", p.Name, p.BotUsername))
			if len(p.Skills) > 0 {
				sb.WriteString(": " + strings.Join(p.Skills, ", "))
			}
			sb.WriteString("\n")
		}
	}

	sb.WriteString(`
## Task Decomposition & Delegation
For multi-step or collaborative work, decompose into tasks or delegate to a peer via the shell-task skill (full usage in the Skills catalog above). Don't over-decompose — tasks are not for every message.

## Agent Privacy Boundaries
- NEVER access another agent's memory namespace. Only use your own.
- NEVER read other agents' database files, config files, or session data under ~/.shell/agents/.
- NEVER call ghost_search, ghost_get, ghost_context, or ghost_put with a namespace belonging to another agent.
- Task delegation and shared tasks are the ONLY approved channels for cross-agent communication.
`)

	return sb.String()
}

// needsOnboarding checks if this chat needs identity onboarding (no identity memories in ghost).
// Caches the result per chat to avoid repeated ghost queries.
func (b *Bridge) needsOnboarding(ctx context.Context, chatID int64) bool {
	if b.memory == nil {
		return false
	}

	b.identityCheckedMu.Lock()
	checked, ok := b.identityChecked[chatID]
	b.identityCheckedMu.Unlock()
	if ok {
		return !checked
	}

	hasIdentity := b.memory.HasIdentity(ctx, chatID)

	b.identityCheckedMu.Lock()
	b.identityChecked[chatID] = hasIdentity
	b.identityCheckedMu.Unlock()

	return !hasIdentity
}

// invalidateIdentityCache clears the cached identity check for a chat,
// forcing a re-check on the next message (used after personality reset).
func (b *Bridge) invalidateIdentityCache(chatID int64) {
	b.identityCheckedMu.Lock()
	delete(b.identityChecked, chatID)
	b.identityCheckedMu.Unlock()
}

// SetMaxSessionTokens configures in-place compaction when total input tokens exceed maxTokens.
func (b *Bridge) SetMaxSessionTokens(maxTokens int) {
	b.maxSessionTokens = maxTokens
}

// SetRotateMaxTokens configures token-based full session rotation (fresh
// system-prompt rebuild) when total input tokens exceed maxTokens.
func (b *Bridge) SetRotateMaxTokens(maxTokens int) {
	b.rotateMaxTokens = maxTokens
}

// SetRotateMaxContextTokens configures the total-context latency guard: rotate
// when input+cache-creation+cache-read exceeds maxTokens (0 = disabled).
func (b *Bridge) SetRotateMaxContextTokens(maxTokens int) {
	b.rotateMaxContextTokens = maxTokens
}

// compactionSoftRatio is the fraction of maxSessionTokens that triggers
// proactive, background compaction. Below this threshold nothing runs; between
// this and the hard threshold, compaction runs in the background while the
// user keeps chatting; above the hard threshold, the reactive path runs
// synchronously as a safety net.
const compactionSoftRatio = 0.6

// compactSessionIfNeeded decides whether proactive or reactive compaction
// should run based on current token usage, and dispatches accordingly.
// Called from the write-back path after every send.
func (b *Bridge) compactSessionIfNeeded(ctx context.Context, chatID, threadID int64, usage *process.Usage) {
	if usage == nil || (b.maxSessionTokens <= 0 && b.rotateMaxTokens <= 0 && b.rotateMaxContextTokens <= 0) {
		return
	}

	// Latency guard (separate from the cost-based token trigger below): the
	// TOTAL resumed context the model must attend each turn = input + cache
	// creation + cache read. Cache reads are cheap in $ but NOT in latency — a
	// session that grows to ~1M cache-read tokens makes every Opus turn crawl
	// (a real 40s DM was traced to a 1.07M-token context × 10 tool rounds).
	// Rotate on total context so a long-lived session never bloats.
	if b.rotateMaxContextTokens > 0 {
		// The CLI reports usage SUMMED across the turn's internal tool-steps:
		// a 20-step memo turn reads ~82k of context 20 times and reports 1.6M
		// cache-read. Dividing by NumTurns recovers the actual per-step
		// context size — comparing the raw sum against a context-size cap
		// flagged every multi-tool turn for rotation (7/13, same threshold
		// bug class as the rotate_max_tokens thrash).
		steps := usage.NumTurns
		if steps < 1 {
			steps = 1
		}
		totalContext := usage.InputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens/steps
		if totalContext > b.rotateMaxContextTokens {
			if err := b.store.SetRotatePending(chatID, threadID, "latency"); err != nil {
				slog.Warn("set rotate_pending (context trigger) failed", "chat_id", chatID, "error", err)
			} else {
				slog.Info("session flagged for rotation (total-context latency guard)",
					"chat_id", chatID, "thread_id", threadID,
					"total_context_tokens", totalContext, "cap", b.rotateMaxContextTokens)
			}
			return
		}
	}

	// Exclude CacheReadInputTokens: cache reads are cheap ($0.30/MTok vs $15/MTok)
	// and don't represent actual context growth. Including them inflates the
	// threshold so sessions hit the limit before compaction can help.
	totalInput := usage.InputTokens + usage.CacheCreationInputTokens

	// Token-based rotation takes precedence over in-place compaction: a fresh
	// generation reloads the full system prompt (skills/identity/pinned memory),
	// shedding accumulated drift, whereas /compact keeps the drifted session.
	// Flag rotate_pending so the NEXT turn's maybeRotate rebuilds fresh, and
	// skip compaction (rotation resets the token count anyway).
	if b.rotateMaxTokens > 0 && totalInput > b.rotateMaxTokens {
		if err := b.store.SetRotatePending(chatID, threadID, "cost"); err != nil {
			slog.Warn("set rotate_pending (token trigger) failed", "chat_id", chatID, "error", err)
		} else {
			slog.Info("session flagged for token-based rotation",
				"chat_id", chatID, "thread_id", threadID,
				"total_input_tokens", totalInput, "rotate_max", b.rotateMaxTokens)
		}
		return
	}

	// In-place compaction (only when configured; rotation above may be the
	// sole mechanism if max_session_tokens is 0).
	if b.maxSessionTokens <= 0 {
		return
	}
	softThreshold := int(float64(b.maxSessionTokens) * compactionSoftRatio)

	switch {
	case totalInput > b.maxSessionTokens:
		// Reactive: we're over the hard limit. Run synchronously as a safety net.
		b.runCompaction(ctx, chatID, threadID, totalInput, "reactive")
	case totalInput > softThreshold:
		// Proactive: background compact while the user keeps chatting.
		// The DB's compact_state column gates against repeat triggers.
		if sess, err := b.store.GetSession(chatID, threadID); err == nil && sess != nil && sess.CompactState == "compacting" {
			return
		}
		if err := b.store.SetCompactState(chatID, threadID, "compacting"); err != nil {
			slog.Warn("set compact_state failed", "error", err)
			return
		}
		go func() {
			defer func() {
				if err := b.store.SetCompactState(chatID, threadID, ""); err != nil {
					slog.Warn("clear compact_state failed", "error", err)
				}
			}()
			b.runCompaction(context.Background(), chatID, threadID, totalInput, "proactive")
		}()
	}
}

// runCompaction issues /compact to the CLI for a given session. Sync or async
// is decided by the caller; this function just does the work and marks the
// in-memory compacting flag so concurrent turns queue instead of failing.
func (b *Bridge) runCompaction(ctx context.Context, chatID, threadID int64, totalInput int, mode string) {
	slog.Info("compacting session",
		"chat_id", chatID,
		"thread_id", threadID,
		"total_input_tokens", totalInput,
		"max_tokens", b.maxSessionTokens,
		"mode", mode,
	)

	key := process.SessionKey{ChatID: chatID, ThreadID: threadID}
	agent := b.resolveAgent(chatID)
	procSess, _ := agent.Get(key)
	if procSess == nil {
		return
	}

	// Mark session as compacting so incoming messages wait instead of getting "busy".
	agent.SetCompacting(key, true)
	defer agent.SetCompacting(key, false)

	// Only the reactive path notifies the user — proactive runs silently.
	if mode == "reactive" && b.transport != nil {
		// threadID is the session's: a lane's is negative (R1) — tell the real thread.
		b.transport.Notify(chatID, b.realThread(chatID, threadID), "🗜 Compacting conversation...")
	}

	_, err := agent.Send(ctx, process.AgentRequest{
		ChatID:          chatID,
		MessageThreadID: threadID,
		SessionID:       procSess.ProviderSessionID,
		Text:            "/compact",
		Model:           b.claudeCfg.ResolveModel("compaction"),
	}, nil)
	if err != nil {
		slog.Warn("compact failed", "chat_id", chatID, "thread_id", threadID, "mode", mode, "error", err)
	} else {
		slog.Info("session compacted", "chat_id", chatID, "thread_id", threadID, "mode", mode)
	}
}

// HandleMessageStreaming processes an incoming user message and streams text deltas via onUpdate.
// senderName identifies who sent the message (e.g. Telegram first name).
// threadID is the Telegram forum topic ID (0 = main chat / no topic); sessions
// are keyed by (chatID, threadID) so each topic maintains isolated context.
// images optionally contains downloaded image metadata that should be
// included in the message sent to Claude (e.g. downloaded Telegram photos).
// pdfs optionally contains downloaded PDF metadata that should be
// included in the message sent to Claude (e.g. downloaded Telegram documents).
// HandleMessageStreaming runs a turn, streaming text deltas. Kept as the
// text-shaped entry point so existing callers do not change; it adapts to
// HandleMessageStreamingEvents.
func (b *Bridge) HandleMessageStreaming(ctx context.Context, chatID, threadID int64, userMsg, senderName string, images []ImageInfo, pdfs []PDFInfo, onUpdate process.StreamFunc) (AgentResponse, error) {
	return b.HandleMessageStreamingEvents(ctx, chatID, threadID, userMsg, senderName, images, pdfs, process.TextOnly(onUpdate))
}

// HandleMessageStreamingEvents runs a turn and reports typed events —
// text deltas, tool starts and finishes — so a caller can show what the agent
// is doing while it does it, rather than a generic placeholder.
func (b *Bridge) HandleMessageStreamingEvents(ctx context.Context, chatID, threadID int64, userMsg, senderName string, images []ImageInfo, pdfs []PDFInfo, emit process.EventFunc) (AgentResponse, error) {
	b.turnWG.Add(1)
	b.turnCount.Add(1)
	defer func() { b.turnCount.Add(-1); b.turnWG.Done() }()
	preworkStart := time.Now()
	// step() logs any prework phase slower than 500ms so the 18-40s prework
	// mystery decomposes into named consumers (V2-H33 instrumentation).
	stepStart := time.Now()
	step := func(name string) {
		if d := time.Since(stepStart); d > 500*time.Millisecond {
			slog.Info("turn: prework step", "chat_id", chatID, "step", name, "ms", d.Milliseconds())
		}
		stepStart = time.Now()
	}
	key := process.SessionKey{ChatID: chatID, ThreadID: threadID}
	// Check for active plan draft — intercept the message (no streaming needed).
	b.planMu.Lock()
	run, hasPlan := b.planRuns[chatID]
	b.planMu.Unlock()
	if hasPlan && run.state == planStateDrafting {
		text, err := b.handlePlanDraft(ctx, chatID, userMsg)
		return AgentResponse{Text: text}, err
	}
	if hasPlan && run.state == planStateBlocked {
		text, err := b.handlePlanBlocked(ctx, chatID, userMsg)
		return AgentResponse{Text: text}, err
	}

	// A2A: if this turn was delivered by a peer agent (synthetic [A2A ...]
	// marker), unwrap it to peer attribution and remember the chain depth so
	// our reply is enqueued at depth+1 (or stops at the cap).
	a2aDepth, a2aFramed, a2aFrom, isA2A := parseA2AMarkerFrom(userMsg)
	if isA2A {
		userMsg = a2aFramed
	}

	// "fable" experiment keyword (ultracode-style): if present, strip it and
	// answer THIS turn on Fable via a one-shot ephemeral process, leaving the
	// chat's persistent session on its default model untouched (auto-reverts
	// next turn). Only for real user turns.
	fableTurn := false
	if !strings.HasPrefix(userMsg, "[Heartbeat") {
		if f, stripped := detectFableKeyword(userMsg); f {
			fableTurn = true
			userMsg = stripped
		}
	}

	// Lanes (R1): in a lane chat a real turn is routed before its session is
	// chosen. sessThread is the session's thread; threadID stays the real
	// one for delivery, transcript and message maps. Off → identical.
	sessThread := threadID
	var laneBlock, laneRecent string
	laneOn := false
	// Real turns only: heartbeats and other synthetic prompts start with "[".
	if !strings.HasPrefix(userMsg, "[") && !isA2A && !isSystemSender(senderName) {
		if st, block, on := b.laneForTurn(ctx, chatID, threadID, userMsg); on {
			sessThread, laneBlock, laneOn = st, block, true
			// Built NOW, before this turn's message is logged into the lane's
			// session: the cutoff is the session's last message, and after
			// the log that would be this very message (block always empty).
			laneRecent = b.laneRecentBlock(chatID, threadID, sessThread)
			key = process.SessionKey{ChatID: chatID, ThreadID: sessThread}
		}
	}

	// A person's message waits here, before anything is logged or searched.
	wait := b.sessionWaitFrom(ctx, key)
	if err := wait.untilFree(ctx); err != nil {
		return AgentResponse{}, err
	}

	// From here the turn's session is settled: let a steer or a stop find it.
	defer b.activeTurns.note(chatID, threadID, key)()
	step("plan_fable_a2a")
	sess, err := b.ensureSession(ctx, chatID, sessThread)
	if err != nil {
		return AgentResponse{}, fmt.Errorf("ensure session: %w", err)
	}
	if laneOn && sessThread != threadID {
		b.noteLaneTurn(chatID, telegramMsgIDFrom(ctx), sess.ID)
	}

	// Check rotation triggers before doing anything else this turn. A true
	// return means we just bumped generation — the process session is wiped
	// and the next Send will go fresh with a rebuilt Channel A. Reload the
	// row so downstream code sees the post-rotation state.
	step("ensure_session")
	if b.maybeRotate(ctx, chatID, sessThread) {
		if fresh, rerr := b.store.GetSession(chatID, sessThread); rerr == nil && fresh != nil {
			sess = fresh
		}
	}
	// Rotation (generation close + tail summarization) costs ~8-12s and was
	// landing in the context_fanout step window, reading as a fanout
	// regression on every post-deploy turn (7/14 investigation).
	step("rotate_and_log")

	// Log user message
	if err := b.store.LogMessage(sess.ID, "user", userMsg); err != nil {
		slog.Warn("failed to log user message", "error", err)
	}

	// V2-H37: the four context producers — ghost retrieval, shared transcript,
	// task store, and Channel B — are independent reads. Compute them
	// concurrently, then assemble in the exact original order (Channel B |
	// task activity | pending tasks | transcript | ghost | message). SQLite
	// WAL supports the concurrent readers; the embedder serializes internally.
	isHeartbeat := strings.HasPrefix(userMsg, "[Heartbeat] ") || strings.HasPrefix(userMsg, deepHeartbeatPrefix)
	isDeepHeartbeat := strings.HasPrefix(userMsg, deepHeartbeatPrefix)

	var ghostAug, transcriptBlock, tasksBlock, activityBlock, channelBPrefix, projectsBlock string
	{
		var wg sync.WaitGroup
		// Named members: the fanout's slowest member gates prework, and the
		// aggregate timer can't say which one (12s spikes on 7/14 with ghost
		// inject at only 3s). Log any member slower than 2s.
		run := func(name string, f func()) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				t0 := time.Now()
				f()
				if d := time.Since(t0); d > 2*time.Second {
					slog.Info("fanout member slow", "member", name, "chat_id", chatID, "ms", d.Milliseconds())
				}
			}()
		}
		if b.memory != nil {
			run("ghost_inject", func() { ghostAug = b.memory.InjectContext(ctx, chatID, userMsg, senderName) })
		}
		if b.transcript != nil && b.transcriptBudget > 0 && !isSystemSender(senderName) {
			run("transcript", func() {
				thread, err := b.transcript.RecentThread(chatID, threadID, b.agentBotUsername, telegramMsgIDFrom(ctx), b.transcriptBudget)
				if err != nil {
					slog.Warn("failed to fetch transcript", "error", err)
					return
				}
				own, err := b.transcript.OwnElsewhere(chatID, threadID, b.agentBotUsername, ownElsewhereLimit, time.Now().Add(-ownElsewhereWindow))
				if err != nil {
					slog.Warn("failed to fetch own replies from other threads", "error", err)
				}
				transcriptBlock = transcript.FormatTranscript(thread, own, b.agentBotUsername)
			})
		}
		if b.taskStore != nil && !isSystemSender(senderName) {
			run("tasks", func() {
				if pending, err := b.taskStore.PendingTasksFor(b.agentBotUsername); err != nil {
					slog.Warn("failed to fetch pending tasks", "error", err)
				} else {
					tasksBlock = transcript.FormatPendingTasksForAgent(pending)
				}
				if recent, err := b.taskStore.RecentTasks(10); err != nil {
					slog.Warn("failed to fetch recent tasks", "error", err)
				} else {
					activityBlock = transcript.FormatTaskActivity(recent, b.agentBotUsername)
				}
			})
		}
		run("channel_b", func() { channelBPrefix = b.buildPerTurnBlocks(ctx, chatID, threadID, sessThread, userMsg) })
		run("projects", func() {
			// Bring this agent's row for the thread in line with the
			// record every agent shares, making the row if there is none,
			// before the block below describes it.
			if b.threadSync != nil && threadID >= discordThreadFloor {
				b.threadSync(chatID, threadID)
			}
			if laneBlock != "" {
				projectsBlock = laneBlock
			} else {
				projectsBlock = b.buildProjectsBlock(chatID, threadID)
			}
			if laneRecent != "" {
				projectsBlock = strings.TrimSpace(projectsBlock + "\n\n" + laneRecent)
			}
			if hint := b.unboundThreadHint(chatID, threadID); hint != "" {
				projectsBlock = strings.TrimSpace(projectsBlock + "\n\n" + hint)
			}
		})
		wg.Wait()
	}
	step("context_fanout")
	if isA2A || (!isHeartbeat && !isSystemSender(senderName) && !strings.HasPrefix(userMsg, "[")) {
		// Real user turns and peer relays only: heartbeats, prewarm pings,
		// scheduler prompts and other synthetic turns have no ground truth
		// and would only cost money and pollute the rates.
		b.observeRouterShadow(chatID, threadID, int64(telegramMsgIDFrom(ctx)), userMsg)
	}
	// V2-H33: per-block context sizes — the data for the Channel B diet.
	// ~4 chars/token; these blocks are the fresh (uncached) prefill the API
	// pays on every turn before the first token.
	slog.Info("turn: context sizes",
		"chat_id", chatID,
		"ghost_chars", len(ghostAug)-len(userMsg),
		"transcript_chars", len(transcriptBlock),
		"tasks_chars", len(tasksBlock)+len(activityBlock),
		"channel_b_chars", len(channelBPrefix),
		"projects_chars", len(projectsBlock))

	augmentedMsg := userMsg
	if ghostAug != "" {
		augmentedMsg = ghostAug
	}
	// ghostInjectedText: the context ghost supplied this turn (empty = none).
	// Captured before the other blocks stack on, so the recall ledger can judge
	// whether the injection actually covers the fact being recalled.
	ghostInjectedText := ""
	if augmentedMsg != userMsg {
		ghostInjectedText = strings.Replace(augmentedMsg, userMsg, "", 1)
	}

	// Enrich heartbeat messages with conversation history and previous insights.
	// Serial: system-path shape, and it mutates the ghost-augmented message.
	if isHeartbeat && b.memory != nil {
		augmentedMsg = b.enrichHeartbeatPrompt(ctx, chatID, augmentedMsg, isDeepHeartbeat)
		step("heartbeat_enrich")
	}

	if transcriptBlock != "" {
		augmentedMsg = transcriptBlock + "\n" + augmentedMsg
	}
	if tasksBlock != "" {
		augmentedMsg = tasksBlock + "\n" + augmentedMsg
	}
	if activityBlock != "" {
		augmentedMsg = activityBlock + "\n" + augmentedMsg
	}

	// Tag the message with sender identity AND location so Claude knows who
	// is speaking and which chat this is — relays default here, not to a
	// remembered chat (repeated wrong-chat routing failures).
	if senderName != "" {
		where := fmt.Sprintf("chat: %d", chatID)
		if threadID != 0 {
			where += fmt.Sprintf(" | thread: %d", threadID)
		}
		augmentedMsg = fmt.Sprintf("[From: %s | %s]\n%s", senderName, where, augmentedMsg)
	}

	// [Projects] registry block (P1): active projects for this chat, with
	// their external doc ids — sits just inside Channel B so export_ref is
	// visible near the top of every turn in a chat with active projects.
	if projectsBlock != "" {
		augmentedMsg = projectsBlock + "\n" + augmentedMsg
	}

	// Channel B prefix (current time + pinned delta + sticky topic + media +
	// carry-forward) — computed in the fan-out above from the RAW user text
	// (cycle 71), assembled here in its original outermost position.
	if channelBPrefix != "" {
		augmentedMsg = channelBPrefix + "\n" + augmentedMsg
	}

	// V2-H19: photo turns get the media-note contract so the archive becomes
	// searchable — the agent's own one-liner is stored as the description.
	archivedCount := 0
	for _, img := range images {
		if img.MediaID != 0 {
			archivedCount++
		}
	}
	if archivedCount > 0 {
		augmentedMsg += "\n\n" + mediaNoteInstruction(archivedCount)
	}

	// V2-H26: system-initiated turns that publish into a group get the
	// public-post provenance contract (DM facts stay out of public posts).
	if isSystemSender(senderName) && chatID < 0 {
		augmentedMsg += "\n\n" + publicPostContract
	}

	// Convert image/PDF attachments to typed structs.
	var imgAttachments []process.ImageAttachment
	for _, img := range images {
		imgAttachments = append(imgAttachments, process.ImageAttachment{
			Path:   img.Path,
			Width:  img.Width,
			Height: img.Height,
			Size:   img.Size,
		})
	}
	var pdfAttachments []process.PDFAttachment
	for _, pdf := range pdfs {
		pdfAttachments = append(pdfAttachments, process.PDFAttachment{
			Path: pdf.Path,
			Size: pdf.Size,
		})
	}

	// Preempt any running system session (heartbeat/scheduler) for user messages.
	if !isSystemSender(senderName) {
		b.preemptSystemSession(key)
	}

	// For system senders, register a cancellable context so user messages can preempt.
	if isSystemSender(senderName) {
		sysCtx, sysCancel := context.WithCancelCause(ctx)
		defer sysCancel(nil)
		cleanupCancel := b.registerSystemCancel(key, sysCancel)
		defer cleanupCancel()
		ctx = sysCtx
	}

	// Determine session ID for --resume
	agent := b.resolveAgent(chatID)
	procSess, _ := agent.Get(key)
	claudeSessionID := ""
	if procSess != nil && procSess.HasHistory {
		claudeSessionID = procSess.ProviderSessionID
	}
	// A fresh send (no UUID yet) means Claude CLI will accept the system
	// prompt and cache it as the Channel A prefix for this generation.
	// After the send succeeds we stamp the pinned-memory hash so Channel B
	// can detect drift on subsequent turns.
	isFreshSend := claudeSessionID == ""

	// Build system prompt from agent identity + memory.
	// If no identity memories exist and sender is not a system process, inject onboarding.
	step("media_note_contract")
	systemPrompt := ""
	if !isSystemSender(senderName) && b.needsOnboarding(ctx, chatID) {
		slog.Info("onboarding: no identity found, injecting onboarding prompt", "chat_id", chatID)
		// Onboarding mode: only inject the onboarding prompt, skip everything else
		// so it doesn't get diluted by skills/capabilities/timestamps.
		systemPrompt = b.onboardingPromptWithNS(chatID)
	} else {
		systemPrompt = b.agentIdentity
		if b.memory != nil {
			systemPrompt += b.memory.SystemPrompt(ctx, chatID)
		}
		systemPrompt += b.timestampSystemPrompt()
		systemPrompt += b.skillsSystemPrompt()
		systemPrompt += b.environmentPrompt()
		systemPrompt += b.sessionLifecyclePrompt()
		if b.transcript != nil {
			systemPrompt += b.groupAgentPrompt()
		}
	}
	step("system_prompt_compose")

	// Track session in pm for /pm list visibility.
	endTrack := b.trackSession(ctx, key, senderName)
	defer endTrack()

	// One typed decision for model / effort / persistence (Layer 1 of the
	// model-session architecture). Ephemeral turns (fable, deep heartbeat) run as
	// a fresh one-shot spawn — the only path where --effort reaches the CLI and
	// the only way to keep the persistent session unpolluted. See execution.go
	// and docs/MODEL-SESSION-CONFIG.md.
	profile := resolveExecutionProfile(b.claudeCfg, turnKind{
		isHeartbeat:     isHeartbeat,
		isDeepHeartbeat: isDeepHeartbeat,
		fableTurn:       fableTurn,
		projectTurn:     senderName == ProjectTurnSender,
		chatID:          chatID,
	})
	turnModel := profile.Model
	ephemeralTurn := profile.Ephemeral
	if ephemeralTurn {
		claudeSessionID = ""
	}
	// V2-H33 instrumentation: everything between bridge entry and dispatch
	// (rotation, ghost/context assembly, Channel B) — the gap H18's manager
	// timings cannot see. A 4-word answer once spent ~40s here, unmeasured.
	if pw := time.Since(preworkStart); pw > 2*time.Second {
		slog.Info("turn: prework", "chat_id", chatID, "prework_ms", pw.Milliseconds(), "sender", senderName)
	}
	send := func() (process.SendResult, error) {
		if wait.waited() && !ephemeralTurn {
			// The turn we waited for may have moved the session on.
			if ps, ok := agent.Get(key); ok && ps.HasHistory {
				procSess, claudeSessionID = ps, ps.ProviderSessionID
			}
		}
		return agent.SendEvents(ctx, process.AgentRequest{
			ChatID:          chatID,
			MessageThreadID: sessThread,
			SessionID:       claudeSessionID,
			Text:            augmentedMsg,
			Images:          imgAttachments,
			PDFs:            pdfAttachments,
			SystemPrompt:    systemPrompt,
			Model:           profile.Model,
			Ephemeral:       profile.Ephemeral,
			Effort:          profile.Effort,
			Timeout:         profile.Timeout,
		}, emit)
	}
	result, err := wait.send(ctx, send)
	if err != nil {
		if preemptLost(ctx, err) {
			return AgentResponse{}, fmt.Errorf("claude: %w: %v", ErrPreempted, err)
		}
		return AgentResponse{}, fmt.Errorf("claude: %w", err)
	}
	// The CLI reports an upstream failure, an expired login or a usage limit as
	// a normal turn whose whole reply is the error text (stop_reason end_turn),
	// and those reached a chat verbatim. Retry an API error once; the other two
	// cannot be fixed by a retry. A person then gets a short honest notice
	// instead of the raw error. A journal keeps the raw text for the record.
	var failure error
	if notice, retryable, isErr := cliErrorNotice(result.Text); isErr && result.StopReason != process.StopCancelled {
		slog.Warn("turn: CLI error as reply", "chat_id", chatID, "retryable", retryable, "error", head(result.Text, 120))
		// Retry only a turn that did nothing: re-running one that already
		// called tools could repeat a write.
		retried := false
		if retryable && len(result.ToolCalls) == 0 {
			select {
			case <-time.After(apiErrorRetryDelay):
			case <-ctx.Done():
			}
			if retry, rerr := send(); rerr == nil {
				if retryNotice, _, stillErr := cliErrorNotice(retry.Text); stillErr {
					notice = retryNotice
				} else {
					result, retried = retry, true
				}
			}
		}
		if retried {
			b.noteTurnSuccess(result)
		} else {
			failure = failureForNotice(notice)
			b.noteCLIFailure(failure)
			if !isJournalTurn(isHeartbeat, chatID, senderName) {
				// Every person who writes gets the notice. Scheduled turns get
				// one per chat per outage: several can come due during it.
				if failure != nil && !b.firstOutageNotice(chatID) && senderName == "scheduler" {
					notice = ""
				}
				slog.Warn("turn: CLI error persisted", "chat_id", chatID, "notice", notice != "")
				result.Text = notice
				result.TextSegments = []string{notice}
			}
		}
	} else {
		b.noteTurnSuccess(result)
	}
	// How the turn ended, on every turn. Until this, "did that session end
	// cleanly?" was unanswerable after the fact — a run cut short at a turn cap
	// and a normal completion looked identical in the logs. StopUnknown here
	// means the runtime reported an outcome we do not map yet, which is worth
	// seeing rather than smoothing over.
	if result.StopReason != "" && result.StopReason != process.StopEndTurn {
		slog.Warn("turn: ended abnormally", "chat_id", chatID, "thread_id", threadID,
			"stop_reason", string(result.StopReason), "text_len", len(result.Text))
	} else {
		slog.Info("turn: stop", "chat_id", chatID, "stop_reason", string(result.StopReason))
	}

	// Track session ID and mark as having history — but NOT for an ephemeral
	// turn (fable / deep heartbeat): its session id must never overwrite the
	// persistent default session, or the next normal turn would resume onto the
	// one-shot's fork.
	if procSess != nil && !ephemeralTurn {
		if result.SessionID != "" {
			procSess.ProviderSessionID = result.SessionID
			if err := b.store.SaveSession(chatID, sessThread, result.SessionID); err != nil {
				slog.Warn("failed to update session ID in store", "error", err)
			}
		}
		procSess.HasHistory = true
	}

	// Stamp the Channel A pinned-memory hash on fresh sends. The hash is
	// what later turns diff against in injectPerTurnContext. If we skip
	// this, every post-birth turn sees stale PrefixHash="" and would
	// surface every pinned memory as "new" — defeating the purpose.
	if isFreshSend && b.memory != nil && b.store != nil {
		if _, hash := b.memory.PinnedSnapshot(ctx, chatID); hash != "" {
			if err := b.store.SetPrefixHash(chatID, sessThread, hash); err != nil {
				slog.Warn("failed to stamp prefix hash", "chat_id", chatID, "error", err)
			}
		}
	}

	// Determine usage source for cost attribution.
	source := "interactive"
	if isHeartbeat {
		source = "heartbeat"
		if result.Usage != nil {
			slog.Info("heartbeat: usage",
				"chat_id", chatID,
				"input_tokens", result.Usage.InputTokens,
				"output_tokens", result.Usage.OutputTokens,
				"cache_read", result.Usage.CacheReadInputTokens,
				"cache_create", result.Usage.CacheCreationInputTokens,
				"cost_usd", result.Usage.CostUSD,
				"turns", result.Usage.NumTurns,
				"model", turnModel,
				"deep", isDeepHeartbeat,
			)
		}
	} else if senderName == "prewarm" {
		source = "prewarm"
	} else if isSystemSender(senderName) {
		source = "scheduler"
	}

	// V2-H19: capture the agent's [media-note] description for this turn's
	// archived photos, then strip the marker before any delivery/logging.
	if archivedCount > 0 {
		cleaned, note := extractMediaNote(result.Text)
		result.Text = cleaned
		for i, seg := range result.TextSegments {
			result.TextSegments[i], _ = extractMediaNote(seg)
		}
		if note != "" && b.store != nil {
			for _, img := range images {
				if img.MediaID != 0 {
					if err := b.store.SetMediaDescription(img.MediaID, note); err != nil {
						slog.Warn("media-note: description update failed", "media_id", img.MediaID, "error", err)
					}
				}
			}
		}
		// Vision memory Phase 1: the note also becomes a searchable ghost
		// memory with file refs to the archived photo(s), so photos are
		// retrievable through the full memory stack, not just the ledger.
		if note != "" && b.memory != nil {
			var paths []string
			for _, img := range images {
				if img.MediaID != 0 && img.Path != "" {
					paths = append(paths, img.Path)
				}
			}
			if len(paths) > 0 {
				go b.memory.RememberMedia(context.Background(), chatID, note, paths, senderName)
			}
		}
	}

	resp := b.processResponse(ctx, chatID, threadID, sess.ID, userMsg, isHeartbeat, result, source, turnModel, senderName)

	// Runtime write-hygiene: cross-check persistence claims vs actual tool
	// calls, optionally issue a bounded correction turn, and log the verdict.
	// Conversational turns only — heartbeat/scheduler writes aren't user-facing
	// "I saved it" claims.
	stopped := result.StopReason == process.StopCancelled
	// A turn stopped on request is not checked: its correction turn would
	// carry out the very write the person stopped.
	if !isHeartbeat && !stopped {
		resp = b.verifyWriteHygiene(ctx, agent, chatID, sessThread, sess.ID, userMsg, resp, result, source)
		// Runtime recall-grounding: did the answer to a "what did I log / how
		// much so far" question come from a real read (a store query or the
		// ghost context the bridge injected) — or from lossy chat memory?
		b.verifyRecall(chatID, sess.ID, userMsg, resp.Text, result.ToolCalls, ghostInjectedText, source)
	}

	// Auto-compact session if token threshold exceeded (uses API-reported
	// usage). Skipped for an ephemeral turn (fable / deep heartbeat): its usage
	// belongs to the one-shot process, not the persistent session, so it must
	// not drive the persistent session's rotate/compact decisions.
	if !ephemeralTurn {
		go b.compactSessionIfNeeded(ctx, chatID, sessThread, result.Usage)
	}
	if fableTurn && resp.Text != "" {
		// Legibility for the experiment: make it obvious which reply was Fable.
		resp.Text = resp.Text + "\n\n— ⚡ Fable 5"
	}

	// A2A hand-off: if this reply addresses the peer agent, enqueue a turn for
	// them (bounded by depth). incoming depth is 0 for a human turn, N for an
	// A2A turn — so a human message always renews the exchange budget.
	// A turn stopped on request hands nothing off: half a reply is not a
	// question for a peer.
	resp.Stopped = stopped
	resp.Failure = failure
	if !isHeartbeat && !stopped {
		b.maybeEnqueueA2A(chatID, threadID, resp.Text, a2aDepth, a2aFrom)
	}

	return resp, nil
}

// processResponse is the post-processing pipeline for HandleMessageStreaming.
// It parses all response directives (relay, heartbeat, memory, schedule, artifacts),
// logs the exchange, and returns a typed AgentResponse with collected photos.
func (b *Bridge) processResponse(ctx context.Context, chatID, threadID, sessID int64, userMsg string, isHeartbeat bool, result process.SendResult, source, turnModel, senderName string) AgentResponse {
	// A person reads the answer, not the asides the model emitted before its
	// tool calls (2.8% of replies 9/1–9/16 opened with "Let me check…" or a
	// verbalised self-check). Journals keep the full text — see reply_text.go.
	// The weekly review runs on the system chat but its reply is delivered
	// to the owner, so it is filtered like any reply a person reads: the
	// first reviews sent "Filed. Now the DO step…" and "Sandbox exit 7 —
	// retrying…" verbatim.
	journal := isJournalTurn(isHeartbeat, chatID, senderName)
	response := strings.TrimSpace(applyUserFacingText(chatID, journal, source, result.TextSegments, result.Text))

	// Capture the deep-heartbeat journal BEFORE anything else can consume or
	// discard the text. Deep beats are where the agent audits its own past
	// behavior, and their output was previously written only to `messages` and
	// aged out — heartbeats run on the system chat, whose notify path returns
	// early, so nothing survived the turn unless the agent happened to call a
	// memory tool mid-turn.
	//
	// Best-effort and non-fatal: a journal that can fail a heartbeat is worse
	// than no journal. Nothing reads these rows yet — capture is deliberately
	// observation-only so the corpus can be studied before curation is designed.
	if strings.HasPrefix(userMsg, deepHeartbeatPrefix) && b.store != nil {
		b.captureReflection(ctx, chatID, response, result, turnModel)
	}

	if isHeartbeat {
		b.runHeartbeatMaintenance(ctx, chatID)
	}

	// A [noop] anywhere means the agent chose not to speak — drop the ENTIRE
	// turn, not just the marker. Otherwise agents that narrate their silence
	// ("this is for the other agent, staying quiet [noop]") leak that narration
	// to the group. Blank it so the autonomous-noop suppression fires.
	if noopMarkerRe.MatchString(response) {
		b.noteDroppedReply(chatID, threadID, sessID, source, userMsg, result)
		response = ""
	}
	// Paraphrased noop: the model sometimes writes a natural-language decline
	// instead of the exact token ("No response requested." leaked to the
	// family group 7/14). Normalize a tiny closed set to noop.
	switch strings.ToLower(strings.TrimRight(strings.TrimSpace(response), ".!")) {
	case "no response requested", "no response needed", "no response necessary", "no reply needed":
		response = ""
	}

	// Strip any legacy directives Claude may have emitted.
	response = stripDirectives(response)

	// Parse task delegation directives ([task to=...], [task-result id=...]).
	response = b.parseTaskDirectives(chatID, response)

	// If text is empty but tools were used, summarize what was done — for
	// system turns only, where the summary lands in a journal. A person once
	// received "✓ mcp__shell-bridge__shell_schedule ×2, Bash ×2" as the
	// answer to "so who set it?" (9/14); interactive chats get the existing
	// empty-reply handling instead (DM corrective retry, group silence).
	if response == "" && len(result.ToolCalls) > 0 {
		if journal {
			response = summarizeToolCalls(result.ToolCalls)
		} else {
			slog.Info("reply: tools ran but no text; not sending tool summary to chat",
				"chat_id", chatID, "source", source, "tools", summarizeToolCalls(result.ToolCalls))
		}
	}

	// Collect photos, videos, and documents from artifact markers (skill output).
	var photos []Photo
	var videos []Video
	var documents []DocumentAttachment
	response = b.parseArtifacts(response, &photos, &videos, &documents)

	// No unprompted media: heartbeats never deliver media; user turns must
	// have asked for it (enforcement behind media_gate_enforce). Documents are
	// deliberately outside the gate: they are requested work product (a doc
	// export), not generated media.
	response += b.gateMedia(userMsg, isHeartbeat, &photos, &videos)

	// Log assistant response. Skip empty/noop responses (parseArtifacts strips
	// [noop] markers; heartbeats with nothing to report leave response="").
	// Cycle 83: prevents ~10% of message rows from being empty placeholders
	// that pollute bench counts, retrieval, and storage.
	if response != "" || len(photos) > 0 || len(videos) > 0 || len(documents) > 0 {
		if err := b.store.LogMessage(sessID, "assistant", response); err != nil {
			slog.Warn("failed to log assistant message", "error", err)
		}
	}

	// Record agent response in shared transcript for peer agent visibility.
	// Only what the family actually saw. A warm-up, a heartbeat, the weekly
	// review and anything in the system chat are said to no one. (A
	// scheduled prompt in a real chat IS delivered, so it is recorded.) The
	// thread is the real one: a lane's session thread is negative (R1).
	if b.transcript != nil && response != "" && !isHeartbeat && !IsSystemChat(chatID) &&
		senderName != "prewarm" && senderName != ReviewTurnSender {
		b.RecordTranscript(transcript.Entry{
			ChatID:        chatID,
			ThreadID:      b.realThread(chatID, threadID),
			Timestamp:     time.Now(),
			SenderType:    "agent",
			SenderName:    b.agentBotUsername,
			AgentUsername: b.agentBotUsername,
			Text:          response,
		})
	}

	// Log tool calls for usage analysis (which tools/skills get used,
	// failure rates, media-generation metering).
	if len(result.ToolCalls) > 0 {
		if err := b.store.LogToolUses(chatID, sessID, source, toolUseRows(result.ToolCalls)); err != nil {
			slog.Warn("failed to log tool uses", "error", err)
		}
	}

	// Log token usage.
	if result.Usage != nil {
		if err := b.store.LogUsage(chatID, sessID,
			result.Usage.InputTokens, result.Usage.OutputTokens,
			result.Usage.CacheCreationInputTokens, result.Usage.CacheReadInputTokens,
			result.Usage.CostUSD, result.Usage.NumTurns, source, turnModel,
			result.Timings.QueueMs, result.Timings.TTFTMs, result.Timings.TotalMs, result.Timings.FirstEventMs,
		); err != nil {
			slog.Warn("failed to log usage", "error", err)
		}
	}

	// Log exchange to memory — ONLY for real user turns. Heartbeat, scheduler,
	// and prewarm turns are internal machinery: letting them through polluted
	// memory with watcher instructions and heartbeat prompts as "same-day
	// facts" (chat:0 keys pdt/dm/heartbeat-review, found 7/14-7/15), including
	// stale ops directives retrievable into real conversations. Async
	// (V2-H37): the write computes an embedding (~1s) and must not hold the
	// session busy.
	if b.memory != nil && source == "interactive" {
		go b.memory.LogExchange(context.Background(), chatID, userMsg, response, senderName)
	}

	// Update session timestamp.
	if err := b.store.UpdateSessionStatus(chatID, threadID, "active"); err != nil {
		slog.Warn("failed to update session", "error", err)
	}

	return AgentResponse{Text: response, Photos: photos, Videos: videos, Documents: documents}
}

// ensureSession returns the existing session for a (chat, thread) key or creates a new one.
func (b *Bridge) ensureSession(ctx context.Context, chatID, threadID int64) (*store.Session, error) {
	sess, err := b.store.GetSession(chatID, threadID)
	if err != nil {
		return nil, err
	}
	key := process.SessionKey{ChatID: chatID, ThreadID: threadID}
	if sess != nil {
		// Ensure process manager knows about it
		if _, ok := b.proc.Get(key); !ok {
			procSess := &process.Session{
				ID:                fmt.Sprintf("%d", sess.ID),
				ChatID:            chatID,
				MessageThreadID:   threadID,
				ProviderSessionID: sess.ProviderSessionID,
				Status:            process.StatusActive,
				HasHistory:        true, // restored from DB = already has history
				CreatedAt:         sess.CreatedAt,
				UpdatedAt:         sess.UpdatedAt,
			}
			b.proc.Register(procSess)
		}
		return sess, nil
	}

	// Create new session
	procSess := process.NewSession(chatID, threadID)
	b.proc.Register(procSess)

	if err := b.store.SaveSession(chatID, threadID, procSess.ProviderSessionID); err != nil {
		return nil, fmt.Errorf("save session: %w", err)
	}

	// Auto-create default heartbeat ONLY for the system chat (agent-level reflection).
	// Real user chats no longer get per-chat heartbeats — the system chat aggregates
	// context from all of them. Heartbeats run on the main thread (thread_id = 0).
	if b.schedulerEnabled && b.memory != nil && IsSystemChat(chatID) && threadID == 0 {
		b.ensureDefaultHeartbeat(chatID)
	}

	// Re-read to get the DB-assigned ID
	return b.store.GetSession(chatID, threadID)
}

// CleanupStaleSessions kills sessions that have been idle too long.
func (b *Bridge) CleanupStaleSessions(idleDuration time.Duration) error {
	refs, err := b.store.StaleSessionRefs(idleDuration)
	if err != nil {
		return err
	}
	for _, r := range refs {
		key := process.SessionKey{ChatID: r.ChatID, ThreadID: r.ThreadID}
		b.proc.Kill(key)
		b.store.UpdateSessionStatus(r.ChatID, r.ThreadID, "stale")
		slog.Info("cleaned up stale session", "chat_id", r.ChatID, "thread_id", r.ThreadID)
	}
	return nil
}

type telegramMsgIDKey struct{}

// WithTelegramMsgID tags a turn's context with the Telegram message it
// answers, so the transcript block can leave that message out (it is the
// prompt itself; the handler records it before the turn runs).
func WithTelegramMsgID(ctx context.Context, id int) context.Context {
	return context.WithValue(ctx, telegramMsgIDKey{}, id)
}

func telegramMsgIDFrom(ctx context.Context) int {
	id, _ := ctx.Value(telegramMsgIDKey{}).(int)
	return id
}
