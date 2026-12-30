// Package rpc provides a lightweight HTTP server on a Unix socket that exposes
// bridge capabilities (pm, tunnel, relay, schedule, memory, task) as JSON endpoints.
// Claude calls these via Bash skill scripts instead of embedding text directives.
package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pm "github.com/rcliao/shell-pm"
	tunnel "github.com/rcliao/shell-tunnel"
	"github.com/rcliao/shell/internal/apps"
	"github.com/rcliao/shell/internal/browserhandoff"
	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/memory"
	"github.com/rcliao/shell/internal/scheduler"
	"github.com/rcliao/shell/internal/store"
	"github.com/rcliao/shell/internal/transcript"
)

// NotifyFunc sends a text message to a Telegram chat/topic. threadID is the
// Telegram forum topic ID (0 = main chat / no topic).
type NotifyFunc func(chatID, threadID int64, msg string) error

// SendPhotoFunc sends a photo to a Telegram chat/topic.
type SendPhotoFunc func(chatID, threadID int64, data []byte, caption string) error

// RelayToBridgeFunc routes a relay message through the bridge so Claude
// processes it and has it in its session history for the target chat/topic.
type RelayToBridgeFunc func(ctx context.Context, chatID, threadID int64, message string) error

// CronParser parses a cron expression and returns something with a Next method.
type CronParser func(expr string) (interface{ Next(time.Time) time.Time }, error)

// SkillsReloadFunc reloads skills and returns the count loaded.
type SkillsReloadFunc func() (int, error)

// SkillsLoadFunc returns the full prompt body for a named skill.
type SkillsLoadFunc func(name string) (string, error)

// Server is the bridge RPC server listening on a Unix socket.
type Server struct {
	listener        net.Listener
	server          *http.Server
	sockPath        string
	pmMgr           *pm.Manager
	tunnelMgr       *tunnel.Manager
	browserMgr      *browserhandoff.Manager
	appsMgr         *apps.Manager
	store           *store.Store
	memory          *memory.Memory
	taskStore       *transcript.TaskStore // shared task store for delegation
	notify          NotifyFunc
	sendPhoto       SendPhotoFunc
	relayToBridge   RelayToBridgeFunc
	cronParse       CronParser
	skillsReload    SkillsReloadFunc
	skillsLoad      SkillsLoadFunc
	timezone        string
	botUsername     string             // this agent's bot username
	agents          []config.PeerAgent // who a task can be sent to
	contextManifest func(ctx context.Context, chatID int64) (any, string)
	killSession     KillSessionFunc
	workspaceDir    string // agent workspace root; project doc repos live under <workspaceDir>/projects/
	// projectHomeRefresh nudges the pinned 📋 Projects message for a chat
	// after create/status/doc-write. Nil when the daemon runs without it.
	projectHomeRefresh func(chatID int64)
	ownerChatID        int64
	stewardInThreads   bool
	stewardAuto        string
	quietStart         int
	quietEnd           int
	goalJudge          GoalJudgeFunc
	places             Places
	sharedRoot         string
	agentName          string
	opsThreads         map[int64]int64

	// resumeTurn gives the agent a turn in a chat; nil disables
	// notify_on_exit. pmStopped holds names the agent stopped itself, so
	// their exit is not reported. stopping is set once Stop begins.
	resumeTurn ResumeTurnFunc
	pmStopped  sync.Map
	pmWatchMu  sync.Mutex // guards the pm-watch.json file
	stopping   atomic.Bool
	// pmOpMu makes a pm start, stop or remove and its pm-keep.json row one
	// step. Taken before pmWatchMu; the exit hook never takes it.
	pmOpMu sync.Mutex
}

// KillSessionFunc terminates the live CLI subprocess for a chat (all threads
// when threadID is -1) inside the DAEMON's own process manager. The CLI cannot
// do this itself: it would build an empty manager and no-op (7/20 incident).
type KillSessionFunc func(chatID, threadID int64) int

// Config holds the dependencies for the RPC server.
type Config struct {
	SocketPath    string
	PMMgr         *pm.Manager
	TunnelMgr     *tunnel.Manager
	BrowserMgr    *browserhandoff.Manager // nil when browser handoffs are disabled
	AppsMgr       *apps.Manager           // nil when agent-hosted apps are disabled
	Store         *store.Store
	Memory        *memory.Memory
	TaskStore     *transcript.TaskStore // shared task store
	Notify        NotifyFunc
	SendPhoto     SendPhotoFunc
	RelayToBridge RelayToBridgeFunc
	CronParse     CronParser
	SkillsReload  SkillsReloadFunc
	SkillsLoad    SkillsLoadFunc
	Timezone      string
	BotUsername   string // this agent's bot username
	// Agents are the valid task recipients: this agent and its peers.
	Agents []config.PeerAgent
	// ContextManifest returns the live composed system-prompt components
	// (and full text) for a chat — the `shell context` instrument.
	ContextManifest func(ctx context.Context, chatID int64) (any, string)
	// KillSession reaps live subprocesses in the daemon's manager.
	KillSession KillSessionFunc
	// WorkspaceDir is the agent's persistent workspace root (same value the
	// bridge advertises in the system prompt). Project doc repos live under
	// <WorkspaceDir>/projects/<slug>/. Empty disables the doc layer.
	WorkspaceDir string
	// ProjectHomeRefresh refreshes the pinned 📋 Projects message for a chat.
	ProjectHomeRefresh func(chatID int64)
	// OwnerChatID is the owner's DM (agent.owner_chat_id). Suggestion
	// decisions are accepted only from that chat. 0 disables decide.
	OwnerChatID int64
	// StewardInThreads addresses steward proposals to their project's chat
	// and thread (scheduler.project_steward "on") instead of the owner.
	StewardInThreads bool
	// StewardAuto is scheduler.steward_auto: "shadow" or "on" accept auto
	// steward proposals (docs/DESIGN-STEWARD-AUTO.md); anything else refuses them.
	StewardAuto string
	// QuietHourStart/End are the scheduler's quiet hours (local hours); a
	// goal schedule may not fire inside them. Equal values mean none.
	QuietHourStart, QuietHourEnd int
	// GoalJudge rules on a goal's done claim (docs/DESIGN-AGENT-LOOPS.md
	// step 3). Nil: every done claim is not met.
	GoalJudge GoalJudgeFunc
	// ResumeTurn gives the agent a turn in a chat when a process started
	// with notify_on_exit ends. Nil disables notify_on_exit.
	ResumeTurn ResumeTurnFunc
	// Places creates and manages projects' own places (forum posts or
	// topics) for project areas. Nil disables --place auto.
	Places Places
	// SharedRoot holds docs both agents share (one per project post,
	// <root>/projects/post-<thread>); AgentName says which agent this is.
	// Empty SharedRoot keeps every doc per agent.
	SharedRoot string
	AgentName  string
	// OpsThreads maps a chat to the thread its task notices go to
	// (agent.ops_threads). A chat not listed gets them in its main thread.
	OpsThreads map[int64]int64
}

// handleContext serves the live system-prompt manifest (GET /context?chat_id=N&full=1).
func (s *Server) handleContext(w http.ResponseWriter, r *http.Request) {
	if s.contextManifest == nil {
		writeError(w, http.StatusServiceUnavailable, "context manifest not wired")
		return
	}
	var chatID int64
	fmt.Sscanf(r.URL.Query().Get("chat_id"), "%d", &chatID)
	parts, full := s.contextManifest(r.Context(), chatID)
	resp := map[string]any{"components": parts}
	if r.URL.Query().Get("full") == "1" {
		resp["full_text"] = full
	}
	writeJSON(w, resp)
}

// DefaultSocketPath returns the default Unix socket path.
func DefaultSocketPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".shell", "bridge.sock")
}

// New creates a new RPC server. Does not start listening.
func New(cfg Config) *Server {
	if cfg.SocketPath == "" {
		cfg.SocketPath = DefaultSocketPath()
	}
	return &Server{
		sockPath:        cfg.SocketPath,
		pmMgr:           cfg.PMMgr,
		tunnelMgr:       cfg.TunnelMgr,
		browserMgr:      cfg.BrowserMgr,
		appsMgr:         cfg.AppsMgr,
		store:           cfg.Store,
		memory:          cfg.Memory,
		taskStore:       cfg.TaskStore,
		notify:          cfg.Notify,
		sendPhoto:       cfg.SendPhoto,
		relayToBridge:   cfg.RelayToBridge,
		cronParse:       cfg.CronParse,
		skillsReload:    cfg.SkillsReload,
		skillsLoad:      cfg.SkillsLoad,
		timezone:        cfg.Timezone,
		botUsername:     cfg.BotUsername,
		agents:          cfg.Agents,
		contextManifest: cfg.ContextManifest,
		killSession:     cfg.KillSession,
		workspaceDir:    cfg.WorkspaceDir,

		projectHomeRefresh: cfg.ProjectHomeRefresh,
		places:             cfg.Places,
		sharedRoot:         cfg.SharedRoot,
		agentName:          cfg.AgentName,
		opsThreads:         cfg.OpsThreads,
		ownerChatID:        cfg.OwnerChatID,
		stewardInThreads:   cfg.StewardInThreads,
		stewardAuto:        cfg.StewardAuto,
		quietStart:         cfg.QuietHourStart,
		quietEnd:           cfg.QuietHourEnd,
		goalJudge:          cfg.GoalJudge,
		resumeTurn:         cfg.ResumeTurn,
	}
}

// SocketPath returns the path to the Unix socket.
func (s *Server) SocketPath() string {
	return s.sockPath
}

// timed wraps the mux with per-call instrumentation: every skill-script hit
// is recorded in the rpc_calls ledger (endpoint, duration, status), and slow
// calls surface in the log. This is the measurement layer for shell-as-tool-
// infra — skill executions were previously invisible.
func (s *Server) timed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		dur := time.Since(start)
		if s.store != nil {
			if err := s.store.LogRPCCall(r.URL.Path, dur.Milliseconds(), sw.status); err != nil {
				slog.Debug("rpc: ledger write failed", "error", err)
			}
		}
		if dur > time.Second || sw.status >= 400 {
			slog.Info("rpc slow/error", "endpoint", r.URL.Path, "ms", dur.Milliseconds(), "status", sw.status)
		}
	})
}

// statusWriter captures the response status code for the RPC ledger.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Start begins listening on the Unix socket. Call in a goroutine.
func (s *Server) Start() error {
	// Remove stale socket file
	os.Remove(s.sockPath)

	// Ensure parent directory exists
	if err := os.MkdirAll(filepath.Dir(s.sockPath), 0755); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}

	ln, err := net.Listen("unix", s.sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", s.sockPath, err)
	}
	s.listener = ln

	mux := http.NewServeMux()
	mux.HandleFunc("POST /pm", s.handlePM)
	mux.HandleFunc("POST /tunnel", s.handleTunnel)
	mux.HandleFunc("POST /browser", s.handleBrowser)
	mux.HandleFunc("POST /app", s.handleApp)
	mux.HandleFunc("POST /relay", s.handleRelay)
	mux.HandleFunc("POST /schedule", s.handleSchedule)
	mux.HandleFunc("POST /schedules", s.handleSchedules)
	mux.HandleFunc("POST /memory", s.handleMemory)
	mux.HandleFunc("POST /task", s.handleTask)
	mux.HandleFunc("POST /queue", s.handleQueue)
	mux.HandleFunc("POST /project", s.handleProject)
	mux.HandleFunc("POST /suggestion", s.handleSuggestion)
	mux.HandleFunc("POST /lane", s.handleLane)
	mux.HandleFunc("POST /event", s.handleEvent)
	mux.HandleFunc("POST /skills-reload", s.handleSkillsReload)
	mux.HandleFunc("POST /skills-load", s.handleSkillsLoad)
	mux.HandleFunc("POST /heartbeat-log", s.handleHeartbeatLog)
	mux.HandleFunc("GET /context", s.handleContext)
	mux.HandleFunc("POST /session-kill", s.handleSessionKill)

	s.server = &http.Server{Handler: s.timed(mux)}
	slog.Info("rpc server starting", "socket", s.sockPath)
	if err := s.server.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// Stop gracefully shuts down the server.
func (s *Server) Stop() {
	s.stopping.Store(true)
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s.server.Shutdown(ctx)
	}
	os.Remove(s.sockPath)
}

// --- Handlers ---

// PMRequest is the JSON body for POST /pm.
type PMRequest struct {
	Action  string `json:"action"`  // start, stop, list, logs, remove
	Name    string `json:"name"`    // process name
	Command string `json:"command"` // shell command (for start)
	Dir     string `json:"dir"`     // working directory (optional)
	// ChatID and ThreadID name the chat session that made the call. A started
	// process gets them in its environment, and NotifyOnExit reports there.
	ChatID       int64 `json:"chat_id"`
	ThreadID     int64 `json:"message_thread_id"`
	NotifyOnExit bool  `json:"notify_on_exit"` // start: give the agent a turn when the process exits
	KeepRunning  bool  `json:"keep_running"`   // start: start it again after a daemon restart
}

func (s *Server) handlePM(w http.ResponseWriter, r *http.Request) {
	if s.pmMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "process manager not enabled")
		return
	}

	var req PMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	d := pm.Directive{
		Action:  req.Action,
		Name:    req.Name,
		Command: req.Command,
		Dir:     req.Dir,
	}
	if d.Action == "" && d.Command != "" {
		d.Action = "start"
	}
	if d.Action == "" {
		d.Action = "list"
	}

	if d.Action == "start" {
		writeJSON(w, map[string]string{"result": s.pmStart(req)})
		return
	}
	if d.Action == "stop" && d.Name != "" {
		// The agent ended it on purpose: its exit is not news. Stop waits
		// for the exit, so the exit hook has consumed the mark by the time
		// Execute returns; the Delete covers a stop that was refused.
		s.pmStopped.Store(d.Name, struct{}{})
		defer s.pmStopped.Delete(d.Name)
	}
	unkept := false
	if (d.Action == "stop" || d.Action == "remove") && d.Name != "" {
		s.pmOpMu.Lock()
		defer s.pmOpMu.Unlock()
		// A remove of a running process is refused and changes nothing. A
		// stop counts even if the process is not running: the agent does
		// not want it back.
		if cur, ok := s.pmMgr.Get(d.Name); d.Action == "stop" || !ok || cur.Status != "running" {
			unkept = s.pmKeepRemove(d.Name)
		}
	}

	// Use Background context: PM processes outlive the HTTP request.
	result := pm.Execute(context.Background(), s.pmMgr, d)
	if unkept {
		result += "\nIt will not be started again after a daemon restart."
	}
	if d.Action == "list" {
		result += s.pmKeepNote()
	}
	writeJSON(w, map[string]string{"result": result})
}

// TunnelRequest is the JSON body for POST /tunnel.
type TunnelRequest struct {
	Action   string `json:"action"`   // start, stop, list
	Port     string `json:"port"`     // local port
	Protocol string `json:"protocol"` // http or https
}

func (s *Server) handleTunnel(w http.ResponseWriter, r *http.Request) {
	if s.tunnelMgr == nil {
		writeError(w, http.StatusServiceUnavailable, "tunnel manager not enabled")
		return
	}

	var req TunnelRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	d := tunnel.Directive{
		Action:   req.Action,
		Port:     req.Port,
		Protocol: req.Protocol,
	}
	if d.Action == "" {
		d.Action = "start"
	}

	// Tunnel processes outlive the HTTP request but we need a timeout
	// for the startup phase (waiting for cloudflared to produce a URL).
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result := tunnel.Execute(ctx, s.tunnelMgr, d)
	writeJSON(w, map[string]string{"result": result})
}

// RelayRequest is the JSON body for POST /relay.
type RelayRequest struct {
	ChatID          int64  `json:"chat_id"`
	MessageThreadID int64  `json:"message_thread_id"` // Telegram forum topic ID (0 = main chat)
	Message         string `json:"message"`
	ImagePath       string `json:"image_path"` // optional: send photo from file path
}

func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	if s.notify == nil {
		writeError(w, http.StatusServiceUnavailable, "notifications not configured")
		return
	}

	var req RelayRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.ChatID == 0 {
		writeError(w, http.StatusBadRequest, "chat_id is required")
		return
	}
	if req.Message == "" && req.ImagePath == "" {
		writeError(w, http.StatusBadRequest, "message or image_path is required")
		return
	}

	// Send photo if image_path is provided.
	if req.ImagePath != "" && s.sendPhoto != nil {
		data, err := os.ReadFile(req.ImagePath)
		if err != nil {
			writeError(w, http.StatusBadRequest, "failed to read image: "+err.Error())
			return
		}
		slog.Info("rpc: relaying photo", "to_chat_id", req.ChatID, "thread_id", req.MessageThreadID, "path", req.ImagePath, "caption_len", len(req.Message))
		if err := s.sendPhoto(req.ChatID, req.MessageThreadID, data, req.Message); err != nil {
			relayFailed(w, req, err)
			return
		}
		// Log to target chat's store so Claude has context (don't send text to Telegram).
		if s.store != nil {
			if sess, err := s.store.GetSession(req.ChatID, req.MessageThreadID); err == nil && sess != nil {
				s.store.LogMessage(sess.ID, "assistant", "[Relayed photo] "+req.Message)
			}
		}
		writeJSON(w, map[string]any{"ok": true, "type": "photo"})
		return
	}

	slog.Info("rpc: relaying message", "to_chat_id", req.ChatID, "thread_id", req.MessageThreadID, "len", len(req.Message))

	// Route through bridge so Claude's session for the target chat has context.
	// This sends to Telegram AND adds to Claude's conversation history.
	var err error
	if s.relayToBridge != nil {
		err = s.relayToBridge(r.Context(), req.ChatID, req.MessageThreadID, req.Message)
	} else {
		err = s.notify(req.ChatID, req.MessageThreadID, req.Message)
	}
	if err != nil {
		relayFailed(w, req, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "type": "text"})
}

// relayFailed tells the caller the chat platform did not take the message, so
// an agent never reports a lost relay as delivered.
func relayFailed(w http.ResponseWriter, req RelayRequest, err error) {
	slog.Warn("rpc: relay failed", "to_chat_id", req.ChatID, "thread_id", req.MessageThreadID, "error", err)
	writeError(w, http.StatusBadGateway, "relay failed (nothing or only part of it was delivered): "+err.Error())
}

// ScheduleRequest is the JSON body for POST /schedule.
type ScheduleRequest struct {
	ChatID  int64  `json:"chat_id"`
	Type    string `json:"type"`    // "once" or "cron"
	At      string `json:"at"`      // RFC3339 or local datetime (for type=once)
	Cron    string `json:"cron"`    // cron expression (for type=cron)
	Message string `json:"message"` // schedule message/label; for mode=event: JSON {"kind": ..., "payload": {...}}
	Mode    string `json:"mode"`    // "notify", "prompt", or "event" (default: notify)
	TZ      string `json:"tz"`      // timezone override

	// Goal schedule (docs/DESIGN-AGENT-LOOPS.md step 2): with goal set, the
	// schedule is a project goal; see goals.go.
	Goal         string `json:"goal"`
	DoneCriteria string `json:"done_criteria"`
	Project      string `json:"project"`
	MaxRuns      int    `json:"max_runs"`
}

func (s *Server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store not available")
		return
	}

	var req ScheduleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Goal) != "" {
		s.createGoalSchedule(w, req)
		return
	}
	if req.DoneCriteria != "" || req.MaxRuns != 0 {
		writeError(w, http.StatusBadRequest, "done_criteria and max_runs belong to a goal: pass goal too")
		return
	}
	if req.Message == "" {
		writeError(w, http.StatusBadRequest, "message is required")
		return
	}
	mode := req.Mode
	if mode == "" {
		mode = "notify"
	}
	switch mode {
	case "notify":
		if req.ChatID == 0 {
			writeError(w, http.StatusBadRequest, "chat_id is required: a notify has to land in a chat")
			return
		}
	case "prompt":
		// chat_id 0 is the system chat: the turn runs, nothing is delivered.
		// That is what an agent wants for a reminder to ITSELF ("refresh my
		// progress phrases in two weeks") — a workspace task with no reader.
		// The daemon already treats a system-chat prompt this way; only this
		// check stood in the way.
	case scheduler.ModeEvent:
		// An event schedule delivers to the task queue, not a chat, so a chat
		// binding is optional (it lives in the payload when the consumer needs
		// one). The envelope is validated HERE so a malformed one is rejected
		// at registration instead of auto-pausing on its first fire.
		if _, _, err := scheduler.ParseEventMessage(req.Message); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "mode must be notify, prompt, or event")
		return
	}

	tz := req.TZ
	if tz == "" {
		tz = s.timezone
	}

	sched := &store.Schedule{
		ChatID:   req.ChatID,
		Label:    req.Message,
		Message:  req.Message,
		Timezone: tz,
		Mode:     mode,
		Enabled:  true,
	}

	switch req.Type {
	case "once":
		sched.Type = "once"
		sched.Schedule = req.At
		loc, _ := time.LoadLocation(tz)
		if loc == nil {
			loc = time.UTC
		}
		t, err := parseOnceAt(req.At, loc, time.Now())
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		sched.NextRunAt = t.UTC()
		if _, ok := relativeAt(req.At); ok {
			// The expression is part of the dedup key. "+30m" asked for again
			// later is a new reminder, so store the time it means.
			sched.Schedule = t.Format(time.RFC3339)
		}

	case "cron":
		if s.cronParse == nil {
			writeError(w, http.StatusServiceUnavailable, "scheduler not enabled")
			return
		}
		sched.Type = "cron"
		sched.Schedule = req.Cron
		cronExpr, err := s.cronParse(req.Cron)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid cron: "+err.Error())
			return
		}
		loc, _ := time.LoadLocation(tz)
		if loc == nil {
			loc = time.UTC
		}
		nextRun := cronExpr.Next(time.Now().In(loc)).UTC()
		if nextRun.IsZero() {
			writeError(w, http.StatusBadRequest, "cron expression has no next run time")
			return
		}
		sched.NextRunAt = nextRun

	default:
		writeError(w, http.StatusBadRequest, "type must be 'once' or 'cron'")
		return
	}

	// Idempotent registration (V3-T1): the same (chat, type, expression,
	// message) registered twice returns the EXISTING row instead of creating a
	// duplicate. This is the class that produced a duplicate recurring schedule
	// that had to be disabled by hand.
	id, created, err := s.store.UpsertScheduleByKey(sched)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to save schedule: "+err.Error())
		return
	}

	status := "existing"
	if created {
		status = "created"
	}

	loc, _ := time.LoadLocation(tz)
	if loc == nil {
		loc = time.UTC
	}
	resp := map[string]any{
		"id":       id,
		"type":     sched.Type,
		"created":  created,
		"status":   status,
		"next_run": sched.NextRunAt.Format("2006-01-02 15:04 UTC"),
		// Preview automates the standing "verify after creating" rule: a wrong
		// expression is visible right here instead of at the first missed fire.
		"next_runs": s.previewRuns(sched, loc, 3),
	}
	writeJSON(w, resp)
}

// previewRuns returns the next n fire times for a schedule, formatted in its
// resolved timezone. Exact occurrences — firing jitter is an implementation
// detail and is deliberately not shown.
func (s *Server) previewRuns(sched *store.Schedule, loc *time.Location, n int) []string {
	if sched.Type == "once" {
		return []string{sched.NextRunAt.In(loc).Format("2006-01-02 15:04 MST")}
	}
	if s.cronParse == nil {
		return nil
	}
	cronExpr, err := s.cronParse(sched.Schedule)
	if err != nil {
		return nil
	}
	out := make([]string, 0, n)
	t := time.Now().In(loc)
	for i := 0; i < n; i++ {
		t = cronExpr.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t.Format("2006-01-02 15:04 MST"))
	}
	return out
}

// relativeAt reads a time given as an offset from now ("+30m", "+1h30m").
func relativeAt(at string) (time.Duration, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(at), "+")
	if !ok {
		return 0, false
	}
	d, err := time.ParseDuration(rest)
	return d, err == nil && d > 0
}

// parseOnceAt resolves a one-shot schedule's --at value. Accepts the formats
// agents actually send (observed 400s in the rpc_calls ledger, V2-H49):
// RFC3339, "2006-01-02T15:04[:05]", "2006-01-02 15:04[:05]", and bare
// "15:04[:05]" (resolved to the NEXT occurrence in loc — today if still
// ahead, else tomorrow), and "+30m" or "+1h30m" from now, rounded up to the
// full minute. Rejects times in the past with an actionable
// message instead of silently creating a reminder that never fires.
func parseOnceAt(at string, loc *time.Location, now time.Time) (time.Time, error) {
	if at == "" {
		return time.Time{}, fmt.Errorf("at is required for type=once; accepted formats: RFC3339, \"2006-01-02 15:04\", \"15:04\" for the next occurrence, or \"+30m\" from now")
	}
	if d, ok := relativeAt(at); ok {
		t := now.Add(d).In(loc)
		if whole := t.Truncate(time.Minute); !whole.Equal(t) {
			t = whole.Add(time.Minute)
		}
		return t, nil
	}
	var t time.Time
	var err error
	if t, err = time.Parse(time.RFC3339, at); err != nil {
		layouts := []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04"}
		for _, l := range layouts {
			if t, err = time.ParseInLocation(l, at, loc); err == nil {
				break
			}
		}
	}
	if err != nil {
		// Bare clock time → next occurrence in loc.
		for _, l := range []string{"15:04:05", "15:04"} {
			c, cerr := time.Parse(l, at)
			if cerr != nil {
				continue
			}
			n := now.In(loc)
			t = time.Date(n.Year(), n.Month(), n.Day(), c.Hour(), c.Minute(), c.Second(), 0, loc)
			if !t.After(now) {
				t = t.AddDate(0, 0, 1)
			}
			err = nil
			break
		}
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid at time %q; accepted formats: RFC3339 (2026-07-23T21:00:00-07:00), \"2006-01-02 15:04\" (local to tz), bare \"15:04\" for the next occurrence, or \"+30m\" / \"+2h\" from now", at)
	}
	// A fully-dated time in the past would be saved and never fire — reject
	// loudly so the agent corrects it instead of the user losing a reminder.
	if t.Before(now.Add(-time.Minute)) {
		return time.Time{}, fmt.Errorf("at time %q resolves to the past (%s, now %s): give a future date-time, or bare \"15:04\" to mean the next occurrence", at, t.In(loc).Format("2006-01-02 15:04 MST"), now.In(loc).Format("2006-01-02 15:04 MST"))
	}
	return t, nil
}

// MemoryRequest is the JSON body for POST /memory.
type MemoryRequest struct {
	ChatID  int64    `json:"chat_id"`
	Action  string   `json:"action"`  // "remember" or "heartbeat-learning"
	Content string   `json:"content"` // memory content
	Kind    string   `json:"kind"`    // "semantic", "episodic", "procedural" (default: semantic)
	Tags    []string `json:"tags"`    // extra tags on top of provenance (e.g. "via:umbreonmini")
	// SourceUser/SourceKind: write provenance — the PERSON the memory
	// originated from and how (stated|observed|self|peer). A via:<agent> tag
	// forces peer mechanically so relayed knowledge keeps its lineage.
	SourceUser string `json:"source_user"`
	SourceKind string `json:"source_kind"`
}

func (s *Server) handleMemory(w http.ResponseWriter, r *http.Request) {
	if s.memory == nil {
		writeError(w, http.StatusServiceUnavailable, "memory not enabled")
		return
	}

	var req MemoryRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Content == "" {
		writeError(w, http.StatusBadRequest, "content is required")
		return
	}

	switch req.Action {
	case "remember":
		srcKind := req.SourceKind
		for _, t := range req.Tags {
			if strings.HasPrefix(t, "via:") {
				srcKind = "peer" // relayed by another agent, regardless of declaration
				break
			}
		}
		err := s.memory.StoreDirectiveTagged(r.Context(), req.ChatID, req.Content, req.Kind, req.Tags, req.SourceUser, srcKind)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to store: "+err.Error())
			return
		}
		slog.Info("rpc: stored memory", "chat_id", req.ChatID, "kind", req.Kind, "len", len(req.Content), "tags", req.Tags)
		writeJSON(w, map[string]any{"ok": true})

	case "heartbeat-learning":
		err := s.memory.StoreHeartbeatLearning(r.Context(), req.ChatID, req.Content)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to store: "+err.Error())
			return
		}
		slog.Info("rpc: stored heartbeat learning", "chat_id", req.ChatID, "len", len(req.Content))
		writeJSON(w, map[string]any{"ok": true})

	case "behavioral":
		err := s.memory.StoreBehavioralLearning(r.Context(), req.ChatID, req.Content)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to store: "+err.Error())
			return
		}
		slog.Info("rpc: stored behavioral learning", "chat_id", req.ChatID, "len", len(req.Content))
		writeJSON(w, map[string]any{"ok": true})

	default:
		writeError(w, http.StatusBadRequest, "action must be 'remember', 'heartbeat-learning', or 'behavioral'")
	}
}

// TaskRequest is the JSON body for POST /task.
// Supports both legacy background tasks (numeric ID) and new delegated tasks (string ID).
type TaskRequest struct {
	ChatID      int64  `json:"chat_id"`
	Action      string `json:"action"`      // create, complete, fail, list, status, post, board, claim, release
	ID          int64  `json:"id"`          // legacy background task ID (numeric)
	TaskID      string `json:"task_id"`     // delegated task ID (string hex)
	To          string `json:"to"`          // "self", or an agent's bot username, name or alias (create)
	Description string `json:"description"` // task description (create)
	Context     string `json:"context"`     // context summary (create)
	GoalID      string `json:"goal_id"`     // parent goal ID (create)
	Result      string `json:"result"`      // result text (complete/fail)
	Reason      string `json:"reason"`      // why (fail, release)
	TTLMinutes  int    `json:"ttl_minutes"` // shown as overdue after this long (create, post; default 60)
}

// notifyTask posts a line about a task between agents to the chat's ops thread,
// or to its main thread when it has none.
func (s *Server) notifyTask(chatID int64, msg string) {
	if err := s.notify(chatID, s.opsThreads[chatID], msg); err != nil {
		slog.Warn("rpc: task notice not sent", "chat_id", chatID, "thread_id", s.opsThreads[chatID], "error", err)
	}
}

func (s *Server) handleTask(w http.ResponseWriter, r *http.Request) {
	var req TaskRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	switch req.Action {
	case "complete":
		// The numeric-ID branch here served the /task backlog, retired with
		// its table. Delegation uses string task ids.
		if req.TaskID == "" {
			writeError(w, http.StatusBadRequest, "task_id is required")
			return
		}
		if s.taskStore == nil {
			writeError(w, http.StatusServiceUnavailable, "task store not available")
			return
		}
		if err := s.taskStore.CompleteTask(req.TaskID, req.Result); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to complete task: "+err.Error())
			return
		}
		slog.Info("rpc: completed delegated task", "task_id", req.TaskID, "by", s.botUsername)
		// Notify originator via Telegram if this is a cross-agent task.
		if t, err := s.taskStore.GetTask(req.TaskID); err == nil && t != nil && t.FromAgent != t.ToAgent && s.notify != nil && t.ChatID != 0 {
			preview := cutRunes(req.Result, 80)
			s.notifyTask(t.ChatID, fmt.Sprintf("✅ %s completed task %s: %s", s.botUsername, req.TaskID[:8], preview))
		}
		writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID})

	// --- New task system: create ---
	case "create":
		if s.taskStore == nil {
			writeError(w, http.StatusServiceUnavailable, "task store not available")
			return
		}
		if req.Description == "" {
			writeError(w, http.StatusBadRequest, "description is required")
			return
		}
		toAgent, err := config.ResolveAgent(req.To, s.botUsername, s.agents)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		fromAgent := s.botUsername
		if fromAgent == "" {
			fromAgent = "unknown"
		}
		taskID, err := s.taskStore.CreateTask(transcript.Task{
			ChatID:      req.ChatID,
			GoalID:      req.GoalID,
			FromAgent:   fromAgent,
			ToAgent:     toAgent,
			Description: req.Description,
			Context:     req.Context,
			TTLMinutes:  req.TTLMinutes,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to create task: "+err.Error())
			return
		}
		slog.Info("rpc: created task", "task_id", taskID, "from", fromAgent, "to", toAgent, "description", req.Description)
		// Send Telegram notification for cross-agent delegation.
		if toAgent != fromAgent && s.notify != nil && req.ChatID != 0 {
			desc := cutRunes(req.Description, 80)
			s.notifyTask(req.ChatID, fmt.Sprintf("📋 %s → @%s: %s", fromAgent, toAgent, desc))
		}
		writeJSON(w, map[string]any{"ok": true, "task_id": taskID})

	// --- New task system: fail ---
	case "fail":
		if s.taskStore == nil {
			writeError(w, http.StatusServiceUnavailable, "task store not available")
			return
		}
		if req.TaskID == "" {
			writeError(w, http.StatusBadRequest, "task_id is required")
			return
		}
		reason := req.Reason
		if reason == "" {
			reason = req.Result // accept either field
		}
		if err := s.taskStore.FailTask(req.TaskID, reason); err != nil {
			writeError(w, http.StatusInternalServerError, "failed to fail task: "+err.Error())
			return
		}
		slog.Info("rpc: failed task", "task_id", req.TaskID, "by", s.botUsername, "reason", reason)
		if t, err := s.taskStore.GetTask(req.TaskID); err == nil && t != nil && t.FromAgent != t.ToAgent && s.notify != nil && t.ChatID != 0 {
			s.notifyTask(t.ChatID, fmt.Sprintf("❌ Task %s failed: %s", req.TaskID[:8], reason))
		}
		writeJSON(w, map[string]any{"ok": true, "task_id": req.TaskID})

	// --- New task system: list ---
	case "list":
		if s.taskStore == nil {
			writeError(w, http.StatusServiceUnavailable, "task store not available")
			return
		}
		agent := s.botUsername
		if agent == "" {
			agent = req.To
		}
		pending, err := s.taskStore.PendingTasksFor(agent)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to list tasks: "+err.Error())
			return
		}
		var items []map[string]any
		for _, t := range pending {
			items = append(items, map[string]any{
				"id":          t.ID,
				"from":        t.FromAgent,
				"to":          t.ToAgent,
				"description": t.Description,
				"status":      t.Status,
				"goal_id":     t.GoalID,
				"created_at":  t.CreatedAt.Format(time.RFC3339),
				"overdue":     t.Overdue(time.Now()),
			})
		}
		writeJSON(w, map[string]any{"ok": true, "tasks": items, "count": len(items)})

	// --- New task system: status ---
	case "status":
		if s.taskStore == nil {
			writeError(w, http.StatusServiceUnavailable, "task store not available")
			return
		}
		if req.TaskID == "" {
			writeError(w, http.StatusBadRequest, "task_id is required")
			return
		}
		t, err := s.taskStore.GetTask(req.TaskID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to get task: "+err.Error())
			return
		}
		if t == nil {
			writeError(w, http.StatusNotFound, "task not found: "+req.TaskID)
			return
		}
		writeJSON(w, map[string]any{
			"ok":          true,
			"id":          t.ID,
			"from":        t.FromAgent,
			"to":          t.ToAgent,
			"description": t.Description,
			"context":     t.Context,
			"status":      t.Status,
			"result":      t.Result,
			"goal_id":     t.GoalID,
			"created_at":  t.CreatedAt.Format(time.RFC3339),
		})

	// --- Task board (docs/DESIGN-TASK-BOARD.md) ---
	case "post", "board", "claim", "release":
		if s.taskStore == nil {
			writeError(w, http.StatusServiceUnavailable, "task store not available")
			return
		}
		if s.botUsername == "" {
			writeError(w, http.StatusServiceUnavailable, "the task board needs agent.bot_username in the config")
			return
		}
		s.handleTaskBoard(w, req)

	default:
		writeError(w, http.StatusBadRequest, "action must be 'create', 'complete', 'fail', 'list', 'status', 'post', 'board', 'claim', or 'release'")
	}
}

// handleTaskBoard serves the actions on tasks open to any agent. None of them
// posts in a chat, and a posted task carries no chat id, so its result doesn't
// either: the poster gets it as an event.
func (s *Server) handleTaskBoard(w http.ResponseWriter, req TaskRequest) {
	if (req.Action == "claim" || req.Action == "release") && req.TaskID == "" {
		writeError(w, http.StatusBadRequest, "task_id is required")
		return
	}
	var err error
	switch req.Action {
	case "post":
		if strings.TrimSpace(req.Description) == "" {
			writeError(w, http.StatusBadRequest, "description is required")
			return
		}
		if req.To != "" {
			writeError(w, http.StatusBadRequest, "a posted task is open to any agent; use 'create' to give it to one")
			return
		}
		req.TaskID, err = s.taskStore.PostTask(transcript.Task{
			GoalID:      req.GoalID,
			FromAgent:   s.botUsername,
			Description: req.Description,
			Context:     req.Context,
			TTLMinutes:  req.TTLMinutes,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to post task: "+err.Error())
			return
		}
	case "claim":
		err = s.taskStore.ClaimTask(req.TaskID, s.botUsername)
	case "release":
		err = s.taskStore.ReleaseTask(req.TaskID, s.botUsername, req.Reason)
	case "board":
		open, held, err := s.taskStore.Board()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to read the board: "+err.Error())
			return
		}
		rows := func(tasks []transcript.Task) []map[string]any {
			out := []map[string]any{}
			for _, t := range tasks {
				out = append(out, map[string]any{
					"id":          t.ID,
					"from":        t.FromAgent,
					"to":          t.ToAgent,
					"description": t.Description,
					"context":     t.Context,
					"status":      t.Status,
					"age_minutes": int(time.Since(t.UpdatedAt).Minutes()),
					"overdue":     t.Overdue(time.Now()),
				})
			}
			return out
		}
		writeJSON(w, map[string]any{"ok": true, "open": rows(open), "held": rows(held)})
		return
	}
	if err != nil {
		status := http.StatusBadRequest
		var taken *transcript.TakenError
		if errors.As(err, &taken) {
			status = http.StatusConflict
		}
		writeError(w, status, err.Error())
		return
	}
	slog.Info("rpc: task board", "action", req.Action, "task_id", req.TaskID, "by", s.botUsername)
	out := map[string]any{"ok": true, "task_id": req.TaskID}
	if req.Action == "claim" {
		// The claimer needs all of it: earlier release reasons and where the
		// result should go are in the context.
		t, err := s.taskStore.GetTask(req.TaskID)
		if err != nil || t == nil {
			writeError(w, http.StatusInternalServerError, fmt.Sprintf("claimed %s, but could not read it back: %v", req.TaskID, err))
			return
		}
		out["from"], out["description"], out["context"] = t.FromAgent, t.Description, t.Context
	}
	writeJSON(w, out)
}

func (s *Server) handleSkillsReload(w http.ResponseWriter, r *http.Request) {
	if s.skillsReload == nil {
		writeError(w, http.StatusServiceUnavailable, "skills reload not configured")
		return
	}
	count, err := s.skillsReload()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "reload failed: "+err.Error())
		return
	}
	slog.Info("rpc: skills reloaded", "count", count)
	writeJSON(w, map[string]any{"ok": true, "count": count})
}

// SkillsLoadRequest is the JSON body for POST /skills-load.
type SkillsLoadRequest struct {
	Name string `json:"name"`
}

func (s *Server) handleSkillsLoad(w http.ResponseWriter, r *http.Request) {
	if s.skillsLoad == nil {
		writeError(w, http.StatusServiceUnavailable, "skills load not configured")
		return
	}
	var req SkillsLoadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	body, err := s.skillsLoad(req.Name)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, map[string]any{"ok": true, "name": req.Name, "body": body})
}

// HeartbeatLogRequest is the JSON body for POST /heartbeat-log.
type HeartbeatLogRequest struct {
	Limit int  `json:"limit"` // number of exchanges to return (default 10)
	Full  bool `json:"full"`  // if true, return full content (no truncation)
}

// HeartbeatLogEntry represents one heartbeat exchange in the system chat.
type HeartbeatLogEntry struct {
	Timestamp string `json:"timestamp"`
	Role      string `json:"role"`
	Kind      string `json:"kind"` // "regular", "deep", or "" for assistant
	Content   string `json:"content"`
}

func (s *Server) handleHeartbeatLog(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeError(w, http.StatusServiceUnavailable, "store not available")
		return
	}

	var req HeartbeatLogRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if req.Limit <= 0 {
		req.Limit = 10
	}

	// Find the system chat session (chat_id = 0, main thread)
	sess, err := s.store.GetSession(0, 0)
	if err != nil || sess == nil {
		writeJSON(w, map[string]any{
			"ok":      true,
			"entries": []HeartbeatLogEntry{},
			"note":    "no system chat session yet — heartbeats haven't fired",
		})
		return
	}

	// Get last N*2 messages (paired user/assistant) — limited to 200 total
	rawLimit := req.Limit * 2
	if rawLimit > 200 {
		rawLimit = 200
	}
	msgs, err := s.store.GetMessages(sess.ID, rawLimit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "get messages: "+err.Error())
		return
	}

	truncLen := 300
	if req.Full {
		truncLen = 4000
	}

	entries := make([]HeartbeatLogEntry, 0, len(msgs))
	for _, m := range msgs {
		entry := HeartbeatLogEntry{
			Timestamp: m.CreatedAt.Format(time.RFC3339),
			Role:      m.Role,
		}
		content := m.Content
		if m.Role == "user" {
			if strings.Contains(content, "[Heartbeat:deep]") {
				entry.Kind = "deep"
			} else if strings.Contains(content, "[Heartbeat]") {
				entry.Kind = "regular"
			}
		}
		entry.Content = cutRunes(content, truncLen)
		entries = append(entries, entry)
	}

	writeJSON(w, map[string]any{
		"ok":      true,
		"entries": entries,
		"count":   len(entries),
	})
}

// --- Helpers ---

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// handleSessionKill reaps the live CLI subprocess(es) for a chat inside the
// daemon's process manager. Without this the `shell session kill` CLI only
// deleted the DB row while the real subprocess kept serving stale state —
// which made a stale-OAuth recovery silently fail on 7/20.
func (s *Server) handleSessionKill(w http.ResponseWriter, r *http.Request) {
	if s.killSession == nil {
		writeError(w, http.StatusServiceUnavailable, "session kill not wired")
		return
	}
	var req struct {
		ChatID   int64 `json:"chat_id"`
		ThreadID int64 `json:"thread_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	killed := s.killSession(req.ChatID, req.ThreadID)
	slog.Info("rpc: session kill", "chat_id", req.ChatID, "thread_id", req.ThreadID, "killed", killed)
	writeJSON(w, map[string]any{"killed": killed})
}
