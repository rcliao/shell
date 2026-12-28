package transcript

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// The task board (docs/DESIGN-TASK-BOARD.md): a task with an empty to_agent is
// open to any agent. Claiming it makes the claimer its recipient and marks it
// working; releasing it empties to_agent again. from_agent never changes, so
// the poster gets the result whoever does the work.

// TakenError says which agent holds a task.
type TakenError struct{ Holder string }

func (e *TakenError) Error() string { return "taken by " + e.Holder }

// PostTask puts a task on the board. It publishes no event: open tasks are
// pulled from the agenda and the board, so no agent is woken for them.
func (s *TaskStore) PostTask(t Task) (string, error) {
	t.ToAgent = ""
	t, err := s.insertTask(t)
	return t.ID, err
}

// ClaimTask gives an open task to agent. One UPDATE decides it, so of two
// agents claiming at once exactly one wins; the other gets a *TakenError.
// Claiming a task already held is not an error.
func (s *TaskStore) ClaimTask(taskID, agent string) error {
	if agent == "" {
		return errors.New("an agent name is needed to claim a task")
	}
	res, err := s.db.Exec(`
		UPDATE tasks SET status = ?,
			to_agent = CASE WHEN to_agent = '' THEN ? ELSE to_agent END,
			updated_at = CASE WHEN status = ? AND to_agent != '' THEN updated_at ELSE ? END
		WHERE id = ? AND status IN (?, ?) AND (to_agent = '' OR LOWER(to_agent) = LOWER(?))`,
		TaskWorking, agent, TaskWorking, taskTime(time.Now()), taskID, TaskPending, TaskWorking, agent)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return s.whyNot(taskID)
}

// ReleaseTask puts a task its holder won't finish back on the board. The
// reason is added to the context, where the next agent reads it.
func (s *TaskStore) ReleaseTask(taskID, agent, reason string) error {
	reason = strings.TrimSpace(reason)
	if agent == "" || reason == "" {
		return errors.New("an agent name and a reason are needed to release a task")
	}
	note := fmt.Sprintf("Released by %s: %s", agent, reason)
	res, err := s.db.Exec(`
		UPDATE tasks SET to_agent = '', status = ?, updated_at = ?,
			context = CASE WHEN context = '' THEN ? ELSE context || char(10) || ? END
		WHERE id = ? AND status IN (?, ?) AND LOWER(to_agent) = LOWER(?)`,
		TaskPending, taskTime(time.Now()), note, note, taskID, TaskPending, TaskWorking, agent)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return s.whyNot(taskID)
}

// whyNot explains why a claim or release changed nothing.
func (s *TaskStore) whyNot(taskID string) error {
	t, err := s.GetTask(taskID)
	switch {
	case err != nil:
		return err
	case t == nil:
		return fmt.Errorf("task %s not found", taskID)
	case t.Status != TaskPending && t.Status != TaskWorking:
		return fmt.Errorf("task %s is already %s", taskID, t.Status)
	case t.ToAgent == "":
		return fmt.Errorf("task %s is open, nobody holds it", taskID)
	}
	return &TakenError{Holder: t.ToAgent}
}

// Board returns the open tasks and the ones an agent has, oldest first. A held
// task is working once claimed, and pending while it waits for its recipient;
// its UpdatedAt is when it was claimed or sent.
func (s *TaskStore) Board() (open, held []Task, err error) {
	rows, err := s.db.Query(`
		SELECT id, chat_id, goal_id, from_agent, to_agent, description, context,
		       status, result, telegram_msg_id, ttl_minutes, created_at, updated_at, completed_at
		FROM tasks
		WHERE status IN (?, ?)
		ORDER BY rowid ASC`, TaskWorking, TaskPending)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	tasks, err := scanTasks(rows)
	if err != nil {
		return nil, nil, err
	}
	for _, t := range tasks {
		if t.ToAgent == "" {
			open = append(open, t)
		} else {
			held = append(held, t)
		}
	}
	return open, held, rows.Err()
}

// route renders who gave a task to whom.
func (t Task) route() string {
	switch t.ToAgent {
	case "":
		return t.FromAgent + " → board"
	case t.FromAgent:
		return t.FromAgent + " (self)"
	}
	return t.FromAgent + " → " + t.ToAgent
}
