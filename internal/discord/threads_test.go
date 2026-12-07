package discord

import (
	"strconv"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	testForum   = "200000000000000050"
	threadGuild = "200000000000000900" // mapped to chat -100200300 in the harness
)

func threadHarness(t *testing.T) (*harness, *[]ThreadEvent) {
	t.Helper()
	h := newHarness(t, "x")
	h.api.channels[testForum] = &discordgo.Channel{ID: testForum, Type: discordgo.ChannelTypeGuildForum, GuildID: threadGuild,
		AvailableTags: []discordgo.ForumTag{{ID: "1", Name: "planning"}, {ID: "2", Name: "booked"}}}
	var got []ThreadEvent
	h.bot.onThread = func(ev ThreadEvent) { got = append(got, ev) }
	return h, &got
}

func post(id, name string, tags []string, md *discordgo.ThreadMetadata) *discordgo.Channel {
	return &discordgo.Channel{ID: id, ParentID: testForum, GuildID: threadGuild, Name: name,
		Type: discordgo.ChannelTypeGuildPublicThread, AppliedTags: tags, ThreadMetadata: md}
}

// flake makes a snowflake id for a moment in time.
func flake(at time.Time) string {
	return strconv.FormatInt((at.UnixMilli()-discordEpochMS)<<22, 10)
}

func TestThreadUpdateReportsWhatChanged(t *testing.T) {
	h, got := threadHarness(t)
	const id = "600000000000000900"
	before := post(id, "Trip", []string{"1"}, &discordgo.ThreadMetadata{})

	h.bot.handleThread(ThreadUpdated, post(id, "Island trip", []string{"1"}, &discordgo.ThreadMetadata{}), before)
	h.bot.handleThread(ThreadUpdated, post(id, "Trip", []string{"2"}, &discordgo.ThreadMetadata{}), before)
	h.bot.handleThread(ThreadUpdated, post(id, "Trip", []string{"1"}, &discordgo.ThreadMetadata{Archived: true}), before)
	if len(*got) != 3 {
		t.Fatalf("events = %d", len(*got))
	}
	rename, retag, closed := (*got)[0], (*got)[1], (*got)[2]
	if rename.ChatID != -100200300 || rename.ThreadID != 600000000000000900 || rename.ForumID != testForum {
		t.Fatalf("where: %+v", rename)
	}
	if !rename.TitleChanged || rename.TagsChanged || rename.ArchiveChanged || rename.Title != "Island trip" {
		t.Fatalf("rename: %+v", rename)
	}
	if retag.TitleChanged || !retag.TagsChanged || len(retag.Tags) != 1 || retag.Tags[0] != "booked" {
		t.Fatalf("re-tag: %+v", retag)
	}
	if !closed.ArchiveChanged || !closed.Archived || closed.AutoArchived || closed.TagsChanged {
		t.Fatalf("close: %+v", closed)
	}
}

func TestThreadClosedByDiscordForBeingQuietIsMarked(t *testing.T) {
	h, got := threadHarness(t)
	now := time.Now()
	lastMsg := now.Add(-24 * time.Hour)
	quiet := post("600000000000000901", "Trip", nil, &discordgo.ThreadMetadata{Archived: true, AutoArchiveDuration: 1440, ArchiveTimestamp: now})
	quiet.LastMessageID = flake(lastMsg)
	h.bot.handleThread(ThreadUpdated, quiet, post("600000000000000901", "Trip", nil, &discordgo.ThreadMetadata{}))

	byHand := post("600000000000000902", "Trip", nil, &discordgo.ThreadMetadata{Archived: true, AutoArchiveDuration: 1440, ArchiveTimestamp: now})
	byHand.LastMessageID = flake(now.Add(-2 * time.Hour))
	h.bot.handleThread(ThreadUpdated, byHand, post("600000000000000902", "Trip", nil, &discordgo.ThreadMetadata{}))

	if !(*got)[0].AutoArchived || (*got)[1].AutoArchived {
		t.Fatalf("auto = %v, by hand = %v", (*got)[0].AutoArchived, (*got)[1].AutoArchived)
	}
}

func TestThreadEventsThatAreNotReported(t *testing.T) {
	h, got := threadHarness(t)
	// A thread under a message in a text channel is not a forum post.
	h.bot.handleThread(ThreadUpdated, &discordgo.Channel{ID: "600000000000000903", ParentID: "200000000000000013", GuildID: threadGuild, Name: "side"}, nil)
	// No parent at all.
	h.bot.handleThread(ThreadDeleted, &discordgo.Channel{ID: "600000000000000904"}, nil)
	if len(*got) != 0 {
		t.Fatalf("reported: %+v", *got)
	}
	// With no earlier state, an update is a thread entering or leaving the
	// archive; title and tags are not claimed to have changed.
	h.bot.handleThread(ThreadUpdated, post("600000000000000905", "Trip", []string{"1"}, &discordgo.ThreadMetadata{}), nil)
	if ev := (*got)[0]; !ev.ArchiveChanged || ev.Archived || ev.TitleChanged || ev.TagsChanged {
		t.Fatalf("no before: %+v", ev)
	}
}

func TestThreadCreatedSaysWhetherAnAgentOpenedIt(t *testing.T) {
	h, got := threadHarness(t)
	h.bot.handler.selfID = selfBot
	mine := post("600000000000000906", "Trip", []string{"1"}, nil)
	mine.OwnerID = selfBot
	theirs := post("600000000000000907", "Food", nil, nil)
	theirs.OwnerID = linkedUser
	h.bot.handleThread(ThreadCreated, mine, nil)
	h.bot.handleThread(ThreadCreated, theirs, nil)
	if !(*got)[0].ByAgent || (*got)[1].ByAgent {
		t.Fatalf("by agent: %v %v", (*got)[0].ByAgent, (*got)[1].ByAgent)
	}
}
