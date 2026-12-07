package rpc

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

// Task threads (docs/DESIGN-PROJECT-AREAS.md, part 6): a long request in a
// busy channel gets a thread of its own, which is an ordinary topic with its
// own session. A thread that turns into lasting work is promoted to a
// project post. Discord cannot move a thread into a forum, so promoting is:
// open the post with a link back, point the thread at the post, close the
// thread.

// projectThread opens a thread in a chat's channel. message_thread_id names
// the channel when it is not the chat's main one (an area's channel); 0 is
// the main channel.
func (s *Server) projectThread(w http.ResponseWriter, req ProjectRequest) {
	title := strings.TrimSpace(req.Title)
	if req.ChatID == 0 || title == "" {
		writeError(w, http.StatusBadRequest, "chat_id and title are required")
		return
	}
	if s.places == nil {
		writeError(w, http.StatusServiceUnavailable, "threads are not available (no platform bot)")
		return
	}
	text := strings.TrimSpace(req.Content)
	if text == "" {
		text = "🧵 " + title
	}
	thread, err := s.places.OpenThread(req.ChatID, req.MessageThreadID, title, text)
	if err != nil {
		writeError(w, http.StatusBadRequest, "thread not opened: "+err.Error())
		return
	}
	slog.Info("rpc: task thread opened", "chat_id", req.ChatID, "parent", req.MessageThreadID, "thread", thread)
	writeJSON(w, map[string]any{
		"message_thread_id": thread,
		"mention":           fmt.Sprintf("<#%d>", thread),
		"result":            fmt.Sprintf("Thread opened: <#%d>. Tell people to continue there; your reply in this channel should only point to it.", thread),
	})
}

// retireThread points a task thread at the project post that replaces it
// and closes it. Best effort: the post already exists, so a failure here is
// a warning, never a failed create.
func (s *Server) retireThread(chatID, thread, post int64) string {
	if s.places == nil {
		return "thread not closed: no platform bot"
	}
	if err := s.places.Say(chatID, thread, fmt.Sprintf("This is now a project: continue in <#%d>.", post)); err != nil {
		slog.Warn("rpc: task thread pointer not posted", "thread", thread, "error", err)
	}
	if err := s.places.ArchiveThread(chatID, thread, "discord:thread"); err != nil {
		slog.Warn("rpc: task thread not closed", "thread", thread, "error", err)
		return "the post was made, but thread " + fmt.Sprint(thread) + " was not closed: " + err.Error()
	}
	slog.Info("rpc: task thread promoted to a post", "thread", thread, "post", post)
	return ""
}
