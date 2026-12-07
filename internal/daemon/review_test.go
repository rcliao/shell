package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/process"
	"github.com/rcliao/shell/internal/scheduler"
	"github.com/rcliao/shell/internal/store"
)

func openReviewStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestReviewRunsTurnAndDeliversCappedSuggestions(t *testing.T) {
	st := openReviewStore(t)
	// Last week's decision, with the owner's words, must reach this week's pack.
	old, _ := st.CreateSuggestion(store.Suggestion{Title: "old idea", Change: "x"})
	st.MarkSuggestionsDelivered([]int64{old})
	st.DecideSuggestion(old, store.SuggestionDeclined, "owner", "too noisy")
	st.LogFeedback(42, 0, 9, "reaction", "👎")

	var prompt, sent string
	var sentTo int64
	d := reviewDeps{
		store: st, agentName: "testagent", ownerChatID: 42,
		ownerEval: func(since, until time.Time) string { return "factual_corrections: 2" },
		proposals: func(context.Context) []string { return []string{"history block duplicated"} },
		runTurn: func(ctx context.Context, p string) (string, error) {
			prompt = p
			// The agent files four; the cap delivers three.
			for i := 0; i < 4; i++ {
				st.CreateSuggestion(store.Suggestion{Title: "idea", Evidence: "seen\ntwice", Change: "do it"})
			}
			return "Trimmed my meal-memo rules.", nil
		},
		notify: func(chatID int64, text string) error { sentTo, sent = chatID, text; return nil },
	}
	res, err := d.handle(context.Background(), scheduler.LeasedTask{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res, "3 suggestion") {
		t.Errorf("result = %q", res)
	}
	for _, want := range []string{"factual_corrections: 2", "👎 ×1", "declined by owner", "too noisy", "history block duplicated", "at most 3",
		"NOT in front of the owner", "sent to your\nowner verbatim", "No preamble, no headings", "project set-instructions"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if sentTo != 42 || !strings.Contains(sent, "Trimmed my meal-memo rules.") || !strings.Contains(sent, "accept") {
		t.Errorf("delivery to %d = %q", sentTo, sent)
	}
	if strings.Contains(sent, "seen\ntwice") || !strings.Contains(sent, "seen twice") {
		t.Errorf("evidence must be one line in the owner message: %q", sent)
	}
	delivered, _ := st.ListSuggestions([]string{store.SuggestionDelivered}, 0)
	proposed, _ := st.ListSuggestions([]string{store.SuggestionProposed}, 0)
	if len(delivered) != 3 || len(proposed) != 1 {
		t.Errorf("delivered=%d proposed=%d, want 3 and 1", len(delivered), len(proposed))
	}
}

// A failed send must leave suggestions proposed (the next review delivers
// them), and a failed or partially-run turn must not be retried by the queue.
func TestReviewFailuresNeverReplayTheTurn(t *testing.T) {
	st := openReviewStore(t)
	d := reviewDeps{store: st, agentName: "a", ownerChatID: 42,
		runTurn: func(context.Context, string) (string, error) {
			st.CreateSuggestion(store.Suggestion{Title: "t", Change: "c"})
			return "summary", nil
		},
		notify: func(int64, string) error { return errors.New("bot blocked") },
	}
	res, err := d.handle(context.Background(), scheduler.LeasedTask{})
	if err != nil || !strings.Contains(res, "delivery failed") {
		t.Fatalf("send failure: res=%q err=%v (must not return an error: the turn ran)", res, err)
	}
	if p, _ := st.ListSuggestions([]string{store.SuggestionProposed}, 0); len(p) != 1 {
		t.Errorf("after a failed send the suggestion must stay proposed, got %d proposed", len(p))
	}

	d.runTurn = func(context.Context, string) (string, error) { return "", errors.New("process killed") }
	if res, err := d.handle(context.Background(), scheduler.LeasedTask{}); err != nil || !strings.Contains(res, "failed") {
		t.Errorf("a turn that ran and failed: res=%q err=%v, want recorded, not retried", res, err)
	}

	d.runTurn = func(context.Context, string) (string, error) {
		return "", fmt.Errorf("wrapped: %w", process.ErrSessionBusy)
	}
	if _, err := d.handle(context.Background(), scheduler.LeasedTask{}); err == nil {
		t.Error("session busy means the turn never started: it must be retried")
	}
}

func TestReviewSkipsWithoutOwner(t *testing.T) {
	st := openReviewStore(t)
	ran := false
	d := reviewDeps{store: st, runTurn: func(context.Context, string) (string, error) { ran = true; return "", nil },
		notify: func(int64, string) error { return nil }}
	if res, err := d.handle(context.Background(), scheduler.LeasedTask{}); err != nil || ran || !strings.Contains(res, "no owner") {
		t.Fatalf("res=%q err=%v ran=%v", res, err, ran)
	}
}

func TestRegisterReviewScheduleReconciles(t *testing.T) {
	st := openReviewStore(t)
	count := func() (live, all int) {
		scheds, _ := st.ListAllSchedules(false)
		for _, s := range scheds {
			if s.DedupKey == ReviewDedupKey {
				all++
				if s.Enabled {
					live++
				}
			}
		}
		return
	}
	registerReviewSchedule(st, "30 10 * * 3", "UTC", true)
	registerReviewSchedule(st, "30 10 * * 3", "UTC", true)
	if live, all := count(); live != 1 || all != 1 {
		t.Fatalf("after two starts: live=%d all=%d, want 1/1", live, all)
	}
	registerReviewSchedule(st, "0 9 * * 1", "UTC", true) // cadence changed
	if live, all := count(); live != 1 || all != 2 {
		t.Fatalf("after cron change: live=%d all=%d, want 1/2", live, all)
	}
	if s, _ := st.FindScheduleByDedupKey(ReviewDedupKey); s == nil || s.Schedule != "0 9 * * 1" {
		t.Fatalf("live schedule = %+v", s)
	}
	registerReviewSchedule(st, "0 9 * * 1", "UTC", false) // owner chat removed
	registerReviewSchedule(st, "0 9 * * 1", "UTC", false)
	if live, all := count(); live != 0 || all != 2 {
		t.Fatalf("after disable: live=%d all=%d, want 0/2 (no disabled pile-up)", live, all)
	}
}

func TestReviewLaneEvidence(t *testing.T) {
	st := openReviewStore(t)
	now := time.Now()
	for i, lane := range []string{"general", "trip", "trip", "general"} {
		st.LogRouteDecision(store.RouteDecision{Source: "lane", ChatID: 42, MsgAt: now, TextHash: string(rune('a' + i)),
			Backend: "jev-v2", Lane: lane, Sticky: i == 2})
	}
	// The agent said message "b" was general, not trip.
	st.UpsertRouteLabel(store.RouteLabel{ChatID: 42, TextHash: "b", Lane: "general", Source: "agent", Note: "small talk"})
	got := reviewDeps{store: st}.laneEvidence(now.Add(-time.Hour))
	for _, want := range []string{"4 messages routed: general ×2, trip ×2", "switches within a thread: 2 of 3", "held in place: 1",
		"routed to trip, you labelled it general — your note: small talk", "re-labelled with shell_lane: 1, of which routed differently: 1",
		"project set-instructions"} {
		if !strings.Contains(got, want) {
			t.Errorf("lane evidence missing %q:\n%s", want, got)
		}
	}
	if (reviewDeps{store: openReviewStore(t)}).laneEvidence(now.Add(-time.Hour)) != "" {
		t.Error("no routing, no section body")
	}
}

func TestReviewRoutingMissesAndCandidateProjects(t *testing.T) {
	st := openReviewStore(t)
	st.SaveSession(7, 0, "c")
	ss, _ := st.GetSession(7, 0)
	st.LogMessage(ss.ID, "user", "lunch memo: noodles")
	st.LogRouteDecision(store.RouteDecision{Source: "lane", ChatID: 7, MsgAt: time.Now(), TextHash: store.TextHash("lunch memo: noodles"), Backend: "jev-v2", Lane: "general"})
	st.UpsertRouteLabel(store.RouteLabel{ChatID: 7, TextHash: store.TextHash("lunch memo: noodles"), Lane: "health", Source: "judge", Subject: "lunch log"})
	judged := false
	var prompt string
	d := reviewDeps{store: st, agentName: "a", ownerChatID: 42,
		judge:   func(context.Context, time.Time) error { judged = true; return nil },
		runTurn: func(_ context.Context, p string) (string, error) { prompt = p; return "", nil },
		notify:  func(int64, string) error { return nil }}
	d.handle(context.Background(), scheduler.LeasedTask{})
	if !judged {
		t.Error("the review runs the judge first")
	}
	for _, want := range []string{"disagreed with an independent judge", "routed general, judge says health — lunch memo: noodles", "keep coming back with no project"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("evidence missing %q", want)
		}
	}
}

// Projects in an area idle for 3+ weeks are listed for a keep/pause/archive
// question; fresh ones and projects outside areas are not.
func TestStaleEvidence(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	fresh := now.Add(-2 * 24 * time.Hour)
	st.CreateProject(store.Project{Slug: "travel", Title: "Travel", ChatID: -100200300, Kind: store.ProjectKindArea})
	st.CreateProject(store.Project{Slug: "idle", Title: "Idle trip", ChatID: -100200300, Area: "travel", Stage: "planning", MessageThreadID: 900000000000000011, LastHumanActivityAt: &old})
	st.CreateProject(store.Project{Slug: "live", Title: "Live trip", ChatID: -100200300, Area: "travel", LastHumanActivityAt: &fresh})
	st.CreateProject(store.Project{Slug: "loose", Title: "Loose", ChatID: -100200300, LastHumanActivityAt: &old})
	got := staleEvidence(st, nil, now, nil)
	if !strings.Contains(got, "- idle — Idle trip (area travel, stage planning, last human activity") || !strings.Contains(got, "post <#900000000000000011>") {
		t.Fatalf("stale = %q", got)
	}
	if strings.Contains(got, "live") || strings.Contains(got, "loose") {
		t.Fatalf("listed a fresh or area-less project: %q", got)
	}
}

// A project the family talks about in its post is not stale, whatever its
// Notion-edit field says.
func TestStaleEvidenceCountsPostTalk(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shell.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := time.Now().Add(-30 * 24 * time.Hour)
	st.CreateProject(store.Project{Slug: "travel", Title: "Travel", ChatID: -100200300, Kind: store.ProjectKindArea})
	st.CreateProject(store.Project{Slug: "busy", Title: "Busy trip", ChatID: -100200300, Area: "travel", MessageThreadID: 900000000000000011, LastHumanActivityAt: &old})
	if err := st.SaveSession(-100200300, 900000000000000011, "claude-post"); err != nil {
		t.Fatal(err)
	}
	sess, err := st.GetSession(-100200300, 900000000000000011)
	if err != nil || sess == nil {
		t.Fatalf("session: %v", err)
	}
	if err := st.LogMessage(sess.ID, "user", "book the hotel?"); err != nil {
		t.Fatal(err)
	}
	if got := staleEvidence(st, nil, time.Now(), nil); got != "" {
		t.Fatalf("a project with talk in its post was listed stale: %q", got)
	}
}

func TestReviewStewardAndGoalEvidence(t *testing.T) {
	st := openReviewStore(t)
	since := time.Now().Add(-time.Hour)
	if stewardEvidence(st, since) != "" || goalEvidence(st, since) != "" {
		t.Error("no proposals or goals, no section body")
	}
	mk := func(title, project string) int64 {
		id, err := st.CreateSuggestion(store.Suggestion{Source: store.SuggestionSourceSteward, Audience: "chat:-100200300", Title: title, Project: project})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := mk("ask about parking", "housing")
	b := mk("swap slot 6", "teams")
	mk("weekly check-in", "fitness")
	st.DecideSuggestion(a, store.SuggestionAccepted, "family", "好")
	st.DecideSuggestion(b, store.SuggestionDeclined, "family", "not now")
	st.CreateSuggestion(store.Suggestion{Title: "a review suggestion"}) // not the steward's
	// An auto step asked nobody: counted apart, not in the answer rate.
	auto, _ := st.CreateSuggestion(store.Suggestion{Source: store.SuggestionSourceSteward, Audience: "chat:-100200300", Title: "price table", Project: "housing", Evidence: "AUTO. e"})
	st.MarkSuggestionsDelivered([]int64{auto})
	st.DecideSuggestion(auto, store.SuggestionAccepted, store.DecidedByAuto, "")
	st.DecideSuggestion(auto, store.SuggestionDone, store.DecidedByAuto, "查好了")

	got := stewardEvidence(st, since)
	for _, want := range []string{"3 asked: 1 accepted or done, 1 declined, 0 withdrawn, 1 still waiting (2 of 3 answered).",
		"1 auto (done without asking): 1 done and reported, 0 dropped by their turn, 0 shadow (owner only), 0 waiting to run.",
		"[auto done] housing: price table (by auto",
		"[accepted] housing: ask about parking (by family: “好”)", "[declined] teams: swap slot 6", "[proposed] fitness: weekly check-in"} {
		if !strings.Contains(got, want) {
			t.Errorf("steward evidence missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "review suggestion") {
		t.Errorf("a review suggestion was counted as the steward's:\n%s", got)
	}

	goal := func(name string) int64 {
		id, err := st.SaveSchedule(&store.Schedule{ChatID: -100200300, Label: name, Message: "m", Schedule: "0 9 * * *",
			Type: "cron", NextRunAt: time.Now().Add(time.Hour), Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetScheduleGoal(id, name, "c", "garden", 4); err != nil {
			t.Fatal(err)
		}
		return id
	}
	open, done := goal("find a drip kit"), goal("pick a hose")
	st.BumpGoalRun(open)
	st.RecordGoalRun(done, store.GoalRun{Outcome: "judged", Verdict: store.VerdictMet, Reason: "ok", CostUSD: 0.04})
	st.CloseGoal(done, store.GoalDone)
	got = goalEvidence(st, since)
	for _, want := range []string{"[open] garden: find a drip kit — run 1 of 4", "[done] garden: pick a hose — run 0 of 4, judged 1× ($0.04)"} {
		if !strings.Contains(got, want) {
			t.Errorf("goal evidence missing %q:\n%s", want, got)
		}
	}
}
