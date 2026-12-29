package scheduler

import (
	"context"
	"testing"
	"time"
)

// A fire that needs every retry runs far longer than one job timeout. A lease
// sized for one attempt lapsed under it, the sweep handed the task back, and a
// second worker ran the same job beside the first.
func TestLeaseOutlivesRetryLadder(t *testing.T) {
	q, st := queueAdapter(t)
	s := New(nil, nil, nil, "UTC")
	s.SetQueue(q, "boot-A")

	var left time.Duration
	s.RegisterHandler(TaskKindScheduleFire, func(_ context.Context, lt LeasedTask) (string, error) {
		task, err := st.GetTask(lt.ID)
		if err != nil || task == nil || task.LeasedUntil == nil {
			t.Fatalf("no lease to inspect: %v %v", task, err)
		}
		left = time.Until(*task.LeasedUntil)
		return "", nil
	})

	entry := fireEntry(7, 42)
	if _, err := q.EnqueueFire(entry, entry.NextRunAt, time.Now().UTC().Add(time.Hour), fireMaxAttempts); err != nil {
		t.Fatal(err)
	}
	if !s.leaseAndRunOne(context.Background()) {
		t.Fatal("nothing leased")
	}

	ladder := time.Duration(s.retry.MaxAttempts) * s.jobTimeout
	for attempt := 2; attempt <= s.retry.MaxAttempts; attempt++ {
		ladder += s.retry.Backoff(attempt)
	}
	if left <= ladder {
		t.Fatalf("lease has %v left, the retry ladder can take %v", left, ladder)
	}
}
