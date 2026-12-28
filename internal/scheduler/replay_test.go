package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/store"
)

type replayRig struct {
	s        *Scheduler
	st       *store.Store
	sent     []string // notify messages to chat 42
	owner    []string
	prompted []string
}

// newReplayRig builds a scheduler on a real store with quiet hours off, so a
// test does not depend on the hour it runs at.
func newReplayRig(t *testing.T) *replayRig {
	t.Helper()
	q, st := queueAdapter(t)
	r := &replayRig{st: st}
	r.s = New(q, func(chat int64, msg string) {
		if chat == 99 {
			r.owner = append(r.owner, msg)
			return
		}
		r.sent = append(r.sent, msg)
	}, func(_ context.Context, _ int64, msg string) error {
		r.prompted = append(r.prompted, msg)
		return nil
	}, "UTC")
	r.s.SetQueue(q, "boot-test")
	r.s.SetQuietHours(0, 0)
	r.s.SetOwnerChat(99)
	r.s.SetJitterSource(nil)
	return r
}

// boot is what a restart does: one tick, then the workers drain the queue.
func (r *replayRig) boot() {
	ctx := context.Background()
	r.s.tick(ctx)
	for r.s.leaseAndRunOne(ctx) {
	}
}

func (r *replayRig) add(t *testing.T, typ, expr, mode string, chat int64, due time.Time) int64 {
	t.Helper()
	msg := "water the plants"
	if mode == ModeEvent {
		msg = `{"kind":"test.kind","payload":{}}`
	}
	id, err := r.st.SaveSchedule(&store.Schedule{
		ChatID: chat, Label: "plants", Message: msg, Schedule: expr, Timezone: "UTC",
		Type: typ, Mode: mode, NextRunAt: due.UTC(), Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (r *replayRig) outcomes(t *testing.T, id int64) []string {
	t.Helper()
	runs, err := r.st.ListJobRuns(id, 20)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, run := range runs {
		out = append(out, run.Outcome)
	}
	return out
}

func cronAt(t time.Time, dom, dow string) string {
	return strings.Join([]string{t.Format("4"), t.Format("15"), dom, "*", dow}, " ")
}

func TestOneShotMissedByNineHoursFiresOnce(t *testing.T) {
	r := newReplayRig(t)
	due := time.Now().UTC().Add(-9 * time.Hour).Truncate(time.Minute)
	r.add(t, "once", due.Format(time.RFC3339), "notify", 42, due)

	r.boot()
	r.boot() // a second restart
	if len(r.sent) != 1 {
		t.Fatalf("sent %d times, want 1: %q", len(r.sent), r.sent)
	}
	if !strings.Contains(r.sent[0], "Was due "+due.Format("Mon Jan 2 15:04")) {
		t.Errorf("late message does not say when it was due: %q", r.sent[0])
	}
	if len(r.owner) != 0 {
		t.Errorf("nothing was dropped, but the owner got %q", r.owner)
	}
}

func TestLatePromptIsToldWhenItWasDue(t *testing.T) {
	r := newReplayRig(t)
	due := time.Now().UTC().Add(-9 * time.Hour)
	r.add(t, "once", due.Format(time.RFC3339), "prompt", 42, due)
	r.boot()
	if len(r.prompted) != 1 || !strings.Contains(r.prompted[0], "was due") {
		t.Fatalf("prompted %q, want one late prompt", r.prompted)
	}
}

func TestMonthlyEventMissedByNineHoursFiresOnce(t *testing.T) {
	r := newReplayRig(t)
	due := time.Now().UTC().Add(-9 * time.Hour).Truncate(time.Minute)
	day := due.Format("2")
	id := r.add(t, "cron", cronAt(due, day, "*"), ModeEvent, 0, due)

	var leased int
	r.s.RegisterHandler("test.kind", func(context.Context, LeasedTask) (string, error) {
		leased++
		return "", nil
	})
	r.boot()
	r.boot()
	if leased != 1 {
		t.Fatalf("event consumed %d times, want 1 (outcomes %v)", leased, r.outcomes(t, id))
	}
}

func TestDailyMissedUntilNextDayIsDroppedAndReported(t *testing.T) {
	r := newReplayRig(t)
	// Due two days ago, and the latest occurrence (yesterday) is also past its day.
	now := time.Now().UTC()
	clock := now.Add(time.Hour) // a time of day that has not come round yet today
	due := time.Date(now.Year(), now.Month(), now.Day()-2, clock.Hour(), clock.Minute(), 0, 0, time.UTC)
	if clock.Day() != now.Day() {
		t.Skip("within an hour of midnight UTC")
	}
	id := r.add(t, "cron", cronAt(due, "*", "*"), "notify", 42, due)

	r.boot()
	r.boot()
	if len(r.sent) != 0 {
		t.Fatalf("a day-old daily job ran: %q", r.sent)
	}
	if got := r.outcomes(t, id); len(got) != 1 || got[0] != OutcomeDroppedMissed {
		t.Fatalf("outcomes = %v, want one %s", got, OutcomeDroppedMissed)
	}
	if len(r.owner) != 1 || !strings.Contains(r.owner[0], "plants") {
		t.Fatalf("owner got %q, want one line naming the job", r.owner)
	}
	all, err := r.st.ListAllSchedules(true)
	if err != nil || len(all) != 1 {
		t.Fatalf("schedules = %v, %v", all, err)
	}
	if all[0].LastRunAt != nil {
		t.Errorf("a dropped fire set last_run_at = %v", all[0].LastRunAt)
	}
	if !all[0].NextRunAt.After(now) {
		t.Errorf("next run %v was not advanced", all[0].NextRunAt)
	}
}

func TestWeekendGapDoesNotMakeAWeekdayJobRare(t *testing.T) {
	r := newReplayRig(t)
	friday := time.Date(2027, 1, 8, 14, 0, 0, 0, time.UTC)
	sc := ScheduleEntry{ID: 1, ChatID: 42, Type: "cron", Schedule: "0 14 * * 1-5", Timezone: "UTC", Mode: "notify", NextRunAt: friday}
	if _, run := r.s.planFire(sc, friday.Add(19*time.Hour)); run {
		t.Error("Friday 14:00 replayed on Saturday 09:00")
	}
	if _, run := r.s.planFire(sc, friday.Add(9*time.Hour)); !run {
		t.Error("Friday 14:00 not replayed Friday 23:00")
	}
}

func TestLongOutageRunsOnlyTheLatestOccurrence(t *testing.T) {
	r := newReplayRig(t)
	now := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	sc := ScheduleEntry{ID: 1, ChatID: 42, Type: "cron", Schedule: "0 9 * * *", Timezone: "UTC", Mode: "notify",
		NextRunAt: time.Date(2027, 2, 26, 9, 0, 0, 0, time.UTC)}
	got, run := r.s.planFire(sc, now)
	if want := time.Date(2027, 3, 1, 9, 0, 0, 0, time.UTC); !run || !got.NextRunAt.Equal(want) || !got.Late {
		t.Fatalf("planFire = %v late=%v run=%v, want %v replayed", got.NextRunAt, got.Late, run, want)
	}
}

func TestReplayWaitsOutQuietHours(t *testing.T) {
	r := newReplayRig(t)
	r.s.SetQuietHours(22, 7)
	night := time.Date(2027, 1, 5, 23, 30, 0, 0, time.UTC)
	morning := time.Date(2027, 1, 6, 7, 0, 0, 0, time.UTC)
	entry := func(typ, expr string, chat int64) ScheduleEntry {
		return ScheduleEntry{ID: 1, ChatID: chat, Type: typ, Schedule: expr, Timezone: "UTC", Mode: "prompt",
			NextRunAt: time.Date(2027, 1, 5, 21, 0, 0, 0, time.UTC)}
	}
	got, run := r.s.planFire(entry("once", "", 42), night)
	if !run || !got.NotBefore.Equal(morning) || !got.ExpiresAt.After(morning) {
		t.Errorf("one-shot: run=%v notBefore=%v expires=%v, want held to %v", run, got.NotBefore, got.ExpiresAt, morning)
	}
	if _, run := r.s.planFire(entry("cron", "0 21 * * *", 42), night); run {
		t.Error("a daily job must not be held into the next day")
	}
	if got, run := r.s.planFire(entry("cron", "0 21 * * *", 0), night); !run || !got.NotBefore.IsZero() {
		t.Errorf("silent job: run=%v notBefore=%v, want at once", run, got.NotBefore)
	}
}

func TestPausedForAWeekFiresNothingExtra(t *testing.T) {
	r := newReplayRig(t)
	now := time.Now().UTC()
	old := now.Add(-7 * 24 * time.Hour)
	id := r.add(t, "cron", cronAt(old, "*", "*"), "notify", 42, old)
	if err := r.st.PauseSchedule(id, "by hand"); err != nil {
		t.Fatal(err)
	}
	r.boot()
	if err := r.st.EnableScheduleFrom(id, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.boot()
	if len(r.sent) != 0 || len(r.outcomes(t, id)) != 0 {
		t.Fatalf("resume fired or recorded something: %q %v", r.sent, r.outcomes(t, id))
	}
}

// A fire cut off by a crash and reclaimed at night waits for the morning.
func TestReclaimedFireIsHeldOvernight(t *testing.T) {
	r := newReplayRig(t)
	hour := time.Now().UTC().Hour()
	r.s.SetQuietHours(hour, (hour+2)%24)
	due := time.Now().UTC().Add(-3 * time.Hour)
	q := r.s.queue
	sc := ScheduleEntry{ID: 5, ChatID: 42, Type: "once", Mode: "notify", Message: "m",
		NextRunAt: due, ExpiresAt: due.Add(missedWindow)}
	if _, err := q.EnqueueFire(sc, due, sc.ExpiresAt, fireMaxAttempts); err != nil {
		t.Fatal(err)
	}
	if got, err := q.LeaseNext("boot-dead", time.Hour); err != nil || got == nil {
		t.Fatalf("lease = %v, %v", got, err)
	}
	if _, err := q.ReclaimFires("boot-test"); err != nil {
		t.Fatal(err)
	}
	for r.s.leaseAndRunOne(context.Background()) {
	}
	if len(r.sent) != 0 {
		t.Fatalf("posted during quiet hours: %q", r.sent)
	}
	if n, err := q.CountActiveFires(5); err != nil || n != 1 {
		t.Fatalf("held fires = %d, %v; want 1", n, err)
	}
}

// A job set inside quiet hours that is only a little late still goes out.
func TestSlightlyLateNightJobRunsAtOnce(t *testing.T) {
	r := newReplayRig(t)
	r.s.SetQuietHours(22, 7)
	due := time.Date(2027, 1, 5, 23, 0, 0, 0, time.UTC)
	for typ, expr := range map[string]string{"once": "", "cron": "0 23 * * *"} {
		sc := ScheduleEntry{ID: 1, ChatID: 42, Type: typ, Schedule: expr, Timezone: "UTC", Mode: "notify", NextRunAt: due}
		if got, run := r.s.planFire(sc, due.Add(10*time.Minute)); !run || !got.NotBefore.IsZero() {
			t.Errorf("%s: run=%v notBefore=%v, want at once", typ, run, got.NotBefore)
		}
	}
}

// A twice-daily job is judged by its latest missed time, not its oldest.
func TestFrequentCronRunsTheLatestMissed(t *testing.T) {
	r := newReplayRig(t)
	sc := ScheduleEntry{ID: 1, ChatID: 42, Type: "cron", Schedule: "0 9,21 * * *", Timezone: "UTC", Mode: "notify",
		NextRunAt: time.Date(2027, 1, 4, 21, 0, 0, 0, time.UTC)}
	want := time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC)
	if got, run := r.s.planFire(sc, want.Add(10*time.Minute)); !run || !got.NextRunAt.Equal(want) {
		t.Fatalf("planFire = %v run=%v, want %v", got.NextRunAt, run, want)
	}
}
