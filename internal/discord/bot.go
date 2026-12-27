package discord

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/rcliao/shell/internal/bridge"
)

// api is the slice of Discord the bot uses. The gateway session implements it
// in production; tests supply a fake, so the turn logic runs without a
// network.
type api interface {
	Send(channelID string, m *discordgo.MessageSend) (*discordgo.Message, error)
	Edit(m *discordgo.MessageEdit) (*discordgo.Message, error)
	Delete(channelID, messageID string) error
	React(channelID, messageID, emoji string) error
	Unreact(channelID, messageID, emoji string) error
	Typing(channelID string) error
	Pin(channelID, messageID string) error
	Unpin(channelID, messageID string) error
	// Messages returns a channel's most recent messages, newest first.
	Messages(channelID string, limit int) ([]*discordgo.Message, error)
	// Channel returns channel metadata, from the gateway's cache when it has it.
	Channel(channelID string) (*discordgo.Channel, error)
	// StartForumThread creates a forum post (places.go).
	StartForumThread(forumID string, t *discordgo.ThreadStart, m *discordgo.MessageSend) (*discordgo.Channel, error)
	// StartMessageThread opens a thread under a message (places.go).
	StartMessageThread(channelID, messageID string, t *discordgo.ThreadStart) (*discordgo.Channel, error)
	// EditChannel edits a channel, thread or post: tags, archived (places.go).
	EditChannel(channelID string, e *discordgo.ChannelEdit) (*discordgo.Channel, error)
	// Area places (places.go): list and create a server's channels, and list
	// its open threads.
	GuildChannels(guildID string) ([]*discordgo.Channel, error)
	CreateGuildChannel(guildID string, d discordgo.GuildChannelCreateData) (*discordgo.Channel, error)
	ActiveThreads(guildID string) ([]*discordgo.Channel, error)
	DeleteChannel(channelID string) error
	// Respond answers an interaction (a button click or slash command).
	Respond(i *discordgo.Interaction, r *discordgo.InteractionResponse) error
	// EditResponse fills a deferred interaction reply; Followup adds more.
	EditResponse(i *discordgo.Interaction, e *discordgo.WebhookEdit) error
	Followup(i *discordgo.Interaction, p *discordgo.WebhookParams) error
}

// Bot is one agent's Discord presence: inbound turns through Handler, and the
// daemon's outbound sends (reminders, relays, the project home) through the
// methods below.
type Bot struct {
	api      api
	session  *discordgo.Session // nil in tests
	addr     *Addresses
	handler  *Handler
	dedup    func(chatID, threadID int64, text string) bool
	mentions *Mentions
	peers    *Peers
	onThread func(ThreadEvent)

	// Edits and pins name a message but not its channel (the outbound
	// interface was cut to Telegram, where chat + message id is enough). A
	// Discord edit needs the channel, so remember it for recent sends; a miss
	// falls back to the chat's main channel.
	chanMu      sync.Mutex
	msgChannel  map[int]string
	msgOrder    []int
	msgCapacity int
}

// Options wires a Bot to the rest of the daemon.
type Options struct {
	Addresses *Addresses
	Bridge    *bridge.Bridge
	Agent     AgentConfig
	// Authorize applies the existing (Telegram-keyed) access policy to a
	// linked person. Passed in so this package does not import telegram.
	Authorize func(userID, chatID int64, isGroup bool) bool
	// ProgressPhrasesPath is the agent's own progress-phrase file (the same
	// one Telegram reads); "" uses the built-in phrases.
	ProgressPhrasesPath string
	// Mentions turns "@name" into a Discord mention that notifies that
	// person; nil = no conversion.
	Mentions *Mentions
	// Peers is the directory of fellow agents' bot accounts (peers.go); nil
	// = none known.
	Peers *Peers
	// ReplyButtons puts Regenerate / Remember buttons under each reply.
	ReplyButtons bool
	// OnThread hears what people do to forum posts with Discord's own
	// controls (threads.go). Each event is delivered on its own goroutine.
	OnThread func(ThreadEvent)
	// Steer folds a message sent during a turn into that turn; StopButton
	// puts a Stop button on the placeholder (steer.go).
	Steer      bool
	StopButton bool
	// AnswerButtons turns a reply's ```choices block into tap-to-answer
	// buttons (experiment).
	AnswerButtons bool
}

// NewBot opens nothing yet: Start connects the gateway.
func NewBot(token string, opts Options) (*Bot, error) {
	if token == "" {
		return nil, errors.New("discord: empty bot token")
	}
	s, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, fmt.Errorf("discord: %w", err)
	}
	s.Identify.Intents = discordgo.IntentsGuilds |
		discordgo.IntentsGuildMessages |
		discordgo.IntentsDirectMessages |
		discordgo.IntentsMessageContent |
		discordgo.IntentsGuildMessageReactions |
		discordgo.IntentsDirectMessageReactions
	s.StateEnabled = true
	s.Client = restClient()

	b := newBot(sessionAPI{s}, opts)
	b.session = s
	s.AddHandler(func(_ *discordgo.Session, r *discordgo.Ready) {
		b.handler.selfID = r.User.ID
		b.peers.Announce(r.User.ID)
		if r.Application != nil {
			go b.registerCommands(r.Application.ID)
		}
		slog.Info("discord: connected", "bot", r.User.Username, "guilds", len(r.Guilds))
	})
	// Turns run under a background context, not Start's: a drain-restart
	// closes the gateway, but a turn in flight must finish (the Telegram
	// handler detaches the same way). discordgo runs each handler in its own
	// goroutine, so a long turn never stalls the gateway.
	s.AddHandler(func(_ *discordgo.Session, t *discordgo.ThreadCreate) {
		if t.NewlyCreated { // also sent when the bot is merely added to a thread
			b.handleThread(ThreadCreated, t.Channel, nil)
		}
	})
	s.AddHandler(func(_ *discordgo.Session, t *discordgo.ThreadUpdate) {
		b.handleThread(ThreadUpdated, t.Channel, t.BeforeUpdate)
	})
	s.AddHandler(func(_ *discordgo.Session, t *discordgo.ThreadDelete) {
		b.handleThread(ThreadDeleted, t.Channel, nil)
	})
	s.AddHandler(func(_ *discordgo.Session, m *discordgo.MessageCreate) {
		b.handler.HandleMessage(context.Background(), m.Message)
	})
	s.AddHandler(func(_ *discordgo.Session, r *discordgo.MessageReactionAdd) {
		b.handler.HandleReaction(context.Background(), r.MessageReaction)
	})
	s.AddHandler(func(_ *discordgo.Session, i *discordgo.InteractionCreate) {
		b.handler.HandleInteraction(context.Background(), i.Interaction)
	})
	return b, nil
}

func newBot(a api, opts Options) *Bot {
	b := &Bot{
		api:         a,
		addr:        opts.Addresses,
		mentions:    opts.Mentions,
		peers:       opts.Peers,
		onThread:    opts.OnThread,
		msgChannel:  map[int]string{},
		msgCapacity: 5000,
	}
	b.handler = newHandler(a, b, opts)
	return b
}

// Start connects the gateway and blocks until ctx is cancelled, matching the
// daemon's transport lifecycle.
func (b *Bot) Start(ctx context.Context) {
	if b.session == nil {
		<-ctx.Done()
		return
	}
	// discordgo reconnects on its own once connected, but not after a failed
	// first Open — so a boot before the network is up would leave the family
	// unanswered until a restart. Retry with backoff instead.
	delay := 5 * time.Second
	for {
		err := b.session.Open()
		if err == nil {
			break
		}
		slog.Error("discord: gateway connect failed — retrying", "error", err, "in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay < 5*time.Minute {
			delay *= 2
		}
	}
	<-ctx.Done()
	if err := b.session.Close(); err != nil {
		slog.Warn("discord: close", "error", err)
	}
}

// Routes reports whether sends for this conversation belong to Discord.
func (b *Bot) Routes(chatID, threadID int64) bool {
	_, ok := b.addr.Outbound(chatID, threadID)
	return ok
}

// SetOutboundDedup installs the proactive-send dedup check.
func (b *Bot) SetOutboundDedup(check func(chatID, threadID int64, text string) bool) {
	b.dedup = check
}

func (b *Bot) target(chatID, threadID int64) (string, error) {
	t, ok := b.addr.Outbound(chatID, threadID)
	if !ok {
		return "", fmt.Errorf("discord: chat %d is not on discord", chatID)
	}
	return t.ChannelID, nil
}

// channelOf finds the channel a sent message lives in.
func (b *Bot) channelOf(chatID int64, messageID int) (string, error) {
	b.chanMu.Lock()
	ch, ok := b.msgChannel[messageID]
	b.chanMu.Unlock()
	if ok {
		return ch, nil
	}
	return b.target(chatID, 0)
}

func (b *Bot) remember(messageID int, channelID string) {
	b.chanMu.Lock()
	defer b.chanMu.Unlock()
	if _, ok := b.msgChannel[messageID]; !ok {
		b.msgOrder = append(b.msgOrder, messageID)
	}
	b.msgChannel[messageID] = channelID
	for len(b.msgOrder) > b.msgCapacity {
		delete(b.msgChannel, b.msgOrder[0])
		b.msgOrder = b.msgOrder[1:]
	}
}

// send posts one message and records where it went.
func (b *Bot) send(channelID string, m *discordgo.MessageSend) (int, error) {
	// A new message is the only thing that notifies: only the people the
	// agent named with "@name" are pinged.
	var users []string
	m.Content, users = b.render(m.Content)
	return b.sendRendered(channelID, m, users)
}

// sendRendered sends a message whose mentions are already converted. users
// are the people the whole text named; only those this message actually
// mentions are pinged by it.
func (b *Bot) sendRendered(channelID string, m *discordgo.MessageSend, users []string) (int, error) {
	var pings []string
	for _, u := range users {
		if strings.Contains(m.Content, "<@"+u+">") {
			pings = append(pings, u)
		}
	}
	m.AllowedMentions = &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}, Users: pings}
	sent, err := b.api.Send(channelID, m)
	if err != nil {
		return 0, err
	}
	id, err := strconv.Atoi(sent.ID)
	if err != nil {
		return 0, fmt.Errorf("discord: message id %q: %w", sent.ID, err)
	}
	b.remember(id, channelID)
	return id, nil
}

// sendChunks sends text as one or more messages; buttons ride the last one.
// Returns the ids of the messages that landed.
func (b *Bot) sendChunks(channelID, text string, buttons []bridge.LinkButton) ([]int, error) {
	return b.sendChunksTo(channelID, text, buttons, "")
}

// sendChunksTo is sendChunks with the first message sent as a Discord reply
// to replyTo ("" = an ordinary message).
func (b *Bot) sendChunksTo(channelID, text string, buttons []bridge.LinkButton, replyTo string) ([]int, error) {
	// Scheduled and relayed messages ask questions too: their choices block
	// becomes answer buttons, same as a live reply's.
	var choices []string
	if b.handler != nil && b.handler.choices {
		text, choices = extractChoices(text)
	}
	text, embeds := extractCards(text)
	if text == "" && len(embeds) == 0 {
		text = "(empty response)"
	}
	// Mentions are converted before the text is cut to Discord's limit: a
	// mention is longer than the "@name" it replaces, so converting a chunk
	// that was cut to exactly the limit pushes it over and Discord refuses it.
	text, users := b.render(text)
	var chunks []string
	if text != "" {
		chunks = splitMessage(fenceTables(text), maxMessageLen)
	}
	// Cards ride the last text chunk; more than one message's worth follow
	// in their own messages. Buttons go on the very last message.
	batches := embedBatches(embeds)
	type msgPlan struct {
		content string
		embeds  []*discordgo.MessageEmbed
	}
	var plan []msgPlan
	for _, c := range chunks {
		plan = append(plan, msgPlan{content: c})
	}
	for i, batch := range batches {
		if i == 0 && len(plan) > 0 {
			plan[len(plan)-1].embeds = batch
			continue
		}
		plan = append(plan, msgPlan{embeds: batch})
	}
	var ids []int
	var lastErr error
	for i, p := range plan {
		m := &discordgo.MessageSend{Content: p.content, Embeds: p.embeds}
		if i == 0 && replyTo != "" {
			// A message deleted in the meantime must not cost the reply.
			exists := false
			m.Reference = &discordgo.MessageReference{MessageID: replyTo, ChannelID: channelID, FailIfNotExists: &exists}
		}
		if i == len(plan)-1 {
			m.Components = append(choiceRow(choices, false, ""), linkButtons(buttons)...)
		}
		id, err := b.sendRendered(channelID, m, users)
		if err != nil {
			slog.Error("discord: send failed", "error", err, "channel", channelID)
			lastErr = err
			continue
		}
		ids = append(ids, id)
	}
	return ids, lastErr
}

// render applies both mention conversions to outgoing text: "@person" (which
// may ping, and returns who) and "@peer" (which only shows as a mention).
func (b *Bot) render(text string) (string, []string) {
	text, users := b.mentions.Render(text)
	return b.peers.Render(text), users
}

// renderWithin converts mentions and then cuts to Discord's limit, in that
// order (see sendChunksTo). For edits, which never ping.
func (b *Bot) renderWithin(text string) string {
	text, _ = b.render(text)
	return truncateRunes(text, maxMessageLen)
}

// peerReplyWindow is how far back a hand-off is looked for. A peer's turn
// starts within seconds of the message that addressed it and runs for well
// under this.
const peerReplyWindow = 15 * time.Minute

// SendPeerReply posts this agent's answer to a fellow agent's hand-off as a
// Discord reply to the message that addressed it, so the family sees which
// message is being answered. peerBot is the bot username of the agent that
// handed off. When that message cannot be found the answer is sent as an
// ordinary message: the link is a courtesy, the answer is not.
func (b *Bot) SendPeerReply(chatID, threadID int64, text, peerBot string) error {
	if b.dedup != nil && b.dedup(chatID, threadID, text) {
		return nil
	}
	ch, err := b.target(chatID, threadID)
	if err != nil {
		slog.Error("discord: send dropped", "error", err)
		return err
	}
	_, err = b.sendChunksTo(ch, text, nil, b.lastMessageFrom(ch, peerBot))
	return err
}

// lastMessageFrom returns the id of the peer's newest recent message in a
// channel, "" when there is none.
func (b *Bot) lastMessageFrom(channelID, peerBot string) string {
	peerID, ok := b.peers.ID(peerBot)
	if !ok {
		return ""
	}
	msgs, err := b.api.Messages(channelID, 50)
	if err != nil {
		slog.Debug("discord: recent messages", "error", err, "channel", channelID)
		return ""
	}
	for _, m := range msgs { // newest first
		if m == nil || m.Author == nil || m.Author.ID != peerID {
			continue
		}
		if !m.Timestamp.IsZero() && time.Since(m.Timestamp) > peerReplyWindow {
			return ""
		}
		return m.ID
	}
	return ""
}

func (b *Bot) SendText(chatID, threadID int64, text string) {
	_ = b.SendTextButtons(chatID, threadID, text, nil)
}

// SendReply delivers the answer to a message and reports whether it landed.
// It skips the outbound dedup, which records a text before sending it and
// would therefore swallow a retry of a reply whose first send failed.
func (b *Bot) SendReply(chatID, threadID int64, text string) error {
	ch, terr := b.target(chatID, threadID)
	if terr != nil {
		return terr
	}
	ids, err := b.sendChunks(ch, text, nil)
	if len(ids) > 0 {
		// Partly delivered. Reporting failure would make the caller re-send
		// every chunk, repeating the ones the person already has.
		return nil
	}
	return err
}

// restClient is discordgo's default REST client (20s timeout) with HTTP/2
// health pings.
//
// Without them a connection that died in a network blip stays in the pool:
// Go keeps handing every request to it, each one waits the full timeout, and
// the bot cannot post anything until the process restarts. Observed
// 2026-11-09: five minutes of "awaiting headers" timeouts on every send while
// a fresh connection from the same host answered in 0.1s. With pings, a
// connection that stops answering is closed within about 25s and the next
// request dials a new one.
func restClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 15 * time.Second, // ping a connection idle this long
		PingTimeout:     10 * time.Second, // close it if the ping goes unanswered
	}
	return &http.Client{Timeout: 20 * time.Second, Transport: tr}
}

func (b *Bot) SendTextButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) error {
	if b.dedup != nil && b.dedup(chatID, threadID, text) {
		return nil
	}
	ch, err := b.target(chatID, threadID)
	if err != nil {
		slog.Error("discord: send dropped", "error", err)
		return err
	}
	_, err = b.sendChunks(ch, text, buttons)
	return err
}

// maxUploadBytes is Discord's default per-file limit for bots (20 MiB since
// 2026-09-03; boosted servers allow more, but this server is not boosted).
const maxUploadBytes = 20 << 20

// errTooLarge is returned for a file over the upload limit.
var errTooLarge = errors.New("discord: file over the upload limit")

// sendFile uploads one file. A file that cannot be delivered is said out
// loud in the conversation — before this, an oversized video or document
// the agent produced vanished with only a log line, and the family was left
// waiting for something that would never come.
func (b *Bot) sendFile(chatID, threadID int64, name string, data []byte, caption string) error {
	ch, err := b.target(chatID, threadID)
	if err != nil {
		return err
	}
	if len(data) > maxUploadBytes {
		b.fileNotice(ch, name, len(data), caption, "Discord's limit is "+humanBytes(maxUploadBytes)+". Ask me for a smaller or shorter version, or a link instead.")
		return fmt.Errorf("%w: %s is %d bytes", errTooLarge, name, len(data))
	}
	caption = truncateRunes(caption, maxMessageLen)
	_, err = b.send(ch, &discordgo.MessageSend{
		Content: caption,
		Files:   []*discordgo.File{{Name: name, Reader: bytes.NewReader(data)}},
	})
	if err != nil {
		b.fileNotice(ch, name, len(data), caption, "Discord refused the upload. Ask me to try again, or for a link instead.")
	}
	return err
}

// fileNotice tells the conversation a file could not be attached, keeping
// the caption so its words are not lost with the file.
func (b *Bot) fileNotice(channelID, name string, size int, caption, why string) {
	msg := "⚠️ I couldn't attach **" + name + "** (" + humanBytes(size) + "). " + why
	if c := strings.TrimSpace(caption); c != "" {
		msg += "\n" + c
	}
	if _, err := b.send(channelID, &discordgo.MessageSend{Content: truncateRunes(msg, maxMessageLen)}); err != nil {
		slog.Error("discord: file notice failed too", "error", err, "file", name)
	}
}

// humanBytes renders a size the way a person reads it: "23.4 MB".
func humanBytes(n int) string {
	const mb = 1 << 20
	if n >= mb {
		return strconv.FormatFloat(float64(n)/mb, 'f', 1, 64) + " MB"
	}
	return strconv.Itoa((n+1023)/1024) + " KB"
}

func (b *Bot) SendPhoto(chatID, threadID int64, data []byte, caption string) error {
	err := b.sendFile(chatID, threadID, "image"+imageExt(data), data, caption)
	if err != nil {
		slog.Error("discord: photo send failed", "error", err, "chat_id", chatID)
	}
	return err
}

func (b *Bot) SendVideo(chatID, threadID int64, data []byte, caption string) {
	if err := b.sendFile(chatID, threadID, "video.mp4", data, caption); err != nil {
		slog.Error("discord: video send failed", "error", err, "chat_id", chatID)
	}
}

func (b *Bot) SendDocument(chatID, threadID int64, path, caption string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("discord: read document: %w", err)
	}
	return b.sendFile(chatID, threadID, filepath.Base(path), data, caption)
}

func (b *Bot) SendMessageID(chatID, threadID int64, text string) (int, error) {
	return b.SendMessageIDButtons(chatID, threadID, text, nil)
}

func (b *Bot) SendMessageIDButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) (int, error) {
	ch, err := b.target(chatID, threadID)
	if err != nil {
		return 0, err
	}
	// An id-returning send is edited in place later (the pinned project
	// home), so it must stay one message.
	return b.send(ch, &discordgo.MessageSend{
		Content:    truncateRunes(text, maxMessageLen),
		Components: linkButtons(buttons),
	})
}

func (b *Bot) EditMessage(chatID int64, messageID int, text string) error {
	return b.EditMessageButtons(chatID, messageID, text, nil)
}

func (b *Bot) EditMessageButtons(chatID int64, messageID int, text string, buttons []bridge.LinkButton) error {
	ch, err := b.channelOf(chatID, messageID)
	if err != nil {
		return err
	}
	content := b.renderWithin(text)
	components := linkButtons(buttons)
	if components == nil {
		components = []discordgo.MessageComponent{} // clear old buttons
	}
	_, err = b.api.Edit(&discordgo.MessageEdit{
		ID: strconv.Itoa(messageID), Channel: ch,
		Content: &content, Components: &components,
		AllowedMentions: noPings(),
	})
	return err
}

func (b *Bot) PinMessage(chatID int64, messageID int, silent bool) error {
	ch, err := b.channelOf(chatID, messageID)
	if err != nil {
		return err
	}
	return b.api.Pin(ch, strconv.Itoa(messageID))
}

func (b *Bot) UnpinMessage(chatID int64, messageID int) error {
	ch, err := b.channelOf(chatID, messageID)
	if err != nil {
		return err
	}
	return b.api.Unpin(ch, strconv.Itoa(messageID))
}

// linkButtons renders URL buttons, five to a row (Discord's limit).
func linkButtons(buttons []bridge.LinkButton) []discordgo.MessageComponent {
	if len(buttons) == 0 {
		return nil
	}
	var rows []discordgo.MessageComponent
	var row []discordgo.MessageComponent
	for _, lb := range buttons {
		row = append(row, discordgo.Button{Label: truncateRunes(lb.Label, 80), Style: discordgo.LinkButton, URL: lb.URL})
		if len(row) == 5 {
			rows = append(rows, discordgo.ActionsRow{Components: row})
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, discordgo.ActionsRow{Components: row})
	}
	return rows
}

// noPings stops the agent's text from notifying anyone: a reply that quotes
// "@everyone" or a user mention must not ping the family.
func noPings() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
}

func imageExt(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG")):
		return ".png"
	case bytes.HasPrefix(data, []byte("GIF8")):
		return ".gif"
	case len(data) > 12 && string(data[8:12]) == "WEBP":
		return ".webp"
	default:
		return ".jpg"
	}
}

func truncateRunes(s string, max int) string {
	i := byteIndexOfRune(s, max)
	return s[:i]
}

// sessionAPI adapts the gateway session to api.
type sessionAPI struct{ s *discordgo.Session }

func (a sessionAPI) Send(ch string, m *discordgo.MessageSend) (*discordgo.Message, error) {
	return a.s.ChannelMessageSendComplex(ch, m)
}
func (a sessionAPI) Edit(m *discordgo.MessageEdit) (*discordgo.Message, error) {
	return a.s.ChannelMessageEditComplex(m)
}
func (a sessionAPI) Delete(ch, id string) error { return a.s.ChannelMessageDelete(ch, id) }
func (a sessionAPI) React(ch, id, emoji string) error {
	return a.s.MessageReactionAdd(ch, id, emoji)
}
func (a sessionAPI) Unreact(ch, id, emoji string) error {
	return a.s.MessageReactionRemove(ch, id, emoji, "@me")
}
func (a sessionAPI) Typing(ch string) error    { return a.s.ChannelTyping(ch) }
func (a sessionAPI) Pin(ch, id string) error   { return a.s.ChannelMessagePin(ch, id) }
func (a sessionAPI) Unpin(ch, id string) error { return a.s.ChannelMessageUnpin(ch, id) }
func (a sessionAPI) StartForumThread(forum string, t *discordgo.ThreadStart, m *discordgo.MessageSend) (*discordgo.Channel, error) {
	return a.s.ForumThreadStartComplex(forum, t, m)
}
func (a sessionAPI) StartMessageThread(channelID, messageID string, t *discordgo.ThreadStart) (*discordgo.Channel, error) {
	return a.s.MessageThreadStartComplex(channelID, messageID, t)
}

func (a sessionAPI) EditChannel(id string, e *discordgo.ChannelEdit) (*discordgo.Channel, error) {
	return a.s.ChannelEditComplex(id, e)
}
func (a sessionAPI) GuildChannels(guild string) ([]*discordgo.Channel, error) {
	return a.s.GuildChannels(guild)
}
func (a sessionAPI) CreateGuildChannel(guild string, d discordgo.GuildChannelCreateData) (*discordgo.Channel, error) {
	return a.s.GuildChannelCreateComplex(guild, d)
}
func (a sessionAPI) DeleteChannel(id string) error {
	_, err := a.s.ChannelDelete(id)
	return err
}
func (a sessionAPI) ActiveThreads(guild string) ([]*discordgo.Channel, error) {
	l, err := a.s.GuildThreadsActive(guild)
	if err != nil {
		return nil, err
	}
	return l.Threads, nil
}
func (a sessionAPI) Respond(i *discordgo.Interaction, r *discordgo.InteractionResponse) error {
	return a.s.InteractionRespond(i, r)
}
func (a sessionAPI) EditResponse(i *discordgo.Interaction, e *discordgo.WebhookEdit) error {
	_, err := a.s.InteractionResponseEdit(i, e)
	return err
}
func (a sessionAPI) Followup(i *discordgo.Interaction, p *discordgo.WebhookParams) error {
	_, err := a.s.FollowupMessageCreate(i, true, p)
	return err
}
func (a sessionAPI) Messages(ch string, limit int) ([]*discordgo.Message, error) {
	return a.s.ChannelMessages(ch, limit, "", "", "")
}
func (a sessionAPI) Channel(id string) (*discordgo.Channel, error) {
	if c, err := a.s.State.Channel(id); err == nil {
		return c, nil
	}
	return a.s.Channel(id)
}
