package bridge

import (
	"log/slog"
	"regexp"
	"strings"
	"time"
)

// asideMaxBytes bounds what counts as a pre-tool ASIDE rather than content.
// Every leak observed 9/1–9/16 ("Probably sandbox network. Retry unsandboxed.",
// "Let me check the actual live schedule config…", "That's a status report —
// reply ≤2 sentences", 「讓我確認一下 Boudin 在 Pier 39 到底有沒有店…」) was
// under 125 bytes; an answer the model gives BEFORE saving a memory ("Long
// reply with content." then Write then "Memory saved") is longer and must
// survive — that shape is the regression behind allText. Bytes, not runes:
// Chinese packs a paragraph into ~50 characters (150 bytes), so a rune count
// that admits an English sentence would swallow a Chinese answer.
const asideMaxBytes = 160

// userFacingText decides what a person sees from a turn that mixed prose and
// tool calls. The CLI streams every assistant text block, so a turn like
//
//	"Let me check the schedule first." → tool → "Your reminder is set for 7:00."
//
// arrives as two segments. The first is the agent thinking out loud; it was
// shown live while the tool ran and has no place in the final message. Rule:
// a segment that precedes a tool call is dropped when it is short (an aside)
// AND shorter than the longest segment after it — long pre-tool prose is
// content and stays; a short answer followed by a memory save and "Memory
// saved" stays, because the confirmation is the shorter one; and a turn that
// ends on a tool call keeps whatever it said. Returns the text to deliver and the
// segments it dropped, for the caller to log.
func userFacingText(segments []string) (text string, dropped []string) {
	if len(segments) == 0 {
		return "", nil
	}
	last := len(segments) - 1
	// longestAfter[i] is the longest segment that follows i: an aside is
	// short AND shorter than what comes after it. A short answer followed
	// by "Memory saved" is longer than what follows, so it stays.
	longestAfter := make([]int, len(segments))
	for i := last - 1; i >= 0; i-- {
		n := len(strings.TrimSpace(segments[i+1]))
		if n < longestAfter[i+1] {
			n = longestAfter[i+1]
		}
		longestAfter[i] = n
	}
	var kept []string
	for i, seg := range segments {
		n := len(strings.TrimSpace(seg))
		if i < last && n <= asideMaxBytes && n < longestAfter[i] {
			dropped = append(dropped, seg)
			continue
		}
		kept = append(kept, seg)
	}
	return strings.Join(kept, "\n\n"), dropped
}

// applyUserFacingText rewrites result text for a turn a person will read,
// logging what was cut so the loss is visible. Journal turns keep the full
// narrative. What decides is the DESTINATION, not who started the turn: a
// prompt-mode schedule is system-initiated but its reply is sent to a real
// chat, so it is filtered like a user turn.
func applyUserFacingText(chatID int64, journal bool, source string, segments []string, full string) string {
	if journal {
		return full
	}
	text, dropped := userFacingText(segments)
	if len(dropped) == 0 {
		return full
	}
	for _, d := range dropped {
		slog.Info("reply: dropped pre-tool aside", "chat_id", chatID, "source", source, "aside", head(d, 120))
	}
	return text
}

// isJournalTurn: a turn nobody reads as a reply keeps its full narrative
// (heartbeats, and system-chat turns) — except the weekly review, whose reply
// is delivered to the owner and so is filtered like any user-facing text.
func isJournalTurn(isHeartbeat bool, chatID int64, sender string) bool {
	return isHeartbeat || (IsSystemChat(chatID) && sender != ReviewTurnSender)
}

// apiErrorRetryDelay is the pause before retrying a turn the API failed.
var apiErrorRetryDelay = 5 * time.Second

// apiErrorNotice replaces a raw CLI API error a person would otherwise read.
// Bilingual: the family writes in Traditional Chinese, the owner in English.
const apiErrorNotice = "⚠️ AI 服務暫時出錯，請稍後再傳一次。\n(The AI service had a temporary error — please send that again in a moment.)"

// loginErrorNotice and usageLimitNotice replace the CLI errors a retry cannot
// fix: "send that again" would be wrong advice until the login is renewed or
// the limit resets.
const (
	loginErrorNotice = "⚠️ AI 服務的登入過期了，要重新登入後我才能回覆，之後請再傳一次。\n(My AI login has expired. I can't reply until it is renewed — please send that again afterwards.)"
	usageLimitNotice = "⚠️ AI 服務的用量到上限了，要等重置後我才能回覆，之後請再傳一次。\n(I've reached the AI usage limit and can't reply until it resets — please send that again afterwards.)"
)

// The CLI's own wording, e.g. "Failed to authenticate: this login reached its
// time limit…", "Not logged in · Please run /login" (the whole reply) and "You've hit your weekly limit · resets 6pm (…)". Matched
// tightly, so a real answer that opens with similar words is left alone.
var (
	cliLoginErrorRe = regexp.MustCompile(`^(Failed to authenticate[:.] |Not logged in\s*·\s*Please run /login\.?$)`)
	cliUsageLimitRe = regexp.MustCompile(`^You['’]ve hit your (\w+ )?limit\s*·\s*resets `)
)

// cliErrorNotice reports whether the whole reply is a synthetic CLI error, the
// notice a person should read instead, and whether a retry could help. Only a
// short reply that starts with the error counts, so an answer that merely
// mentions one is never replaced.
func cliErrorNotice(text string) (notice string, retryable, isError bool) {
	t := strings.TrimSpace(text)
	if len(t) >= 800 {
		return "", false, false
	}
	switch {
	case strings.HasPrefix(t, "API Error:"):
		return apiErrorNotice, true, true
	case cliLoginErrorRe.MatchString(t):
		return loginErrorNotice, false, true
	case cliUsageLimitRe.MatchString(t):
		return usageLimitNotice, false, true
	}
	return "", false, false
}
