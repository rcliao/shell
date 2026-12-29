package bridge

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
)

// ReactionContext holds the message context for a reaction: the original
// user message and bot response that the reaction was placed on.
type ReactionContext struct {
	UserMessage string // original user message text
	BotResponse string // bot response text
	MessageMap  *store.MessageMap
}

// SaveMessageMap persists a mapping between a user's Telegram message and the
// bot's response message for the current session, including message content.
func (b *Bridge) SaveMessageMap(chatID, threadID int64, userMessageID, botMessageID int, userMessage, botResponse string) error {
	// A lane turn (R1) was answered by the lane's session, not the thread's.
	if sid, ok := b.laneTurnSession(chatID, userMessageID); ok {
		return b.store.SaveMessageMap(chatID, userMessageID, botMessageID, sid, userMessage, botResponse)
	}
	sess, err := b.store.GetSession(chatID, threadID)
	if err != nil || sess == nil {
		return err
	}
	return b.store.SaveMessageMap(chatID, userMessageID, botMessageID, sess.ID, userMessage, botResponse)
}

// SaveTurnE2E stamps owner-experienced timings onto the exchange's map row.
func (b *Bridge) SaveTurnE2E(chatID int64, userMessageID int, recvLagMs, lockWaitMs, firstVisibleMs, totalMs int64) {
	if b.store == nil {
		return
	}
	if err := b.store.SaveTurnE2E(chatID, userMessageID, recvLagMs, lockWaitMs, firstVisibleMs, totalMs); err != nil {
		slog.Warn("failed to save e2e timings", "chat_id", chatID, "error", err)
	}
}

// GetMessageMapByBotMsg looks up a message mapping by bot response message ID.
func (b *Bridge) GetMessageMapByBotMsg(chatID int64, botMessageID int) (*store.MessageMap, error) {
	return b.store.GetMessageMapByBotMsg(chatID, botMessageID)
}

// SessionThreadID returns the Telegram forum topic ID (message_thread_id)
// that owns the given session row, or 0 if the session doesn't exist.
// Used by reactions to route replies back to the same topic as the original
// exchange — Telegram's MessageReactionUpdated doesn't carry thread_id.
// LogReaction records a human reaction as a feedback signal (S0). Reactions
// are also commands (go, stop, regenerate, remember); this keeps what the
// human felt about a reply, whatever the reaction then does. Best-effort.
func (b *Bridge) LogReaction(chatID, threadID int64, botMessageID int, emoji string) {
	if b.store == nil {
		return
	}
	if err := b.store.LogFeedback(chatID, threadID, int64(botMessageID), "reaction", emoji); err != nil {
		slog.Warn("feedback: reaction log failed", "chat_id", chatID, "error", err)
	}
}

func (b *Bridge) SessionThreadID(chatID int64, sessionID int64) int64 {
	// A lane session's thread is negative (R1): reaction replies go to the
	// real thread it belongs to.
	return b.realThread(chatID, b.store.SessionThreadID(sessionID))
}

// HandleReaction processes an emoji reaction as a user action.
// The emoji→action mapping is controlled by Config.Telegram.ReactionMap.
// messageID is the Telegram message ID that was reacted to, used to look up
// which exchange the reaction targets. threadID is the forum topic the
// reaction originated in (0 = main chat).
// Returns a response message if the reaction triggered an action, or empty string if ignored.
func (b *Bridge) HandleReaction(ctx context.Context, chatID, threadID int64, messageID int, emoji string) (string, error) {
	action, ok := b.reactionMap[emoji]
	if !ok || action == "" {
		return b.unmappedReactionHint(emoji), nil
	}

	// Look up which exchange the reaction targets (if any).
	var rc *ReactionContext
	if msgMap, err := b.store.GetMessageMapByBotMsg(chatID, messageID); err == nil && msgMap != nil {
		rc = &ReactionContext{
			UserMessage: msgMap.UserMessage,
			BotResponse: msgMap.BotResponse,
			MessageMap:  msgMap,
		}
		slog.Info("reaction targets mapped exchange",
			"chat_id", chatID, "emoji", emoji, "action", action,
			"bot_message_id", msgMap.BotMessageID,
			"user_message_id", msgMap.UserMessageID,
			"session_id", msgMap.SessionID,
			"user_message_len", len(msgMap.UserMessage),
			"bot_response_len", len(msgMap.BotResponse),
		)
	}

	// Actions that work regardless of plan state.
	switch action {
	case "status":
		return b.Status(chatID, threadID)
	case "cancel":
		return b.PlanStop(chatID)
	case "retry":
		return b.PlanRetry(ctx, chatID)
	case "regenerate":
		resp, err := b.Regenerate(ctx, chatID, threadID, rc)
		return resp.Text, err
	case "remember":
		return b.RememberResponse(ctx, chatID, rc)
	case "forget":
		return b.ForgetExchange(ctx, chatID, rc)
	}

	// Log context availability for plan actions.
	if rc != nil {
		slog.Debug("reaction context available for plan action",
			"action", action, "user_message", rc.UserMessage)
	}

	// Remaining actions ("go", "stop", or custom) require an interactive plan.
	b.planMu.Lock()
	run, hasPlan := b.planRuns[chatID]
	b.planMu.Unlock()

	if !hasPlan {
		return "", nil
	}

	switch run.state {
	case planStateDrafting:
		return b.handlePlanDraft(ctx, chatID, action)
	case planStateBlocked:
		return b.handlePlanBlocked(ctx, chatID, action)
	default:
		return "", nil
	}
}

// ReactionAction returns the action name mapped to the given emoji, or "".
func (b *Bridge) ReactionAction(emoji string) string {
	return b.reactionMap[emoji]
}

// Reactions returns a formatted list of the current emoji→action mappings.
func (b *Bridge) Reactions() string {
	if len(b.reactionMap) == 0 {
		return "No emoji reactions configured."
	}
	msg := "## Reactions\n\nReact to any message with these emoji:\n\n"
	for emoji, action := range b.reactionMap {
		msg += fmt.Sprintf("- %s → `%s`\n", emoji, action)
	}
	return msg
}

// unmappedReactionHint returns a short message listing available emoji reactions.
func (b *Bridge) unmappedReactionHint(emoji string) string {
	if len(b.reactionMap) == 0 {
		return fmt.Sprintf("%s is not a recognized reaction.", emoji)
	}
	pairs := make([]string, 0, len(b.reactionMap))
	for e, action := range b.reactionMap {
		pairs = append(pairs, fmt.Sprintf("%s %s", e, action))
	}
	sort.Strings(pairs)
	return fmt.Sprintf("%s is not mapped. Available reactions: %s", emoji, strings.Join(pairs, ", "))
}

// Regenerate re-sends the original user message to get a fresh response from Claude.
func (b *Bridge) Regenerate(ctx context.Context, chatID, threadID int64, rc *ReactionContext) (AgentResponse, error) {
	if rc == nil || rc.UserMessage == "" {
		return AgentResponse{Text: "Cannot regenerate: message not found."}, nil
	}
	// Don't regenerate during an active plan.
	b.planMu.Lock()
	run, hasPlan := b.planRuns[chatID]
	b.planMu.Unlock()
	if hasPlan && run.state != planStateDone {
		return AgentResponse{Text: "Cannot regenerate while a plan is active."}, nil
	}
	return b.HandleMessageStreaming(ctx, chatID, threadID, rc.UserMessage, "", nil, nil, nil)
}

// RegenerateStreaming re-sends the original user message with streaming support.
// It looks up the exchange by botMessageID, checks plan state, and streams the
// new response via onUpdate. On success it updates the stored message map entry.
func (b *Bridge) RegenerateStreaming(ctx context.Context, chatID, threadID int64, botMessageID int, onUpdate process.StreamFunc) (AgentResponse, error) {
	msgMap, err := b.store.GetMessageMapByBotMsg(chatID, botMessageID)
	if err != nil || msgMap == nil || msgMap.UserMessage == "" {
		return AgentResponse{Text: "Cannot regenerate: message not found."}, nil
	}

	// Don't regenerate during an active plan.
	b.planMu.Lock()
	run, hasPlan := b.planRuns[chatID]
	b.planMu.Unlock()
	if hasPlan && run.state != planStateDone {
		return AgentResponse{Text: "Cannot regenerate while a plan is active."}, nil
	}

	resp, err := b.HandleMessageStreaming(ctx, chatID, threadID, msgMap.UserMessage, "", nil, nil, onUpdate)
	if err != nil {
		return AgentResponse{}, err
	}

	// Update the stored bot response so subsequent reactions see the new text.
	if err := b.store.UpdateMessageMapResponse(msgMap.ID, resp.Text); err != nil {
		slog.Warn("failed to update message map response", "error", err)
	}

	return resp, nil
}

// RememberResponse saves the bot response (with user question context) to long-term memory.
func (b *Bridge) RememberResponse(ctx context.Context, chatID int64, rc *ReactionContext) (string, error) {
	if b.memory == nil {
		return "Memory is not enabled.", nil
	}
	if rc == nil || rc.BotResponse == "" {
		return "Cannot remember: message not found.", nil
	}
	// Build a memory entry with both question and answer for context.
	userPart := truncateRunesTo(rc.UserMessage, 200)
	botPart := truncateRunesTo(rc.BotResponse, 500)
	content := fmt.Sprintf("Q: %s\nA: %s", userPart, botPart)
	if err := b.memory.Remember(ctx, chatID, content, ""); err != nil {
		return "", fmt.Errorf("remember: %w", err)
	}
	return "Response saved to memory.", nil
}

// ForgetExchange removes a specific exchange from the message log and message map.
func (b *Bridge) ForgetExchange(ctx context.Context, chatID int64, rc *ReactionContext) (string, error) {
	if rc == nil || rc.MessageMap == nil {
		return "Cannot forget: message not found.", nil
	}
	mm := rc.MessageMap
	// Delete the message log entries for this exchange.
	if err := b.store.DeleteExchangeMessages(mm.SessionID, mm.UserMessage, mm.BotResponse); err != nil {
		slog.Warn("failed to delete exchange messages", "error", err)
	}
	// Delete the message_map entry.
	if err := b.store.DeleteMessageMap(mm.ID); err != nil {
		return "", fmt.Errorf("forget: %w", err)
	}
	return "Exchange forgotten.", nil
}

// Remember handles the /remember command.
func (b *Bridge) Remember(ctx context.Context, chatID int64, content string) (string, error) {
	if b.memory == nil {
		return "Memory is not enabled.", nil
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return "Usage: /remember <text to remember>", nil
	}
	if err := b.memory.Remember(ctx, chatID, content, ""); err != nil {
		return "", fmt.Errorf("remember: %w", err)
	}
	return fmt.Sprintf("Remembered: %s", content), nil
}

// Forget handles the /forget command.
func (b *Bridge) Forget(ctx context.Context, chatID int64, key string) (string, error) {
	if b.memory == nil {
		return "Memory is not enabled.", nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "Usage: /forget <memory key>\nUse /memories to see keys.", nil
	}
	if err := b.memory.Forget(ctx, chatID, key); err != nil {
		return "", fmt.Errorf("forget: %w", err)
	}
	return fmt.Sprintf("Forgot memory: %s", key), nil
}

// ListMemories handles the /memories command.
func (b *Bridge) ListMemories(ctx context.Context, chatID int64) (string, error) {
	if b.memory == nil {
		return "Memory is not enabled.", nil
	}
	return b.memory.ListMemories(ctx, chatID)
}

// Review handles the /review command — shows all memories with correction indices.
func (b *Bridge) Review(ctx context.Context, chatID int64) (string, error) {
	if b.memory == nil {
		return "Memory is not enabled.", nil
	}
	text, entries, err := b.memory.ReviewMemories(ctx, chatID)
	if err != nil {
		return "", err
	}
	if entries != nil {
		b.reviewMu.Lock()
		b.reviewCache[chatID] = entries
		b.reviewMu.Unlock()
	}
	return text, nil
}

// Correct handles the /correct command — updates a memory by review index.
func (b *Bridge) Correct(ctx context.Context, chatID int64, args string) (string, error) {
	if b.memory == nil {
		return "Memory is not enabled.", nil
	}
	args = strings.TrimSpace(args)
	if args == "" {
		return "Usage: /correct <number> <new content>\nRun /review first to see numbered memories.", nil
	}

	parts := strings.SplitN(args, " ", 2)
	if len(parts) < 2 {
		return "Usage: /correct <number> <new content>", nil
	}
	idx, err := strconv.Atoi(parts[0])
	if err != nil || idx < 1 {
		return "Invalid number. Run /review to see the list.", nil
	}
	newContent := strings.TrimSpace(parts[1])
	if newContent == "" {
		return "New content cannot be empty.", nil
	}

	b.reviewMu.Lock()
	entries := b.reviewCache[chatID]
	b.reviewMu.Unlock()

	if len(entries) == 0 {
		return "No review data cached. Run /review first.", nil
	}
	if idx > len(entries) {
		return fmt.Sprintf("Number %d out of range (1–%d). Run /review to refresh.", idx, len(entries)), nil
	}

	entry := entries[idx-1]
	if err := b.memory.CorrectMemory(ctx, entry.NS, entry.Key, newContent); err != nil {
		return "", fmt.Errorf("correct memory: %w", err)
	}
	return fmt.Sprintf("Updated memory #%d (**%s**): %s", idx, entry.Key, newContent), nil
}

// TurnLedger records an inbound message from receipt to answered, so a restart
// mid-turn cannot silently eat it.
//
// It is an interface because there are two implementations with identical
// semantics and very different guarantees: the original pending_turns table,
// and the durable queue. Putting the seam HERE rather than in the Telegram
// handler is deliberate — the handler is ~600 lines of streaming, coalescing
// and locking that has been tuned against real traffic, and the safest way to
// move Telegram onto the queue is to not touch it at all.
type TurnLedger interface {
	// Begin records the message. alreadyDone reports a redelivery of something
	// already answered, which the caller drops.
	Begin(chatID, threadID int64, telegramMsgID int, senderName, text string) (alreadyDone bool, err error)
	// Complete marks it answered.
	Complete(chatID int64, telegramMsgID int) error
	// Abandon gives up on answering in this process, leaving the message to be
	// replayed. Distinct from Complete because the person is still unanswered.
	Abandon(chatID int64, telegramMsgID int) error
	// Renew says the turn is still running, so its record must not go stale.
	Renew(chatID int64, telegramMsgID int) error
	// Undelivered counts turns received within maxAge whose reply has not been
	// delivered. Drain's second phase blocks on this, so a ledger that cannot
	// answer it turns the barrier into a no-op — which is exactly what happened
	// when the queue cutover left drain reading the table it had stopped
	// writing. Every ledger must answer for its OWN records.
	Undelivered(maxAge time.Duration) (int, error)
}

// SetTurnLedger swaps in a different ledger. Unset means pending_turns, which
// keeps every existing caller and test on the original path.
func (b *Bridge) SetTurnLedger(l TurnLedger) { b.turnLedger = l }

// BeginPendingTurn / CompletePendingTurn expose the replay ledger to the
// telegram handler (V2-H30: replay turns killed by a deploy restart).
func (b *Bridge) BeginPendingTurn(chatID, threadID int64, telegramMsgID int, senderName, text string) (bool, error) {
	if b.turnLedger != nil {
		return b.turnLedger.Begin(chatID, threadID, telegramMsgID, senderName, text)
	}
	return b.store.BeginPendingTurn(chatID, threadID, telegramMsgID, senderName, text)
}

func (b *Bridge) CompletePendingTurn(chatID int64, telegramMsgID int) error {
	if b.turnLedger != nil {
		return b.turnLedger.Complete(chatID, telegramMsgID)
	}
	return b.store.CompletePendingTurn(chatID, telegramMsgID)
}

// AbandonPendingTurn releases a turn this process cannot finish, so something
// else can answer it.
//
// On pending_turns this is a no-op: an unfinished row is already "pending", and
// the boot replay will find it. On the queue it matters twice over — the task
// goes back on the queue for a worker to replay in SECONDS rather than at the
// next restart, and, just as importantly, it stops holding its partition. A
// lease abandoned by a live process would otherwise block that conversation's
// scheduled work until the lease aged out.
func (b *Bridge) AbandonPendingTurn(chatID int64, telegramMsgID int) error {
	if b.turnLedger != nil {
		return b.turnLedger.Abandon(chatID, telegramMsgID)
	}
	return nil
}

// keepPendingEvery is how often a running turn renews its record: several times
// within the ledger's lease, so one failed write costs nothing.
var keepPendingEvery = 5 * time.Minute

// KeepPendingTurn keeps a turn's ledger record alive until release is called.
// Hold it from BeginPendingTurn until the turn is over, waiting included. When
// a restart kills the turn, nobody calls release and the record is recent
// enough to be replayed. release may be called more than once.
//
// On pending_turns this does nothing: its boot replay goes by arrival time.
func (b *Bridge) KeepPendingTurn(chatID int64, telegramMsgID int) (release func()) {
	if b.turnLedger == nil {
		return func() {}
	}
	stop := make(chan struct{})
	go func() {
		tick := time.NewTicker(keepPendingEvery)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if err := b.turnLedger.Renew(chatID, telegramMsgID); err != nil {
					slog.Warn("pending turn: renew failed", "chat_id", chatID, "error", err)
				}
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(stop) }) }
}

// CutOffNotice is what a person sees in place of a reply when a restart cuts
// off their turn. replays says whether the turn is on record and will be run
// again by the next daemon.
func CutOffNotice(replays bool) string {
	if replays {
		return "I have to restart in the middle of this. I'll pick it up again right after."
	}
	return "I had to restart in the middle of this and lost it. Please send it again."
}

// UndeliveredTurns counts recent turns whose reply has not landed yet, asking
// whichever ledger is actually recording them.
//
// Reading the raw store here instead is what broke drain: the count came from
// pending_turns while the writes had moved to the queue, so it answered 0
// forever and the barrier passed instantly. Routing the READ through the same
// interface as the WRITE makes that class of drift impossible rather than
// merely fixed — a new ledger cannot be added without answering this.
func (b *Bridge) UndeliveredTurns(maxAge time.Duration) (int, error) {
	if b.turnLedger != nil {
		return b.turnLedger.Undelivered(maxAge)
	}
	if b.store == nil {
		return 0, nil
	}
	return b.store.UndeliveredSince(maxAge)
}
