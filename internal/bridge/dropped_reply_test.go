package bridge

import (
	"context"
	"strings"
	"testing"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
)

// An answer to a person that is dropped because the turn also said [noop]
// stays undelivered, but shows up on the next heartbeat agenda.
func TestDroppedReplyIsRecorded(t *testing.T) {
	answer := strings.Repeat("Here is how I would split the work. ", 20)
	cases := []struct {
		name     string
		source   string
		userMsg  string
		segments []string
		want     int
	}{
		{"answer, bookkeeping, then noop", "interactive", "how should we split this?", []string{answer, "[noop]"}, 1},
		{"answer and noop in one block", "interactive", "how should we split this?", []string{answer + "\n[noop]"}, 1},
		{"bare noop", "interactive", "hello both", []string{"[noop]"}, 0},
		{"narrated silence", "interactive", "hello both", []string{"This is for the other agent, staying quiet. [noop]"}, 0},
		{"many short asides are not an answer", "interactive", "hello both", append(strings.SplitAfter(answer, ". ")[:15], "[noop]"), 0},
		{"peer hand-off", "interactive", "[a peer said this in the group]", []string{answer, "[noop]"}, 0},
		{"scheduled turn", "scheduler", "run the check", []string{answer, "[noop]"}, 0},
		{"answer without noop", "interactive", "how should we split this?", []string{answer}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := testBridge(t)
			if err := b.store.SaveSession(-100, 7, "c"); err != nil {
				t.Fatal(err)
			}
			sess, err := b.store.GetSession(-100, 7)
			if err != nil {
				t.Fatal(err)
			}
			sender := "someone"
			if tc.source == "scheduler" {
				sender = "scheduler"
			}
			resp := b.processResponse(context.Background(), -100, 7, sess.ID, tc.userMsg, false,
				process.SendResult{Text: strings.Join(tc.segments, "\n\n"), TextSegments: tc.segments}, tc.source, "", sender)
			if noop := strings.Contains(strings.Join(tc.segments, ""), "[noop]"); noop != (resp.Text == "") {
				t.Errorf("delivery changed: noop=%v, text=%q", noop, resp.Text)
			}
			evs, err := b.store.ListEvents([]string{store.EventNew}, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != tc.want {
				t.Fatalf("events = %+v, want %d", evs, tc.want)
			}
			if tc.want == 0 {
				return
			}
			if evs[0].ChatID != -100 || !strings.Contains(evs[0].Summary, "in thread 7") || !strings.Contains(evs[0].Summary, "Here is how I would split") {
				t.Errorf("event = %+v", evs[0])
			}
			if agenda := b.HeartbeatAgenda(context.Background()).Render(); !strings.Contains(agenda, "bridge/dropped_reply") {
				t.Errorf("not on the agenda:\n%s", agenda)
			}
		})
	}
}
