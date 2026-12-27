package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/discord"
)

// Outbound delivery, abstracted away from Telegram.
//
// The daemon required a Telegram bot token to start at all: NewBot rejects an
// empty token, so an agent with no Telegram could not exist. That made the
// "transport-agnostic intake" claim only half true — messages could arrive from
// anywhere, but the process still could not run without the one transport it
// was supposed to be independent of.
//
// Fifteen call sites sent through the bot directly. Nil-guarding each would
// have worked and taught nothing; naming the capability they actually depend on
// is the same amount of code and leaves a seam a TUI or a test harness can fill.
type outbound interface {
	SendText(chatID, threadID int64, text string)
	SendPhoto(chatID, threadID int64, data []byte, caption string) error
	SendVideo(chatID, threadID int64, data []byte, caption string)
	SendDocument(chatID, threadID int64, path, caption string) error
	// SendMessageID sends a text message and returns its id for later
	// pin/edit; EditMessage/PinMessage/UnpinMessage operate on that id.
	// These return errors (unlike the fire-and-forget sends) because their
	// callers hold state — a pinned message id — that must not be updated
	// from a send that never happened.
	SendMessageID(chatID, threadID int64, text string) (int, error)
	EditMessage(chatID int64, messageID int, text string) error
	// Button variants: same sends with inline URL buttons attached (project
	// doc links). SendTextButtons returns an error unlike SendText because
	// its callers report whether a linked delivery landed.
	SendTextButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) error
	// SendReply delivers the answer to a message: no dedup, error returned.
	// A reply whose send failed must be retryable, and dedup would judge the
	// retry a duplicate and report it delivered.
	SendReply(chatID, threadID int64, text string) error
	SendMessageIDButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) (int, error)
	EditMessageButtons(chatID int64, messageID int, text string, buttons []bridge.LinkButton) error
	PinMessage(chatID int64, messageID int, silent bool) error
	UnpinMessage(chatID int64, messageID int) error
	SetOutboundDedup(check func(chatID, threadID int64, text string) bool)
	// Start runs the inbound poller. A transport with no inbound side blocks
	// until the context is cancelled, matching the bot's lifecycle contract.
	Start(ctx context.Context)
}

// errNoTransport is what the request/response-shaped outbound methods return
// when no transport is attached.
var errNoTransport = errors.New("no transport attached")

// headlessOutbound is the no-Telegram implementation: an agent reachable only
// through the CLI transport (and later a TUI).
//
// Sends are LOGGED rather than silently dropped. A proactive message with
// nowhere to go is a real event — a scheduled reminder firing into the void —
// and a test agent that hides them would make the queue look healthier than it
// is.
type headlessOutbound struct{}

func (headlessOutbound) SendText(chatID, threadID int64, text string) {
	slog.Info("headless: outbound text dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "chars", len(text))
}

func (headlessOutbound) SendPhoto(chatID, threadID int64, data []byte, caption string) error {
	slog.Info("headless: outbound photo dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "bytes", len(data))
	return errNoTransport
}

func (headlessOutbound) SendVideo(chatID, threadID int64, data []byte, caption string) {
	slog.Info("headless: outbound video dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "bytes", len(data))
}

// The id-returning and id-consuming methods error instead of logging: their
// callers keep state (a pinned message id) that a fabricated success would
// poison.
func (headlessOutbound) SendDocument(chatID, threadID int64, path, caption string) error {
	slog.Info("headless: outbound document dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "path", path)
	return errNoTransport
}

func (headlessOutbound) SendMessageID(chatID, threadID int64, text string) (int, error) {
	slog.Info("headless: outbound message dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "chars", len(text))
	return 0, errNoTransport
}

func (headlessOutbound) EditMessage(chatID int64, messageID int, text string) error {
	return errNoTransport
}

func (headlessOutbound) SendTextButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) error {
	slog.Info("headless: outbound text dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "chars", len(text), "buttons", len(buttons))
	return errNoTransport
}

func (headlessOutbound) SendReply(chatID, threadID int64, text string) error {
	slog.Info("headless: reply dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "chars", len(text))
	return errNoTransport
}

func (headlessOutbound) SendMessageIDButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) (int, error) {
	slog.Info("headless: outbound message dropped (no transport attached)",
		"chat_id", chatID, "thread_id", threadID, "chars", len(text), "buttons", len(buttons))
	return 0, errNoTransport
}

func (headlessOutbound) EditMessageButtons(chatID int64, messageID int, text string, buttons []bridge.LinkButton) error {
	return errNoTransport
}

func (headlessOutbound) PinMessage(chatID int64, messageID int, silent bool) error {
	return errNoTransport
}

func (headlessOutbound) UnpinMessage(chatID int64, messageID int) error {
	return errNoTransport
}

func (headlessOutbound) SetOutboundDedup(func(chatID, threadID int64, text string) bool) {}

// Start blocks until cancelled: there is no inbound poller, but the daemon's
// run loop expects this call to own the process's lifetime.
func (headlessOutbound) Start(ctx context.Context) { <-ctx.Done() }

// tokenOwnedByAnotherAgent reports whether another agent's config on this
// machine already claims the same Telegram token.
//
// The check is by TOKEN VALUE, not by env-var name: the failure that motivated
// it was an agent inheriting the DEFAULT env name and therefore a different
// agent's token, so comparing names would have missed it entirely.
func tokenOwnedByAnotherAgent(cfg config.Config, token string) (string, bool) {
	return tokenOwnedBy(cfg, token, config.Config.TelegramToken)
}

// discordTokenOwnedByAnotherAgent is the same guard for Discord. Two gateway
// sessions on one token both receive every message, so the failure is the
// mirror image of Telegram's: not a lost message but a doubled answer.
func discordTokenOwnedByAnotherAgent(cfg config.Config, token string) (string, bool) {
	return tokenOwnedBy(cfg, token, config.Config.DiscordToken)
}

func tokenOwnedBy(cfg config.Config, token string, tokenOf func(config.Config) string) (string, bool) {
	agentsDir := filepath.Join(config.DefaultConfigDir(), "agents")
	entries, err := os.ReadDir(agentsDir)
	if err != nil {
		return "", false // no agents dir: nothing to clash with
	}
	self := filepath.Dir(cfg.Daemon.PIDFile)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(agentsDir, e.Name())
		if dir == self {
			continue
		}
		other, err := config.Load(filepath.Join(dir, "config.json"))
		if err != nil {
			continue // a broken sibling config is not this daemon's problem
		}
		if tokenOf(other) == token {
			return e.Name(), true
		}
	}
	return "", false
}

// discordOutbound is the Discord side of routedOutbound: the full outbound
// surface plus the one question routing needs.
type discordOutbound interface {
	outbound
	// Routes reports whether a conversation is delivered on Discord.
	Routes(chatID, threadID int64) bool
}

// peerReplier is the optional capability of answering a fellow agent's
// hand-off as a reply to the message that made it. Discord has it; Telegram
// bots cannot see each other's messages, so there is nothing to reply to.
type peerReplier interface {
	SendPeerReply(chatID, threadID int64, text, peerBot string) error
}

// SendPeerReply answers a hand-off on the conversation's platform: a linked
// reply on Discord, an ordinary message elsewhere.
func (r routedOutbound) SendPeerReply(chatID, threadID int64, text, peerBot string) error {
	if r.discord.Routes(chatID, threadID) {
		if pr, ok := r.discord.(peerReplier); ok {
			return pr.SendPeerReply(chatID, threadID, text, peerBot)
		}
	}
	r.pick(chatID, threadID).SendText(chatID, threadID, text)
	return nil
}

// routedOutbound sends each message on the platform its conversation lives
// on. A chat linked to Discord (or born there) goes to Discord; everything
// else stays on Telegram. This is what lets the family move one conversation
// at a time: linking a channel is the switch, and every proactive path —
// reminders, relays, heartbeats, the project home, replays — follows it
// without knowing Discord exists.
type routedOutbound struct {
	telegram outbound
	discord  discordOutbound
}

// pick chooses by conversation: a thread can be linked on its own (a carried-
// over forum topic) while its chat stays on Telegram.
func (r routedOutbound) pick(chatID, threadID int64) outbound {
	if r.discord.Routes(chatID, threadID) {
		return r.discord
	}
	return r.telegram
}

// pickMsg chooses by message id for operations on an existing message (edit,
// pin): the id says which platform sent it.
func (r routedOutbound) pickMsg(messageID int) outbound {
	if discord.IsMessageID(messageID) {
		return r.discord
	}
	return r.telegram
}

func (r routedOutbound) SendText(chatID, threadID int64, text string) {
	r.pick(chatID, threadID).SendText(chatID, threadID, text)
}
func (r routedOutbound) SendPhoto(chatID, threadID int64, data []byte, caption string) error {
	return r.pick(chatID, threadID).SendPhoto(chatID, threadID, data, caption)
}
func (r routedOutbound) SendVideo(chatID, threadID int64, data []byte, caption string) {
	r.pick(chatID, threadID).SendVideo(chatID, threadID, data, caption)
}
func (r routedOutbound) SendDocument(chatID, threadID int64, path, caption string) error {
	return r.pick(chatID, threadID).SendDocument(chatID, threadID, path, caption)
}
func (r routedOutbound) SendMessageID(chatID, threadID int64, text string) (int, error) {
	return r.pick(chatID, threadID).SendMessageID(chatID, threadID, text)
}
func (r routedOutbound) EditMessage(chatID int64, messageID int, text string) error {
	return r.pickMsg(messageID).EditMessage(chatID, messageID, text)
}
func (r routedOutbound) SendTextButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) error {
	return r.pick(chatID, threadID).SendTextButtons(chatID, threadID, text, buttons)
}
func (r routedOutbound) SendReply(chatID, threadID int64, text string) error {
	return r.pick(chatID, threadID).SendReply(chatID, threadID, text)
}
func (r routedOutbound) SendMessageIDButtons(chatID, threadID int64, text string, buttons []bridge.LinkButton) (int, error) {
	return r.pick(chatID, threadID).SendMessageIDButtons(chatID, threadID, text, buttons)
}
func (r routedOutbound) EditMessageButtons(chatID int64, messageID int, text string, buttons []bridge.LinkButton) error {
	return r.pickMsg(messageID).EditMessageButtons(chatID, messageID, text, buttons)
}
func (r routedOutbound) PinMessage(chatID int64, messageID int, silent bool) error {
	return r.pickMsg(messageID).PinMessage(chatID, messageID, silent)
}
func (r routedOutbound) UnpinMessage(chatID int64, messageID int) error {
	return r.pickMsg(messageID).UnpinMessage(chatID, messageID)
}
func (r routedOutbound) SetOutboundDedup(check func(chatID, threadID int64, text string) bool) {
	r.telegram.SetOutboundDedup(check)
	r.discord.SetOutboundDedup(check)
}

// Start runs both transports and returns when both have stopped.
func (r routedOutbound) Start(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		r.discord.Start(ctx)
		close(done)
	}()
	r.telegram.Start(ctx)
	<-done
}
