package scheduler

import (
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Missed fires: what still runs after the daemon (or the machine) was down.
//
// Each occurrence of a cron or one-shot has a deadline set by how often it
// comes round:
//
//	one-shot, or a cron rarer than daily   24h after it was due
//	daily cron                             end of the same local day
//	more frequent cron                     1h after it was due
//
// No deadline is shorter than 1h. Only the LATEST missed occurrence of a
// schedule is considered. Past the deadline the fire is dropped: recorded as
// dropped_missed, last_run_at left alone, and the owner told once. Heartbeats
// are not handled here; a missed beat is worth nothing.
const (
	missedWindow = 24 * time.Hour
	minFireTTL   = time.Hour
	// lateAfter separates a replay from an ordinary tick. Jitter is already in
	// next_run_at and the tick is one minute, so this is generous.
	lateAfter = 5 * time.Minute
	// gapSamples is how many occurrences are compared to find a cron's period.
	gapSamples = 14
)

type cadence int

const (
	cadenceFrequent cadence = iota // more than once a day
	cadenceDaily
	cadenceRare // one-shot, or less than daily
)

// cronCadence classifies by the SMALLEST gap between coming occurrences: the
// next gap alone would make a weekday job look like a 3-day one on a Friday.
func cronCadence(c *CronExpr, from time.Time) cadence {
	var smallest time.Duration
	prev := c.Next(from)
	for i := 0; i < gapSamples && !prev.IsZero(); i++ {
		next := c.Next(prev)
		if next.IsZero() {
			break
		}
		if gap := next.Sub(prev); smallest == 0 || gap < smallest {
			smallest = gap
		}
		prev = next
	}
	switch {
	case smallest == 0 || smallest > 25*time.Hour:
		return cadenceRare
	case smallest >= 23*time.Hour: // DST makes a daily gap 23h or 25h
		return cadenceDaily
	default:
		return cadenceFrequent
	}
}

// planFire decides what to do with a due cron or one-shot. It returns the entry
// to enqueue, with NextRunAt set to the occurrence being run and ExpiresAt,
// NotBefore and Late filled in. run=false means the occurrence is too old.
func (s *Scheduler) planFire(sc ScheduleEntry, now time.Time) (planned ScheduleEntry, run bool) {
	loc := s.loadLocation(sc.Timezone)
	kind := cadenceRare
	if sc.Type != "once" {
		cron, err := ParseCron(sc.Schedule)
		if err != nil {
			return sc, true // advance() pauses it with the reason
		}
		occ := sc.NextRunAt.In(loc)
		kind = cronCadence(cron, occ)
		for next := cron.Next(occ); !next.IsZero() && !next.After(now); next = cron.Next(occ) {
			occ = next
			sc.NextRunAt = next.UTC()
		}
	}

	occ := sc.NextRunAt
	deadline := occ.Add(minFireTTL)
	switch kind {
	case cadenceRare:
		deadline = occ.Add(missedWindow)
	case cadenceDaily:
		local := occ.In(loc)
		endOfDay := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
		if endOfDay.After(deadline) {
			deadline = endOfDay
		}
	}

	// A replay that would post to a person waits out quiet hours. Silent jobs
	// (chat 0) and events run at once, and so does anything under an hour late:
	// a job set for 23:00 on purpose still goes out at 23:06.
	if kind != cadenceFrequent && now.Sub(occ) > lateAfter {
		sc.Late = true
		local := now.In(s.loadLocation(s.defaultTZ))
		if now.Sub(occ) > minFireTTL && sc.ChatID != 0 && sc.Mode != ModeEvent && s.isQuietAt(local) {
			sc.NotBefore = s.nextWakeTime(local).UTC()
			// A daily job does not spill into the next day; the others get
			// time to run after the wait.
			if kind == cadenceRare && deadline.Before(sc.NotBefore.Add(minFireTTL)) {
				deadline = sc.NotBefore.Add(minFireTTL)
			}
		}
	}
	sc.ExpiresAt = deadline.UTC()
	return sc, now.Before(deadline) && sc.NotBefore.Before(deadline)
}

// dropMissed records an occurrence that will not run.
func (s *Scheduler) dropMissed(sc ScheduleEntry) {
	slog.Warn("scheduler: missed fire dropped", "id", sc.ID, "label", sc.Label, "due", sc.NextRunAt)
	s.recordComplete(sc, OutcomeDroppedMissed, "missed while the scheduler was not running")
	name := sc.Label
	if name == "" {
		name = sc.Message
	}
	name = strings.Join(strings.Fields(name), " ")
	if r := []rune(name); len(r) > 40 {
		name = string(r[:40]) + "…"
	}
	line := fmt.Sprintf("#%d %s (due %s)", sc.ID, name, s.dueTime(sc))
	s.droppedMu.Lock()
	defer s.droppedMu.Unlock()
	s.dropped = append(s.dropped, line)
}

func (s *Scheduler) dueTime(sc ScheduleEntry) string {
	return sc.NextRunAt.In(s.loadLocation(sc.Timezone)).Format("Mon Jan 2 15:04 MST")
}

// reportDropped sends the owner one line for everything dropped so far, which
// after a restart is the whole outage (all of it is due on the first tick). It
// waits for quiet hours to end. Held in memory: job_runs is the durable record.
func (s *Scheduler) reportDropped() {
	s.droppedMu.Lock()
	defer s.droppedMu.Unlock()
	if len(s.dropped) == 0 || s.isQuietHours() {
		return
	}
	if s.ownerChatID != 0 && s.onNotify != nil {
		s.onNotify(s.ownerChatID, "Missed while I was down, not run: "+strings.Join(s.dropped, "; "))
	}
	s.dropped = nil
}

// markLate tells a late job's reader when it was meant to run.
func (s *Scheduler) markLate(sc ScheduleEntry, msg string) string {
	if !sc.Late {
		return msg
	}
	switch sc.Mode {
	case "prompt":
		return "[This scheduled job was due " + s.dueTime(sc) + " and is running late after an outage.]\n\n" + msg
	case ModeEvent:
		return msg
	default:
		return msg + "\n\n(Was due " + s.dueTime(sc) + ", sent late after an outage.)"
	}
}

// holdForMorning keeps a reclaimed fire from posting during quiet hours: it is
// queued again for the morning, or dropped if its deadline ends before then.
// held=false means run it now.
func (s *Scheduler) holdForMorning(sc ScheduleEntry, now time.Time) (held bool, err error) {
	local := now.In(s.loadLocation(s.defaultTZ))
	if sc.ChatID == 0 || sc.Mode == ModeEvent || !s.isQuietAt(local) {
		return false, nil
	}
	sc.NotBefore = s.nextWakeTime(local).UTC()
	if !sc.NotBefore.Before(sc.ExpiresAt) {
		s.dropMissed(sc)
		return true, nil
	}
	// A new idempotency key: the original occurrence already has its row.
	_, err = s.queue.EnqueueFire(sc, sc.NextRunAt.Add(time.Nanosecond), sc.ExpiresAt, 1)
	return true, err
}
