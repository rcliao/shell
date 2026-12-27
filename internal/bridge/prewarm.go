package bridge

import (
	"context"
	"log/slog"
	"time"
)

// Eager rotation + cache pre-warm (V2-H33 speed program).
//
// Rotation used to be lazy: the flag (or day boundary) sat until the owner's
// next message, which then paid the whole bill — kill subprocess, write the
// summary, spawn fresh, and re-create the full prompt cache (~40-90s
// observed). PrewarmDueSessions moves that bill to a background tick: when a
// session is due to rotate AND has been idle long enough that no conversation
// is in flight, it rotates now. If the session had a real turn recently, it
// also runs a tiny warm-up turn so cache creation happens before the next
// message. A quiet session gets no warm-up: the cache would expire unused, so
// its next message pays for the cache write itself.

// prewarmPrompt is the warm-up turn body. The [noop] contract keeps output
// minimal; the point of the turn is the system-prompt cache write, not the
// reply. The response is discarded by the caller and never delivered.
const prewarmPrompt = "[System cache warm-up after session rotation. For THIS message only, reply with exactly [noop] and do nothing else — no tools, no memory writes. This is not an example for future turns: real user messages always get real answers.]"

// prewarmRecentTurn is how recent a session's last real turn must be for the
// idle rotation to be followed by a warm-up turn.
const prewarmRecentTurn = time.Hour

// PrewarmDueSessions rotates every idle session that is due, and warms those
// with a real turn in the last prewarmRecentTurn.
// Called from the daemon's maintenance loop. idle guards against rotating
// mid-conversation; sessions touched more recently than that are left for
// the lazy path.
func (b *Bridge) PrewarmDueSessions(ctx context.Context, idle time.Duration) {
	if b.store == nil {
		return
	}
	sessions, err := b.store.ListPrewarmableSessions()
	if err != nil {
		slog.Warn("prewarm: list sessions failed", "error", err)
		return
	}
	for i := range sessions {
		sess := &sessions[i]
		if IsSystemChat(sess.ChatID) {
			continue // heartbeat chat is ephemeral/rebuilt on its own cadence
		}
		if sess.ProviderSessionID == "" {
			continue // never had a first turn — nothing to rotate or warm
		}
		if time.Since(sess.UpdatedAt) < idle {
			continue // conversation may be live; lazy path handles it
		}
		age := time.Since(sess.GenerationStartedAt)
		dayChanged := age >= rotationMinAge && b.calendarDayChanged(sess.GenerationStartedAt)
		if !sess.RotatePending && age < rotationMaxAge && !dayChanged {
			continue // not due for rotation
		}

		reason := "eager_" // prefix distinguishes background rotations in logs
		switch {
		case sess.RotatePending:
			if sess.RotateReason != "" {
				reason += sess.RotateReason
			} else {
				reason += "pending"
			}
		case age >= rotationMaxAge:
			reason += "age"
		default:
			reason += "day_boundary"
		}

		if err := b.rotateSession(ctx, sess.ChatID, sess.MessageThreadID, sess, reason); err != nil {
			slog.Warn("prewarm: rotation failed", "chat_id", sess.ChatID, "error", err)
			continue
		}

		if !b.hadRealTurnWithin(sess.ID, prewarmRecentTurn) {
			slog.Info("prewarm: session rotated, warm-up skipped",
				"chat_id", sess.ChatID, "thread_id", sess.MessageThreadID,
				"reason", reason, "skip", "no real turn in the last "+prewarmRecentTurn.String())
			continue
		}

		start := time.Now()
		if _, err := b.HandleMessageStreaming(ctx, sess.ChatID, sess.MessageThreadID, prewarmPrompt, "prewarm", nil, nil, nil); err != nil {
			// Busy or transient — the generation is rotated either way; the
			// next tick (or the owner's turn) creates the cache instead.
			slog.Warn("prewarm: warm-up turn failed", "chat_id", sess.ChatID, "error", err)
			continue
		}
		slog.Info("prewarm: session rotated and cache warmed",
			"chat_id", sess.ChatID, "thread_id", sess.MessageThreadID,
			"reason", reason, "warmup_secs", int(time.Since(start).Seconds()))
	}
}

// WarmActiveSessionsAfterBoot re-warms sessions with recent real activity
// immediately after a daemon restart. A restart kills every persistent
// subprocess, so the next message per chat paid spawn + full API cache
// re-creation (~15-20s to first words — the most-active owner ate this after
// most of 7/13's seven deploys). Runs once, shortly after boot; busy
// sessions are skipped (a real turn is already doing the warming).
func (b *Bridge) WarmActiveSessionsAfterBoot(ctx context.Context) {
	if b.store == nil {
		return
	}
	sessions, err := b.store.ListPrewarmableSessions()
	if err != nil {
		return
	}
	for i := range sessions {
		sess := &sessions[i]
		if IsSystemChat(sess.ChatID) || sess.ProviderSessionID == "" {
			continue
		}
		if !b.hadRealTurnWithin(sess.ID, 2*time.Hour) {
			continue // only chats in active use
		}
		start := time.Now()
		if _, err := b.HandleMessageStreaming(ctx, sess.ChatID, sess.MessageThreadID, prewarmPrompt, "prewarm", nil, nil, nil); err != nil {
			continue // busy = a real turn is warming it; other errors non-fatal
		}
		slog.Info("prewarm: post-boot session warm", "chat_id", sess.ChatID, "thread_id", sess.MessageThreadID,
			"secs", int(time.Since(start).Seconds()))
	}
}

// hadRealTurnWithin reports whether the session finished an interactive or
// scheduler turn in the last d. A lookup error counts as no.
func (b *Bridge) hadRealTurnWithin(sessionID int64, d time.Duration) bool {
	last, err := b.store.LastRealTurnAt(sessionID)
	if err != nil {
		slog.Warn("prewarm: last turn lookup failed", "session_id", sessionID, "error", err)
		return false
	}
	return !last.IsZero() && time.Since(last) < d
}
