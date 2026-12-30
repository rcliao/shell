package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/store"
)

const ownerChat = 42

// turnAgent answers every turn and keeps what it was asked, in order. The
// session state is the real process manager's.
type turnAgent struct {
	*process.Manager
	mu       sync.Mutex
	asked    []string
	injected int
}

func (a *turnAgent) SendEvents(_ context.Context, req process.AgentRequest, emit process.EventFunc) (process.SendResult, error) {
	a.mu.Lock()
	a.asked = append(a.asked, req.Text)
	a.mu.Unlock()
	if emit != nil {
		emit(process.TurnStarted{})
		emit(process.TextDelta{Text: "done"})
	}
	return process.SendResult{Text: "done"}, nil
}

func (a *turnAgent) InjectUserText(process.SessionKey, string) (time.Duration, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.injected++
	return 0, nil
}

func (a *turnAgent) turns() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

func (a *turnAgent) hold(st process.SessionStatus) {
	s := process.NewSession(ownerChat, 0)
	s.Status = st
	a.Register(s)
}

type tgHarness struct {
	h     *Handler
	b     *bot.Bot
	agent *turnAgent
	store *store.Store
	mu    sync.Mutex
	texts []string // every text sent or edited, in order
}

func newTGHarness(t *testing.T) *tgHarness {
	t.Helper()
	t.Setenv("GHOST_EMBED_PROVIDER", "none")
	th := &tgHarness{agent: &turnAgent{Manager: process.NewManager(process.ManagerConfig{Binary: "echo"})}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var result any = true
		if method == "sendMessage" || method == "editMessageText" {
			th.mu.Lock()
			th.texts = append(th.texts, r.FormValue("text"))
			th.mu.Unlock()
			result = map[string]any{"message_id": 9000, "date": 1, "chat": map[string]any{"id": ownerChat, "type": "private"}}
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	t.Cleanup(srv.Close)
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	th.store = st
	th.b, err = bot.New("1:x", bot.WithServerURL(srv.URL), bot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	br := bridge.New(th.agent, st, nil, nil, false, "", nil, nil, nil, nil)
	th.h = NewHandler(NewAuth(AuthOptions{ConfigUsers: []int64{ownerChat}}), br, AgentConfig{AbsorbEnabled: true})
	return th
}

func (th *tgHarness) say(id int, text string) {
	th.h.HandleMessage(context.Background(), th.b, &models.Message{ID: id, Text: text, Date: int(time.Now().Unix()),
		From: &models.User{ID: ownerChat, FirstName: "Owner"}, Chat: models.Chat{ID: ownerChat, Type: "private"}})
}

func (th *tgHarness) showed(text string) bool {
	th.mu.Lock()
	defer th.mu.Unlock()
	for _, s := range th.texts {
		if strings.Contains(s, text) {
			return true
		}
	}
	return false
}

func (th *tgHarness) unfinished(t *testing.T) int {
	t.Helper()
	left, err := th.store.ListUnfinishedTurns(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return len(left)
}

// Giving up says so, and closes the record: the person is asked to send it
// again, so a replay must not answer it too.
func TestGivingUpOnABusySessionIsHonestAndNotReplayed(t *testing.T) {
	t.Cleanup(bridge.SetSessionWaitForTest(30*time.Millisecond, 5*time.Millisecond))
	th := newTGHarness(t)
	th.agent.hold(process.StatusBusy)
	th.say(601, "hello")
	if !th.showed(bridge.GaveUpNotice) {
		t.Fatalf("shown = %q", th.texts)
	}
	if n, turns := th.unfinished(t), th.agent.turns(); n != 0 || len(turns) != 0 {
		t.Fatalf("unfinished=%d turns=%q", n, turns)
	}
}

// Two messages behind a job: neither reaches the job's turn, and each is
// answered after it, in order.
func TestTwoMessagesWaitForABusySession(t *testing.T) {
	t.Cleanup(bridge.SetSessionWaitForTest(20*time.Second, 5*time.Millisecond))
	th := newTGHarness(t)
	th.agent.hold(process.StatusBusy)
	key := chatLockKey{chatID: ownerChat}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); th.say(601, "first question") }()
	waitFor(t, "the first message to wait", func() bool {
		th.h.activeTurnsMu.Lock()
		defer th.h.activeTurnsMu.Unlock()
		at, ok := th.h.activeTurns[key]
		if ok && at.waiting {
			at.startedAt = time.Now().Add(-10 * time.Minute) // old enough to absorb into
			th.h.activeTurns[key] = at
		}
		return ok && at.waiting
	})
	go func() { defer wg.Done(); th.say(602, "second question") }()
	waitFor(t, "the second message to queue", func() bool {
		th.h.coalesceMu.Lock()
		defer th.h.coalesceMu.Unlock()
		return len(th.h.coalesceQueues[key]) == 1
	})
	waitFor(t, "the notice", func() bool { return th.showed("Your message is next") })
	if turns := th.agent.turns(); len(turns) != 0 || th.agent.injected != 0 {
		t.Fatalf("turns=%q injected=%d while the job ran", turns, th.agent.injected)
	}
	th.agent.hold(process.StatusActive)
	wg.Wait()
	turns := th.agent.turns()
	if len(turns) != 2 || !strings.Contains(turns[0], "first question") || !strings.Contains(turns[1], "second question") {
		t.Fatalf("turns = %q, want each message once and in order", turns)
	}
	if n := th.unfinished(t); n != 0 || th.agent.injected != 0 {
		t.Fatalf("unfinished=%d injected=%d", n, th.agent.injected)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
