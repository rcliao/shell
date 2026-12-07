package discord

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Steer and stop: what a person can do to a turn that is already running.
//
// Steer: a message sent while a turn runs is folded into that turn instead
// of waiting behind it for a turn of its own. Anyone in the conversation may
// steer, not only whoever started the turn: a thread belongs to everyone in
// it. The guards are the ones the Telegram handler learned (absorb.go there):
// not before the turn has had time to start working, and never once its
// reply has begun, because a message injected then is answered one turn late
// and every reply after it is one behind.
//
// Stop: a button on the placeholder interrupts the turn. The session is kept,
// what was written so far stays, and the reply says who stopped it.

// steerMinTurnAge is how old a turn must be before a message is folded into
// it. A younger turn ends soon anyway, and an injection in its first moments
// races its first inference.
const steerMinTurnAge = 20 * time.Second

// stopCustomID is the Stop button on a running turn's placeholder.
const stopCustomID = "turn:stop"

// liveTurn is the turn holding a conversation's lock.
type liveTurn struct {
	startedAt   time.Time
	placeholder string // message id of the placeholder, where Stop lives
	running     bool   // the runtime has taken this turn's message (process.TurnStarted)
	answering   bool   // the reply has started; too late to steer
	stoppedBy   string // label of whoever pressed Stop, "" if nobody
}

func (h *Handler) beginTurn(c Conv, placeholderID string) {
	h.turnsMu.Lock()
	h.turns[c] = &liveTurn{startedAt: time.Now(), placeholder: placeholderID}
	h.turnsMu.Unlock()
}

func (h *Handler) endTurn(c Conv) {
	h.turnsMu.Lock()
	delete(h.turns, c)
	h.turnsMu.Unlock()
}

// markRunning records that the runtime has taken this turn's message. Until
// then the session may be busy with another turn (a scheduled or peer turn
// the handler is waiting behind), and a steer or a stop would reach that one.
func (h *Handler) markRunning(c Conv) {
	h.turnsMu.Lock()
	if t := h.turns[c]; t != nil {
		t.running = true
	}
	h.turnsMu.Unlock()
}

// markAnswering records that the turn has started writing its reply.
func (h *Handler) markAnswering(c Conv) {
	h.turnsMu.Lock()
	if t := h.turns[c]; t != nil {
		t.answering = true
	}
	h.turnsMu.Unlock()
}

// stoppedBy returns who stopped the conversation's running turn, "" if nobody.
func (h *Handler) stoppedBy(c Conv) string {
	h.turnsMu.Lock()
	defer h.turnsMu.Unlock()
	if t := h.turns[c]; t != nil {
		return t.stoppedBy
	}
	return ""
}

// trySteer folds a message into the conversation's running turn. true means
// it landed and the caller must not run a turn of its own. Every refusal is
// logged with its reason, and the message then waits its turn as before.
func (h *Handler) trySteer(w where, msgID int, text, sender string) bool {
	if !h.steer {
		return false
	}
	h.turnsMu.Lock()
	t := h.turns[w.conv]
	var age time.Duration
	reason := ""
	switch {
	case t == nil || !t.running:
		// The lock is held by something that is not a tracked turn (a turn
		// still posting its placeholder, or one that just ended).
		reason = "no_live_turn"
	case t.answering:
		reason = "already_answering"
	case t.stoppedBy != "":
		reason = "stopping"
	default:
		if age = time.Since(t.startedAt); age < h.steerMinAge {
			reason = "turn_too_young"
		}
	}
	h.turnsMu.Unlock()
	if reason == "" {
		if _, err := h.bridge.InjectFollowUp(w.conv.ChatID, w.conv.ThreadID, text, sender); err != nil {
			// The runtime judged it unsafe right now (no tool running, the
			// turn just ended, one message already folded in).
			reason = "runtime_refused: " + err.Error()
		}
	}
	if reason != "" {
		slog.Info("discord: steer skipped", "chat_id", w.conv.ChatID, "thread_id", w.conv.ThreadID,
			"msg_id", msgID, "reason", reason, "turn_age_s", int(age.Seconds()))
		return false
	}
	slog.Info("discord: steered into the running turn", "chat_id", w.conv.ChatID, "thread_id", w.conv.ThreadID,
		"msg_id", msgID, "turn_age_s", int(age.Seconds()))
	return true
}

// stopRow is the Stop button for a placeholder; nil when the feature is off.
func (h *Handler) stopRow() []discordgo.MessageComponent {
	if !h.stop {
		return nil
	}
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.Button{Label: "Stop", Style: discordgo.SecondaryButton, CustomID: stopCustomID},
	}}}
}

// clearStop removes the Stop button from a placeholder that is being kept as
// a message (an error notice). No-op when the feature is off.
func (h *Handler) clearStop(channelID, messageID string) {
	if !h.stop {
		return
	}
	none := []discordgo.MessageComponent{}
	if _, err := h.api.Edit(&discordgo.MessageEdit{ID: messageID, Channel: channelID, Components: &none}); err != nil {
		slog.Debug("discord: remove stop button", "error", err)
	}
}

// handleStop answers a press of the Stop button.
func (h *Handler) handleStop(_ context.Context, i *discordgo.Interaction) {
	// Acknowledge first: Discord shows "interaction failed" after 3 s.
	if err := h.api.Respond(i, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}); err != nil {
		slog.Warn("discord: acknowledge stop", "error", err)
	}
	user := interactionUser(i)
	if user == nil {
		return
	}
	userID, linked := h.addr.User(user.ID)
	if !linked {
		return
	}
	w, err := h.locate(i.ChannelID)
	if err != nil {
		return
	}
	if h.authorize != nil && !h.authorize(userID, w.conv.ChatID, !w.isDM) {
		return
	}
	who := h.label(userID, user)

	h.turnsMu.Lock()
	t := h.turns[w.conv]
	// The button must belong to the turn that is running now: a press on a
	// stale placeholder must not stop whatever came after it.
	live := t != nil && t.running && t.placeholder == i.Message.ID && t.stoppedBy == ""
	if live {
		t.stoppedBy = who
	}
	h.turnsMu.Unlock()
	if !live {
		// Nothing to stop (any more, or yet). A dead button is taken away,
		// but only while the message still shows one: a press that arrives
		// just after the turn ended must not wipe the finished reply's own
		// buttons, and a turn still waiting for the session keeps its button.
		if t == nil && hasStop(i.Message) {
			h.clearStop(i.ChannelID, i.Message.ID)
		}
		return
	}
	if err := h.bridge.InterruptTurn(w.conv.ChatID, w.conv.ThreadID); err != nil {
		// Not stopped: the turn will finish and must not be signed as stopped.
		slog.Warn("discord: stop failed", "chat_id", w.conv.ChatID, "error", err)
		h.turnsMu.Lock()
		if cur := h.turns[w.conv]; cur == t {
			t.stoppedBy = ""
		}
		h.turnsMu.Unlock()
		return
	}
	slog.Info("discord: turn stopped", "chat_id", w.conv.ChatID, "thread_id", w.conv.ThreadID)
}

// hasStop reports whether a message still shows the Stop button.
func hasStop(m *discordgo.Message) bool {
	for _, row := range m.Components {
		var inner []discordgo.MessageComponent
		switch r := row.(type) {
		case discordgo.ActionsRow:
			inner = r.Components
		case *discordgo.ActionsRow:
			inner = r.Components
		}
		for _, c := range inner {
			switch b := c.(type) {
			case discordgo.Button:
				if b.CustomID == stopCustomID {
					return true
				}
			case *discordgo.Button:
				if b.CustomID == stopCustomID {
					return true
				}
			}
		}
	}
	return false
}

// stoppedText is what a stopped turn shows: what it had written, then who
// stopped it. A turn stopped before it wrote anything shows only the line.
func stoppedText(partial, by string) string {
	note := "⏹ Stopped by " + by + "."
	if strings.TrimSpace(partial) == "" {
		return note
	}
	return strings.TrimRight(partial, "\n ") + "\n\n" + note
}
