package discord

import (
	"errors"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestOpenTaskThreadPostsAStarterAndOpensTheThreadUnderIt(t *testing.T) {
	h := newHarness(t, "x")
	id, err := h.bot.OpenTaskThread(-100200300, 0, "Plan the party", "🧵 Plan the party")
	if err != nil {
		t.Fatal(err)
	}
	if len(h.api.sends) != 1 || h.api.sends[0].channel != groupChan || h.api.sends[0].content != "🧵 Plan the party" {
		t.Fatalf("starter: %+v", h.api.sends)
	}
	th := h.api.channels[h.api.sends[0].id]
	if th == nil || th.ParentID != groupChan || th.Name != "Plan the party" || itoa(int(id)) != th.ID {
		t.Fatalf("thread: %+v id=%d", th, id)
	}
	// The thread is a topic of the same chat, with its own session.
	conv, err := h.bot.handler.addr.Inbound(th.ID, groupChan, th.GuildID, false)
	if err != nil || conv.ChatID != -100200300 || conv.ThreadID != id {
		t.Fatalf("conv = %+v %v", conv, err)
	}
}

func TestOpenTaskThreadRefusals(t *testing.T) {
	h := newHarness(t, "x")
	// Not in a DM.
	if _, err := h.bot.OpenTaskThread(42, 0, "x", "x"); err == nil || !strings.Contains(err.Error(), "text channel") {
		t.Fatalf("DM: %v", err)
	}
	if len(h.api.sends) != 0 {
		t.Fatal("nothing may be posted when the thread cannot be opened there")
	}
	// Discord refuses the thread: the starter is not left pointing nowhere.
	h.api.threadErr = errors.New("missing permission")
	if _, err := h.bot.OpenTaskThread(-100200300, 0, "x", "x"); err == nil {
		t.Fatal("want the error")
	}
	if len(h.api.deletes) != 1 || h.api.deletes[0] != h.api.sends[0].id {
		t.Fatalf("starter not removed: %v", h.api.deletes)
	}
}

func TestTaskThreadAcceptsOnlyAThreadUnderATextChannelOfTheChat(t *testing.T) {
	h := newHarness(t, "x")
	id, err := h.bot.OpenTaskThread(-100200300, 0, "Party", "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.bot.TaskThread(-100200300, id); err != nil {
		t.Fatalf("a task thread of the chat: %v", err)
	}
	if err := h.bot.TaskThread(42, id); err == nil {
		t.Fatal("a thread of another chat was accepted")
	}
	// A forum post, the channel itself, and an unknown id.
	h.api.channels["200000000000000060"] = &discordgo.Channel{ID: "200000000000000060", Type: discordgo.ChannelTypeGuildForum, GuildID: "200000000000000900"}
	h.api.channels["600000000000000950"] = &discordgo.Channel{ID: "600000000000000950", ParentID: "200000000000000060",
		GuildID: "200000000000000900", Type: discordgo.ChannelTypeGuildPublicThread}
	for _, bad := range []int64{600000000000000950, 200000000000000011, 600000000000000999} {
		if err := h.bot.TaskThread(-100200300, bad); err == nil {
			t.Fatalf("%d was accepted", bad)
		}
	}
}
