package discord

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/progress"
)

// streamEditInterval paces streaming edits. Discord does not document its
// per-channel edit limit; community reports put it near 5 per 5 seconds, so
// 1.5 s leaves room for the status reactions that share the channel bucket.
const streamEditInterval = 1500 * time.Millisecond

// longRunningThreshold is when the 👀 receipt turns into ⏳.
const longRunningThreshold = 15 * time.Second

// maxAttachmentBytes caps what a turn downloads. Discord's own upload limit
// is lower for most users; this only stops a runaway download.
const maxAttachmentBytes = 50 << 20

// AgentConfig is the group-chat identity the handler needs, the Discord
// counterpart of telegram.AgentConfig.
type AgentConfig struct {
	Aliases              []string
	PeerAliases          []string
	GroupMode            string // "autonomous" = every message goes to the agent, which may [noop]
	BroadcastProbability float64
	// UserLabels maps a Telegram user id (the linked identity) to the label
	// used in the [From: ...] tag.
	UserLabels map[int64]string
}

// Handler turns Discord messages into bridge turns.
type Handler struct {
	api       api
	bot       *Bot
	addr      *Addresses
	bridge    *bridge.Bridge
	agent     AgentConfig
	authorize func(userID, chatID int64, isGroup bool) bool
	voice     *progress.Voice
	buttons   bool // reply buttons under each reply
	choices   bool // answer buttons from ```choices blocks (experiment)
	selfID    string
	http      *http.Client
	// editRetry and sendRetry are the waits between delivery attempts of a
	// finished reply; nil means the package defaults. Tests shorten them.
	editRetry []time.Duration
	sendRetry []time.Duration

	locksMu sync.Mutex
	locks   map[Conv]*sync.Mutex

	// Steer and stop (steer.go).
	steer       bool
	stop        bool
	steerMinAge time.Duration
	turnsMu     sync.Mutex
	turns       map[Conv]*liveTurn
}

func newHandler(a api, b *Bot, opts Options) *Handler {
	h := &Handler{
		api:         a,
		bot:         b,
		addr:        opts.Addresses,
		bridge:      opts.Bridge,
		agent:       opts.Agent,
		authorize:   opts.Authorize,
		voice:       progress.New(opts.ProgressPhrasesPath),
		buttons:     opts.ReplyButtons,
		choices:     opts.AnswerButtons,
		http:        &http.Client{Timeout: 60 * time.Second},
		locks:       map[Conv]*sync.Mutex{},
		steer:       opts.Steer,
		stop:        opts.StopButton,
		steerMinAge: steerMinTurnAge,
		turns:       map[Conv]*liveTurn{},
	}
	for i, a := range h.agent.Aliases {
		h.agent.Aliases[i] = strings.ToLower(a)
	}
	for i, a := range h.agent.PeerAliases {
		h.agent.PeerAliases[i] = strings.ToLower(a)
	}
	return h
}

// where describes the channel a message arrived in.
type where struct {
	conv      Conv
	channelID string
	isDM      bool
}

func (h *Handler) locate(channelID string) (where, error) {
	ch, err := h.api.Channel(channelID)
	if err != nil {
		return where{}, fmt.Errorf("channel %s: %w", channelID, err)
	}
	isDM := ch.Type == discordgo.ChannelTypeDM || ch.Type == discordgo.ChannelTypeGroupDM
	parent := ""
	if ch.IsThread() {
		parent = ch.ParentID
	}
	conv, err := h.addr.Inbound(channelID, parent, ch.GuildID, isDM)
	if err != nil {
		return where{}, err
	}
	return where{conv: conv, channelID: channelID, isDM: isDM}, nil
}

// HandleMessage runs one inbound message.
func (h *Handler) HandleMessage(ctx context.Context, m *discordgo.Message) {
	if m == nil || m.Author == nil || m.Author.ID == h.selfID {
		return
	}
	// v1 loop guard: other bots (including the peer agent) are not answered.
	// Discord, unlike Telegram, shows bots each other's messages; the peer
	// exchange limits in the Telegram handler can be ported when that is
	// wanted. Webhook posts carry a WebhookID and are skipped the same way.
	if m.Author.Bot || m.WebhookID != "" {
		return
	}
	w, err := h.locate(m.ChannelID)
	if err != nil {
		slog.Warn("discord: message from unknown channel", "channel", m.ChannelID, "error", err)
		return
	}
	userID, linked := h.addr.User(m.Author.ID)
	if !linked {
		slog.Info("discord: message from an unlinked user", "discord_user", m.Author.ID, "channel", m.ChannelID)
		if w.isDM {
			// The one place an unlinked person learns what to do; groups
			// stay quiet so a visitor cannot make the agent talk.
			h.reply(w.channelID, "I don't know you yet. Ask the owner to link your Discord id "+m.Author.ID+".")
		}
		return
	}
	isGroup := !w.isDM
	if h.authorize != nil && !h.authorize(userID, w.conv.ChatID, isGroup) {
		slog.Info("discord: access denied", "user_id", userID, "chat_id", w.conv.ChatID)
		return
	}

	msgID, err := strconv.Atoi(m.ID)
	if err != nil {
		slog.Warn("discord: bad message id", "id", m.ID)
		return
	}
	sender := h.label(userID, m.Author)
	text := strings.TrimSpace(h.stripSelfMention(m.Content))

	if isGroup {
		// Record what a person said before deciding whether to answer: a
		// message for another agent is still something this one observed.
		// Local time, like every other transcript row: Discord timestamps are UTC,
		// and a UTC human row sorts hours after the agents' replies to it.
		h.bridge.RecordHumanMessage(w.conv.ChatID, w.conv.ThreadID, msgID, m.Timestamp.Local(), sender, transcriptText(m))
		if !h.shouldHandleGroup(m, text) {
			return
		}
	}

	if strings.HasPrefix(text, "/") && len(m.Attachments) == 0 {
		if cmd := commandName(text); !h.mayRun(m.Author.ID, cmd) {
			slog.Info("discord: owner-only command refused", "cmd", cmd, "user_id", userID)
			h.reply(w.channelID, ownerOnlyNotice(cmd))
			return
		}
		h.handleCommand(ctx, w, text)
		return
	}
	text = h.withReplyContext(m, text)

	images, pdfs, files, text, ok := h.downloadAttachments(ctx, m, w, msgID, text)
	if !ok {
		h.setStatus(w.channelID, m.ID, "", "❌")
		return
	}
	images, text = h.stickerTurn(ctx, m, sender, text, images)
	defer cleanupMedia(images, pdfs)
	defer removeFiles(files)
	if text == "" {
		// Say so: a message that silently vanishes (a sticker did, before
		// stickers were handled) is invisible in every log.
		slog.Info("discord: message has nothing to answer", "chat_id", w.conv.ChatID, "msg_id", msgID,
			"attachments", len(m.Attachments), "stickers", len(m.StickerItems))
		return
	}
	h.runTurn(ctx, w, m, msgID, sender, text, images, pdfs, isGroup)
}

func (h *Handler) runTurn(ctx context.Context, w where, m *discordgo.Message, msgID int, sender, text string,
	images []bridge.ImageInfo, pdfs []bridge.PDFInfo, isGroup bool) {
	chat, thread := w.conv.ChatID, w.conv.ThreadID
	// A restart waits until the reply is posted, not just written.
	defer h.bridge.HoldRestart()()

	// Replay ledger: recorded before the turn so a restart can't eat it, and
	// a redelivered message that was already answered is skipped. Media
	// turns are left out (their temp files don't survive a restart), as on
	// Telegram.
	if len(images) == 0 && len(pdfs) == 0 {
		if done, err := h.bridge.BeginPendingTurn(chat, thread, msgID, sender, text); err == nil && done {
			slog.Info("discord: skipping already-answered message", "chat_id", chat, "msg_id", msgID)
			return
		}
		defer h.bridge.KeepPendingTurn(chat, msgID)()
	}
	start := time.Now()
	status := h.statusSetter(w.channelID, m.ID)
	status("👀")

	mu := h.lock(w.conv)
	if !mu.TryLock() {
		// A turn is running here. A plain message may join it instead of
		// waiting behind it (steer.go); media needs a turn of its own.
		if len(images) == 0 && len(pdfs) == 0 && h.trySteer(w, msgID, text, sender) {
			status("📨")
			h.complete(chat, msgID)
			return
		}
		status("🕐")
		mu.Lock()
	}
	lockWait := time.Since(start)
	defer mu.Unlock()
	status("👀")
	longRunning := time.AfterFunc(longRunningThreshold, func() { status("⏳") })
	defer longRunning.Stop()

	placeholder, err := h.api.Send(w.channelID, &discordgo.MessageSend{
		Content:         h.voice.Thinking(0),
		Reference:       &discordgo.MessageReference{MessageID: m.ID, ChannelID: w.channelID},
		AllowedMentions: noPings(),
		Components:      h.stopRow(),
	})
	if err != nil {
		slog.Error("discord: placeholder failed — turn stays pending for replay", "error", err, "chat_id", chat)
		if aerr := h.bridge.AbandonPendingTurn(chat, msgID); aerr != nil {
			slog.Warn("discord: abandon pending turn", "error", aerr)
		}
		return
	}
	stopTyping := h.typing(w.channelID)
	defer stopTyping()
	h.beginTurn(w.conv, placeholder.ID)
	defer h.endTurn(w.conv)

	s := newStreamer(h.api, w.channelID, placeholder.ID, h.voice)
	s.render = h.bot.render
	onEvent := func(ev process.StreamEvent) {
		switch e := ev.(type) {
		case process.TurnStarted:
			h.markRunning(w.conv)
		case process.TextDelta:
			h.markAnswering(w.conv)
			s.append(e.Text)
		case process.ToolStarted:
			s.setTool(e.Name)
		case process.ToolFinished:
			s.setTool("")
		}
	}
	turnCtx := bridge.WithTelegramMsgID(ctx, msgID)
	resp, err := h.sendWithBusyRetry(turnCtx, chat, thread, text, sender, images, pdfs, onEvent)
	firstVisible := s.close()
	// Stopped on request: keep what was written and say who stopped it.
	// Whether it stopped is the runtime's word, not the button's: a press
	// can lose the race with a turn that was already finishing.
	stopped := err == nil && resp.Stopped
	if stopped {
		by := h.stoppedBy(w.conv)
		if by == "" {
			by = "request"
		}
		resp.Text = stoppedText(resp.Text, by)
	}

	if errors.Is(err, process.ErrShuttingDown) {
		// Not completed: the next daemon replays it from the ledger.
		replays := len(images) == 0 && len(pdfs) == 0
		slog.Warn("discord: turn cut off by a restart", "chat_id", chat, "thread_id", thread, "msg_id", msgID, "replays", replays)
		h.clearStop(w.channelID, placeholder.ID)
		h.editText(w.channelID, placeholder.ID, bridge.CutOffNotice(replays))
		return
	}
	if err != nil {
		slog.Error("discord: turn failed", "error", err, "chat_id", chat)
		status("❌")
		h.clearStop(w.channelID, placeholder.ID)
		msg := "Sorry, that didn't go through. Please try again."
		if errors.Is(err, context.DeadlineExceeded) {
			msg = "That took too long and timed out. Please try again, or ask for something smaller."
		}
		h.editText(w.channelID, placeholder.ID, msg)
		return
	}

	response := resp.Text
	noMedia := len(resp.Photos) == 0 && len(resp.Videos) == 0 && len(resp.Documents) == 0
	if isGroup && h.agent.GroupMode == "autonomous" && response == "" && noMedia {
		slog.Info("discord: autonomous noop — agent chose not to speak", "chat_id", chat)
		_ = h.api.Delete(w.channelID, placeholder.ID)
		status("")
		h.complete(chat, msgID)
		return
	}
	for _, p := range resp.Photos {
		h.bot.SendPhoto(chat, thread, p.Data, p.Caption)
	}
	for _, v := range resp.Videos {
		h.bot.SendVideo(chat, thread, v.Data, v.Caption)
	}
	for _, d := range resp.Documents {
		if err := h.bot.SendDocument(chat, thread, d.Path, d.Caption); err != nil {
			slog.Error("discord: document send failed", "error", err)
		}
	}
	if response == "" && !isGroup && noMedia {
		// An empty reply is never right in a DM: it was addressed to the agent.
		slog.Warn("discord: empty DM reply — retrying with a corrective note", "chat_id", chat)
		retry, rerr := h.bridge.HandleMessageStreamingEvents(turnCtx, chat, thread,
			"[system: your reply to the user's last message came back empty or [noop]. That is never valid in a direct chat — the message was addressed to you. Answer it now; if it is ambiguous, ask a brief clarifying question.]",
			sender, nil, nil, nil)
		if rerr == nil {
			response = retry.Text
		}
	}
	if response == "" {
		response = "(empty response)"
	}

	var botIDs []int
	shown := response
	var choices []string
	if h.choices {
		shown, choices = extractChoices(response)
	}
	botIDs, err = h.deliverReply(w.channelID, placeholder.ID, shown)
	if err != nil {
		// Every attempt failed: the answer was written and nobody can see it.
		// Hand the turn back to the queue rather than recording it answered —
		// the replay gets one more try, and its sink retries the send too.
		slog.Error("discord: reply not delivered — turn stays pending for replay",
			"error", err, "chat_id", chat, "thread_id", thread, "chars", len(response))
		status("❌")
		if aerr := h.bridge.AbandonPendingTurn(chat, msgID); aerr != nil {
			slog.Warn("discord: abandon pending turn", "error", aerr)
		}
		return
	}
	if len(botIDs) > 0 {
		rows := h.finalComponents(choices)
		if len(rows) == 0 && h.stop && itoa(botIDs[0]) == placeholder.ID {
			// The reply is the placeholder, edited: take its Stop button off.
			rows = []discordgo.MessageComponent{}
		}
		h.addComponents(w.channelID, botIDs[len(botIDs)-1], rows)
	}
	for _, id := range botIDs {
		if err := h.bridge.SaveMessageMap(chat, thread, msgID, id, text, response); err != nil {
			slog.Warn("discord: save message map", "error", err)
		}
	}
	h.complete(chat, msgID)

	total := time.Since(start)
	fv := total
	if !firstVisible.IsZero() {
		fv = firstVisible.Sub(start)
	}
	h.bridge.SaveTurnE2E(chat, msgID, 0, lockWait.Milliseconds(), fv.Milliseconds(), total.Milliseconds())
	slog.Info("discord: turn done", "chat_id", chat, "thread_id", thread,
		"first_visible_s", fv.Seconds(), "total_s", total.Seconds(), "chunks", len(botIDs))

	if stopped {
		status("⏹")
	} else if looksLikeQuestion(response) {
		status("🤔")
	} else {
		status("✅")
	}
}

func (h *Handler) complete(chat int64, msgID int) {
	if err := h.bridge.CompletePendingTurn(chat, msgID); err != nil {
		slog.Warn("discord: complete pending turn", "error", err, "chat_id", chat)
	}
}

// userBusyRetryDelays matches the Telegram handler: a user message that finds
// the session held by a synthetic turn (A2A, scheduler) waits it out rather
// than being dropped.
var userBusyRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}

func (h *Handler) sendWithBusyRetry(ctx context.Context, chat, thread int64, text, sender string,
	images []bridge.ImageInfo, pdfs []bridge.PDFInfo, onEvent process.EventFunc) (bridge.AgentResponse, error) {
	resp, err := h.bridge.HandleMessageStreamingEvents(ctx, chat, thread, text, sender, images, pdfs, onEvent)
	for _, d := range userBusyRetryDelays {
		if !errors.Is(err, process.ErrSessionBusy) {
			return resp, err
		}
		slog.Info("discord: session busy, retrying", "chat_id", chat, "delay", d)
		select {
		case <-ctx.Done():
			return resp, err
		case <-time.After(d):
		}
		resp, err = h.bridge.HandleMessageStreamingEvents(ctx, chat, thread, text, sender, images, pdfs, onEvent)
	}
	return resp, err
}

func (h *Handler) handleCommand(ctx context.Context, w where, text string) {
	parts := strings.SplitN(strings.TrimPrefix(text, "/"), " ", 2)
	cmd := parts[0]
	args := ""
	if len(parts) > 1 {
		args = parts[1]
	}
	resp, err := h.bridge.HandleCommand(ctx, w.conv.ChatID, w.conv.ThreadID, cmd, args)
	if err != nil {
		slog.Error("discord: command failed", "cmd", cmd, "error", err)
		resp = "Command failed: " + err.Error()
	}
	h.bot.sendChunks(w.channelID, resp, nil)
}

// HandleReaction routes a person's reaction on one of this agent's replies
// (👍 remember, 🔄 regenerate, ...) to the bridge. Reactions on anything else
// — family members reacting to each other — say nothing about the agent.
func (h *Handler) HandleReaction(ctx context.Context, r *discordgo.MessageReaction) {
	if r == nil || r.UserID == h.selfID || r.Emoji.ID != "" { // custom server emoji carry no action
		return
	}
	userID, linked := h.addr.User(r.UserID)
	if !linked {
		return
	}
	w, err := h.locate(r.ChannelID)
	if err != nil {
		return
	}
	if h.authorize != nil && !h.authorize(userID, w.conv.ChatID, !w.isDM) {
		return
	}
	msgID, err := strconv.Atoi(r.MessageID)
	if err != nil {
		return
	}
	mm, err := h.bridge.GetMessageMapByBotMsg(w.conv.ChatID, msgID)
	if err != nil || mm == nil {
		return
	}
	emoji := r.Emoji.Name
	thread := w.conv.ThreadID
	h.bridge.LogReaction(w.conv.ChatID, thread, msgID, emoji)
	if h.bridge.ReactionAction(emoji) == "" {
		return // plain feedback: logged, no reply
	}
	resp, err := h.bridge.HandleReaction(ctx, w.conv.ChatID, thread, msgID, emoji)
	if err != nil {
		slog.Error("discord: reaction failed", "error", err, "emoji", emoji)
		h.mark(w.channelID, r.MessageID, "❌")
		return
	}
	// The result mark tells the person their reaction did something: 📌 on
	// a reply is otherwise silent when remembering succeeds.
	h.mark(w.channelID, r.MessageID, "✅")
	if resp != "" {
		h.bot.sendChunks(w.channelID, resp, nil)
	}
}

// replyQuoteRunes caps how much of a replied-to message is quoted.
const replyQuoteRunes = 300

// withReplyContext prefixes the text with the message it replies to. Discord
// shows replies prominently, so people answer a specific earlier message —
// "yes, that one" — and without the quote the agent sees only "yes".
func (h *Handler) withReplyContext(m *discordgo.Message, text string) string {
	ref := m.ReferencedMessage
	if ref == nil || ref.Author == nil {
		return text
	}
	quoted := strings.TrimSpace(h.stripSelfMention(ref.Content))
	if quoted == "" {
		switch {
		case len(ref.Attachments) > 0:
			quoted = "(attachment)"
		case len(ref.StickerItems) > 0:
			quoted = "(sticker)"
		default:
			return text
		}
	}
	if utf8.RuneCountInString(quoted) > replyQuoteRunes {
		quoted = truncateRunes(quoted, replyQuoteRunes) + "…"
	}
	quoted = strings.ReplaceAll(quoted, "\n", " ")
	who := ref.Author.Username
	switch {
	case ref.Author.ID == h.selfID:
		who = "your earlier message"
	case ref.Author.Bot:
		// A fellow agent is named as the family names it; any other bot is
		// just a bot, not a peer to hand work to.
		if name, ok := h.bot.peers.Name(ref.Author.ID); ok {
			who = name + " (a fellow agent)"
		} else {
			who = ref.Author.Username + " (a bot)"
		}
	default:
		if id, ok := h.addr.User(ref.Author.ID); ok {
			who = h.label(id, ref.Author)
		}
	}
	return "[Replying to " + who + ": \"" + quoted + "\"]\n" + text
}

// shouldHandleGroup applies the group addressing rules: a mention of this bot
// or a reply to it is always handled; a message for another bot, or opening
// with the peer agent's name, is left to them; otherwise autonomous mode hands
// everything to the agent, which may stay silent.
func (h *Handler) shouldHandleGroup(m *discordgo.Message, text string) bool {
	if m.ReferencedMessage != nil && m.ReferencedMessage.Author != nil && m.ReferencedMessage.Author.ID == h.selfID {
		return true
	}
	mentionsPeer := false
	for _, u := range m.Mentions {
		if u.ID == h.selfID {
			return true
		}
		// Only a fellow agent's mention means "not for me": a mention of a
		// music or utility bot says nothing about who should answer.
		if u.Bot && h.bot.peers.YieldsTo(u.ID) {
			mentionsPeer = true
		}
	}
	if mentionsPeer {
		return false
	}
	me := addressedTo(text, h.agent.Aliases)
	if namedIn(text, h.agent.Aliases) && namedIn(text, h.agent.PeerAliases) {
		return true
	}
	if addressedTo(text, h.agent.PeerAliases) && !me {
		return false
	}
	if h.agent.GroupMode == "autonomous" {
		return true
	}
	p := h.agent.BroadcastProbability
	return p >= 1 || (p > 0 && rand.Float64() < p)
}

var addressLeadRe = regexp.MustCompile(`^[\s\p{P}\p{S}]+`)

// addressedTo reports whether text opens by naming one of the aliases.
func addressedTo(text string, aliases []string) bool {
	lower := strings.ToLower(addressLeadRe.ReplaceAllString(text, ""))
	for _, a := range aliases {
		if a != "" && strings.HasPrefix(lower, a) {
			return true
		}
	}
	return false
}

// namedIn reports whether any alias appears anywhere in text.
func namedIn(text string, aliases []string) bool {
	lower := strings.ToLower(text)
	for _, a := range aliases {
		if a != "" && strings.Contains(lower, a) {
			return true
		}
	}
	return false
}

func (h *Handler) stripSelfMention(s string) string {
	if h.selfID == "" {
		return s
	}
	s = strings.ReplaceAll(s, "<@"+h.selfID+">", "")
	return strings.ReplaceAll(s, "<@!"+h.selfID+">", "")
}

// label is the [From: ...] name: the configured label for the linked person,
// else their Discord display name.
func (h *Handler) label(userID int64, u *discordgo.User) string {
	if p, ok := h.addr.Person(u.ID); ok && p.Label != "" {
		return p.Label
	}
	if l := h.agent.UserLabels[userID]; l != "" {
		return l
	}
	if u.GlobalName != "" {
		return u.GlobalName
	}
	return u.Username
}

func (h *Handler) lock(c Conv) *sync.Mutex {
	h.locksMu.Lock()
	defer h.locksMu.Unlock()
	mu, ok := h.locks[c]
	if !ok {
		mu = &sync.Mutex{}
		h.locks[c] = mu
	}
	return mu
}

// statusSetter returns a function that shows one status reaction on the
// user's message. Discord adds reactions rather than replacing them, so the
// previous one is removed first — otherwise 👀 ⏳ ✅ pile up. "" clears it.
func (h *Handler) statusSetter(channelID, messageID string) func(string) {
	var mu sync.Mutex
	current := ""
	return func(emoji string) {
		mu.Lock()
		defer mu.Unlock()
		h.setStatus(channelID, messageID, current, emoji)
		current = emoji
	}
}

// mark adds a result reaction to a message (the agent's reply a person
// reacted to).
func (h *Handler) mark(channelID, messageID, emoji string) {
	if err := h.api.React(channelID, messageID, emoji); err != nil {
		slog.Debug("discord: result mark", "error", err)
	}
}

func (h *Handler) setStatus(channelID, messageID, prev, next string) {
	if prev == next {
		return
	}
	if prev != "" {
		if err := h.api.Unreact(channelID, messageID, prev); err != nil {
			slog.Debug("discord: remove reaction", "error", err)
		}
	}
	if next != "" {
		if err := h.api.React(channelID, messageID, next); err != nil {
			slog.Debug("discord: add reaction", "error", err)
		}
	}
}

// typing keeps the typing indicator up (it lasts ~10 s per call) until the
// returned stop is called.
func (h *Handler) typing(channelID string) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(8 * time.Second)
		defer t.Stop()
		for {
			_ = h.api.Typing(channelID)
			select {
			case <-done:
				return
			case <-t.C:
			}
		}
	}()
	return func() { close(done) }
}

func (h *Handler) reply(channelID, text string) {
	if _, err := h.api.Send(channelID, &discordgo.MessageSend{Content: text, AllowedMentions: noPings()}); err != nil {
		slog.Warn("discord: reply failed", "error", err)
	}
}

// Waits between attempts to deliver a finished reply. The edit gets a short
// run because a new message is the fallback; the new message gets about two
// minutes, long enough for a dead connection to be detected and replaced (see
// restClient). Observed 2026-11-09: a final edit timed out once, was only
// logged, and the turn was recorded answered while the person saw a
// placeholder.
var (
	editRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}
	sendRetryDelays = []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second}
)

// retry runs try, then again after each delay while it fails.
func retry(what string, delays []time.Duration, try func() error) error {
	err := try()
	for i := 0; err != nil && i < len(delays); i++ {
		slog.Warn("discord: "+what+" failed, retrying", "try", i+1, "wait", delays[i], "error", err)
		time.Sleep(delays[i])
		err = try()
	}
	return err
}

// deliverReply puts a finished reply in front of the person and returns the
// ids of the messages that hold it, or an error when no attempt landed.
//
// A reply that fits one message replaces the placeholder. If that edit keeps
// failing, the reply goes out as a new message instead. A longer reply
// replaces the placeholder with chunks; those are retried only while none has
// landed, because re-sending after a partial send would repeat the chunks the
// person already has.
func (h *Handler) deliverReply(channelID, placeholderID, shown string) ([]int, error) {
	editDelays, sendDelays := editRetryDelays, sendRetryDelays
	if h.editRetry != nil {
		editDelays = h.editRetry
	}
	if h.sendRetry != nil {
		sendDelays = h.sendRetry
	}
	body, embeds := extractCards(shown)
	// Converted before it is measured: a mention is longer than "@name".
	body, _ = h.bot.render(body)
	if len([]rune(fenceTables(body))) <= maxMessageLen && len(embeds) <= maxEmbedsPerMessage {
		err := retry("final edit", editDelays, func() error {
			return h.editFinal(channelID, placeholderID, fenceTables(body), embeds)
		})
		if err == nil {
			id, aerr := strconv.Atoi(placeholderID)
			if aerr != nil {
				return nil, nil
			}
			h.bot.remember(id, channelID)
			return []int{id}, nil
		}
		slog.Warn("discord: placeholder cannot be edited; posting the reply as a new message", "error", err)
	}
	if err := h.api.Delete(channelID, placeholderID); err != nil {
		slog.Warn("discord: delete placeholder before reply", "error", err)
	}
	var ids []int
	err := retry("reply send", sendDelays, func() error {
		var err error
		ids, err = h.bot.sendChunks(channelID, shown, nil)
		if len(ids) > 0 {
			return nil // partly delivered: keep what landed rather than repeat it
		}
		if err == nil {
			err = errors.New("no message sent")
		}
		return err
	})
	return ids, err
}

// editFinal writes the finished reply into the placeholder, with any cards
// as embeds under it.
func (h *Handler) editFinal(channelID, messageID, text string, embeds []*discordgo.MessageEmbed) error {
	if len(embeds) == 0 {
		return h.editText(channelID, messageID, text)
	}
	content := h.bot.renderWithin(text)
	if _, err := h.api.Edit(&discordgo.MessageEdit{ID: messageID, Channel: channelID, Content: &content,
		Embeds: &embeds, AllowedMentions: noPings()}); err != nil {
		slog.Warn("discord: final edit with cards failed", "error", err, "message", messageID)
		return err
	}
	return nil
}

func (h *Handler) editText(channelID, messageID, text string) error {
	// Edits never notify on Discord, so a reply's "@name" shows as a mention
	// without pinging — the person is already in the conversation.
	content := h.bot.renderWithin(text)
	if _, err := h.api.Edit(&discordgo.MessageEdit{ID: messageID, Channel: channelID, Content: &content, AllowedMentions: noPings()}); err != nil {
		slog.Warn("discord: edit failed", "error", err, "message", messageID)
		return err
	}
	return nil
}

// downloadAttachments fetches images, PDFs and text files for the turn. Images
// and PDFs go to the model as media; a text file (HTML, Markdown, CSV, JSON,
// source code) is saved to a temp path named in the turn text so the agent can
// Read it. Any other file is named in the text as unreadable, so it never
// vanishes without a word. It returns the text to send (a caption stand-in
// when the message had no words), the text-file paths to remove after the
// turn, and false when a download failed and the turn should not run.
func (h *Handler) downloadAttachments(ctx context.Context, m *discordgo.Message, w where, msgID int, text string) ([]bridge.ImageInfo, []bridge.PDFInfo, []string, string, bool) {
	var images []bridge.ImageInfo
	var pdfs []bridge.PDFInfo
	var files []string
	var notes []string
	fail := func() ([]bridge.ImageInfo, []bridge.PDFInfo, []string, string, bool) {
		cleanupMedia(images, pdfs)
		removeFiles(files)
		return nil, nil, nil, text, false
	}
	got, ok := h.downloadAll(ctx, m.Attachments)
	if !ok {
		return fail()
	}
	for i, a := range m.Attachments {
		path, size := got[i].path, got[i].size
		switch attachmentKind(a) {
		case kindImage:
			img := bridge.ImageInfo{Path: path, Width: a.Width, Height: a.Height, Size: size}
			h.bridge.ArchiveInboundMedia(w.conv.ChatID, w.conv.ThreadID, msgID, text, &img)
			images = append(images, img)
		case kindPDF:
			pdfs = append(pdfs, bridge.PDFInfo{Path: path, Size: size})
		case kindText:
			files = append(files, path)
			notes = append(notes, fmt.Sprintf("[attached file %q (%d bytes) saved at %s — Read it to see the contents]", a.Filename, size, path))
		default:
			slog.Warn("discord: attachment type not supported, not downloaded",
				"chat_id", w.conv.ChatID, "file", a.Filename, "content_type", a.ContentType, "size", a.Size)
			notes = append(notes, fmt.Sprintf("[attached file %q (%s) could not be opened: this file type is not supported — ask for a PDF, an image, or the text pasted]", a.Filename, orUnknown(a.ContentType)))
		}
	}
	if len(notes) > 0 {
		if text != "" {
			text += "\n\n"
		}
		text += strings.Join(notes, "\n")
	}
	if text == "" {
		switch {
		case len(images) > 0:
			text = "(photo)"
		case len(pdfs) > 0:
			text = "(pdf)"
		}
	}
	return images, pdfs, files, text, true
}

type attachKind int

const (
	kindOther attachKind = iota // named in the text as unsupported, not downloaded
	kindImage
	kindPDF
	kindText
)

func attachmentKind(a *discordgo.MessageAttachment) attachKind {
	ct := strings.ToLower(a.ContentType)
	switch {
	case strings.HasPrefix(ct, "image/"):
		return kindImage
	case ct == "application/pdf":
		return kindPDF
	case isTextFile(ct, a.Filename):
		return kindText
	}
	return kindOther
}

type fetched struct {
	path string
	size int64
	err  error
}

// downloadAll fetches every downloadable attachment of a message at once and
// returns the results in attachment order. They used to be fetched one after
// another, so a 3-photo message waited for three downloads in a row (about
// 1–1.5 s each for 4 MB photos) before the turn could start. If any download
// fails, the ones that succeeded are removed and ok is false.
func (h *Handler) downloadAll(ctx context.Context, atts []*discordgo.MessageAttachment) ([]fetched, bool) {
	out := make([]fetched, len(atts))
	var wg sync.WaitGroup
	for i, a := range atts {
		var pattern string
		switch attachmentKind(a) {
		case kindImage:
			pattern = "dc-photo-*" + extFor(a.Filename, ".jpg")
		case kindPDF:
			pattern = "dc-pdf-*.pdf"
		case kindText:
			pattern = "dc-file-*" + extFor(a.Filename, ".txt")
		default:
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			path, size, err := h.download(ctx, a, pattern)
			out[i] = fetched{path: path, size: size, err: err}
		}()
	}
	wg.Wait()
	ok := true
	for i, f := range out {
		if f.err != nil {
			slog.Error("discord: attachment download failed", "error", f.err, "file", atts[i].Filename)
			ok = false
		}
	}
	if !ok {
		for _, f := range out {
			if f.path != "" {
				os.Remove(f.path)
			}
		}
		return nil, false
	}
	return out, true
}

// textFileExts are files the agent can Read as text when Discord sends no
// content type, or a generic one (application/octet-stream).
var textFileExts = map[string]bool{
	".txt": true, ".md": true, ".markdown": true, ".html": true, ".htm": true,
	".csv": true, ".tsv": true, ".json": true, ".jsonl": true, ".xml": true,
	".yaml": true, ".yml": true, ".toml": true, ".log": true, ".svg": true,
	".go": true, ".py": true, ".js": true, ".ts": true, ".tsx": true, ".jsx": true,
	".css": true, ".sh": true, ".sql": true,
}

// isTextFile reports whether an attachment is text the agent can Read.
func isTextFile(contentType, filename string) bool {
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.TrimSpace(ct)
	switch {
	case strings.HasPrefix(ct, "text/"):
		return true
	case ct == "application/json", ct == "application/xml", ct == "application/javascript",
		ct == "application/x-yaml", ct == "application/yaml", ct == "application/toml":
		return true
	}
	return textFileExts[strings.ToLower(filepath.Ext(filename))]
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown type"
	}
	return s
}

// removeFiles deletes the text-file temp copies once the turn is over.
func removeFiles(paths []string) {
	for _, p := range paths {
		os.Remove(p)
	}
}

func (h *Handler) download(ctx context.Context, a *discordgo.MessageAttachment, pattern string) (string, int64, error) {
	if a.Size > maxAttachmentBytes {
		return "", 0, fmt.Errorf("attachment %s is %d bytes, over the %d cap", a.Filename, a.Size, maxAttachmentBytes)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("download %s: status %d", a.Filename, resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxAttachmentBytes))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", 0, err
	}
	return tmp.Name(), n, nil
}

// stickerURL is where Discord serves a sticker's image. A variable so tests
// can point it at a local server.
var stickerURL = func(id, ext string) string {
	return "https://media.discordapp.net/stickers/" + id + "." + ext
}

// stickerTurn turns a sticker into something the agent can read, the way the
// Telegram handler does: the sender and sticker name in words, and the image
// when there is one. A sticker-only message used to arrive with empty text and
// be dropped without a trace. Lottie stickers are vector animations with no
// image form, so they are described in words only.
func (h *Handler) stickerTurn(ctx context.Context, m *discordgo.Message, sender, text string, images []bridge.ImageInfo) ([]bridge.ImageInfo, string) {
	for _, st := range m.StickerItems {
		if st == nil {
			continue
		}
		desc := "(sticker from " + sender + ": " + st.Name + ")"
		if text == "" {
			text = desc
		} else {
			text += " [sticker: " + st.Name + "]"
		}
		ext := ""
		switch st.FormatType {
		case discordgo.StickerFormatTypePNG, discordgo.StickerFormatTypeAPNG:
			ext = "png"
		case discordgo.StickerFormatTypeGIF:
			ext = "gif"
		default:
			text += " [animated sticker, no image]"
			continue
		}
		if len(images) > 0 {
			continue // a photo in the same message says more than the sticker
		}
		path, size, err := h.download(ctx, &discordgo.MessageAttachment{URL: stickerURL(st.ID, ext), Filename: st.Name + "." + ext}, "dc-sticker-*."+ext)
		if err != nil {
			slog.Warn("discord: sticker image download failed, sending words only", "error", err, "sticker", st.ID)
			continue
		}
		images = append(images, bridge.ImageInfo{Path: path, Size: size})
	}
	return images, text
}

// cleanupMedia removes downloaded temp files. Archived images were moved to
// the media store (MediaID set) and are kept.
func cleanupMedia(images []bridge.ImageInfo, pdfs []bridge.PDFInfo) {
	for _, img := range images {
		if img.MediaID == 0 {
			os.Remove(img.Path)
		}
	}
	for _, p := range pdfs {
		os.Remove(p.Path)
	}
}

func extFor(name, def string) string {
	if e := strings.ToLower(filepath.Ext(name)); e != "" && len(e) <= 5 {
		return e
	}
	return def
}

// transcriptText is what a group message contributes to the shared
// transcript: its words, else a marker for what was attached.
func transcriptText(m *discordgo.Message) string {
	if t := strings.TrimSpace(m.Content); t != "" {
		return t
	}
	if len(m.Attachments) > 0 {
		return "(attachment)"
	}
	for _, st := range m.StickerItems {
		if st != nil {
			return "(sticker: " + st.Name + ")"
		}
	}
	return ""
}

func looksLikeQuestion(s string) bool {
	t := strings.TrimSpace(s)
	return strings.HasSuffix(t, "?") || strings.HasSuffix(t, "？")
}

// progressInterval is how often the placeholder's progress phrase changes
// before the first words arrive — the same 2 s cadence as Telegram.
const progressInterval = 2 * time.Second

// streamer owns every edit of the placeholder. Before the reply's first
// words it shows the agent's progress voice (what it is thinking or which
// kind of tool it is using); after, it flushes the growing reply at most once
// per streamEditInterval. One goroutine does both, so a late progress edit
// can never overwrite streamed text.
type streamer struct {
	api       api
	channelID string
	messageID string
	voice     *progress.Voice
	render    func(string) (string, []string) // mentions; nil = as written

	mu           sync.Mutex
	text         strings.Builder
	tool         string
	firstVisible time.Time
	dirty        chan struct{}
	done         chan struct{}
}

func newStreamer(a api, channelID, messageID string, voice *progress.Voice) *streamer {
	s := &streamer{api: a, channelID: channelID, messageID: messageID, voice: voice,
		dirty: make(chan struct{}, 1), done: make(chan struct{})}
	go s.loop(progressInterval)
	return s
}

func (s *streamer) append(delta string) {
	s.mu.Lock()
	s.text.WriteString(delta)
	s.mu.Unlock()
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

// setTool records the tool now running ("" when it finished), for the
// progress phrase.
func (s *streamer) setTool(name string) {
	s.mu.Lock()
	s.tool = name
	s.mu.Unlock()
}

func (s *streamer) edit(content string) error {
	_, err := s.api.Edit(&discordgo.MessageEdit{ID: s.messageID, Channel: s.channelID, Content: &content, AllowedMentions: noPings()})
	return err
}

func (s *streamer) loop(every time.Duration) {
	defer close(s.done)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	tick := 0
	last := ""
	var lastEdit time.Time
	for {
		select {
		case _, ok := <-s.dirty:
			if !ok {
				return
			}
			if !lastEdit.IsZero() {
				if wait := streamEditInterval - time.Since(lastEdit); wait > 0 {
					time.Sleep(wait)
				}
			}
			s.mu.Lock()
			cur := s.text.String()
			s.mu.Unlock()
			if cur == last || strings.TrimSpace(cur) == "" {
				continue
			}
			view := streamView(hideCards(cur), maxMessageLen)
			if s.render != nil {
				view, _ = s.render(view)
				view = truncateRunes(view, maxMessageLen)
			}
			if err := s.edit(view); err != nil {
				slog.Debug("discord: streaming edit failed", "error", err)
				continue
			}
			last = cur
			lastEdit = time.Now()
			s.mu.Lock()
			if s.firstVisible.IsZero() {
				s.firstVisible = lastEdit
			}
			s.mu.Unlock()
		case <-ticker.C:
			s.mu.Lock()
			started := s.text.Len() > 0
			tool := s.tool
			s.mu.Unlock()
			if started {
				ticker.Stop() // the reply itself is the progress now
				continue
			}
			tick++
			msg := s.voice.Thinking(tick)
			if tool != "" {
				msg = s.voice.Tool(tick, tool)
			}
			if err := s.edit(msg); err != nil {
				slog.Debug("discord: progress edit failed", "error", err)
			}
		}
	}
}

// close stops streaming and returns when the first words became visible
// (zero if nothing streamed). The final text is written by the caller.
func (s *streamer) close() time.Time {
	close(s.dirty)
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstVisible
}
