package discord

import (
	"log/slog"
	"strconv"
	"time"

	"github.com/bwmarrin/discordgo"
)

// Thread events: what a person does to a forum post with Discord's own
// controls (rename, tag, close, reopen, delete, or opening a new post). The
// bot used to hear none of them, so a project's record never followed
// (docs/DESIGN-PROJECT-AREAS.md, part 5). This file only reports them; what
// they mean for a project is decided where projects live (Options.OnThread).

// ThreadEvent is one change to a forum post.
type ThreadEvent struct {
	Kind     string // ThreadCreated | ThreadUpdated | ThreadDeleted
	ChatID   int64
	ThreadID int64
	ForumID  string

	Title    string
	Tags     []string // names of the applied forum tags, in Discord's order
	Archived bool

	// For an update, what changed since the state the gateway last had.
	TitleChanged   bool
	TagsChanged    bool
	ArchiveChanged bool
	// AutoArchived: Discord closed the post for being quiet, nobody did.
	AutoArchived bool
	// ByAgent: this bot or a fellow agent opened the post.
	ByAgent bool
}

const (
	ThreadCreated = "created"
	ThreadUpdated = "updated"
	ThreadDeleted = "deleted"
)

// discordEpochMS is the first millisecond of 2015, where snowflakes start.
const discordEpochMS = 1420070400000

// snowflakeTime is when a snowflake id was made; zero if it is not one.
func snowflakeTime(id string) time.Time {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(n>>22 + discordEpochMS)
}

// autoArchiveSlack allows for Discord archiving a little before or after
// the exact duration.
const autoArchiveSlack = 10 * time.Minute

// autoArchived reports whether an archived thread was closed by Discord's
// inactivity timer and not by a person: it was archived no sooner than its
// auto-archive duration after its last message. A person closing a post
// that happens to have been quiet that long reads as automatic too, and is
// left alone; they can close it again or archive the project.
func autoArchived(ch *discordgo.Channel) bool {
	md := ch.ThreadMetadata
	if md == nil || !md.Archived || md.AutoArchiveDuration <= 0 || md.ArchiveTimestamp.IsZero() {
		return false
	}
	last := snowflakeTime(ch.LastMessageID)
	if last.IsZero() {
		last = snowflakeTime(ch.ID)
	}
	if last.IsZero() {
		return false
	}
	return md.ArchiveTimestamp.Sub(last) >= time.Duration(md.AutoArchiveDuration)*time.Minute-autoArchiveSlack
}

func archived(ch *discordgo.Channel) bool {
	return ch != nil && ch.ThreadMetadata != nil && ch.ThreadMetadata.Archived
}

func sameIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// handleThread reports a change to a forum post. Threads that are not forum
// posts (a thread under a message in a text channel) are not reported:
// only a forum's posts are projects.
func (b *Bot) handleThread(kind string, ch, before *discordgo.Channel) {
	if b.onThread == nil || ch == nil || ch.ParentID == "" {
		return
	}
	parent, err := b.api.Channel(ch.ParentID)
	if err != nil || parent == nil || parent.Type != discordgo.ChannelTypeGuildForum {
		return
	}
	conv, err := b.handler.addr.Inbound(ch.ID, ch.ParentID, ch.GuildID, false)
	if err != nil {
		slog.Debug("discord: thread event for an unknown place", "thread", ch.ID, "error", err)
		return
	}
	ev := ThreadEvent{
		Kind: kind, ChatID: conv.ChatID, ThreadID: conv.ThreadID, ForumID: parent.ID,
		Title: ch.Name, Archived: archived(ch),
	}
	for _, id := range ch.AppliedTags {
		for _, t := range parent.AvailableTags {
			if t.ID == id {
				ev.Tags = append(ev.Tags, t.Name)
			}
		}
	}
	switch kind {
	case ThreadCreated:
		_, peer := b.peers.Name(ch.OwnerID)
		ev.ByAgent = ch.OwnerID != "" && (ch.OwnerID == b.handler.selfID || peer)
	case ThreadUpdated:
		if before != nil {
			ev.TitleChanged = before.Name != ch.Name
			ev.TagsChanged = !sameIDs(before.AppliedTags, ch.AppliedTags)
			ev.ArchiveChanged = archived(before) != archived(ch)
		} else {
			// The gateway keeps no state for an archived thread, so an
			// update with nothing to compare against is a thread coming
			// back from, or going into, the archive.
			ev.ArchiveChanged = true
		}
		ev.AutoArchived = ev.Archived && autoArchived(ch)
	}
	b.onThread(ev)
}
