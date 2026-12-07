package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rcliao/shell/internal/bench"
	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/daemon"
	shellmcp "github.com/rcliao/shell/internal/mcp"
	"github.com/rcliao/shell/internal/memory"
	"github.com/rcliao/shell/internal/rpc"
	"github.com/rcliao/shell/internal/scheduler"
	"github.com/rcliao/shell/internal/search"
	"github.com/rcliao/shell/internal/skill"
	"github.com/rcliao/shell/internal/store"
	"github.com/rcliao/shell/internal/telegram"
	"github.com/spf13/cobra"
)

// drainTimeout bounds how long a restart waits for in-flight work. Sized to
// the longest legitimate turn (deep reflection beats, 5-8.5 min observed),
// because a budget shorter than that does not risk killing work — it
// guarantees it.
const drainTimeout = 15 * time.Minute

func main() {
	var verbose bool

	rootCmd := &cobra.Command{
		Use:   "shell",
		Short: "Telegram Bot to Claude Code CLI bridge",
	}
	rootCmd.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "Verbose output")

	// init command
	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize config directory and default config",
		RunE: func(cmd *cobra.Command, args []string) error {
			configDir := config.DefaultConfigDir()
			os.MkdirAll(configDir, 0755)
			fmt.Printf("Created %s\n", configDir)

			configPath := filepath.Join(configDir, "config.json")
			if _, err := os.Stat(configPath); os.IsNotExist(err) {
				cfg := config.Default()
				data, _ := json.MarshalIndent(cfg, "", "  ")
				os.WriteFile(configPath, data, 0644)
				fmt.Printf("Created %s\n", configPath)
			} else {
				fmt.Printf("Config already exists: %s\n", configPath)
			}

			fmt.Println("\nDone! Next steps:")
			fmt.Println("1. Create a Telegram bot via @BotFather")
			fmt.Println("2. Set TELEGRAM_BOT_TOKEN environment variable")
			fmt.Println("3. Add your Telegram user ID to allowed_users in config.json")
			fmt.Println("4. Run: shell daemon")
			return nil
		},
	}

	// daemon command
	var watch bool
	var configFlag string
	daemonCmd := &cobra.Command{
		Use:   "daemon",
		Short: "Start the Telegram bot daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			if verbose {
				slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
			}

			cfg := loadConfigFrom(configFlag)

			// Daemon file logging: the daemon writes its own log file so slog
			// is captured even when the process was launched with stdout/stderr
			// → /dev/null. Survives HUP re-exec (main() re-runs, reopens append).
			if logF, err := setupDaemonLogging(cfg.Daemon.LogFile, configFlag, verbose); err != nil {
				slog.Warn("daemon file logging setup failed", "error", err)
			} else if logF != nil {
				defer logF.Close()
			}

			if watch {
				cfg.Reload.Enabled = true
			}

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			d, err := daemon.New(cfg)
			if err != nil {
				return fmt.Errorf("init daemon: %w", err)
			}

			// SIGHUP → graceful restart (re-exec with same args)
			sighup := make(chan os.Signal, 1)
			signal.Notify(sighup, syscall.SIGHUP)
			go func() {
				<-sighup
				slog.Info("received SIGHUP, restarting")
				// Graceful drain: never exec over an in-flight turn — a
				// mid-turn restart kills the Claude subprocess and the
				// user's message is lost (7/13 16:09, 7/14 07:43).
				//
				// The budget must cover the LONGEST legitimate turn, not a
				// typical one. At 120s it did not: on 2026-08-01 a deep
				// reflection beat was 3.7 minutes in when a deploy arrived,
				// drain waited its two minutes and then killed it anyway
				// ("claude process failed: signal: killed", 340s of work
				// discarded). Deep beats run 5-8.5 minutes by design, so the
				// old budget guaranteed that outcome rather than risking it.
				// 15m sits above the scheduler's own 20m job timeout floor
				// minus a margin; a genuinely wedged turn is still bounded.
				d.Drain(drainTimeout)
				d.Shutdown()
				binary, err := os.Executable()
				if err != nil {
					slog.Error("restart: cannot resolve executable", "error", err)
					os.Exit(1)
				}
				if err := syscall.Exec(binary, os.Args, os.Environ()); err != nil {
					slog.Error("restart: exec failed", "error", err)
					os.Exit(1)
				}
			}()

			// Run blocks until ctx is cancelled (SIGINT/SIGTERM).
			// Shutdown synchronously after Run returns to avoid
			// racing context cancellation against pm restart loops.
			err = d.Run(ctx)
			if d.RestartPending() {
				// Run returned because Drain stopped the poller; the
				// SIGHUP goroutine owns shutdown+exec. Exiting here
				// would race the exec and kill the daemon for good.
				select {}
			}
			d.Shutdown()
			return err
		},
	}
	daemonCmd.Flags().BoolVarP(&watch, "watch", "w", false, "Enable live reload on source changes")
	daemonCmd.Flags().StringVar(&configFlag, "config", "", "Path to config file (default: ~/.shell/config.json)")

	// send command — one-shot test without Telegram
	sendCmd := &cobra.Command{
		Use:   "send [message]",
		Short: "Send a one-shot message to Claude (no Telegram)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if verbose {
				slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})))
			}

			cfg := loadConfig()
			message := args[0]

			binary := cfg.Claude.Binary
			if binary == "" {
				binary = "claude"
			}

			cliArgs := []string{"-p", message, "--output-format", "text"}
			if cfg.Claude.Model != "" {
				cliArgs = append(cliArgs, "--model", cfg.Claude.Model)
			}

			c := exec.Command(binary, cliArgs...)
			var stdout, stderr bytes.Buffer
			c.Stdout = &stdout
			c.Stderr = &stderr

			if err := c.Run(); err != nil {
				if stderr.Len() > 0 {
					return fmt.Errorf("claude: %w\n%s", err, stderr.String())
				}
				return fmt.Errorf("claude: %w", err)
			}

			fmt.Print(stdout.String())
			return nil
		},
	}

	// status command
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show active sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfig()
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			sessions, err := st.ListActiveSessions()
			if err != nil {
				return err
			}

			if len(sessions) == 0 {
				fmt.Println("No active sessions.")
				return nil
			}

			fmt.Printf("Active sessions: %d\n\n", len(sessions))
			for _, s := range sessions {
				topic := ""
				if s.MessageThreadID != 0 {
					topic = fmt.Sprintf("  Topic: %d\n", s.MessageThreadID)
				}
				fmt.Printf("  Chat ID: %d\n%s  Session: %s\n  Status: %s\n  Created: %s\n  Updated: %s\n\n",
					s.ChatID, topic, s.ProviderSessionID[:12]+"...", s.Status,
					s.CreatedAt.Format("2006-01-02 15:04:05"),
					s.UpdatedAt.Format("2006-01-02 15:04:05"),
				)
			}
			return nil
		},
	}

	// write-hygiene command — read the runtime confabulation ledger.
	var whSinceFlag string
	var whChatFlag int64
	var whConfigFlag string
	writeHygieneCmd := &cobra.Command{
		Use:   "write-hygiene",
		Short: "Report runtime write-hygiene (confabulation) stats from the ledger",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(whConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			var since time.Time
			if whSinceFlag != "" {
				d, perr := time.ParseDuration(whSinceFlag)
				if perr != nil {
					return fmt.Errorf("invalid --since %q: %w", whSinceFlag, perr)
				}
				since = time.Now().Add(-d)
			}

			h, err := st.GetWriteHygieneSummary(whChatFlag, since)
			if err != nil {
				return err
			}
			window := "all-time"
			if whSinceFlag != "" {
				window = "last " + whSinceFlag
			}
			fmt.Printf("Write-hygiene ledger (%s):\n\n", window)
			fmt.Printf("  Total persistence-relevant turns: %d\n", h.Total)
			fmt.Printf("  verified           %d\n", h.Verified)
			fmt.Printf("  verbal_save        %d  (claimed a write, none landed — confabulation)\n", h.VerbalSave)
			fmt.Printf("  silent_failure     %d  (write tool errored)\n", h.SilentFailure)
			fmt.Printf("  unclaimed_trigger  %d  (asked to persist, agent ignored)\n", h.UnclaimedTrigger)
			fmt.Printf("\n  Confabulation rate: %.1f%%  (verbal_save / claimed writes)\n",
				100*h.ConfabulationRate())
			if scored := h.Verified + h.VerbalSave + h.SilentFailure; scored > 0 {
				fmt.Printf("  Verified rate:      %.1f%%  (verified / claimed writes)\n",
					100*float64(h.Verified)/float64(scored))
			}
			return nil
		},
	}
	writeHygieneCmd.Flags().StringVar(&whSinceFlag, "since", "", "lookback window (e.g. 168h, 24h); empty = all-time")
	writeHygieneCmd.Flags().Int64Var(&whChatFlag, "chat", 0, "filter by chat ID (0 = all chats)")
	writeHygieneCmd.Flags().StringVar(&whConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/pikamini/config.json); default ~/.shell/config.json")

	// recall-hygiene command — read the runtime recall-grounding ledger (the
	// read-side twin of write-hygiene).
	var rhSinceFlag string
	var rhChatFlag int64
	var rhConfigFlag string
	recallHygieneCmd := &cobra.Command{
		Use:   "recall-hygiene",
		Short: "Report runtime recall-grounding stats from the ledger",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(rhConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			var since time.Time
			if rhSinceFlag != "" {
				d, perr := time.ParseDuration(rhSinceFlag)
				if perr != nil {
					return fmt.Errorf("invalid --since %q: %w", rhSinceFlag, perr)
				}
				since = time.Now().Add(-d)
			}

			h, err := st.GetRecallHygieneSummary(rhChatFlag, since)
			if err != nil {
				return err
			}
			window := "all-time"
			if rhSinceFlag != "" {
				window = "last " + rhSinceFlag
			}
			fmt.Printf("Recall-hygiene ledger (%s):\n\n", window)
			fmt.Printf("  Total recall-trigger turns: %d\n", h.Total)
			fmt.Printf("  grounded_recall    %d  (answer backed by a real read)\n", h.GroundedRecall)
			fmt.Printf("    ├─ active_read   %d  (agent queried a store: ghost/Notion/food-log)\n", h.ActiveRead)
			fmt.Printf("    └─ ghost_inject  %d  (bridge injected ghost memories behind the scenes)\n", h.GhostInject)
			fmt.Printf("  memory_recall      %d  (answered from chat memory, no read — risky)\n", h.MemoryRecall)
			fmt.Printf("\n  Ungrounded rate:   %.1f%%  (memory_recall / recall turns)\n",
				100*h.UngroundedRate())
			fmt.Printf("  Ghost coverage:    %.1f%%  (ghost_inject / grounded — how much ghost carries)\n",
				100*h.GhostCoverage())
			return nil
		},
	}
	recallHygieneCmd.Flags().StringVar(&rhSinceFlag, "since", "", "lookback window (e.g. 168h, 24h); empty = all-time")
	recallHygieneCmd.Flags().Int64Var(&rhChatFlag, "chat", 0, "filter by chat ID (0 = all chats)")
	recallHygieneCmd.Flags().StringVar(&rhConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/pikamini/config.json); default ~/.shell/config.json")

	// lesson-actions command — read-only view of the V2-H47 lesson-to-action
	// ledger: "[lesson-action]"-prefixed heartbeat learnings in the memory store.
	var laChatFlag int64
	var laConfigFlag string
	lessonActionsCmd := &cobra.Command{
		Use:   "lesson-actions [n]",
		Short: "List recent [lesson-action] ledger entries from deep-heartbeat lesson-to-action passes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n := 10
			if len(args) == 1 {
				v, perr := strconv.Atoi(args[0])
				if perr != nil || v <= 0 {
					return fmt.Errorf("invalid count %q: want a positive integer", args[0])
				}
				n = v
			}

			cfg := loadConfigFrom(laConfigFlag)
			mem, err := openMemoryFromConfig(cfg)
			if err != nil {
				return err
			}
			defer mem.Close()

			// Over-fetch: heartbeat learnings mix lesson-actions with regular
			// insights, so scan a wider window and filter by prefix.
			learnings, err := mem.ListHeartbeatLearnings(cmd.Context(), laChatFlag, n*10)
			if err != nil {
				return err
			}

			const prefix = "[lesson-action]"
			count := 0
			for _, l := range learnings {
				if !strings.HasPrefix(strings.TrimSpace(l.Content), prefix) {
					continue
				}
				if count == 0 {
					fmt.Printf("Recent lesson-actions (newest first, max %d):\n\n", n)
				}
				text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l.Content), prefix))
				if r := []rune(text); len(r) > 100 { // rune-safe: content may be CJK
					text = string(r[:100]) + "..."
				}
				fmt.Printf("  %s  %s\n", l.CreatedAt.Local().Format("2006-01-02 15:04"), text)
				count++
				if count >= n {
					break
				}
			}
			if count == 0 {
				fmt.Println("No [lesson-action] entries found. Deep heartbeats record one entry per acted-on lesson.")
			}
			return nil
		},
	}
	lessonActionsCmd.Flags().Int64Var(&laChatFlag, "chat", 0, "filter by chat ID (0 = agent-wide/system-chat entries)")
	lessonActionsCmd.Flags().StringVar(&laConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/pikamini/config.json); default ~/.shell/config.json")

	// job-runs command — read-only view of the V3-T1 fire ledger. Every fire
	// ATTEMPT lands here, including ones that died before spawning, so a
	// schedule that fires and fails is distinguishable from one that never
	// fired at all.
	var jrScheduleFlag int64
	var jrConfigFlag string
	jobRunsCmd := &cobra.Command{
		Use:   "job-runs [n]",
		Short: "List recent scheduler fire attempts from the job_runs ledger",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n := 20
			if len(args) == 1 {
				v, perr := strconv.Atoi(args[0])
				if perr != nil || v <= 0 {
					return fmt.Errorf("invalid count %q: want a positive integer", args[0])
				}
				n = v
			}

			cfg := loadConfigFrom(jrConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			runs, err := st.ListJobRuns(jrScheduleFlag, n)
			if err != nil {
				return err
			}
			if len(runs) == 0 {
				fmt.Println("No job runs recorded yet. Every schedule fire attempt appends one row here.")
				return nil
			}
			fmt.Printf("Recent job runs (newest first, max %d):\n\n", n)
			for _, r := range runs {
				label := r.Label
				if label == "" {
					label = "(no label)"
				}
				line := fmt.Sprintf("  %s  #%-4d %-19s %-12s %s",
					r.FiredAt.Local().Format("2006-01-02 15:04:05"),
					r.ScheduleID, r.Outcome, r.TriggerContext, label)
				fmt.Println(line)
				if r.ErrorMessage != "" {
					msg := r.ErrorMessage
					if len(msg) > 160 {
						msg = msg[:160] + "..."
					}
					fmt.Printf("        error: %s\n", msg)
				}
			}
			return nil
		},
	}
	// reflections command — read-only view of the deep-heartbeat journal.
	// Capture is automatic and nothing reads these rows back into a prompt, so
	// this command is the ONLY way to see what deep reflection actually
	// produces. That is its purpose: observe the corpus before designing
	// curation against it.
	var refConfigFlag string
	var refFullFlag bool
	reflectionsCmd := &cobra.Command{
		Use:   "reflections [n]",
		Short: "List captured deep-heartbeat reflections (read-only journal)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n := 20
			if len(args) == 1 {
				v, perr := strconv.Atoi(args[0])
				if perr != nil || v <= 0 {
					return fmt.Errorf("invalid count %q: want a positive integer", args[0])
				}
				n = v
			}
			cfg := loadConfigFrom(refConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			refs, err := st.ListReflections(n)
			if err != nil {
				return err
			}
			if len(refs) == 0 {
				fmt.Println("No reflections captured yet. Deep heartbeats fire every 6th beat; the journal fills from there.")
				return nil
			}
			fmt.Printf("Deep-heartbeat reflections (newest first, max %d):\n\n", n)
			for _, r := range refs {
				fmt.Printf("  #%-4d %s  beat=%-4d run=%-5d %-18s tools=%-3d %s\n",
					r.ID, r.CreatedAt.Local().Format("2006-01-02 15:04:05"),
					r.BeatCount, r.JobRunID, r.Model, r.ToolCalls, noopLabel(r.Noop))
				text := r.Text
				if !refFullFlag && len(text) > 240 {
					text = text[:240] + "..."
				}
				for _, line := range strings.Split(text, "\n") {
					if strings.TrimSpace(line) != "" {
						fmt.Printf("        %s\n", line)
					}
				}
				fmt.Println()
			}
			return nil
		},
	}
	reflectionsCmd.Flags().StringVar(&refConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json)")
	reflectionsCmd.Flags().BoolVar(&refFullFlag, "full", false, "print the full reflection text instead of a preview")

	// chat command — talk to the RUNNING agent from a terminal.
	//
	// `shell send` spawns a fresh `claude -p` and so reaches nobody: no
	// session, no memory, no skills. This goes through the queue as a
	// message.turn, so a CLI conversation lands in the same session a Telegram
	// one would, and is the first non-Telegram producer — which is what proves
	// intake is transport-agnostic rather than Telegram-shaped.
	var chatConfigFlag, chatSenderFlag string
	var chatChatIDFlag, chatThreadFlag int64
	var chatTimeoutFlag time.Duration
	chatCmd := &cobra.Command{
		Use:   "chat [message]",
		Short: "Send a message to the running agent and print its reply",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(chatConfigFlag)
			sockPath := filepath.Join(filepath.Dir(cfg.Daemon.PIDFile), "bridge.sock")
			client := &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			}}
			post := func(body map[string]any) (map[string]any, error) {
				b, _ := json.Marshal(body)
				resp, err := client.Post("http://unix/queue", "application/json", bytes.NewReader(b))
				if err != nil {
					return nil, fmt.Errorf("daemon not reachable at %s: %w", sockPath, err)
				}
				defer resp.Body.Close()
				var out map[string]any
				if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
					return nil, err
				}
				if msg, ok := out["error"].(string); ok {
					return nil, fmt.Errorf("%s", msg)
				}
				return out, nil
			}

			sender := chatSenderFlag
			if sender == "" {
				sender = "cli"
			}
			// A unique external id per invocation: re-running the command is a
			// new question, while a retried POST of the SAME id is not.
			external := fmt.Sprintf("%s-%d", sender, time.Now().UnixNano())
			created, err := post(map[string]any{
				"action": "chat", "prompt": args[0], "external_id": external,
				"chat_id": chatChatIDFlag, "thread_id": chatThreadFlag, "sender_name": sender,
			})
			if err != nil {
				return err
			}
			id := int64(created["id"].(float64))
			fmt.Fprintf(os.Stderr, "task %d queued; waiting for reply...\n", id)

			// Poll the task result. The reply grows as the turn streams, so
			// print only what is new — the same experience as watching it
			// arrive, without holding a connection the daemon would have to
			// keep alive across its own restarts.
			deadline := time.Now().Add(chatTimeoutFlag)
			printed := 0
			for time.Now().Before(deadline) {
				got, err := post(map[string]any{"action": "get", "id": id})
				if err != nil {
					return err
				}
				if r, ok := got["result"].(string); ok && len(r) > printed {
					fmt.Print(r[printed:])
					printed = len(r)
				}
				switch got["state"] {
				case "done":
					fmt.Println()
					return nil
				case "failed", "expired":
					fmt.Println()
					return fmt.Errorf("turn %s: %v", got["state"], got["last_error"])
				}
				time.Sleep(500 * time.Millisecond)
			}
			return fmt.Errorf("timed out after %s waiting for task %d (it may still be running: shell tasks)", chatTimeoutFlag, id)
		},
	}
	chatCmd.Flags().StringVar(&chatConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json)")
	chatCmd.Flags().StringVar(&chatSenderFlag, "sender", "cli", "sender name the agent sees")
	chatCmd.Flags().Int64Var(&chatChatIDFlag, "chat", 0, "chat id to converse in (0 = the system chat)")
	chatCmd.Flags().Int64Var(&chatThreadFlag, "thread", 0, "thread id within the chat")
	chatCmd.Flags().DurationVar(&chatTimeoutFlag, "timeout", 5*time.Minute, "how long to wait for the reply")

	// latency — the turn-path baseline. The e2e columns have recorded
	// owner-experienced timings since V2-H33, but nothing read them back, so
	// "did that refactor make replies slower?" has only ever been answerable
	// from memory. Capture a distribution before changing the turn path.
	var latencyConfigFlag, latencyWindowFlag string
	latencyCmd := &cobra.Command{
		Use:   "latency",
		Short: "Turn-path latency distribution (p50/p95/max) over a window",
		RunE: func(cmd *cobra.Command, args []string) error {
			window, perr := time.ParseDuration(latencyWindowFlag)
			if perr != nil {
				return fmt.Errorf("invalid --since %q: %w", latencyWindowFlag, perr)
			}
			cfg := loadConfigFrom(latencyConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			stats, err := st.TurnLatency(window)
			if err != nil {
				return err
			}
			if len(stats) == 0 || stats[0].Count == 0 {
				fmt.Printf("No stamped turns in the last %s.\n", latencyWindowFlag)
				return nil
			}
			fmt.Printf("Turn latency, last %s (unstamped turns excluded):\n\n", latencyWindowFlag)
			for _, s := range stats {
				fmt.Printf("  %s\n", s)
			}
			fmt.Printf("\n  recv_lag      Telegram receipt → handler entry\n")
			fmt.Printf("  lock_wait     waiting on the per-topic lock\n")
			fmt.Printf("  first_visible handler entry → first words on screen\n")
			fmt.Printf("  total         handler entry → final delivery\n")
			return nil
		},
	}
	latencyCmd.Flags().StringVar(&latencyConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json)")
	latencyCmd.Flags().StringVar(&latencyWindowFlag, "since", "168h", "lookback window (e.g. 24h, 168h)")

	// media verify — the archive is the only copy of a photo once Telegram's
	// temp file is gone, and until now nothing checked it. A truncated download
	// or half-finished move produced a file that listed fine and failed only
	// when a later turn tried to read it, months after the cause.
	var mediaConfigFlag string
	var mediaBackfillFlag bool
	mediaCmd := &cobra.Command{
		Use:   "media",
		Short: "Inspect the inbound photo archive",
	}
	mediaVerifyCmd := &cobra.Command{
		Use:   "verify",
		Short: "Re-digest every archived photo and report corrupt, missing or unverifiable ones",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(mediaConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			if mediaBackfillFlag {
				// Establishes a baseline for FUTURE damage only. It certifies
				// the bytes on disk today, which is all that can be known —
				// anything already corrupt is being blessed, and saying so
				// plainly matters more than the count.
				rows, berr := st.AllMedia()
				if berr != nil {
					return berr
				}
				var filled, skipped int
				for _, r := range rows {
					if r.SHA256 != "" {
						continue
					}
					sum, size, derr := store.FileDigest(r.Path)
					if derr != nil {
						skipped++
						continue
					}
					if ok, uerr := st.BackfillMediaDigest(r.ID, sum, size); uerr != nil {
						return uerr
					} else if ok {
						filled++
					}
				}
				fmt.Printf("Backfilled %d digest(s), skipped %d unreadable.\n", filled, skipped)
				fmt.Printf("These certify the bytes on disk NOW — they cannot detect damage that already happened.\n\n")
			}

			verdicts, err := st.VerifyMedia()
			if err != nil {
				return err
			}
			if len(verdicts) == 0 {
				fmt.Println("No archived media.")
				return nil
			}
			counts := map[string]int{}
			for _, v := range verdicts {
				counts[v.Status]++
				// Only the problems are worth listing; a clean archive should
				// print a summary line, not hundreds of OKs.
				if v.Status != store.MediaOK && v.Status != store.MediaUnverifiable {
					fmt.Printf("  %-10s #%-5d %s\n             %s\n", v.Status, v.Row.ID, v.Row.Path, v.Detail)
				}
			}
			fmt.Printf("\n%d archived: %d ok, %d corrupt, %d missing, %d unverifiable (pre-digest)\n",
				len(verdicts), counts[store.MediaOK], counts[store.MediaCorrupt],
				counts[store.MediaMissing], counts[store.MediaUnverifiable])
			// Non-zero exit on real damage so this can gate a backup or cron.
			if counts[store.MediaCorrupt] > 0 || counts[store.MediaMissing] > 0 {
				return fmt.Errorf("%d archived photo(s) failed verification", counts[store.MediaCorrupt]+counts[store.MediaMissing])
			}
			return nil
		},
	}
	mediaVerifyCmd.Flags().StringVar(&mediaConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json)")
	mediaVerifyCmd.Flags().BoolVar(&mediaBackfillFlag, "backfill", false, "Digest pre-existing photos first. Establishes a baseline for future damage; cannot detect damage already done")
	mediaCmd.AddCommand(mediaVerifyCmd)

	// tasks command — the queue's status surface. A durable queue nobody can
	// see is a queue nobody can trust: without this, "did that beat get
	// replayed or silently dropped?" has no answer short of raw SQL.
	var tasksConfigFlag, tasksStateFlag string
	tasksCmd := &cobra.Command{
		Use:   "tasks [n]",
		Short: "Show the durable task queue: state counts and recent tasks",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n := 20
			if len(args) == 1 {
				v, perr := strconv.Atoi(args[0])
				if perr != nil || v <= 0 {
					return fmt.Errorf("invalid count %q: want a positive integer", args[0])
				}
				n = v
			}
			cfg := loadConfigFrom(tasksConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			counts, err := st.CountTasksByState()
			if err != nil {
				return err
			}
			if len(counts) == 0 {
				fmt.Println("Task queue is empty. Scheduled fires enqueue here; nothing has run yet.")
				return nil
			}
			fmt.Print("Queue: ")
			for _, state := range []string{store.TaskQueued, store.TaskLeased, store.TaskDone, store.TaskFailed, store.TaskExpired} {
				fmt.Printf("%s=%d  ", state, counts[state])
			}
			fmt.Printf("\n\n")

			tasks, err := st.ListTasks(tasksStateFlag, n)
			if err != nil {
				return err
			}
			for _, t := range tasks {
				age := time.Since(t.EnqueuedAt).Round(time.Second)
				fmt.Printf("  #%-5d %-14s %-9s %-16s try=%d/%d  %s ago\n",
					t.ID, t.Kind, t.State, t.PartitionKey, t.Attempts, t.MaxAttempts, age)
				if t.LastError != "" {
					fmt.Printf("        %s\n", t.LastError)
				}
			}
			return nil
		},
	}
	tasksCmd.Flags().StringVar(&tasksConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json)")
	tasksCmd.Flags().StringVar(&tasksStateFlag, "state", "", "filter by state: queued, leased, done, failed, expired")

	jobRunsCmd.Flags().Int64Var(&jrScheduleFlag, "schedule", 0, "filter by schedule ID (0 = all schedules)")
	jobRunsCmd.Flags().StringVar(&jrConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json); default ~/.shell/config.json")

	// schedules command — read-only schedule inventory with the next 3 fires.
	// Automates the standing "verify against the DB after creating" rule.
	var schConfigFlag string
	var schAllFlag bool
	schedulesCmd := &cobra.Command{
		Use:   "schedules",
		Short: "List schedules with their next 3 fire times, enabled state, and pause reason",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(schConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			list, err := st.ListAllSchedules(!schAllFlag)
			if err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Println("No schedules.")
				return nil
			}
			now := time.Now().UTC()
			for _, sc := range list {
				state := "enabled"
				if !sc.Enabled {
					state = "disabled"
					if sc.PausedReason != "" {
						state = "paused:" + sc.PausedReason
					}
				}
				label := sc.Label
				if label == "" {
					label = "(no label)"
				}
				fmt.Printf("#%-4d %-9s %-10s %s\n", sc.ID, sc.Type, state, label)
				fmt.Printf("      expr: %s  tz: %s  chat: %d\n", sc.Schedule, stringOr(sc.Timezone, "UTC"), sc.ChatID)
				runs, rerr := scheduler.NextRuns(sc.Type, sc.Schedule, sc.Timezone, sc.NextRunAt, now, 3)
				if rerr != nil {
					fmt.Printf("      next: unresolvable (%s)\n", rerr)
				} else if len(runs) == 0 {
					fmt.Printf("      next: none\n")
				} else {
					parts := make([]string, 0, len(runs))
					for _, t := range runs {
						parts = append(parts, t.Format("2006-01-02 15:04 MST"))
					}
					fmt.Printf("      next: %s\n", strings.Join(parts, " | "))
				}
				if sc.LastSuccessAt != nil {
					fmt.Printf("      last success: %s\n", sc.LastSuccessAt.Local().Format("2006-01-02 15:04"))
				} else {
					fmt.Printf("      last success: never\n")
				}
				fmt.Println()
			}
			return nil
		},
	}
	schedulesCmd.Flags().StringVar(&schConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/<agent>/config.json); default ~/.shell/config.json")
	schedulesCmd.Flags().BoolVar(&schAllFlag, "all", false, "include disabled/paused schedules")

	// eval command — the owner-fitness scorecard (V2-H31).
	var evSinceFlag, evConfigFlag string
	var evJSONFlag bool
	evalCmd := &cobra.Command{
		Use:   "eval",
		Short: "Owner-fitness scorecard: corrections, brevity, recall, delivery, latency (numbers only)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(evConfigFlag)
			window := 7 * 24 * time.Hour
			if evSinceFlag != "" {
				d, perr := time.ParseDuration(evSinceFlag)
				if perr != nil {
					return fmt.Errorf("invalid --since %q: %w", evSinceFlag, perr)
				}
				window = d
			}
			until := time.Now()
			agent := cfg.Agent.BotUsername
			if agent == "" {
				agent = "default"
			}
			rep, err := bench.OwnerEval(cfg.Store.DBPath, agent, until.Add(-window), until)
			if err != nil {
				return err
			}
			if evJSONFlag {
				out, err := bench.OwnerEvalJSON(rep)
				if err != nil {
					return err
				}
				fmt.Println(string(out))
				return nil
			}
			fmt.Print(bench.FormatOwnerEval(rep))
			return nil
		},
	}
	evalCmd.Flags().StringVar(&evSinceFlag, "since", "", "lookback window (default 168h)")
	evalCmd.Flags().BoolVar(&evJSONFlag, "json", false, "emit redaction-safe JSON snapshot")
	evalCmd.Flags().StringVar(&evConfigFlag, "config", "", "agent config path (default ~/.shell/config.json)")

	// context command — live system-prompt manifest from the running daemon.
	var cxChatFlag int64
	var cxFullFlag bool
	var cxConfigFlag string
	contextCmd := &cobra.Command{
		Use:   "context",
		Short: "Show the live composed system prompt per component (from the running daemon)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(cxConfigFlag)
			sockPath := filepath.Join(filepath.Dir(cfg.Daemon.PIDFile), "bridge.sock")
			client := &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			}}
			url := fmt.Sprintf("http://unix/context?chat_id=%d", cxChatFlag)
			if cxFullFlag {
				url += "&full=1"
			}
			resp, err := client.Get(url)
			if err != nil {
				return fmt.Errorf("daemon not reachable at %s: %w", sockPath, err)
			}
			defer resp.Body.Close()
			var out struct {
				Components []struct {
					Name      string `json:"name"`
					Chars     int    `json:"chars"`
					EstTokens int    `json:"est_tokens"`
				} `json:"components"`
				FullText string `json:"full_text"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				return err
			}
			fmt.Printf("Live system-prompt manifest (chat %d):\n\n", cxChatFlag)
			fmt.Printf("  %-22s %10s %12s\n", "COMPONENT", "CHARS", "EST TOKENS")
			for _, c := range out.Components {
				fmt.Printf("  %-22s %10d %12d\n", c.Name, c.Chars, c.EstTokens)
			}
			fmt.Println("\n  (excludes CLI baseline + MCP tool schemas — not shell-authored)")
			if cxFullFlag {
				fmt.Println("\n===== FULL TEXT =====")
				fmt.Println(out.FullText)
			}
			return nil
		},
	}
	contextCmd.Flags().Int64Var(&cxChatFlag, "chat", 0, "chat ID to compose for (0 = default profile)")
	contextCmd.Flags().BoolVar(&cxFullFlag, "full", false, "print the full composed text")
	contextCmd.Flags().StringVar(&cxConfigFlag, "config", "", "agent config path")

	// tool-usage command — read the per-exchange tool-call ledger.
	var tuSinceFlag string
	var tuChatFlag int64
	var tuConfigFlag string
	toolUsageCmd := &cobra.Command{
		Use:   "tool-usage",
		Short: "Report tool-call counts and failure rates from the ledger",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(tuConfigFlag)
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			var since time.Time
			if tuSinceFlag != "" {
				d, perr := time.ParseDuration(tuSinceFlag)
				if perr != nil {
					return fmt.Errorf("invalid --since %q: %w", tuSinceFlag, perr)
				}
				since = time.Now().Add(-d)
			}

			rows, err := st.GetToolUsageSummary(tuChatFlag, since)
			if err != nil {
				return err
			}
			window := "all-time"
			if tuSinceFlag != "" {
				window = "last " + tuSinceFlag
			}
			fmt.Printf("Tool-use ledger (%s):\n\n", window)
			if len(rows) == 0 {
				fmt.Println("  no tool calls recorded (ledger started with this build)")
				return nil
			}
			fmt.Printf("  %-40s %7s %7s %8s %8s %8s  %s\n", "TOOL", "CALLS", "FAILED", "P50", "P95", "MAX", "LAST USED")
			var calls, failed int64
			for _, r := range rows {
				dur := func(ms int64) string {
					if r.Timed == 0 {
						return "-"
					}
					return fmtMs(ms)
				}
				fmt.Printf("  %-40s %7d %7d %8s %8s %8s  %s\n", r.Name, r.Calls, r.Failed,
					dur(r.P50Ms), dur(r.P95Ms), dur(r.MaxMs), r.LastUsed)
				calls += r.Calls
				failed += r.Failed
			}
			fmt.Printf("\n  Total: %d calls, %d failed (%.1f%%)\n", calls, failed,
				100*float64(failed)/float64(max(calls, 1)))

			// Skill-script RPC ledger — the other half of the tool-infra
			// surface (Bash skill scripts hitting bridge.sock).
			rpcRows, err := st.GetRPCUsageSummary(since)
			if err == nil && len(rpcRows) > 0 {
				fmt.Printf("\nSkill-script RPC ledger (%s):\n\n", window)
				fmt.Printf("  %-40s %7s %7s %8s %8s %8s  %s\n", "ENDPOINT", "CALLS", "ERRORS", "P50", "P95", "MAX", "LAST USED")
				for _, r := range rpcRows {
					fmt.Printf("  %-40s %7d %7d %8s %8s %8s  %s\n", r.Endpoint, r.Calls, r.Errors,
						fmtMs(r.P50Ms), fmtMs(r.P95Ms), fmtMs(r.MaxMs), r.LastUsed)
				}
			}
			return nil
		},
	}
	toolUsageCmd.Flags().StringVar(&tuSinceFlag, "since", "", "lookback window (e.g. 168h, 24h); empty = all-time")
	toolUsageCmd.Flags().Int64Var(&tuChatFlag, "chat", 0, "filter by chat ID (0 = all chats)")
	toolUsageCmd.Flags().StringVar(&tuConfigFlag, "config", "", "agent config path (e.g. ~/.shell/agents/pikamini/config.json); default ~/.shell/config.json")

	// a2a command group — develop/test agent-to-agent hand-off detection and
	// inspect the pipeline WITHOUT touching a live daemon or the family group.
	a2aCmd := &cobra.Command{Use: "a2a", Short: "Agent-to-agent conversation dev/test tools"}

	var a2aCheckConfig string
	a2aCheckCmd := &cobra.Command{
		Use:   "check [reply text]",
		Short: "Dry-run: would this reply hand off to a peer agent? (no daemon touch)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfigFrom(a2aCheckConfig)
			self := cfg.Agent.BotUsername
			peers := loadPeerAgentsForCLI(cfg.Agent.PeerBots)
			if len(peers) == 0 {
				fmt.Printf("⚠ no peer agents found for %s (peer_bots=%v). Check --config points at an agent config.\n", self, cfg.Agent.PeerBots)
			}
			text := strings.Join(args, " ")
			m := bridge.DetectPeerAddress(text, peers, self)
			fmt.Printf("reply: %q\n", text)
			fmt.Printf("self:  %s\n", self)
			fmt.Printf("peers: ")
			for i, p := range peers {
				if i > 0 {
					fmt.Print(", ")
				}
				fmt.Printf("%s%v", p.Name, p.Aliases)
			}
			fmt.Println()
			if m == nil {
				fmt.Println("→ NO hand-off (stays in the group as a normal reply)")
			} else {
				fmt.Printf("→ HAND-OFF to %s (@%s) — matched alias %q via %s\n", m.Name, m.BotUsername, m.Alias, m.Reason)
			}
			return nil
		},
	}
	a2aCheckCmd.Flags().StringVar(&a2aCheckConfig, "config", "", "agent config path (whose peers/aliases to check against)")

	a2aEventsCmd := &cobra.Command{
		Use:   "events",
		Short: "Show recent a2a.message events in the shared store (the hand-off pipeline)",
		RunE: func(cmd *cobra.Command, args []string) error {
			path := filepath.Join(config.DefaultConfigDir(), "shared", "tasks.db")
			db, err := sql.Open("sqlite", path+"?mode=ro")
			if err != nil {
				return err
			}
			defer db.Close()
			rows, err := db.Query(`SELECT id, target, payload, created_at, consumed_at FROM events WHERE event_type='a2a.message' ORDER BY id DESC LIMIT 20`)
			if err != nil {
				return err
			}
			defer rows.Close()
			n := 0
			for rows.Next() {
				var id int64
				var target, payload, created string
				var consumed sql.NullString
				if err := rows.Scan(&id, &target, &payload, &created, &consumed); err != nil {
					return err
				}
				status := "PENDING"
				if consumed.Valid {
					status = "consumed " + consumed.String
				}
				fmt.Printf("#%d → %s [%s]\n   %s\n   at %s\n", id, target, status, payload, created)
				n++
			}
			if n == 0 {
				fmt.Println("no a2a.message events yet — no hand-off has crossed over.")
			}
			return nil
		},
	}
	a2aCmd.AddCommand(a2aCheckCmd, a2aEventsCmd)

	// route-check — full e2e dry-run: runs the REAL RouteDecision for BOTH
	// agents against a message and shows who actually responds (name-address,
	// @mention, and 3-way domain routing all together). No daemon touch.
	var routeConfig string
	routeCheckCmd := &cobra.Command{
		Use:   "route-check [message]",
		Short: "Dry-run: exactly which agent(s) answer this group message? (no daemon touch)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args, " ")
			agents := loadAllAgentConfigsForCLI() // name, aliases, group_domain per agent
			fmt.Printf("message: %q\n", text)
			fmt.Printf("classified domain: %s\n", telegram.ClassifyGroupDomain(text))
			var responders []string
			for _, a := range agents {
				var peerAliases []string
				for _, other := range agents {
					if other.name != a.name {
						peerAliases = append(peerAliases, lowerAll(other.aliases)...)
					}
				}
				handle, reason := telegram.RouteDecision(telegram.RouteInput{
					Text: text, MyAliases: lowerAll(a.aliases), PeerAliases: peerAliases, MyDomain: a.domain,
				})
				mark := "quiet "
				if handle {
					mark = "ANSWER"
					responders = append(responders, a.name)
				}
				fmt.Printf("  %-14s [%s]  (%s)\n", a.name, mark, reason)
			}
			fmt.Printf("→ responders: %s\n", strings.Join(responders, ", "))
			return nil
		},
	}
	routeCheckCmd.Flags().StringVar(&routeConfig, "config", "", "agent config path (an agent whose peers to load)")
	a2aCmd.AddCommand(routeCheckCmd)

	// session command group — persistent --config flag lets all subcommands
	// target a specific agent's DB (e.g. ~/.shell/agents/pikamini/config.json).
	// Without it, session commands load ~/.shell/config.json which in a
	// multi-agent setup points at an unrelated DB.
	var sessionConfigFlag string
	sessionCmd := &cobra.Command{
		Use:   "session",
		Short: "Manage sessions",
	}
	sessionCmd.PersistentFlags().StringVar(&sessionConfigFlag, "config", "",
		"Path to agent config (default: ~/.shell/config.json)")
	loadSessionConfig := func() config.Config { return loadConfigFrom(sessionConfigFlag) }

	sessionListCmd := &cobra.Command{
		Use:   "list",
		Short: "List all sessions",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadSessionConfig()
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			sessions, err := st.ListActiveSessions()
			if err != nil {
				return err
			}

			if len(sessions) == 0 {
				fmt.Println("No sessions.")
				return nil
			}

			for _, s := range sessions {
				fmt.Printf("%d\t%d\t%s\t%s\t%s\n",
					s.ChatID, s.MessageThreadID, s.ProviderSessionID[:12], s.Status,
					s.UpdatedAt.Format("2006-01-02 15:04"),
				)
			}
			return nil
		},
	}

	sessionKillCmd := &cobra.Command{
		Use:   "kill <chat-id>",
		Short: "Kill a session by chat ID",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadSessionConfig()
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			var chatID int64
			if _, err := fmt.Sscanf(args[0], "%d", &chatID); err != nil {
				return fmt.Errorf("invalid chat ID: %s", args[0])
			}

			// Reap the LIVE subprocesses via the daemon's own process
			// manager. Building a manager here would create an empty one and
			// silently no-op — which is exactly what happened on 7/20: the DB
			// rows were deleted while the real subprocesses kept serving a
			// dead OAuth token, so the "recovery" changed nothing.
			sockPath := filepath.Join(filepath.Dir(cfg.Daemon.PIDFile), "bridge.sock")
			client := &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			}}
			body, _ := json.Marshal(map[string]any{"chat_id": chatID, "thread_id": -1})
			reaped := -1
			resp, err := client.Post("http://unix/session-kill", "application/json", bytes.NewReader(body))
			if err != nil {
				// No daemon running: nothing holds a subprocess, so clearing
				// the rows below is the whole job. Say so rather than implying
				// a process was killed.
				fmt.Printf("daemon not reachable at %s — clearing stored session rows only\n", sockPath)
			} else {
				defer resp.Body.Close()
				var out struct {
					Killed int `json:"killed"`
				}
				if json.NewDecoder(resp.Body).Decode(&out) == nil {
					reaped = out.Killed
				}
			}

			if err := st.DeleteSession(chatID, -1); err != nil {
				return err
			}

			if reaped >= 0 {
				fmt.Printf("Killed session for chat %d (%d live subprocess(es) reaped)\n", chatID, reaped)
			} else {
				fmt.Printf("Killed session for chat %d (rows cleared; no daemon to reap)\n", chatID)
			}
			return nil
		},
	}

	// restart command
	restartCmd := &cobra.Command{
		Use:   "restart",
		Short: "Send SIGHUP to running daemon (graceful restart)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfig()
			pid, err := daemon.ReadPID(cfg.Daemon.PIDFile)
			if err != nil {
				return fmt.Errorf("cannot read PID file %s: %w", cfg.Daemon.PIDFile, err)
			}
			// Check if process is alive
			if err := syscall.Kill(pid, 0); err != nil {
				return fmt.Errorf("daemon (pid %d) is not running: %w", pid, err)
			}
			if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
				return fmt.Errorf("failed to send SIGHUP to pid %d: %w", pid, err)
			}
			fmt.Printf("Sent SIGHUP to daemon (pid %d) — restarting\n", pid)
			return nil
		},
	}

	// stop command
	stopCmd := &cobra.Command{
		Use:   "stop",
		Short: "Send SIGTERM to running daemon (graceful shutdown)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadConfig()
			pid, err := daemon.ReadPID(cfg.Daemon.PIDFile)
			if err != nil {
				return fmt.Errorf("cannot read PID file %s: %w", cfg.Daemon.PIDFile, err)
			}
			if err := syscall.Kill(pid, 0); err != nil {
				return fmt.Errorf("daemon (pid %d) is not running: %w", pid, err)
			}
			if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
				return fmt.Errorf("failed to send SIGTERM to pid %d: %w", pid, err)
			}
			// Poll for process exit (up to 5 seconds)
			for i := 0; i < 50; i++ {
				time.Sleep(100 * time.Millisecond)
				if err := syscall.Kill(pid, 0); err != nil {
					fmt.Printf("Daemon (pid %d) stopped\n", pid)
					return nil
				}
			}
			fmt.Printf("Sent SIGTERM to daemon (pid %d) — still shutting down\n", pid)
			return nil
		},
	}

	// search command — web search for use by Claude via Bash
	var (
		searchCount     int
		searchFreshness string
		searchCountry   string
		searchJSON      bool
	)
	searchCmd := &cobra.Command{
		Use:   "search <query>",
		Short: "Web search (Brave/Tavily/DuckDuckGo)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			query := strings.Join(args, " ")

			cfg := loadConfig()
			config.OpenSecretStore(cfg.Secrets)
			defer config.CloseSecretStore()

			braveKey := cfg.Secret("BRAVE_SEARCH_API_KEY")
			tavilyKey := cfg.Secret("TAVILY_API_KEY")

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			resp, err := search.Search(ctx, braveKey, tavilyKey, search.Options{
				Query:     query,
				Count:     searchCount,
				Freshness: searchFreshness,
				Country:   searchCountry,
			})
			if err != nil {
				return err
			}

			if searchJSON {
				data, err := json.MarshalIndent(resp, "", "  ")
				if err != nil {
					return err
				}
				fmt.Println(string(data))
			} else {
				fmt.Print(search.Markdown(resp))
			}
			return nil
		},
	}
	searchCmd.Flags().IntVarP(&searchCount, "num", "n", 5, "Number of results")
	searchCmd.Flags().StringVarP(&searchFreshness, "freshness", "f", "", "Time filter: pd (24h), pw (7d), pm (31d), py (1yr)")
	searchCmd.Flags().StringVar(&searchCountry, "country", "", "Country code (e.g. us, jp)")
	searchCmd.Flags().BoolVar(&searchJSON, "json", false, "Output as JSON")

	// pairing command group
	pairingCmd := &cobra.Command{
		Use:   "pairing",
		Short: "Manage pairing requests and allowlist",
	}

	pairingListCmd := &cobra.Command{
		Use:   "list",
		Short: "List pending pairing requests",
		RunE: func(cmd *cobra.Command, args []string) error {
			configDir := config.DefaultConfigDir()
			pairingPath := filepath.Join(configDir, "pairing.json")

			requests, err := telegram.LoadPendingFromFile(pairingPath)
			if err != nil {
				return fmt.Errorf("load pending requests: %w", err)
			}

			if len(requests) == 0 {
				fmt.Println("No pending pairing requests.")
				return nil
			}

			fmt.Printf("Pending pairing requests: %d\n\n", len(requests))
			for _, req := range requests {
				name := req.FirstName
				if req.LastName != "" {
					name += " " + req.LastName
				}
				username := ""
				if req.Username != "" {
					username = " (@" + req.Username + ")"
				}
				fmt.Printf("  Code: %s\n  User: %s%s (ID: %d)\n  Chat: %d\n  Created: %s\n\n",
					req.Code, name, username, req.UserID, req.ChatID, req.CreatedAt)
			}
			return nil
		},
	}

	pairingApproveCmd := &cobra.Command{
		Use:   "approve <code>",
		Short: "Approve a pending pairing request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			configDir := config.DefaultConfigDir()
			pairingPath := filepath.Join(configDir, "pairing.json")
			allowlistStore := telegram.NewAllowlistStore(filepath.Join(configDir, "allowlist.json"))

			code := strings.ToUpper(strings.TrimSpace(args[0]))
			req, err := telegram.ApproveFromFile(pairingPath, allowlistStore, code)
			if err != nil {
				return err
			}

			name := req.FirstName
			if req.LastName != "" {
				name += " " + req.LastName
			}
			username := ""
			if req.Username != "" {
				username = " (@" + req.Username + ")"
			}
			fmt.Printf("Approved: %s%s (ID: %d)\n", name, username, req.UserID)
			return nil
		},
	}

	pairingAllowlistCmd := &cobra.Command{
		Use:   "allowlist",
		Short: "List approved users from the dynamic allowlist",
		RunE: func(cmd *cobra.Command, args []string) error {
			configDir := config.DefaultConfigDir()
			allowlistStore := telegram.NewAllowlistStore(filepath.Join(configDir, "allowlist.json"))

			users, err := allowlistStore.ListApproved()
			if err != nil {
				return fmt.Errorf("load allowlist: %w", err)
			}

			if len(users) == 0 {
				fmt.Println("No approved users in dynamic allowlist.")
				return nil
			}

			fmt.Printf("Approved users: %d\n\n", len(users))
			for _, u := range users {
				username := ""
				if u.Username != "" {
					username = " (@" + u.Username + ")"
				}
				fmt.Printf("  %s%s (ID: %d) — approved %s\n",
					u.FirstName, username, u.UserID, u.ApprovedAt)
			}
			return nil
		},
	}

	pairingRevokeCmd := &cobra.Command{
		Use:   "revoke <user-id>",
		Short: "Revoke a user from the dynamic allowlist",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			configDir := config.DefaultConfigDir()
			allowlistStore := telegram.NewAllowlistStore(filepath.Join(configDir, "allowlist.json"))

			var userID int64
			if _, err := fmt.Sscanf(args[0], "%d", &userID); err != nil {
				return fmt.Errorf("invalid user ID: %s", args[0])
			}

			if err := allowlistStore.Remove(userID); err != nil {
				return err
			}
			fmt.Printf("Revoked user ID %d\n", userID)
			return nil
		},
	}

	// mcp command — MCP stdio server for Claude CLI
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run MCP server on stdio (used by Claude CLI)",
		RunE: func(cmd *cobra.Command, args []string) error {
			sockPath := os.Getenv("SHELL_BRIDGE_SOCK")
			if sockPath == "" {
				sockPath = rpc.DefaultSocketPath()
			}
			return shellmcp.Serve(context.Background(), sockPath)
		},
	}

	pairingCmd.AddCommand(pairingListCmd, pairingApproveCmd, pairingAllowlistCmd, pairingRevokeCmd)
	sessionRotateCmd := &cobra.Command{
		Use:   "rotate <chat-id> [thread-id]",
		Short: "Flag a session for rotation on its next turn",
		Args:  cobra.RangeArgs(1, 2),
		Long: `Sets the rotate_pending flag on the given session. The next message in that
chat will close the current generation (summarizing the tail and packing
relevant memories into session_summaries) and start a fresh one with a
rebuilt system prompt. See docs/SESSION-LIFECYCLE.md.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadSessionConfig()
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			var chatID int64
			if _, err := fmt.Sscanf(args[0], "%d", &chatID); err != nil {
				return fmt.Errorf("invalid chat ID: %s", args[0])
			}
			var threadID int64
			if len(args) == 2 {
				if _, err := fmt.Sscanf(args[1], "%d", &threadID); err != nil {
					return fmt.Errorf("invalid thread ID: %s", args[1])
				}
			}

			if err := st.SetRotatePending(chatID, threadID, "manual"); err != nil {
				return err
			}
			fmt.Printf("Flagged chat %d thread %d for rotation on next turn.\n", chatID, threadID)
			return nil
		},
	}

	var sessionInspectFull bool
	sessionInspectCmd := &cobra.Command{
		Use:   "inspect <chat-id> [thread-id]",
		Short: "Show lifecycle details for a session (generation, hash, age, flags)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := loadSessionConfig()
			st, err := store.Open(cfg.Store.DBPath)
			if err != nil {
				return err
			}
			defer st.Close()

			var chatID int64
			if _, err := fmt.Sscanf(args[0], "%d", &chatID); err != nil {
				return fmt.Errorf("invalid chat ID: %s", args[0])
			}
			var threadID int64
			if len(args) == 2 {
				if _, err := fmt.Sscanf(args[1], "%d", &threadID); err != nil {
					return fmt.Errorf("invalid thread ID: %s", args[1])
				}
			}

			sess, err := st.GetSession(chatID, threadID)
			if err != nil {
				return err
			}
			if sess == nil {
				fmt.Printf("No session for chat %d thread %d.\n", chatID, threadID)
				return nil
			}

			hashShort := sess.PrefixHash
			if len(hashShort) > 12 {
				hashShort = hashShort[:12]
			}
			uuidShort := sess.ProviderSessionID
			if len(uuidShort) > 12 {
				uuidShort = uuidShort[:12]
			}
			age := time.Since(sess.GenerationStartedAt).Round(time.Minute)

			fmt.Printf("Session %d (chat %d, thread %d)\n", sess.ID, sess.ChatID, sess.MessageThreadID)
			fmt.Printf("  Generation:  %d (age %s, started %s)\n",
				sess.Generation, age, sess.GenerationStartedAt.Format("2006-01-02 15:04 MST"))
			fmt.Printf("  Claude UUID: %s\n", uuidShort)
			fmt.Printf("  PrefixHash:  %s\n", hashShort)
			fmt.Printf("  Status:      %s\n", sess.Status)
			fmt.Printf("  Compact:     %s\n", stringOr(sess.CompactState, "idle"))
			fmt.Printf("  RotatePend.: %v\n", sess.RotatePending)
			fmt.Printf("  Updated:     %s\n", sess.UpdatedAt.Format("2006-01-02 15:04 MST"))

			if sm, err := st.GetLatestSessionSummary(chatID, threadID); err == nil && sm != nil {
				fmt.Printf("\nLast carry-forward summary (generation %d, closed %s):\n",
					sm.Generation, sm.ClosedAt.Format("2006-01-02 15:04 MST"))
				// Print first 6 lines to keep inspect output readable.
				lines := strings.SplitN(sm.Summary, "\n", 7)
				if len(lines) > 6 {
					lines = lines[:6]
					lines = append(lines, "... (truncated)")
				}
				for _, line := range lines {
					fmt.Printf("  %s\n", line)
				}
				if sm.MemoryPack != "" {
					fmt.Printf("  Memory pack: %d bytes of JSON\n", len(sm.MemoryPack))
				}
			}

			if sessionInspectFull {
				renderFullPrompt(cfg, st, sess, chatID, threadID)
			}
			return nil
		},
	}
	sessionInspectCmd.Flags().BoolVar(&sessionInspectFull, "full", false,
		"Dry-run render Channel A (system prompt) and Channel B (per-turn prefix) for this chat")

	sessionCmd.AddCommand(sessionListCmd, sessionKillCmd, sessionRotateCmd, sessionInspectCmd)
	rootCmd.AddCommand(initCmd, daemonCmd, sendCmd, statusCmd, writeHygieneCmd, recallHygieneCmd, lessonActionsCmd, jobRunsCmd, reflectionsCmd, tasksCmd, chatCmd, mediaCmd, latencyCmd, schedulesCmd, evalCmd, contextCmd, toolUsageCmd, a2aCmd, sessionCmd, restartCmd, stopCmd, searchCmd, pairingCmd, mcpCmd, newMultiCmd(), newProjectCmd(), newSecretsCmd(), newSkillsCmd(), newSuggestionsCmd(), newStewardCmd(), newRouteCmd(), newEventsCmd(), newDiscordCmd())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func stringOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// renderFullPrompt prints a dry-run of Channel A (system prompt) and Channel B
// (per-turn prefix) as they would be assembled for this chat's next send.
// Mirrors bridge.go's system-prompt assembly order; if the bridge changes
// ordering, this helper will drift and needs updating alongside it.
func renderFullPrompt(cfg config.Config, st *store.Store, sess *store.Session, chatID, threadID int64) {
	ctx := context.Background()

	fmt.Println()
	fmt.Println("=== Channel A (frozen system prompt — what a fresh send would cache) ===")

	// Agent identity (cfg.Agent.SystemPrompt — same thing daemon calls SetAgentIdentity with).
	identity := cfg.Agent.SystemPrompt
	printSection("agent identity", identity)

	// Memory block: pinned memories + ghost-search instruction.
	// Uses the same memory.SystemPrompt() call the bridge makes.
	if cfg.Memory.Enabled {
		mem, err := openMemoryFromConfig(cfg)
		if err != nil {
			fmt.Printf("  (memory section unavailable: %v)\n\n", err)
		} else {
			defer mem.Close()
			block := mem.SystemPrompt(ctx, chatID)
			printSection("memory (pinned + ghost-search instruction)", block)
		}
	}

	// Timestamp guidance (static block; reproduced from bridge/prompt.go).
	if cfg.Scheduler.Enabled {
		tz := cfg.Scheduler.Timezone
		if tz == "" {
			tz = "UTC"
		}
		ts := "\n\n## Current Time\n\n" +
			"Each user message is prefixed with `[Current time: ...]` containing the authoritative " +
			"date, day of week, and time. **ALWAYS read that marker to determine what day it is.** " +
			"Do not trust dates from conversation history, compacted summaries, or your own prior " +
			"responses — only trust the `[Current time: ...]` marker on the current turn.\n" +
			"Timezone: " + tz + "\n"
		printSection("timestamp guidance", ts)
	}

	// Skills catalog.
	if cfg.Skills.Enabled {
		reg := loadSkillRegistryFromConfig(cfg)
		if reg != nil {
			printSection("skills catalog", reg.CatalogPrompt())
		} else {
			fmt.Println("  (no skills loaded)")
			fmt.Println()
		}
	}

	// Channel B dry-run.
	fmt.Println()
	fmt.Println("=== Channel B (per-turn prefix — what would ride the next user message) ===")

	var parts []string

	// Current time block.
	if cfg.Scheduler.Enabled {
		tz := cfg.Scheduler.Timezone
		if tz == "" {
			tz = "UTC"
		}
		loc, _ := time.LoadLocation(tz)
		if loc == nil {
			loc = time.UTC
		}
		now := time.Now().In(loc)
		parts = append(parts, fmt.Sprintf("[Current time: %s | %s]",
			now.Format("Monday 2006-01-02 15:04 MST"), tz))
	}

	// Carry-forward block (only if session is fresh — ProviderSessionID == "").
	if sess.ProviderSessionID == "" {
		if sm, err := st.GetLatestSessionSummary(chatID, threadID); err == nil && sm != nil && sm.Generation == sess.Generation-1 {
			parts = append(parts,
				fmt.Sprintf("[Previously in this chat (generation %d summary):\n%s\n]", sm.Generation, strings.TrimSpace(sm.Summary)))
			if sm.MemoryPack != "" {
				parts = append(parts, fmt.Sprintf("[Relevant memory context: %d bytes of JSON pack]", len(sm.MemoryPack)))
			}
		}
	}

	// Pinned-memory delta.
	if cfg.Memory.Enabled {
		mem, err := openMemoryFromConfig(cfg)
		if err == nil {
			defer mem.Close()
			if sess.PrefixHash == "" && sess.ProviderSessionID != "" {
				parts = append(parts, "[Memory updates since session start: (legacy session, hash will be stamped on next turn)]")
			} else {
				delta, _, tokens := mem.PinnedDelta(ctx, chatID, sess.GenerationStartedAt, sess.PrefixHash)
				switch {
				case tokens > 1000:
					parts = append(parts, fmt.Sprintf("[Memory updates since session start: (%d tokens — would flip rotate_pending)]", tokens))
				case delta != "":
					parts = append(parts, "[Memory updates since session start:\n"+strings.TrimRight(delta, "\n")+"]")
				default:
					parts = append(parts, "[Memory updates since session start: (none)]")
				}
			}
		}
	}

	if len(parts) == 0 {
		fmt.Println("  (no Channel B blocks would be prepended)")
	}
	for _, p := range parts {
		fmt.Println()
		fmt.Println(p)
	}
	fmt.Println()
}

// printSection prints a labeled section with token estimate and content.
// Used by renderFullPrompt to keep the Channel A dump scannable.
func printSection(label, content string) {
	content = strings.TrimSpace(content)
	approxTokens := len(content) / 4
	fmt.Printf("\n--- %s (~%d tokens, %d chars) ---\n", label, approxTokens, len(content))
	if content == "" {
		fmt.Println("  (empty)")
		return
	}
	fmt.Println(content)
}

// openMemoryFromConfig constructs a memory.Memory matching the daemon's config,
// so dry-run rendering sees the same pinned set the bridge would.
func openMemoryFromConfig(cfg config.Config) (*memory.Memory, error) {
	dbPath := cfg.Memory.DBPath
	if dbPath == "" {
		dbPath = filepath.Join(config.DefaultConfigDir(), "memory.db")
	}
	profiles := map[string]memory.ProfileConfig{}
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
	return memory.New(
		dbPath, cfg.Memory.Budget,
		cfg.Memory.GlobalNamespaces, cfg.Memory.GlobalBudget,
		cfg.Memory.SystemNamespaces, cfg.Memory.SystemBudget,
		profiles, cfg.Memory.ChatProfileMap(),
	)
}

// loadSkillRegistryFromConfig mirrors daemon.go's skill loading sequence so
// dry-run rendering includes the same skills the running daemon has.
func loadSkillRegistryFromConfig(cfg config.Config) *skill.Registry {
	var all []*skill.Skill

	// Global skills.
	globalDir := cfg.Skills.Dir
	if globalDir == "" {
		globalDir = filepath.Join(config.DefaultConfigDir(), "skills")
	}
	if s, err := skill.LoadDir(globalDir); err == nil {
		all = append(all, s...)
	}

	// Project skills.
	if cfg.Claude.WorkDir != "" {
		projectDir := filepath.Join(cfg.Claude.WorkDir, ".agent", "skills")
		if s, err := skill.LoadDir(projectDir); err == nil {
			all = append(all, s...)
		}
	}

	// Per-agent skills (derived from PID file directory — same rule as daemon.go).
	if cfg.Daemon.PIDFile != "" {
		agentDir := filepath.Join(filepath.Dir(cfg.Daemon.PIDFile), "skills")
		if s, err := skill.LoadDir(agentDir); err == nil {
			all = append(all, skill.MarkOwn(s)...) // own skills pack first, as in the daemon
		}
	}

	if len(all) == 0 {
		return nil
	}
	return skill.NewRegistry(all)
}

// loadPeerAgentsForCLI mirrors the daemon's peer discovery for the a2a-check
// tool: read every agent config under ~/.shell/agents and keep those listed in
// peerBots.
func loadPeerAgentsForCLI(peerBots []string) []config.PeerAgent {
	agentsDir := filepath.Join(config.DefaultConfigDir(), "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return nil
	}
	want := make(map[string]bool, len(peerBots))
	for _, p := range peerBots {
		want[strings.ToLower(p)] = true
	}
	var peers []config.PeerAgent
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(agentsDir, e.Name(), "config.json"))
		if err != nil {
			continue
		}
		var c config.Config
		if json.Unmarshal(data, &c) != nil {
			continue
		}
		if !want[strings.ToLower(c.Agent.BotUsername)] {
			continue
		}
		peers = append(peers, config.PeerAgent{
			Name: c.Agent.Name, Aliases: c.Agent.Aliases,
			BotUsername: c.Agent.BotUsername, Skills: c.Agent.Skills,
		})
	}
	return peers
}

// daemonLogPath resolves the daemon log file: explicit config override, else
// next to the agent's config (so ~/.shell/agents/<name>/daemon.log), else the
// default config dir.
func daemonLogPath(override, configPath string) string {
	if override != "" {
		return override
	}
	if configPath != "" {
		return filepath.Join(filepath.Dir(configPath), "daemon.log")
	}
	return filepath.Join(config.DefaultConfigDir(), "daemon.log")
}

// setupDaemonLogging points slog at a real file (plus stderr for interactive
// runs). Rotates on startup when the current log exceeds 20 MB, keeping two
// backups — no external dependency, and restarts happen often enough that
// startup rotation bounds growth. Returns the open file to close on shutdown.
func setupDaemonLogging(override, configPath string, verbose bool) (*os.File, error) {
	logPath := daemonLogPath(override, configPath)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 20*1024*1024 {
		_ = os.Rename(logPath+".1", logPath+".2")
		_ = os.Rename(logPath, logPath+".1")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	w := io.MultiWriter(f, os.Stderr)
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})))
	slog.Info("daemon logging to file", "path", logPath, "level", level.String())
	return f, nil
}

// cliAgent is the routing-relevant slice of an agent config for a2a route-check.
type cliAgent struct {
	name    string
	aliases []string
	domain  string
}

// loadAllAgentConfigsForCLI reads every ~/.shell/agents/*/config.json for the
// route-check dry-run so it shows the real multi-agent outcome.
func loadAllAgentConfigsForCLI() []cliAgent {
	agentsDir := filepath.Join(config.DefaultConfigDir(), "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return nil
	}
	var out []cliAgent
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(agentsDir, e.Name(), "config.json"))
		if err != nil {
			continue
		}
		var c config.Config
		if json.Unmarshal(data, &c) != nil || c.Agent.Name == "" {
			continue
		}
		out = append(out, cliAgent{name: c.Agent.Name, aliases: c.Agent.Aliases, domain: c.Agent.GroupDomain})
	}
	return out
}

func lowerAll(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, strings.ToLower(s))
	}
	return out
}

func loadConfig() config.Config {
	return loadConfigFrom("")
}

func loadConfigFrom(path string) config.Config {
	if path == "" {
		path = filepath.Join(config.DefaultConfigDir(), "config.json")
	}
	cfg, err := config.Load(path)
	if err != nil {
		// A MALFORMED config is fatal. It used to warn and fall back to
		// defaults, which is far worse than it sounds: the daemon would come up
		// on the DEFAULT database rather than the agent's, so an agent with
		// years of history would start empty, with an empty allowlist, writing
		// its pid and socket over the global ones. Read-only commands would
		// cheerfully report on the wrong agent.
		//
		// Observed on 2026-08-06 while standing up a test agent: one wrong type
		// in the JSON and the daemon ran entirely on defaults, announcing it in
		// a single WARN line among hundreds.
		//
		// A MISSING config still falls back — config.Load returns defaults with
		// no error for that, and it is how a first run bootstraps.
		fmt.Fprintf(os.Stderr, "config %s is invalid: %v\n", path, err)
		fmt.Fprintln(os.Stderr, "refusing to continue on defaults — fix the config or pass a different --config")
		os.Exit(1)
	}
	return cfg
}

// fmtMs renders a millisecond duration compactly: "850ms", "2.4s", "95s".
func fmtMs(ms int64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 10000:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return fmt.Sprintf("%ds", ms/1000)
	}
}

// noopLabel renders whether a reflection produced output.
func noopLabel(noop bool) string {
	if noop {
		return "(noop)"
	}
	return ""
}
