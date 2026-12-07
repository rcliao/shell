package discord

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rcliao/shell/internal/config"
)

func TestAMemberLinkedByDiscordIDAloneIsAnsweredUnderTheirLabel(t *testing.T) {
	h := newHarness(t, "Hello.")
	h.bot.handler.HandleMessage(context.Background(), msg("600000000000000700", dmChan, memberUser, "hi"))
	if h.agent.turnCount() != 1 {
		t.Fatalf("turns = %d: a linked member must be answered", h.agent.turnCount())
	}
	if !strings.Contains(h.agent.turns[0].Text, "Sam") {
		t.Fatalf("the turn should name the person by their configured label: %q", h.agent.turns[0].Text)
	}
	p, ok := h.bot.handler.addr.Person(memberUser)
	if !ok || p.ID != 300000000000000002 || p.Owner() || !h.bot.handler.addr.Native(p.ID) {
		t.Fatalf("person = %+v", p)
	}
	if h.bot.handler.addr.Native(42) {
		t.Fatal("a person with a Telegram id still goes through the allowlist")
	}
}

func TestOwnerOnlyCommandsAreRefusedForAMember(t *testing.T) {
	for _, typed := range []string{"/new", "/NEW", "/new now", "/pm list", "/tunnel@agent list"} {
		h := newHarness(t, "x")
		h.bot.handler.HandleMessage(context.Background(), msg("600000000000000701", dmChan, memberUser, typed))
		if len(h.api.sends) != 1 || !strings.HasPrefix(h.api.sends[0].content, "Only an owner can use /") {
			t.Fatalf("%q: got %+v", typed, h.api.sends)
		}
	}
	h := newHarness(t, "x")
	h.bot.handler.HandleInteraction(context.Background(), slash("new", dmChan, memberUser))
	if len(h.api.slashReplies) != 1 || h.api.slashReplies[0] != "Only an owner can use /new." {
		t.Fatalf("slash: %q", h.api.slashReplies)
	}
}

func TestOtherCommandsAndOwnersAreUnaffected(t *testing.T) {
	h := newHarness(t, "x")
	h.bot.handler.HandleInteraction(context.Background(), slash("help", dmChan, memberUser))
	if len(h.api.slashReplies) == 0 || !strings.Contains(h.api.slashReplies[0], "Commands") {
		t.Fatalf("a member may use /help: %q", h.api.slashReplies)
	}
	h = newHarness(t, "x")
	h.bot.handler.HandleInteraction(context.Background(), slash("new", dmChan, linkedUser))
	if len(h.api.slashReplies) != 1 || strings.Contains(h.api.slashReplies[0], "Only an owner") {
		t.Fatalf("an owner may use /new: %q", h.api.slashReplies)
	}
}

// Entries that must not link anyone: a slip in the config must not admit a
// person, and above all not as an owner.
func TestBadUserEntriesLinkNobody(t *testing.T) {
	var cfg config.DiscordConfig
	in := `{"users": {"300000000000000005": 0, "300000000000000006": null, "300000000000000007": {"rol": "owner"}, "300000000000000008": {"id": 300000000000000001}, "300000000000000009": {"label": "Kit"}}}`
	if err := json.Unmarshal([]byte(in), &cfg); err != nil {
		t.Fatal(err)
	}
	a := NewAddresses(cfg)
	for _, id := range []string{"300000000000000005", "300000000000000006", "300000000000000007", "300000000000000008"} {
		if _, ok := a.Person(id); ok {
			t.Errorf("%s was linked", id)
		}
	}
	if p, ok := a.Person("300000000000000009"); !ok || p.Owner() {
		t.Fatalf("a record with no role is a member: %+v %v", p, ok)
	}
}

func TestCommandName(t *testing.T) {
	for in, want := range map[string]string{"/new": "new", "/New args": "new", "/pm@bot list": "pm", "/tunnel\nx": "tunnel"} {
		if got := commandName(in); got != want {
			t.Errorf("commandName(%q) = %q, want %q", in, got, want)
		}
	}
}
