package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrSessionBusy reports that the target session is mid-turn. Synthetic
// callers (a2a events, scheduler prompts) should retry on a backoff instead
// of dropping their message (V2-H16).
var ErrSessionBusy = errors.New("session busy")

// StreamFunc is called with a text delta as Claude generates it.
type StreamFunc func(delta string)

// Artifact represents binary output produced by a tool call (image, file, etc.).
type Artifact struct {
	Type    string // "image", "file", "audio"
	Data    []byte // binary content
	Caption string // optional description
	Path    string // optional file path (alternative to inline Data)
}

// Usage contains token consumption data from a Claude CLI result event.
type Usage struct {
	InputTokens              int
	OutputTokens             int
	CacheCreationInputTokens int
	CacheReadInputTokens     int
	CostUSD                  float64
	NumTurns                 int
}

// SendResult contains the response text, session ID, and any binary artifacts.
type SendResult struct {
	Text string
	// TextSegments is Text split at tool_use boundaries, in order: every
	// element before the last is prose the model emitted BEFORE a tool call
	// (usually an aside like "Let me check the schedule first"); the last is
	// what it said after its final tool call. Text == strings.Join(TextSegments,
	// "\n\n"). Empty when the turn produced no text.
	TextSegments []string
	SessionID    string
	Artifacts    []Artifact
	ToolCalls    []ToolCall // tool calls observed during execution
	Usage        *Usage     // token usage from result event (nil if absent)
	Timings      Timings    // per-turn phase timings (V2-H18 latency attribution)
	FirstEventAt time.Time  // wall time of the first stdout event this turn (protocol layer)
	// StopReason says WHY the turn ended. Empty on paths that predate it;
	// callers should treat "" as StopEndTurn for compatibility.
	StopReason StopReason
}

// Timings breaks a turn's wall clock into attributable phases so the >60s
// long tail can be diagnosed from the usage ledger instead of guessed at
// (V2-H18). All values in milliseconds.
type Timings struct {
	QueueMs      int64 // waiting to start (compaction/busy wait) before dispatch
	FirstEventMs int64 // dispatch → first stdout event (network + server prefill)
	TTFTMs       int64 // dispatch → first streamed text delta (prefill + thinking)
	TotalMs      int64 // Send entry → return
}

type Manager struct {
	sessions   map[SessionKey]*Session
	persistent map[SessionKey]*persistentProc // long-lived Claude processes per (chat, thread)
	mu         sync.RWMutex
	readyCond  *sync.Cond // signaled when any session transitions out of busy/compacting

	binary          string
	model           string
	timeout         time.Duration
	maxSessions     int
	workDir         string
	allowedTools    []string
	disallowedTools []string
	extraArgs       []string
	env             map[string]string
	stripEnv        []string
	passEnv         map[string]string
	settingSources  []string
	bridgeSockPath  string
	mcpConfigPath   string
	settingsPath    string
	agentNS         string
	ghostDB         string
	botUsername     string
	permissionMode  string
	// onUnsolicited receives turns the CLI produced on its own inside a
	// persistent process (background subagent completions). Nil = log and drop.
	onUnsolicited func(SessionKey, SendResult)

	// closing is closed by KillAll: from then on no process is started, and a
	// turn that loses its process reports ErrShuttingDown.
	closing   chan struct{}
	closeOnce sync.Once
}

// ErrShuttingDown is returned for a turn cut off by KillAll, or sent after it.
// The daemon is about to exit or restart, so running the turn again here would
// only start a process that is orphaned a moment later, on a session the next
// daemon also uses.
var ErrShuttingDown = errors.New("shutting down: the turn was cut off")

func (m *Manager) isClosing() bool {
	select {
	case <-m.closing:
		return true
	default:
		return false
	}
}

type ManagerConfig struct {
	Binary       string
	Model        string
	Timeout      time.Duration
	MaxSessions  int
	WorkDir      string
	AllowedTools []string
	// DisallowedTools makes tools unreachable for the session. See args.go.
	DisallowedTools []string
	ExtraArgs       []string
	Env             map[string]string // extra environment variables for Claude CLI subprocess
	// StripEnv names variables that must never reach a Claude CLI child
	// (the secret store's names, the configured token references). PassEnv
	// is the allowlist that does reach children, with values. Applied by
	// childEnv on every spawn.
	StripEnv       []string
	PassEnv        map[string]string
	SettingSources []string
	BridgeSockPath string
	MCPConfigPath  string
	SettingsPath   string // path to per-agent settings.json for --settings flag
	AgentNS        string // ghost namespace for this agent (e.g. "agent:pikamini")
	GhostDB        string // ghost database path for this agent
	BotUsername    string // Telegram bot username (available as SHELL_BOT_USERNAME to skill scripts)
	PermissionMode string // --permission-mode value (default "bypassPermissions")
}

func NewManager(cfg ManagerConfig) *Manager {
	if cfg.Binary == "" {
		cfg.Binary = "claude"
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Minute
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 4
	}
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = "bypassPermissions"
	}
	mgr := &Manager{
		sessions:        make(map[SessionKey]*Session),
		persistent:      make(map[SessionKey]*persistentProc),
		binary:          cfg.Binary,
		model:           cfg.Model,
		timeout:         cfg.Timeout,
		maxSessions:     cfg.MaxSessions,
		workDir:         cfg.WorkDir,
		allowedTools:    cfg.AllowedTools,
		disallowedTools: cfg.DisallowedTools,
		extraArgs:       cfg.ExtraArgs,
		env:             cfg.Env,
		stripEnv:        cfg.StripEnv,
		passEnv:         cfg.PassEnv,
		settingSources:  cfg.SettingSources,
		bridgeSockPath:  cfg.BridgeSockPath,
		mcpConfigPath:   cfg.MCPConfigPath,
		settingsPath:    cfg.SettingsPath,
		agentNS:         cfg.AgentNS,
		ghostDB:         cfg.GhostDB,
		botUsername:     cfg.BotUsername,
		permissionMode:  cfg.PermissionMode,
		closing:         make(chan struct{}),
	}
	mgr.readyCond = sync.NewCond(&mgr.mu)
	return mgr
}

// SetUnsolicitedHandler installs the sink for CLI-initiated turns on
// persistent processes (see persistentProc). Set before any turn runs.
func (m *Manager) SetUnsolicitedHandler(fn func(SessionKey, SendResult)) {
	m.mu.Lock()
	m.onUnsolicited = fn
	m.mu.Unlock()
}

// Send sends a prompt and streams text deltas via onUpdate (nil for no streaming).
// If the session is busy due to compaction, waits for compaction to finish before proceeding.
// Send is the StreamFunc-shaped entry point, kept so existing callers do not
// change. It adapts down to SendEvents, which is where the work happens.
func (m *Manager) Send(ctx context.Context, req AgentRequest, onUpdate StreamFunc) (SendResult, error) {
	return m.SendEvents(ctx, req, textOnly(onUpdate))
}

// SendEvents runs a turn and reports typed events as they happen.
func (m *Manager) SendEvents(ctx context.Context, req AgentRequest, emit EventFunc) (SendResult, error) {
	sendStart := time.Now()
	key := req.Key()
	m.mu.Lock()
	sess, exists := m.sessions[key]

	// If session is busy due to compaction, wait for it to finish.
	if exists && sess.Status == StatusBusy && sess.Compacting {
		slog.Info("session compacting, waiting for completion", "chat_id", req.ChatID, "thread_id", req.MessageThreadID)
		waitDone := make(chan struct{})
		go func() {
			m.mu.Lock()
			for sess.Status == StatusBusy && sess.Compacting {
				m.readyCond.Wait()
			}
			m.mu.Unlock()
			close(waitDone)
		}()
		m.mu.Unlock()

		select {
		case <-waitDone:
			slog.Info("compaction finished, proceeding with message", "chat_id", req.ChatID, "thread_id", req.MessageThreadID)
		case <-ctx.Done():
			return SendResult{}, ctx.Err()
		case <-time.After(2 * time.Minute):
			return SendResult{}, fmt.Errorf("timed out waiting for compaction to finish for chat %d thread %d", req.ChatID, req.MessageThreadID)
		}

		// Re-acquire and re-check status after wait.
		m.mu.Lock()
		sess, exists = m.sessions[key]
	}

	if exists && sess.Status == StatusBusy {
		m.mu.Unlock()
		return SendResult{}, fmt.Errorf("session for chat %d thread %d is busy: %w", req.ChatID, req.MessageThreadID, ErrSessionBusy)
	}

	// Check concurrency limit
	busy := 0
	for _, s := range m.sessions {
		if s.Status == StatusBusy {
			busy++
		}
	}
	if busy >= m.maxSessions {
		m.mu.Unlock()
		return SendResult{}, fmt.Errorf("max concurrent sessions (%d) reached", m.maxSessions)
	}

	// Mark session as busy
	if exists {
		sess.Status = StatusBusy
		sess.UpdatedAt = time.Now()
	}
	m.mu.Unlock()

	defer func() {
		if exists {
			m.mu.Lock()
			sess.Status = StatusActive
			sess.UpdatedAt = time.Now()
			m.mu.Unlock()
			m.readyCond.Broadcast()
		}
	}()

	// V2-H18: attribute the turn's wall clock. Queue = time before dispatch
	// (compaction wait); TTFT = dispatch → first streamed text delta.
	dispatchStart := time.Now()
	queueMs := dispatchStart.Sub(sendStart).Milliseconds()
	var ttftOnce sync.Once
	var ttftMs atomic.Int64
	// TTFT is time-to-first-TEXT, deliberately: a tool call starting is not
	// the owner seeing words appear, and counting it would flatter the metric
	// the latency baseline compares against.
	wrapped := func(ev StreamEvent) {
		if d, ok := ev.(TextDelta); ok && d.Text != "" {
			ttftOnce.Do(func() { ttftMs.Store(time.Since(dispatchStart).Milliseconds()) })
		}
		if emit != nil {
			emit(ev)
		}
	}
	stamp := func(r SendResult) SendResult {
		r.Timings = Timings{
			QueueMs: queueMs,
			TTFTMs:  ttftMs.Load(),
			TotalMs: time.Since(sendStart).Milliseconds(),
		}
		if !r.FirstEventAt.IsZero() {
			if fe := r.FirstEventAt.Sub(dispatchStart).Milliseconds(); fe > 0 {
				r.Timings.FirstEventMs = fe
			}
		}
		return r
	}

	if m.isClosing() {
		return stamp(SendResult{}), ErrShuttingDown
	}

	// Ephemeral (one-shot) turns bypass the persistent process entirely: a
	// fresh subprocess answers this turn on req.Model and exits, leaving the
	// chat's persistent session on its default model undisturbed. Used by the
	// "fable" experiment keyword so a single reply can run on a different model
	// without a session rotation or cache rebuild for the ongoing conversation.
	if req.Ephemeral {
		result, err := m.runClaudeBidirectional(ctx, req, wrapped)
		return stamp(result), err
	}

	// Try persistent process first (keeps process alive between messages).
	result, err := m.sendPersistent(ctx, req, wrapped)
	if (err != nil || looksLikeFailedResume(result)) && m.isClosing() {
		return stamp(SendResult{}), fmt.Errorf("%w (%v)", ErrShuttingDown, err)
	}
	if err == nil && looksLikeFailedResume(result) {
		// Zero-usage empty result: the subprocess produced NOTHING — no API
		// call, no tokens, no error. Seen when resuming a transcript that a
		// restart killed mid-tool-call (7/13: owner-A's memo turn returned
		// "(empty response)"). A legitimate [noop] still reports usage, so
		// this shape is safe to treat as a resume failure and retry fresh.
		err = fmt.Errorf("persistent send returned zero-usage empty result (corrupt resume?)")
		slog.Warn("empty zero-usage result from persistent session, retrying", "chat_id", req.ChatID, "thread_id", req.MessageThreadID)
	}
	if err == nil {
		return stamp(result), nil
	}
	if errors.Is(err, ErrTurnAbandoned) {
		// The persistent turn is still running and will surface as a
		// follow-up. Spawning a second process on the same session here would
		// interleave two transcripts — the one thing worse than a late reply.
		return stamp(result), err
	}
	if errors.Is(err, ErrTurnKilled) {
		// The caller's context is gone; a fallback spawn under it would only
		// fail to start. Report the loss as is — the caller decides on retry.
		return stamp(result), err
	}

	// Fall back to spawn-per-message. The turn keeps the budget it had on the
	// persistent path: claude.timeout is far shorter, and killing a heavy turn
	// there throws all its work away.
	slog.Warn("falling back to spawn-per-message", "chat_id", req.ChatID, "thread_id", req.MessageThreadID, "reason", err)
	if req.Timeout <= 0 {
		req.Timeout = max(m.timeout, maxTurnBusy)
	}
	result, err = m.runClaudeBidirectional(ctx, req, wrapped)
	// A turn that used up its whole budget is not a failed resume: running it
	// again would repeat its side effects for another full budget.
	if err != nil && req.SessionID != "" && !errors.Is(err, errSpawnTimeout) && !m.isClosing() {
		slog.Warn("resume failed, retrying as fresh session", "chat_id", req.ChatID, "thread_id", req.MessageThreadID, "error", err)
		freshReq := req
		freshReq.SessionID = ""
		result, err = m.runClaudeBidirectional(ctx, freshReq, wrapped)
	}
	if err != nil && m.isClosing() && !errors.Is(err, ErrShuttingDown) {
		err = fmt.Errorf("%w (%v)", ErrShuttingDown, err)
	}
	return stamp(result), err
}

// errSpawnTimeout marks a spawn-per-message turn killed at its deadline.
var errSpawnTimeout = errors.New("claude process timed out")

// looksLikeFailedResume reports whether a result is the "produced nothing"
// shape that means a broken resume and is worth running again in a fresh
// process. A turn stopped on request (Interrupt) can have the same empty
// shape, and is never that: running its message again would undo the stop.
func looksLikeFailedResume(r SendResult) bool {
	if r.StopReason == StopCancelled {
		return false
	}
	return r.Text == "" && r.Usage == nil && len(r.Artifacts) == 0
}

func (m *Manager) runClaudeBidirectional(ctx context.Context, req AgentRequest, emit EventFunc) (SendResult, error) {
	claudeSessionID := req.SessionID
	timeout := m.timeout
	if req.Timeout > 0 {
		timeout = req.Timeout // per-request override (e.g. background deep reflection)
	}
	procCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// KillAll only reaches persistent processes; this one stops itself.
	go func() {
		select {
		case <-m.closing:
			cancel()
		case <-procCtx.Done():
		}
	}()

	args, _ := buildClaudeArgs(req, m.claudeArgOpts())

	hasAttachments := len(req.Images) > 0 || len(req.PDFs) > 0
	slog.Info("claude send", "resume", claudeSessionID != "", "multimodal", hasAttachments)

	cmd := exec.CommandContext(procCtx, m.binary, args...)
	// Same politeness as the persistent path: SIGTERM first, SIGKILL only if
	// it is ignored. Ephemeral turns include deep reflection beats, which are
	// the longest-running work in the system and the most expensive to lose.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = sigtermGrace

	env := m.childEnv()
	// Log the NAMES of overrides, never the values: a passthrough secret
	// listed in claude.env would otherwise land in daemon.log.
	for k := range m.env {
		slog.Info("claude env override", "var", k)
	}
	env = append(env, fmt.Sprintf("SHELL_CHAT_ID=%d", req.ChatID))
	if req.MessageThreadID != 0 {
		env = append(env, fmt.Sprintf("SHELL_MESSAGE_THREAD_ID=%d", req.MessageThreadID))
	}
	if m.bridgeSockPath != "" {
		env = append(env, "SHELL_BRIDGE_SOCK="+m.bridgeSockPath)
	}
	if m.agentNS != "" {
		env = append(env, "GHOST_NS="+m.agentNS)
	}
	if m.ghostDB != "" {
		env = append(env, "GHOST_DB="+m.ghostDB)
	}
	if m.botUsername != "" {
		env = append(env, "SHELL_BOT_USERNAME="+m.botUsername)
	}
	cmd.Env = env
	if m.workDir != "" {
		cmd.Dir = m.workDir
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return SendResult{}, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return SendResult{}, fmt.Errorf("stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return SendResult{}, fmt.Errorf("start claude: %w", err)
	}

	// Phase 1: Send initialize control request (SDK → CLI)
	if err := writeJSON(stdin, stdinControlRequest{
		Type:      "control_request",
		RequestID: initRequestID,
		Request:   map[string]any{"subtype": "initialize"},
	}); err != nil {
		stdin.Close()
		cmd.Wait()
		return SendResult{}, fmt.Errorf("send initialize: %w", err)
	}

	// Phase 2: Send user message immediately after init (SDK → CLI)
	// The CLI processes messages in order; no need to wait for init response
	// before sending the user message. parseBidirectionalEvents handles all
	// event types including control_response.
	if err := writeJSON(stdin, newUserMessage(req, claudeSessionID)); err != nil {
		stdin.Close()
		cmd.Wait()
		return SendResult{}, fmt.Errorf("send user message: %w", err)
	}

	// Phase 3: Stream all responses through a single reader
	finalResult := parseEventsReader(stdout, stdin, emit)

	// Phase 4: Close stdin, wait for process
	stdin.Close()

	if err := cmd.Wait(); err != nil {
		if procCtx.Err() == context.DeadlineExceeded {
			return SendResult{}, fmt.Errorf("%w after %s", errSpawnTimeout, timeout)
		}
		if m.isClosing() {
			// Before the partial-text case: half an answer is not the answer.
			return SendResult{}, fmt.Errorf("%w (%v)", ErrShuttingDown, err)
		}
		if finalResult.Text != "" {
			return finalResult, nil
		}
		stderrStr := stderr.String()
		slog.Warn("claude process failed", "error", err, "stderr", stderrStr, "resume", claudeSessionID != "")
		if stderrStr != "" {
			return SendResult{}, fmt.Errorf("claude process failed: %w\nstderr: %s", err, stderrStr)
		}
		return SendResult{}, fmt.Errorf("claude process failed: %w", err)
	}

	return finalResult, nil
}

// Register adds or updates a session in the manager.
func (m *Manager) Register(sess *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[sess.Key()] = sess
}

// Get returns the session for a (chat, thread) key.
func (m *Manager) Get(key SessionKey) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[key]
	return s, ok
}

// SetCompacting marks whether a session is being compacted.
// When compacting is true, incoming messages will wait instead of getting "busy".
func (m *Manager) SetCompacting(key SessionKey, compacting bool) {
	m.mu.Lock()
	if sess, ok := m.sessions[key]; ok {
		sess.Compacting = compacting
		sess.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
}

// Remove removes a session from the manager.
func (m *Manager) Remove(key SessionKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, key)
}

// Kill terminates any running process for a (chat, thread) key and removes the session.
func (m *Manager) Kill(key SessionKey) {
	m.killPersistent(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	if sess, ok := m.sessions[key]; ok {
		sess.Status = StatusClosed
	}
	delete(m.sessions, key)
}

// KillProcess terminates only the live CLI subprocess for a key, leaving the
// logical session (m.sessions bookkeeping) intact so Get/writeback keep working.
// The next Send finds no live proc and spawns fresh — which is how a rotation's
// rebuilt system prompt actually takes effect on an actively-chatting session.
func (m *Manager) KillProcess(key SessionKey) {
	m.killPersistent(key)
}

// KillAll terminates all sessions, for good: later sends get ErrShuttingDown.
func (m *Manager) KillAll() {
	m.closeOnce.Do(func() { close(m.closing) })
	m.killAllPersistent()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sess := range m.sessions {
		sess.Status = StatusClosed
	}
	m.sessions = make(map[SessionKey]*Session)
}

// ActiveCount returns the number of active sessions.
func (m *Manager) ActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// ListSessions returns info about all tracked sessions.
func (m *Manager) ListSessions() []Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sessions := make([]Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, *s)
	}
	return sessions
}

// FormatMessage builds the prompt string from an AgentRequest, prepending
// image and PDF attachment metadata so the CLI can read the files.
func FormatMessage(req AgentRequest) string {
	if len(req.Images) == 0 && len(req.PDFs) == 0 {
		return req.Text
	}

	var sb strings.Builder
	for _, img := range req.Images {
		fmt.Fprintf(&sb, "[Attached image: %s", img.Path)
		if img.Width > 0 && img.Height > 0 {
			fmt.Fprintf(&sb, " | %dx%d", img.Width, img.Height)
		}
		if img.Size > 0 {
			fmt.Fprintf(&sb, " | %s", formatFileSize(img.Size))
		}
		sb.WriteString("]\n")
	}
	for _, pdf := range req.PDFs {
		fmt.Fprintf(&sb, "[Attached PDF: %s", pdf.Path)
		if pages := countPDFPages(pdf.Path); pages > 0 {
			fmt.Fprintf(&sb, " | %d pages", pages)
		}
		if pdf.Size > 0 {
			fmt.Fprintf(&sb, " | %s", formatFileSize(pdf.Size))
		}
		sb.WriteString("]\n")
	}
	sb.WriteString(req.Text)
	return sb.String()
}

// formatFileSize returns a human-readable file size string.
func formatFileSize(size int64) string {
	switch {
	case size >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(size)/float64(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(size)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", size)
	}
}

// pdfPagePattern matches "/Type /Page" but not "/Type /Pages".
var pdfPagePattern = regexp.MustCompile(`/Type\s*/Page[^s]`)

// countPDFPages returns the number of pages in a PDF file by counting
// "/Type /Page" object references (excluding "/Type /Pages" which is the
// page tree root). Returns 0 if the file cannot be read or parsed.
func countPDFPages(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return len(pdfPagePattern.FindAllIndex(data, -1))
}

// filterEnv returns env with the named variable removed.
// ChildEnv exposes the child-env policy to other spawners (the planner).
func (m *Manager) ChildEnv() []string { return m.childEnv() }

// childEnv builds the environment a Claude CLI child starts with: the
// daemon's own environment minus everything a child must not see, plus the
// configured overrides and the secret passthrough allowlist.
//
// Why strip rather than just not export: exported secrets survive every
// in-place restart (the daemon exec's itself with os.Environ()), and the
// launch environment itself carries the bot tokens. Anything ending in
// _BOT_TOKEN is stripped unconditionally — no skill needs a bot token, and
// a prompt-injected `env` in a family chat must never print one.
func (m *Manager) childEnv() []string {
	env := filterEnv(os.Environ(), "CLAUDECODE")
	for _, name := range m.stripEnv {
		env = filterEnv(env, name)
	}
	kept := env[:0]
	for _, e := range env {
		if name, _, ok := strings.Cut(e, "="); ok && strings.HasSuffix(name, "_BOT_TOKEN") {
			continue
		}
		kept = append(kept, e)
	}
	env = kept
	for k := range m.env {
		env = filterEnv(env, k)
	}
	for k, v := range m.env {
		env = append(env, k+"="+v)
	}
	for k := range m.passEnv {
		env = filterEnv(env, k)
	}
	for k, v := range m.passEnv {
		env = append(env, k+"="+v)
	}
	return env
}

func filterEnv(env []string, name string) []string {
	prefix := name + "="
	filtered := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

// KillChat terminates every session (all threads) belonging to a chat and
// returns how many were reaped. Used by the session-kill RPC so an operator
// recovering a chat — e.g. after an OAuth refresh leaves subprocesses holding
// a dead token — actually reaps the processes, not just their DB rows.
func (m *Manager) KillChat(chatID int64) int {
	m.mu.Lock()
	var keys []SessionKey
	for k := range m.sessions {
		if k.ChatID == chatID {
			keys = append(keys, k)
		}
	}
	m.mu.Unlock()
	for _, k := range keys {
		m.Kill(k)
	}
	// Persistent procs can outlive session bookkeeping; sweep those too.
	m.mu.Lock()
	var pkeys []SessionKey
	for k := range m.persistent {
		if k.ChatID == chatID {
			pkeys = append(pkeys, k)
		}
	}
	m.mu.Unlock()
	for _, k := range pkeys {
		m.killPersistent(k)
	}
	return len(keys) + len(pkeys)
}
