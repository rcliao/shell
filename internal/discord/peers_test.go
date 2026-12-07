package discord

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	thirdBot   = "100000000000000003" // a fellow agent that has not announced itself
	utilityBot = "100000000000000004" // a bot that is not an agent
)

// twoAgents returns the directory as each of two agents sees it, both
// announced, the way two daemons sharing ~/.shell/shared would.
func twoAgents(t *testing.T) (pika, umbreon *Peers) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "discord-bots")
	pika = NewPeers(dir, "Pika_Bot", []PeerInfo{{Name: "Umbreon", BotUsername: "Umbreon_Bot", Aliases: []string{"哥哥"}}})
	umbreon = NewPeers(dir, "umbreon_bot", []PeerInfo{{Name: "Pika", BotUsername: "pika_bot"}})
	pika.Announce(selfBot)
	umbreon.Announce(peerBot)
	return pika, umbreon
}

func TestPeersFindEachOtherWithNoConfig(t *testing.T) {
	pika, umbreon := twoAgents(t)
	if id, ok := pika.ID("umbreon_bot"); !ok || id != peerBot {
		t.Fatalf("pika sees umbreon as %q, %v", id, ok)
	}
	if id, ok := umbreon.ID("PIKA_BOT"); !ok || id != selfBot {
		t.Fatalf("umbreon sees pika as %q, %v", id, ok)
	}
	if _, ok := pika.ID("pika_bot"); ok {
		t.Fatal("an agent is not its own peer")
	}
	if name, ok := pika.Name(peerBot); !ok || name != "Umbreon" {
		t.Fatalf("Name = %q, %v", name, ok)
	}
	if _, ok := pika.Name(utilityBot); ok {
		t.Fatal("a bot nobody configured is not a peer")
	}
}

func TestPeerStartingLaterIsPickedUp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "discord-bots")
	pika := NewPeers(dir, "pika_bot", []PeerInfo{{Name: "Umbreon", BotUsername: "umbreon_bot"}})
	pika.Announce(selfBot)
	if _, ok := pika.ID("umbreon_bot"); ok {
		t.Fatal("umbreon has not started yet")
	}
	NewPeers(dir, "umbreon_bot", nil).Announce(peerBot)
	pika.loaded = time.Now().Add(-2 * peersReload) // the cache has gone stale
	if id, ok := pika.ID("umbreon_bot"); !ok || id != peerBot {
		t.Fatalf("after umbreon starts: %q, %v", id, ok)
	}
}

func TestPeersIgnoreABadDirectoryEntry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "discord-bots")
	pika := NewPeers(dir, "pika_bot", []PeerInfo{{Name: "Umbreon", BotUsername: "umbreon_bot"}})
	pika.Announce("12") // below the snowflake floor: refused
	if _, err := os.Stat(filepath.Join(dir, "pika_bot.id")); err == nil {
		t.Fatal("an id below the floor must not be written")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "umbreon_bot.id"), []byte("not an id\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := pika.ID("umbreon_bot"); ok {
		t.Fatal("a file that holds no id is not a peer")
	}
}

func TestNilPeersKnowNobody(t *testing.T) {
	var p *Peers
	p.Announce(selfBot)
	if _, ok := p.ID("x"); ok {
		t.Fatal("nil directory resolved an id")
	}
	if got := p.Render("@umbreon hi"); got != "@umbreon hi" {
		t.Fatalf("nil directory rewrote text: %q", got)
	}
	if !p.YieldsTo(utilityBot) {
		t.Fatal("with no directory any bot mention yields, as before")
	}
	if NewPeers("", "pika_bot", nil) != nil || NewPeers(t.TempDir(), "", nil) != nil {
		t.Fatal("no directory or no own name must give nil")
	}
}

func TestPeerMentionRendering(t *testing.T) {
	pika, _ := twoAgents(t)
	cases := []struct{ name, in, want string }{
		{"name", "@Umbreon can you check the prices?", "<@" + peerBot + "> can you check the prices?"},
		{"bot username", "over to @umbreon_bot", "over to <@" + peerBot + ">"},
		{"alias ending in a non-ASCII character", "@哥哥 你覺得呢？", "<@" + peerBot + "> 你覺得呢？"},
		{"alias followed by non-ASCII text", "@哥哥你覺得呢？", "<@" + peerBot + ">你覺得呢？"},
		{"without @ it is left alone", "Umbreon, can you check?", "Umbreon, can you check?"},
		{"a longer word is not the peer", "@umbreonfan said hi", "@umbreonfan said hi"},
		{"an email is not a mention", "mail a@umbreon.example", "mail a@umbreon.example"},
		{"code is left alone", "run `@umbreon` then @umbreon", "run `@umbreon` then <@" + peerBot + ">"},
		{"twice", "@umbreon and again @Umbreon!", "<@" + peerBot + "> and again <@" + peerBot + ">!"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pika.Render(c.in); got != c.want {
				t.Fatalf("Render(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// withPeers gives a harness bot the directory of an agent whose peers are
// Umbreon (announced) and, when third is set, one more that has not started.
func withPeers(t *testing.T, h *harness, third bool) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "discord-bots")
	peers := []PeerInfo{{Name: "Umbreon", BotUsername: "umbreon_bot"}}
	if third {
		peers = append(peers, PeerInfo{Name: "Eevee", BotUsername: "eevee_bot"})
	}
	h.bot.peers = NewPeers(dir, "pika_bot", peers)
	h.bot.peers.Announce(selfBot)
	NewPeers(dir, "umbreon_bot", nil).Announce(peerBot)
}

func TestOnlyAFellowAgentsMentionSilencesTheAgent(t *testing.T) {
	cases := []struct {
		name    string
		third   bool
		mention string
		want    bool
	}{
		{"a fellow agent is mentioned: stay out", false, peerBot, false},
		{"a utility bot is mentioned: still answer", false, utilityBot, true},
		{"a peer has not announced itself: any bot might be it", true, thirdBot, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "ok")
			withPeers(t, h, c.third)
			m := msg("600000000000000300", groupChan, linkedUser, "<@"+c.mention+"> play something")
			m.Mentions = []*discordgo.User{{ID: c.mention, Bot: true}}
			h.bot.handler.HandleMessage(context.Background(), m)
			if got := h.agent.turnCount() == 1; got != c.want {
				t.Fatalf("handled = %v, want %v", got, c.want)
			}
		})
	}
}

func TestReplyContextNamesAPeerAndNotAStrangerBot(t *testing.T) {
	for _, c := range []struct{ author, want string }{
		{peerBot, `[Replying to Umbreon (a fellow agent): "the ramen place"]`},
		{utilityBot, `[Replying to jukebox (a bot): "the ramen place"]`},
	} {
		h := newHarness(t, "ok")
		withPeers(t, h, false)
		m := msg("600000000000000310", dmChan, linkedUser, "is that right?")
		m.ReferencedMessage = &discordgo.Message{ID: "600000000000000309", Content: "the ramen place",
			Author: &discordgo.User{ID: c.author, Username: "jukebox", Bot: true}}
		h.bot.handler.HandleMessage(context.Background(), m)
		if text := h.agent.turns[0].Text; !strings.Contains(text, c.want) {
			t.Fatalf("turn text lacks %q:\n%s", c.want, text)
		}
	}
}

func TestHandOffShowsAsAMentionAndPingsNoOne(t *testing.T) {
	h := newHarness(t, "")
	withPeers(t, h, false)
	h.bot.SendText(-100200300, 0, "@Umbreon can you verify the total? @owner fyi")
	got := h.api.sends[len(h.api.sends)-1]
	if want := "<@" + peerBot + "> can you verify the total? <@" + linkedUser + "> fyi"; got.content != want {
		t.Fatalf("content = %q, want %q", got.content, want)
	}
	if len(got.pings) != 1 || got.pings[0] != linkedUser {
		t.Fatalf("pings = %v, want only the person, never the peer bot", got.pings)
	}
}

func TestPeerReplyIsADiscordReplyToTheHandOff(t *testing.T) {
	h := newHarness(t, "")
	withPeers(t, h, false)
	now := time.Now()
	h.api.recent = map[string][]*discordgo.Message{groupChan: {
		{ID: "600000000000000403", Author: &discordgo.User{ID: linkedUser}, Timestamp: now},
		{ID: "600000000000000402", Author: &discordgo.User{ID: peerBot, Bot: true}, Timestamp: now.Add(-20 * time.Second)},
		{ID: "600000000000000401", Author: &discordgo.User{ID: peerBot, Bot: true}, Timestamp: now.Add(-time.Minute)},
	}}
	long := strings.Repeat("Checked, the total is right. ", 120) // more than one message
	if err := h.bot.SendPeerReply(-100200300, 0, long, "umbreon_bot"); err != nil {
		t.Fatal(err)
	}
	if len(h.api.sends) < 2 {
		t.Fatalf("want a chunked reply, got %d messages", len(h.api.sends))
	}
	if got := h.api.sends[0].replyTo; got != "600000000000000402" {
		t.Fatalf("first chunk replies to %q, want the peer's newest message", got)
	}
	for _, s := range h.api.sends[1:] {
		if s.replyTo != "" {
			t.Fatalf("only the first chunk is a reply, got %q on a later one", s.replyTo)
		}
	}
}

func TestPeerReplyStillLandsWhenThereIsNothingToReplyTo(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		peer   string
		recent []*discordgo.Message
		err    error
	}{
		{"the peer wrote nothing recently", "umbreon_bot", []*discordgo.Message{{ID: "600000000000000411", Author: &discordgo.User{ID: linkedUser}, Timestamp: now}}, nil},
		{"the peer's last message is old", "umbreon_bot", []*discordgo.Message{{ID: "600000000000000412", Author: &discordgo.User{ID: peerBot}, Timestamp: now.Add(-2 * peerReplyWindow)}}, nil},
		{"history cannot be read", "umbreon_bot", nil, errors.New("missing permission")},
		{"the sender is not in the directory", "eevee_bot", []*discordgo.Message{{ID: "600000000000000413", Author: &discordgo.User{ID: peerBot}, Timestamp: now}}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "")
			withPeers(t, h, false)
			h.api.recent = map[string][]*discordgo.Message{groupChan: c.recent}
			h.api.recentErr = c.err
			if err := h.bot.SendPeerReply(-100200300, 0, "Checked.", c.peer); err != nil {
				t.Fatal(err)
			}
			if len(h.api.sends) != 1 || h.api.sends[0].content != "Checked." || h.api.sends[0].replyTo != "" {
				t.Fatalf("want one ordinary message, got %+v", h.api.sends)
			}
		})
	}
}

func TestPlatformNoteNamesThePeers(t *testing.T) {
	note := PlatformNote(nil, []string{"Eevee", "Umbreon"}, false)
	if !strings.Contains(note, "`@Eevee` or `@Umbreon`") {
		t.Fatalf("note does not say how to address the peers:\n%s", note)
	}
}

// A mention is longer than the "@name" it replaces. A reply cut to exactly
// Discord's limit and then converted would be refused, and the answer lost.
func TestReplyWithAMentionStaysWithinTheLimit(t *testing.T) {
	h := newHarness(t, "")
	withPeers(t, h, false)
	h.bot.SendText(-100200300, 0, "@Umbreon @owner "+strings.Repeat("a", maxMessageLen-16))
	if len(h.api.sends) < 2 {
		t.Fatalf("want the text split, got %d messages", len(h.api.sends))
	}
	for i, s := range h.api.sends {
		if n := len([]rune(s.content)); n > maxMessageLen {
			t.Fatalf("message %d is %d characters, over Discord's limit", i, n)
		}
	}
	if p := h.api.sends[0].pings; len(p) != 1 || p[0] != linkedUser {
		t.Fatalf("the message that names the person pings them: %v", p)
	}
	if p := h.api.sends[len(h.api.sends)-1].pings; len(p) != 0 {
		t.Fatalf("a later message that names nobody pings nobody: %v", p)
	}
	if got := h.bot.renderWithin("@Umbreon " + strings.Repeat("a", maxMessageLen-9)); len([]rune(got)) > maxMessageLen {
		t.Fatalf("an edit of %d characters is over the limit", len([]rune(got)))
	}
}

func TestMentionsLeaveLinksAlone(t *testing.T) {
	pika, _ := twoAgents(t)
	in := "see https://example.com/@umbreon/repo"
	if got := pika.Render(in); got != in {
		t.Fatalf("a link was rewritten: %q", got)
	}
	people := NewMentions(map[string]string{"owner": linkedUser})
	in = "see https://example.com/@owner/repo"
	if got, pings := people.Render(in); got != in || len(pings) != 0 {
		t.Fatalf("a link was rewritten: %q %v", got, pings)
	}
}

// A configured peer that this agent knows only by bot username (its config
// could not be read) is still a peer that has not announced itself.
func TestAPeerKnownOnlyByBotNameStillCounts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "discord-bots")
	pika := NewPeers(dir, "pika_bot", []PeerInfo{{BotUsername: "umbreon_bot"}})
	pika.Announce(selfBot)
	if !pika.YieldsTo(peerBot) {
		t.Fatal("before the peer announces, any bot mention might be it")
	}
	NewPeers(dir, "umbreon_bot", nil).Announce(peerBot)
	pika.loaded = time.Time{}
	if !pika.YieldsTo(peerBot) || pika.YieldsTo(utilityBot) {
		t.Fatal("once announced: the peer yields, a utility bot does not")
	}
	if name, ok := pika.Name(peerBot); !ok || name != "umbreon_bot" {
		t.Fatalf("a nameless peer is called by its bot username, got %q %v", name, ok)
	}
	if len(pika.Names()) != 0 {
		t.Fatal("a nameless peer is not offered in the prompt")
	}
}
