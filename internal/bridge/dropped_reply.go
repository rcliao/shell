package bridge

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
)

// droppedReplyMinBytes separates a lost answer from narrated silence. A
// [noop] often comes with a sentence or two of explanation ("this one is for
// the other agent, staying quiet"), which is meant to be dropped. Bytes, not
// runes, for the reason given at asideMaxBytes.
const droppedReplyMinBytes = 400

// noteDroppedReply makes a probably lost answer visible. A [noop] anywhere
// drops the whole turn, on purpose; but an agent that writes its answer, does
// some bookkeeping with tools and then closes with [noop] loses the answer,
// and the log used to look like a choice to stay silent. What is delivered
// does not change: the drop is logged as a warning and put on the agent's next
// heartbeat agenda as an event, so the agent can check and answer again.
//
// Only for a message from a person. Synthetic prompts and peer hand-offs start
// with "[", and system turns have their own source.
func (b *Bridge) noteDroppedReply(chatID, threadID, sessID int64, source, userMsg string, result process.SendResult) {
	if source != "interactive" || strings.HasPrefix(userMsg, "[") {
		return
	}
	text := longestDroppedText(result)
	if len(text) < droppedReplyMinBytes {
		return
	}
	chars := len([]rune(text))
	slog.Warn("reply dropped: a long answer to a person came with [noop]",
		"chat_id", chatID, "thread_id", threadID, "chars", chars, "tool_calls", len(result.ToolCalls))
	if b.store == nil {
		return
	}
	now := time.Now()
	where := ""
	if threadID != 0 {
		where = fmt.Sprintf(" in thread %d", threadID)
	}
	if _, _, err := b.store.AddEvent(store.Event{
		Source:     "bridge",
		Kind:       "dropped_reply",
		DedupID:    fmt.Sprintf("%d-%d", sessID, now.UnixNano()),
		ChatID:     chatID,
		OccurredAt: now,
		Summary: fmt.Sprintf("your %d-character answer to a person%s was not sent, because the turn also said [noop]. It began: «%s». If they still need it, send it again",
			chars, where, clipRunes(text, 200)),
	}); err != nil {
		slog.Warn("dropped reply: event not recorded", "chat_id", chatID, "error", err)
	}
}

// longestDroppedText is the longest single block of prose in the turn, without
// the marker. The blocks are not added up: several short asides between tool
// calls are not an answer.
func longestDroppedText(result process.SendResult) string {
	segments := result.TextSegments
	if len(segments) == 0 {
		segments = []string{result.Text}
	}
	longest := ""
	for _, seg := range segments {
		seg = strings.TrimSpace(noopMarkerRe.ReplaceAllString(seg, ""))
		if len(seg) > len(longest) {
			longest = seg
		}
	}
	return longest
}
