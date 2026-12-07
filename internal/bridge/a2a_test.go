package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/decide"
	"github.com/rcliao/shell/internal/transcript"
)

func TestA2AMarkerRoundTrip(t *testing.T) {
	prompt := A2ADeliveryPrompt("Pika", 2, "哥哥 can you take the plant part?")
	depth, framed, isA2A := parseA2AMarker(prompt)
	if !isA2A {
		t.Fatal("expected A2A marker to parse")
	}
	if depth != 2 {
		t.Errorf("depth = %d, want 2", depth)
	}
	if !strings.Contains(framed, "Pika") || !strings.Contains(framed, "plant part") {
		t.Errorf("framed message lost content: %q", framed)
	}
	if strings.Contains(framed, "[A2A from=") {
		t.Errorf("framed message should not still contain the raw marker: %q", framed)
	}
}

func TestA2AMarkerAbsent(t *testing.T) {
	depth, framed, isA2A := parseA2AMarker("just a normal human message")
	if isA2A {
		t.Error("plain message should not parse as A2A")
	}
	if depth != 0 {
		t.Errorf("plain message depth = %d, want 0", depth)
	}
	if framed != "just a normal human message" {
		t.Errorf("plain message should pass through unchanged, got %q", framed)
	}
}

func TestPeerAddressedInReply(t *testing.T) {
	b := &Bridge{
		agentBotUsername: "Pikamini_bot",
		peerAgents: []config.PeerAgent{
			{Name: "Umbreon", BotUsername: "umbreon_mini_bot", Aliases: []string{"umbreon", "哥哥", "小傘"}},
		},
	}
	cases := []struct {
		reply string
		want  string // expected peer bot username, "" for none
	}{
		{"哥哥 你覺得這個要怎麼分工？", "umbreon_mini_bot"},
		{"Umbreon, can you take the plant question?", "umbreon_mini_bot"},
		{"@小傘 幫我看一下", "umbreon_mini_bot"},
		// vocative address mid-message (the real-world case that was missed)
		{"Testing it now — Hey Umbreon, you copy?", "umbreon_mini_bot"},
		{"好，我先回，哥哥，植物那段你補一下？", "umbreon_mini_bot"},
		{"@umbreon can you confirm?", "umbreon_mini_bot"},
		// em-dash / dash address — the real misses from the family group
		{"Hey Umbreon — quick one, so I'll ask straight", "umbreon_mini_bot"},
		{"And Pika — I did catch your message", ""}, // addresses pika, but self IS pika here → no self-match; peer is umbreon, not addressed
		{"哥哥— 你看這個", "umbreon_mini_bot"},
		{"好的，我來處理這個", ""},                               // addresses a human, not the peer
		{"這個問題我覺得...", ""},                              // no address
		{"the umbreon evolution line is cool", ""},      // substring, not addressed
		{"Umbreon usually handles the plant stuff", ""}, // passing mention, no vocative punctuation
	}
	for _, c := range cases {
		got := b.peerAddressedInReply(c.reply)
		gotUser := ""
		if got != nil {
			gotUser = got.BotUsername
		}
		if gotUser != c.want {
			t.Errorf("peerAddressedInReply(%q) = %q, want %q", c.reply, gotUser, c.want)
		}
	}
}

// The hop cap is the only thing bounding a bot-to-bot loop, so it must hold at
// whatever value is configured — and an unconfigured Bridge must still be
// bounded rather than looping forever. Exercises the real enqueue path, not
// just the accessor: at the cap no event is published, one hop below it is.
func TestA2ADepthCapConfigurable(t *testing.T) {
	const chatID = int64(-100123)
	cases := []struct {
		name     string
		configed int
		want     int
	}{
		{"unset falls back to default", 0, a2aDefaultMaxDepth},
		{"negative falls back to default", -5, a2aDefaultMaxDepth},
		{"raised for a long sync agenda", 12, 12},
		{"lowered to a single hop", 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "task.db"))
			if err != nil {
				t.Fatal(err)
			}

			b := &Bridge{
				taskStore:        ts,
				agentBotUsername: "Pikamini_bot",
				peerAgents:       []config.PeerAgent{{Name: "Umbreon", BotUsername: "umbreon_mini_bot"}},
			}
			b.SetA2AMaxDepth(tc.configed)
			if got := b.a2aMaxDepth(); got != tc.want {
				t.Fatalf("a2aMaxDepth() = %d, want %d", got, tc.want)
			}

			reply := "Umbreon, what did you get wrong this week?"

			// One hop below the cap: the chain must continue.
			b.maybeEnqueueA2A(chatID, 0, reply, tc.want-2, "")
			evs, err := ts.ConsumeEvents("umbreon_mini_bot")
			if err != nil {
				t.Fatal(err)
			}
			if tc.want >= 2 && len(evs) != 1 {
				t.Fatalf("below cap: got %d events, want 1", len(evs))
			}

			// At the cap: the chain must stop and yield to a human.
			b.maybeEnqueueA2A(chatID, 0, reply, tc.want, "")
			evs, err = ts.ConsumeEvents("umbreon_mini_bot")
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != 0 {
				t.Errorf("at cap %d: got %d events, want 0 (should yield to human)", tc.want, len(evs))
			}
		})
	}
}

// The first scheduled agent sync died at depth 1 of a four-item agenda: one
// reply omitted the peer's name and the relay dropped it, indistinguishable
// from "we're done". These pin the continuation rule that fixes it.
func TestA2AChainContinuation(t *testing.T) {
	const chatID = int64(-100123)
	newBridge := func(ts *transcript.TaskStore) *Bridge {
		return &Bridge{
			taskStore:        ts,
			agentBotUsername: "Pikamini_bot",
			peerAgents:       []config.PeerAgent{{Name: "Umbreon", Aliases: []string{"umbreonmini"}, BotUsername: "umbreon_mini_bot"}},
		}
	}
	cases := []struct {
		name          string
		reply         string
		incomingDepth int
		fromPeer      string
		wantHandoff   bool
	}{
		// The failure that motivated this: mid-agenda, no name, but asking.
		{"in-flight question without naming the peer", "I got the plant watering wrong. What did you get wrong?", 1, "Umbreon", true},
		{"in-flight question, full-width mark", "我這週搞錯了澆水頻率。你呢？", 2, "Umbreon", true},
		// A statement is how a conversation ends — no marker needed.
		{"in-flight statement ends the chain", "That's everything from me. Sync finished.", 2, "Umbreon", false},
		// Starting a NEW exchange still requires addressing the peer, or the
		// agents would strike up conversations nobody asked for.
		{"human turn, question but no address", "Should we water the plants today?", 0, "", false},
		{"human turn, addressed", "Umbreon, can you take the plant part?", 0, "", true},
		// Unknown sender must not resolve to a peer.
		{"in-flight but unknown sender", "And you? What changed?", 1, "Nobody", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "task.db"))
			if err != nil {
				t.Fatal(err)
			}
			b := newBridge(ts)
			b.SetA2AMaxDepth(10)
			b.maybeEnqueueA2A(chatID, 0, tc.reply, tc.incomingDepth, tc.fromPeer)
			evs, err := ts.ConsumeEvents("umbreon_mini_bot")
			if err != nil {
				t.Fatal(err)
			}
			if got := len(evs) == 1; got != tc.wantHandoff {
				t.Errorf("handoff = %v, want %v (%d events)", got, tc.wantHandoff, len(evs))
			}
		})
	}
}

// Continuation must not outlive the depth cap — it is still the only thing
// bounding a bot-to-bot loop.
func TestA2AChainContinuationRespectsCap(t *testing.T) {
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "task.db"))
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{taskStore: ts, agentBotUsername: "Pikamini_bot",
		peerAgents: []config.PeerAgent{{Name: "Umbreon", BotUsername: "umbreon_mini_bot"}}}
	b.SetA2AMaxDepth(4)
	b.maybeEnqueueA2A(-100123, 0, "And you? What changed?", 4, "Umbreon")
	evs, _ := ts.ConsumeEvents("umbreon_mini_bot")
	if len(evs) != 0 {
		t.Errorf("continuation at the cap should yield to a human; got %d events", len(evs))
	}
}

// Regression from the 2026-08-05 verification run: the chain died at the
// safety item because the turn passed the baton with an imperative instead of
// a question. Shapes are taken from that run; contents are synthetic.
func TestA2AInvitesReply(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  bool
	}{
		{"question mark", "And what did you get wrong this week?", true},
		{"full-width question", "你這週搞錯了什麼？", true},
		// The exact shape that broke it: baton passed, no question mark.
		{"imperative handoff zh", "換你念一遍你手上的。有跟我打架的當場講出來。", true},
		{"your turn en", "That's my list. Your turn.", true},
		{"what about you", "I changed my approach. What about you", true},
		{"plain statement ends it", "I finished the plant log and filed the note.", false},
		{"explicit close wins over a question", "Sync finished. Same time next week?", false},
		{"explicit close zh", "同步結束，下週見。", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := invitesReply(tc.reply); got != tc.want {
				t.Errorf("invitesReply(%q) = %v, want %v", tc.reply, got, tc.want)
			}
		})
	}
}

// fakeGate answers the hand-off check with a fixed choice, or fails.
type fakeGate struct {
	choice string
	p      float64
	err    error
	asked  int
}

func (g *fakeGate) Enabled() bool { return true }
func (g *fakeGate) Ask(ctx context.Context, state any, qs map[string]decide.Question) (decide.Result, error) {
	g.asked++
	if g.err != nil {
		return decide.Result{}, g.err
	}
	return decide.Result{Answers: map[string]decide.Answer{"reply": {
		Type: "choice", Choice: g.choice, Probabilities: map[string]float64{"needs_reply": g.p},
	}}}, nil
}

func TestA2AGate(t *testing.T) {
	const chatID = int64(-100123)
	cases := []struct {
		name          string
		gate          *fakeGate
		incomingDepth int
		wantHandoff   bool
	}{
		{"an acknowledgement ends the exchange", &fakeGate{choice: "no_reply", p: 0.1}, 1, false},
		{"a real ask hands off", &fakeGate{choice: "needs_reply", p: 0.9}, 1, true},
		{"a weak yes is not enough", &fakeGate{choice: "needs_reply", p: 0.4}, 0, false},
		{"gate down on the first hop after a person: hand off", &fakeGate{err: errors.New("timeout")}, 0, true},
		{"gate down deeper in a chain: stop", &fakeGate{err: errors.New("timeout")}, 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "task.db"))
			if err != nil {
				t.Fatal(err)
			}
			b := &Bridge{
				taskStore:        ts,
				agentBotUsername: "Pikamini_bot",
				peerAgents:       []config.PeerAgent{{Name: "Umbreon", BotUsername: "umbreon_mini_bot"}},
			}
			b.SetA2AMaxDepth(10)
			b.SetA2AGate(tc.gate)
			b.maybeEnqueueA2A(chatID, 0, "Got it, Umbreon, you take the plants.", tc.incomingDepth, "Umbreon")
			evs, err := ts.ConsumeEvents("umbreon_mini_bot")
			if err != nil {
				t.Fatal(err)
			}
			if got := len(evs) == 1; got != tc.wantHandoff {
				t.Errorf("handoff = %v, want %v", got, tc.wantHandoff)
			}
			if tc.gate.asked != 1 {
				t.Errorf("gate asked %d times, want 1", tc.gate.asked)
			}
		})
	}
}

func TestA2AGateNotAskedWhenNoPeerIsAddressed(t *testing.T) {
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "task.db"))
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGate{choice: "needs_reply", p: 1}
	b := &Bridge{taskStore: ts, agentBotUsername: "Pikamini_bot",
		peerAgents: []config.PeerAgent{{Name: "Umbreon", BotUsername: "umbreon_mini_bot"}}}
	b.SetA2AGate(g)
	b.maybeEnqueueA2A(-100123, 0, "Dinner is at six.", 0, "")
	if g.asked != 0 {
		t.Fatal("no hand-off candidate, so no model call")
	}
}

// The hand-off names the sender's bot account, which is how the receiving
// side finds the sender's message and answers it as a reply.
func TestA2AHandOffCarriesTheSendersBot(t *testing.T) {
	ts, err := transcript.OpenTaskStore(filepath.Join(t.TempDir(), "task.db"))
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{
		taskStore:        ts,
		agentBotUsername: "Pikamini_bot",
		peerAgents:       []config.PeerAgent{{Name: "Umbreon", BotUsername: "umbreon_mini_bot"}},
	}
	b.maybeEnqueueA2A(-100123, 7, "Umbreon, can you check the total?", 0, "")
	evs, err := ts.ConsumeEvents("umbreon_mini_bot")
	if err != nil || len(evs) != 1 {
		t.Fatalf("events = %d, err = %v", len(evs), err)
	}
	var p A2APayload
	if err := json.Unmarshal([]byte(evs[0].Payload), &p); err != nil {
		t.Fatal(err)
	}
	if p.FromBot != "Pikamini_bot" || p.ThreadID != 7 {
		t.Fatalf("payload = %+v", p)
	}
	// An event from a daemon that predates the field still parses.
	var old A2APayload
	if err := json.Unmarshal([]byte(`{"chat_id":-100123,"from":"Pika","text":"hi","depth":1}`), &old); err != nil || old.FromBot != "" {
		t.Fatalf("old payload: %+v, %v", old, err)
	}
}
