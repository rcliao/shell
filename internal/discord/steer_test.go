package discord

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// liveHarness starts a turn that stays in flight and returns once it is
// running, with the id of its placeholder. done is closed when it ends.
func liveHarness(t *testing.T, steer, stop bool, early string) (h *harness, placeholder string, done chan struct{}) {
	t.Helper()
	h = newHarness(t, "the full answer")
	h.bot.handler.steer, h.bot.handler.stop = steer, stop
	h.bot.handler.steerMinAge = 0
	h.agent.holdTurns()
	h.agent.early = early
	done = make(chan struct{})
	go func() {
		h.bot.handler.HandleMessage(context.Background(), msg("600000000000000500", dmChan, linkedUser, "plan the trip"))
		close(done)
	}()
	select {
	case <-h.agent.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn never started")
	}
	h.api.mu.Lock()
	placeholder = h.api.sends[0].id
	h.api.mu.Unlock()
	return h, placeholder, done
}

func wait(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the turn never ended")
	}
}

func pressStop(h *harness, placeholder, user string) {
	h.bot.handler.HandleInteraction(context.Background(), &discordgo.Interaction{
		Type: discordgo.InteractionMessageComponent, ChannelID: dmChan,
		Message: &discordgo.Message{ID: placeholder, Author: &discordgo.User{ID: selfBot, Bot: true}},
		User:    &discordgo.User{ID: user},
		Data:    discordgo.MessageComponentInteractionData{CustomID: stopCustomID},
	})
}

func (h *harness) edited(id string) string {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	return h.api.edits[id]
}

func (h *harness) reacted(emoji string) bool {
	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	for _, r := range h.api.reacts {
		if r == "+"+emoji {
			return true
		}
	}
	return false
}

func TestStopEndsTheTurnKeepsWhatWasWrittenAndSaysWho(t *testing.T) {
	h, ph, done := liveHarness(t, false, true, "Day one: the coast road.")
	if h.api.sends[0].buttons != 1 {
		t.Fatalf("the placeholder should carry the Stop button, rows = %d", h.api.sends[0].buttons)
	}
	pressStop(h, ph, linkedUser)
	wait(t, done)

	if h.agent.interrupts != 1 {
		t.Fatalf("interrupts = %d, want 1", h.agent.interrupts)
	}
	got := h.edited(ph)
	if !strings.Contains(got, "Day one: the coast road.") || !strings.HasSuffix(got, "⏹ Stopped by The Owner.") {
		t.Fatalf("final text = %q", got)
	}
	if strings.Contains(got, "the full answer") {
		t.Fatal("a stopped turn must not be run again to completion")
	}
	if n, ok := h.api.compsOn[ph]; !ok || n != 0 {
		t.Fatalf("the Stop button must be taken off the finished reply (rows=%d, edited=%v)", n, ok)
	}
	if !h.reacted("⏹") || h.reacted("❌") {
		t.Fatalf("status should be ⏹, not a failure: %v", h.api.reacts)
	}
	if h.agent.turnCount() != 1 {
		t.Fatalf("turns = %d, want 1", h.agent.turnCount())
	}
}

func TestStopBeforeAnythingWasWritten(t *testing.T) {
	h, ph, done := liveHarness(t, false, true, "")
	pressStop(h, ph, linkedUser)
	wait(t, done)
	if got := h.edited(ph); got != "⏹ Stopped by The Owner." {
		t.Fatalf("final text = %q", got)
	}
}

func TestStopIsOffUnlessConfigured(t *testing.T) {
	h, ph, done := liveHarness(t, false, false, "")
	if h.api.sends[0].buttons != 0 {
		t.Fatal("no Stop button unless discord.stop_button is on")
	}
	close(h.agent.release)
	wait(t, done)
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("final text = %q", got)
	}
}

func TestStopFromSomeoneNotLinkedDoesNothing(t *testing.T) {
	h, ph, done := liveHarness(t, false, true, "")
	pressStop(h, ph, "100000000000000099")
	if h.agent.interrupts != 0 {
		t.Fatal("an unlinked person stopped a turn")
	}
	close(h.agent.release)
	wait(t, done)
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("final text = %q", got)
	}
}

func TestStopOnAnOldPlaceholderDoesNotStopTheCurrentTurn(t *testing.T) {
	h, ph, done := liveHarness(t, false, true, "")
	pressStop(h, "600000000000000001", linkedUser) // some earlier message's button
	if h.agent.interrupts != 0 {
		t.Fatal("a stale button stopped the running turn")
	}
	close(h.agent.release)
	wait(t, done)

	// With no turn running, a leftover Stop button is taken away, but a
	// message that no longer shows one is left alone: a late press must not
	// wipe a finished reply's own buttons.
	press := func(id string, rows []discordgo.MessageComponent) {
		h.bot.handler.HandleInteraction(context.Background(), &discordgo.Interaction{
			Type: discordgo.InteractionMessageComponent, ChannelID: dmChan,
			Message: &discordgo.Message{ID: id, Components: rows, Author: &discordgo.User{ID: selfBot, Bot: true}},
			User:    &discordgo.User{ID: linkedUser},
			Data:    discordgo.MessageComponentInteractionData{CustomID: stopCustomID},
		})
	}
	press("600000000000000002", h.bot.handler.stopRow())
	if n, ok := h.api.compsOn["600000000000000002"]; !ok || n != 0 {
		t.Fatal("a dead Stop button should be removed")
	}
	press("600000000000000003", h.bot.handler.replyButtons())
	if _, touched := h.api.compsOn["600000000000000003"]; touched {
		t.Fatal("a finished reply's own buttons were wiped by a late Stop press")
	}
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("final text = %q", got)
	}
}

func TestAStopThatFailsIsNotSignedAsStopped(t *testing.T) {
	h, ph, done := liveHarness(t, false, true, "")
	h.agent.interruptErr = errors.New("no turn in flight")
	pressStop(h, ph, linkedUser)
	close(h.agent.release)
	wait(t, done)
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("the turn finished on its own and must read so, got %q", got)
	}
}

func TestSteerFoldsAMessageIntoTheRunningTurn(t *testing.T) {
	h, ph, done := liveHarness(t, true, false, "")
	second := make(chan struct{})
	go func() {
		h.bot.handler.HandleMessage(context.Background(), msg("600000000000000501", dmChan, linkedUser, "and add a rest day"))
		close(second)
	}()
	wait(t, second) // it must not wait for the first turn to finish
	if len(h.agent.injected) != 1 || !strings.Contains(h.agent.injected[0], "and add a rest day") {
		t.Fatalf("injected = %q", h.agent.injected)
	}
	if !strings.Contains(h.agent.injected[0], "The Owner") {
		t.Fatalf("the folded message must say who sent it: %q", h.agent.injected[0])
	}
	if !h.reacted("📨") {
		t.Fatalf("the steering message should be marked as taken: %v", h.api.reacts)
	}
	close(h.agent.release)
	wait(t, done)
	if h.agent.turnCount() != 1 {
		t.Fatalf("turns = %d: the steering message must not get a turn of its own", h.agent.turnCount())
	}
	if len(h.api.sends) != 1 {
		t.Fatalf("messages sent = %d, want only the first turn's placeholder", len(h.api.sends))
	}
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("final text = %q", got)
	}
}

// Each refusal: the message waits and gets its own turn, as before.
func TestSteerRefusals(t *testing.T) {
	cases := []struct {
		name  string
		steer bool
		early string
		setup func(h *harness)
	}{
		{"off unless configured", false, "", nil},
		{"the reply has already started", true, "Day one:", nil},
		{"the turn is too young", true, "", func(h *harness) { h.bot.handler.steerMinAge = time.Hour }},
		{"the runtime refuses", true, "", func(h *harness) { h.agent.injectErr = errors.New("no tool in flight") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _, done := liveHarness(t, c.steer, false, c.early)
			if c.setup != nil {
				c.setup(h)
			}
			second := make(chan struct{})
			go func() {
				h.bot.handler.HandleMessage(context.Background(), msg("600000000000000502", dmChan, linkedUser, "and add a rest day"))
				close(second)
			}()
			select {
			case <-second:
				t.Fatal("a refused message must wait for the running turn")
			case <-time.After(150 * time.Millisecond):
			}
			if len(h.agent.injected) != 0 {
				t.Fatalf("injected = %q", h.agent.injected)
			}
			close(h.agent.release)
			wait(t, done)
			wait(t, second)
			if h.agent.turnCount() != 2 {
				t.Fatalf("turns = %d, want the waiting message answered in its own turn", h.agent.turnCount())
			}
		})
	}
}

func TestStoppedText(t *testing.T) {
	if got := stoppedText("  \n", "Sam"); got != "⏹ Stopped by Sam." {
		t.Fatalf("%q", got)
	}
	if got := stoppedText("Half an answer\n\n", "Sam"); got != "Half an answer\n\n⏹ Stopped by Sam." {
		t.Fatalf("%q", got)
	}
}

// While the handler waits for a session that is busy with someone else's turn
// (a scheduled or peer turn), nothing of this person's is running. Stop and
// steer must not reach that other turn, and the answer that follows must not
// be signed as stopped.
func TestStopAndSteerDoNotReachAnotherTurnWhileTheSessionIsBusy(t *testing.T) {
	old := userBusyRetryDelays
	userBusyRetryDelays = []time.Duration{400 * time.Millisecond}
	t.Cleanup(func() { userBusyRetryDelays = old })

	h := newHarness(t, "the full answer")
	h.bot.handler.steer, h.bot.handler.stop = true, true
	h.bot.handler.steerMinAge = 0
	h.agent.busyFirst = true
	done := make(chan struct{})
	go func() {
		h.bot.handler.HandleMessage(context.Background(), msg("600000000000000510", dmChan, linkedUser, "plan the trip"))
		close(done)
	}()
	var ph string
	for i := 0; i < 200 && ph == ""; i++ { // the placeholder is posted before the first send
		time.Sleep(5 * time.Millisecond)
		h.api.mu.Lock()
		if len(h.api.sends) > 0 {
			ph = h.api.sends[0].id
		}
		h.api.mu.Unlock()
	}
	if ph == "" {
		t.Fatal("no placeholder")
	}
	pressStop(h, ph, linkedUser)
	second := make(chan struct{})
	go func() {
		h.bot.handler.HandleMessage(context.Background(), msg("600000000000000511", dmChan, linkedUser, "and add a rest day"))
		close(second)
	}()
	wait(t, done)
	wait(t, second)

	if h.agent.interrupts != 0 {
		t.Fatalf("interrupts = %d: Stop reached a turn that was not this one", h.agent.interrupts)
	}
	if len(h.agent.injected) != 0 {
		t.Fatalf("injected = %q: the message was folded into a turn that was not this one", h.agent.injected)
	}
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("a turn that ran to the end must not be signed as stopped, got %q", got)
	}
}

// The press loses the race: the turn finishes on its own right after Stop was
// accepted. What the runtime says decides, so the reply is not signed.
func TestAStopThatLosesTheRaceIsNotSigned(t *testing.T) {
	h, ph, done := liveHarness(t, false, true, "")
	h.agent.mu.Lock()
	h.agent.stopIgnored = true // the interrupt is accepted but changes nothing
	h.agent.mu.Unlock()
	pressStop(h, ph, linkedUser)
	close(h.agent.release)
	wait(t, done)
	if h.agent.interrupts != 1 {
		t.Fatalf("interrupts = %d", h.agent.interrupts)
	}
	if got := h.edited(ph); got != "the full answer" {
		t.Fatalf("final text = %q", got)
	}
}
