package rpc

import (
	"log/slog"

	"github.com/rcliao/shell/internal/project"
	"github.com/rcliao/shell/internal/store"
)

// The shared project record, as this agent uses it (internal/project/
// record.go; docs/DESIGN-PROJECT-AREAS.md, part 5).
//
//   - publishRecord: this agent changed one of its projects on purpose
//     (create, join, stage, status, move); the record takes the new values.
//   - SyncThread: this agent's row for a post is refreshed from the record,
//     and made if the agent has none. Run before a turn in the thread and
//     after every thread event.
//   - ThreadEvent: a person used Discord's own controls on a post (rename,
//     tag, close, reopen, delete, or a new post in an area's forum).

// recordFloor: only Discord posts have records (snowflakes; see
// discord.snowflakeFloor).
const recordFloor = 100_000_000_000_000_000

// ThreadEvent is a change to a thread, as the platform reported it.
type ThreadEvent struct {
	Kind     string // ThreadCreated | ThreadUpdated | ThreadDeleted
	ChatID   int64
	ThreadID int64
	Forum    string // place ref of the forum the thread is a post in, "" if none

	Title    string
	Tags     []string
	Archived bool

	// What changed, for an update. An event that cannot say (no earlier
	// state to compare with) sets none of them and is ignored: applying
	// "the tags as they are now" would wipe a stage that has no tag.
	TitleChanged   bool
	TagsChanged    bool
	ArchiveChanged bool
	// AutoArchived: the platform closed a quiet thread on its own. Not a
	// decision about the project.
	AutoArchived bool
	// ByAgent: an agent opened the thread. It publishes the record itself
	// once its row is bound; the event must not race that.
	ByAgent bool
}

const (
	ThreadCreated = "created"
	ThreadUpdated = "updated"
	ThreadDeleted = "deleted"
)

// recordFor reports whether p has a shared record, and under which forum.
func (s *Server) recordFor(p *store.Project) (forum string, ok bool) {
	if s.sharedRoot == "" || p == nil || p.Kind == store.ProjectKindArea || p.MessageThreadID < recordFloor {
		return "", false
	}
	a := s.placeOf(p)
	if a == nil {
		return "", false
	}
	return a.PlaceRef, true
}

// What a publish may write. An agent's row holds its own view of every
// field, and only the one it just changed on purpose is news for the others:
// a stage change from an agent whose row happens to be paused must not pause
// the project for everyone.
const (
	recordNew    = "new"    // make the record if there is none; never overwrite
	recordSeed   = "seed"   // recordNew, marked as made from an old row
	recordStage  = "stage"  // the stage changed
	recordStatus = "status" // the status changed
)

// publishRecord writes what this agent just changed about p to its record.
func (s *Server) publishRecord(p *store.Project, what string) {
	forum, ok := s.recordFor(p)
	if !ok {
		return
	}
	_, changed, err := project.UpdateRecord(s.sharedRoot, p.MessageThreadID, s.agentName, func(r *project.Record, exists bool) bool {
		if !exists {
			*r = project.Record{ChatID: p.ChatID, Forum: forum, Title: p.Title, Emoji: p.Emoji,
				Stage: p.Stage, Status: p.Status, Seeded: what == recordSeed}
			if what == recordSeed {
				// A row from before records never followed a rename or a
				// tag change, and the other agent's row may be the fuller
				// one. The post itself is what both agree on.
				if s.places == nil {
					return false
				}
				title, _, tags, err := s.places.ThreadInfo(p.ChatID, p.MessageThreadID)
				if err != nil {
					return false // seeded on a later start, or by the other agent
				}
				if emoji, bare := splitLeadingEmoji(title); bare != "" {
					r.Title = bare
					if emoji != "" {
						r.Emoji = emoji
					}
				}
				if len(tags) > 0 {
					r.Stage = tags[0]
				}
			}
			return true
		}
		before := *r
		switch what {
		case recordStage:
			r.Stage = p.Stage
		case recordStatus:
			r.Status, r.Seeded, r.ClosedInDiscord = p.Status, false, false
		}
		return *r != before
	})
	if err != nil {
		slog.Warn("rpc: project record not written", "slug", p.Slug, "thread", p.MessageThreadID, "error", err)
	} else if changed {
		slog.Info("rpc: project record written", "slug", p.Slug, "thread", p.MessageThreadID, "what", what)
	}
}

// publishSlug is publishRecord for a row that was just changed.
func (s *Server) publishSlug(slug, what string) {
	if p, err := s.store.GetProjectBySlug(slug); err == nil && p != nil {
		s.publishRecord(p, what)
	}
}

// SeedRecords gives every active project post of this agent a record, where
// none exists yet. Run at startup: it is how posts from before records get
// one, and it does nothing afterwards.
func (s *Server) SeedRecords() {
	if s.sharedRoot == "" {
		return
	}
	projects, err := s.store.ListProjects(0)
	if err != nil {
		return
	}
	for i := range projects {
		if projects[i].Status == "active" {
			s.publishRecord(&projects[i], recordSeed)
		}
	}
}

// ownRowOn returns this agent's row for a post, preferring a live one.
func (s *Server) ownRowOn(chatID, threadID int64) *store.Project {
	projects, err := s.store.ListProjects(chatID)
	if err != nil {
		return nil
	}
	var found *store.Project
	for i := range projects {
		p := &projects[i]
		if p.MessageThreadID != threadID || p.Kind == store.ProjectKindArea {
			continue
		}
		if p.Status != "archived" {
			return p
		}
		if found == nil {
			found = p
		}
	}
	return found
}

// areaOn returns this agent's live area whose projects live in forum.
func (s *Server) areaOn(chatID int64, forum string) *store.Project {
	if forum == "" {
		return nil
	}
	projects, err := s.store.ListProjects(chatID)
	if err != nil {
		return nil
	}
	for i := range projects {
		p := &projects[i]
		if p.Kind == store.ProjectKindArea && p.PlaceRef == forum && p.Status != "archived" {
			return p
		}
	}
	return nil
}

// SyncThread brings this agent's row for a post in line with the shared
// record, making the row when the agent has none. It returns the row's slug
// ("" when the post has no record or is not in one of this agent's areas).
func (s *Server) SyncThread(chatID, threadID int64) string {
	if s.sharedRoot == "" || threadID < recordFloor {
		return ""
	}
	rec, ok := project.ReadRecord(s.sharedRoot, threadID)
	if !ok || rec.ChatID != chatID {
		return ""
	}
	p := s.ownRowOn(chatID, threadID)
	if p == nil {
		return s.adoptRecord(rec)
	}
	changed := false
	var u store.ProjectFieldUpdate
	if rec.Title != "" && rec.Title != p.Title {
		u.Title = &rec.Title
	}
	// A seeded record's empty field is "the post does not say", not "clear
	// it": it must not blank what this agent's row already has.
	if rec.Emoji != p.Emoji && !(rec.Seeded && rec.Emoji == "") {
		u.Emoji = &rec.Emoji
	}
	if rec.Stage != p.Stage && !(rec.Seeded && rec.Stage == "") {
		u.Stage = &rec.Stage
	}
	if u.Title != nil || u.Emoji != nil || u.Stage != nil {
		if err := s.store.UpdateProjectFields(p.Slug, u); err != nil {
			slog.Warn("rpc: project row not refreshed", "slug", p.Slug, "error", err)
			return p.Slug
		}
		changed = true
	}
	if !rec.Seeded && rec.Status != "" && rec.Status != p.Status {
		if err := s.store.UpdateProjectStatus(p.Slug, rec.Status); err != nil {
			slog.Warn("rpc: project status not refreshed", "slug", p.Slug, "error", err)
		} else {
			changed = true
			if fresh, err := s.store.GetProjectBySlug(p.Slug); err == nil && fresh != nil {
				// The research schedule follows the status, as it does
				// when the agent sets the status itself.
				s.syncResearchSchedule(fresh, fresh.Status)
			}
		}
	}
	if changed {
		slog.Info("rpc: project row refreshed from the shared record", "slug", p.Slug, "thread", threadID,
			"title", rec.Title, "stage", rec.Stage, "status", rec.Status)
		// Not for a finished project: the opener edit can fall back to
		// posting a summary, which would reopen a post just closed.
		if fresh, err := s.store.GetProjectBySlug(p.Slug); err == nil && fresh != nil && fresh.Status != "archived" {
			s.refreshOpener(fresh, "")
		}
		s.refreshProjectHome(chatID)
	}
	return p.Slug
}

// adoptRecord makes this agent's row for a post it has no row for: the
// `project join` an agent used to have to remember. No research schedule, as
// with join. "" when the post is not in one of this agent's areas, or is
// finished.
func (s *Server) adoptRecord(rec project.Record) string {
	if rec.Status == "archived" || rec.Title == "" {
		return ""
	}
	area := s.areaOn(rec.ChatID, rec.Forum)
	if area == nil {
		return ""
	}
	if dup := s.sameTitleInArea(area, rec.Title); dup != nil {
		// The agent already has a project of this name in the area, on
		// another thread or none. Two rows for one title would split the
		// work; leave it for the agent to sort out with `project move`.
		slog.Info("rpc: post not adopted, a project of that title exists", "thread", rec.ThreadID, "slug", dup.Slug)
		return ""
	}
	p, err := s.store.CreateProject(store.Project{
		Title: rec.Title, Emoji: rec.Emoji, ChatID: rec.ChatID, MessageThreadID: rec.ThreadID,
		Area: area.Slug, Stage: rec.Stage, Lang: area.Lang,
	})
	if err != nil {
		slog.Warn("rpc: post not adopted", "thread", rec.ThreadID, "error", err)
		return ""
	}
	if !rec.Seeded && rec.Status == "paused" {
		_ = s.store.UpdateProjectStatus(p.Slug, "paused")
	}
	if s.workspaceDir != "" {
		if warn := s.scaffoldProjectDoc(p); warn != "" {
			slog.Warn("rpc: adopted project has no doc", "slug", p.Slug, "warning", warn)
		}
	}
	if fresh, err := s.store.GetProjectBySlug(p.Slug); err == nil && fresh != nil {
		p = fresh
	}
	s.linkShared(p)
	slog.Info("rpc: project row made from the shared record", "slug", p.Slug, "thread", rec.ThreadID, "area", area.Slug)
	s.refreshProjectHome(rec.ChatID)
	return p.Slug
}

// ThreadEvent applies a change a person made with the platform's own
// controls. Every agent hears the same event and writes the same result;
// UpdateRecord drops the repeats.
func (s *Server) ThreadEvent(ev ThreadEvent) {
	if s.sharedRoot == "" || ev.ThreadID < recordFloor {
		return
	}
	if own := s.ownRowOn(ev.ChatID, ev.ThreadID); own != nil && own.Status == "active" {
		// A post from before records, heard of for the first time.
		s.publishRecord(own, recordSeed)
	}
	_, exists := project.ReadRecord(s.sharedRoot, ev.ThreadID)
	switch ev.Kind {
	case ThreadCreated:
		// A record another agent already wrote for this event is fine:
		// this agent's row still has to be made from it below.
		if ev.ByAgent || s.areaOn(ev.ChatID, ev.Forum) == nil {
			return
		}
	case ThreadUpdated, ThreadDeleted:
		if !exists {
			return // not a project post
		}
	default:
		return
	}
	_, changed, err := project.UpdateRecord(s.sharedRoot, ev.ThreadID, s.agentName, func(r *project.Record, exists bool) bool {
		before := *r
		switch ev.Kind {
		case ThreadCreated:
			if exists {
				return false
			}
			r.ChatID, r.Forum, r.Status = ev.ChatID, ev.Forum, "active"
			r.Emoji, r.Title = splitLeadingEmoji(ev.Title)
			if len(ev.Tags) > 0 {
				r.Stage = ev.Tags[0]
			}
			return r.Title != ""
		case ThreadDeleted:
			r.Status, r.Seeded, r.ClosedInDiscord = "archived", false, false
		case ThreadUpdated:
			if ev.TitleChanged {
				if emoji, title := splitLeadingEmoji(ev.Title); title != "" {
					r.Emoji, r.Title = emoji, title
				}
			}
			if ev.TagsChanged {
				r.Stage = ""
				if len(ev.Tags) > 0 {
					r.Stage = ev.Tags[0]
				}
			}
			if ev.ArchiveChanged && !ev.AutoArchived {
				switch {
				case ev.Archived && r.Status != "archived":
					r.Status, r.Seeded, r.ClosedInDiscord = "archived", false, true
				case !ev.Archived && r.Status == "archived" && r.ClosedInDiscord:
					// Only what a person closed in Discord comes back by
					// reopening. A message in the post of a project an
					// agent archived reopens the thread too, and that is
					// nobody's decision.
					r.Status, r.ClosedInDiscord = "active", false
				}
			}
		}
		return *r != before
	})
	if err != nil {
		slog.Warn("rpc: thread event not recorded", "thread", ev.ThreadID, "kind", ev.Kind, "error", err)
		return
	}
	if changed {
		slog.Info("rpc: project record changed by a thread event", "thread", ev.ThreadID, "kind", ev.Kind)
	}
	// Even when another agent wrote the record first, this agent's row
	// still has to catch up.
	s.SyncThread(ev.ChatID, ev.ThreadID)
}
