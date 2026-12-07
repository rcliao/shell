package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeCLI is an io.Pipe pair standing in for the claude subprocess: the test
// writes stdout lines the CLI would emit and reads what the bridge wrote to
// stdin.
type fakeCLI struct {
	stdoutW *io.PipeWriter // test writes CLI stdout here
	stdinR  *io.PipeReader // test reads what the proc wrote to stdin
	proc    *persistentProc
	got     chan SendResult // unsolicited results
}

func newFakeCLI(t *testing.T) *fakeCLI {
	t.Helper()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	f := &fakeCLI{stdoutW: stdoutW, stdinR: stdinR, got: make(chan SendResult, 4)}
	f.proc = newPersistentProc(stdinW, stdoutR, SessionKey{ChatID: 42}, "m", func(_ SessionKey, r SendResult) { f.got <- r })
	// Drain stdin so writes never block.
	go io.Copy(io.Discard, stdinR)
	t.Cleanup(func() { stdoutW.Close() })
	return f
}

// emit writes one CLI stdout line.
func (f *fakeCLI) emit(line string) {
	if _, err := io.WriteString(f.stdoutW, line+"\n"); err != nil {
		panic(err)
	}
}

// turn writes a complete assistant turn: one text block and a result.
func (f *fakeCLI) turn(text string) {
	f.emit(fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, text))
	f.emit(fmt.Sprintf(`{"type":"result","subtype":"success","result":%q,"num_turns":1,"usage":{"input_tokens":1,"output_tokens":1}}`, text))
}

func (f *fakeCLI) send(ctx context.Context) (SendResult, error) {
	return f.proc.sendMessage(ctx, AgentRequest{ChatID: 42, Text: "hi"}, nil)
}

func waitResult(t *testing.T, ch chan SendResult) SendResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for result")
	}
	return SendResult{}
}

// The init handshake must not count as a turn, and a normal exchange works.
func TestPersistentInitThenTurn(t *testing.T) {
	f := newFakeCLI(t)
	f.emit(`{"type":"system","subtype":"init","session_id":"s1"}`)
	f.emit(`{"type":"control_response","response":{"subtype":"success","request_id":"init_1"}}`)
	done := make(chan SendResult, 1)
	go func() { r, _ := f.send(context.Background()); done <- r }()
	time.Sleep(50 * time.Millisecond) // let the send get past waitIdle and write
	f.turn("hello")
	r := waitResult(t, done)
	if r.Text != "hello" || r.SessionID != "s1" {
		t.Fatalf("got %+v", r)
	}
}

// The incident shape: a whole turn arrives between messages. It must go to
// the unsolicited handler, and the next send must get ITS OWN answer.
func TestPersistentStragglerBufferedBeforeSend(t *testing.T) {
	f := newFakeCLI(t)
	f.turn("late research result")
	late := waitResult(t, f.got)
	if late.Text != "late research result" {
		t.Fatalf("unsolicited = %+v", late)
	}
	done := make(chan SendResult, 1)
	go func() { r, _ := f.send(context.Background()); done <- r }()
	time.Sleep(50 * time.Millisecond)
	f.turn("answer to the new message")
	if r := waitResult(t, done); r.Text != "answer to the new message" {
		t.Fatalf("send got %q — off by one", r.Text)
	}
}

// A CLI-initiated turn is mid-stream when the send begins: the send must
// wait for it (handler gets it) and then receive the turn that follows.
func TestPersistentStragglerMidParseAtSend(t *testing.T) {
	f := newFakeCLI(t)
	f.emit(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"partial"}]}}`)
	time.Sleep(30 * time.Millisecond) // pump has opened the turn
	done := make(chan SendResult, 1)
	go func() { r, _ := f.send(context.Background()); done <- r }()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("send returned while a CLI-initiated turn was open")
	default:
	}
	f.emit(`{"type":"result","subtype":"success","result":"partial","num_turns":1}`)
	if late := waitResult(t, f.got); !strings.Contains(late.Text, "partial") {
		t.Fatalf("unsolicited = %+v", late)
	}
	time.Sleep(30 * time.Millisecond)
	f.turn("ours")
	if r := waitResult(t, done); r.Text != "ours" {
		t.Fatalf("send got %q", r.Text)
	}
}

// EOF while a send is waiting must return (empty result), not hang.
func TestPersistentEOFWhileWaiting(t *testing.T) {
	f := newFakeCLI(t)
	done := make(chan SendResult, 1)
	go func() { r, _ := f.send(context.Background()); done <- r }()
	time.Sleep(50 * time.Millisecond)
	f.stdoutW.Close()
	r := waitResult(t, done)
	if r.Text != "" || r.Usage != nil {
		t.Fatalf("expected empty result on EOF, got %+v", r)
	}
}

// Caller gives up mid-turn: the send returns ErrTurnAbandoned, the pump stays
// alive, and the late result reaches the unsolicited handler.
func TestPersistentAbandonedTurnBecomesFollowUp(t *testing.T) {
	f := newFakeCLI(t)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { _, err := f.send(ctx); errCh <- err }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrTurnAbandoned) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send did not return on ctx cancel")
	}
	f.turn("finished after the caller left")
	if late := waitResult(t, f.got); late.Text != "finished after the caller left" {
		t.Fatalf("late result = %+v", late)
	}
	select {
	case <-f.proc.pumpDone:
		t.Fatal("pump exited")
	default:
	}
}

// A CLI-initiated turn that never ends must not stall a send forever: after
// claimWait the send fails with ErrStalledBehindCLITurn (the manager then
// kills the process and falls back to a one-shot resume).
func TestPersistentStallBehindCLITurnIsBounded(t *testing.T) {
	f := newFakeCLI(t)
	f.proc.claimWait = 100 * time.Millisecond
	f.emit(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"still going"}]}}`)
	time.Sleep(30 * time.Millisecond)
	_, err := f.send(context.Background())
	if !errors.Is(err, ErrStalledBehindCLITurn) {
		t.Fatalf("err = %v", err)
	}
}

// A send that spawned its own process loses the turn with it when the caller
// leaves (the process lives under the caller's context): sendPersistent
// reports ErrTurnKilled, not "will arrive as follow-up", and drops the dying
// process so the next send spawns fresh. A send onto a process someone else
// spawned keeps the follow-up path (ErrTurnAbandoned, process kept).
func TestSendPersistentKilledOnlyWhenSpawnedByCaller(t *testing.T) {
	// spawned=false: an existing process in the map.
	m := &Manager{persistent: map[SessionKey]*persistentProc{}}
	f := newFakeCLI(t)
	f.proc.idleTimer = time.AfterFunc(time.Hour, func() {})
	f.proc.cmd = &exec.Cmd{} // ProcessState nil: reads as running
	m.persistent[SessionKey{ChatID: 42}] = f.proc

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := m.sendPersistent(ctx, AgentRequest{ChatID: 42, Text: "hi", Model: "m"}, nil)
		errCh <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	err := <-errCh
	if !errors.Is(err, ErrTurnAbandoned) || errors.Is(err, ErrTurnKilled) {
		t.Fatalf("existing process: err = %v, want ErrTurnAbandoned", err)
	}
	if m.persistent[SessionKey{ChatID: 42}] != f.proc {
		t.Fatal("existing process must stay in the map: its turn is still running")
	}
}

// spawned=true: the send starts the process itself. A fake CLI that reads
// stdin and never answers stands in for a turn in flight.
func TestSendPersistentSpawnedProcessDiesWithCaller(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n# Keeps stdout open (the reader must not see EOF) and never answers.\nwhile read -r line; do :; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{Binary: bin})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := m.sendPersistent(ctx, AgentRequest{ChatID: 43, Text: "diary"}, nil)
		errCh <- err
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, ErrTurnKilled) {
			t.Fatalf("err = %v, want ErrTurnKilled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("send did not return on ctx cancel")
	}
	m.mu.Lock()
	_, still := m.persistent[SessionKey{ChatID: 43}]
	m.mu.Unlock()
	if still {
		t.Fatal("dying process left in the map: the next send would write into it")
	}
}

// A reply the CLI flushes on SIGTERM still reaches the chat as a follow-up,
// so the send must not report the turn as killed (the scheduler would re-run
// it and post twice).
func TestSendPersistentSpawnedProcessFlushOnTermIsNotKilled(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fake-claude")
	script := `#!/bin/sh
trap 'echo "{\"type\":\"assistant\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"done\"}]}}"; echo "{\"type\":\"result\",\"subtype\":\"success\",\"result\":\"done\",\"num_turns\":1,\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}"; exit 0' TERM
while :; do sleep 0.05; done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	m := NewManager(ManagerConfig{Binary: bin})
	followUps := make(chan SendResult, 2)
	m.SetUnsolicitedHandler(func(_ SessionKey, r SendResult) { followUps <- r })
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := m.sendPersistent(ctx, AgentRequest{ChatID: 44, Text: "diary"}, nil)
		errCh <- err
	}()
	time.Sleep(300 * time.Millisecond)
	cancel()
	var err error
	select {
	case err = <-errCh:
	case <-time.After(15 * time.Second):
		t.Fatal("send did not return")
	}
	if errors.Is(err, ErrTurnKilled) || !errors.Is(err, ErrTurnAbandoned) {
		t.Fatalf("err = %v, want ErrTurnAbandoned (the reply was delivered)", err)
	}
	if r := waitResult(t, followUps); r.Text != "done" {
		t.Fatalf("follow-up = %+v", r)
	}
}

// A photo Read echoes the image back as one stdout line over 1 MiB. That used to
// trip the stdout scanner's token cap, which ended the stream: the turn read as
// a dead process, came back empty, and was retried on a second process whose own
// reader hit the same cap (10/8: four phone photos, reply never sent).
func TestPersistentSurvivesStdoutLineOverOldCap(t *testing.T) {
	f := newFakeCLI(t)
	big := strings.Repeat("A", 3<<20)
	go func() {
		f.emit(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{}}]}}`)
		f.emit(fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","data":%q}}]}]}}`, big))
		f.turn("it is Lucy")
	}()
	res, err := f.send(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "it is Lucy" {
		t.Fatalf("reply lost after oversize tool_result line: %+v", res)
	}
}

func TestLineScannerLongLinesAndUnterminatedTail(t *testing.T) {
	long := strings.Repeat("x", 2<<20)
	sc := newLineScanner(strings.NewReader("a\n" + long + "\r\n\nb"))
	var got []int
	for sc.Scan() {
		got = append(got, len(sc.Bytes()))
	}
	want := []int{1, len(long), 0, 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("lines = %v, want %v", got, want)
	}
}

// A stop requested mid-turn: the CLI ends the turn with an error-shaped
// result. That result must come back marked as cancelled, not as a failure,
// and must never be taken for a broken resume and run again.
func TestPersistentInterruptedTurnComesBackCancelled(t *testing.T) {
	f := newFakeCLI(t)
	f.emit(`{"type":"system","subtype":"init","session_id":"s1"}`)
	started := make(chan struct{}, 1)
	done := make(chan SendResult, 1)
	go func() {
		r, _ := f.proc.sendMessage(context.Background(), AgentRequest{ChatID: 42, Text: "hi"}, func(ev StreamEvent) {
			if _, ok := ev.(TurnStarted); ok {
				started <- struct{}{}
			}
		})
		done <- r
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("TurnStarted was never emitted")
	}
	if err := f.proc.interrupt(); err != nil {
		t.Fatal(err)
	}
	// The order the real CLI uses (checked 2026-12-06): its own "interrupted"
	// user line first, then the result. The user line must not leave a turn
	// open behind the result, or the next send would wait forever.
	f.emit(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`)
	f.emit(`{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":2}`)
	r := waitResult(t, done)
	if r.StopReason != StopCancelled {
		t.Fatalf("stop reason = %q, want cancelled", r.StopReason)
	}
	if looksLikeFailedResume(r) {
		t.Fatal("a stopped turn would be run again as a failed resume")
	}

	// The same shape without a stop is still a failed resume, and the next
	// turn on the process does not inherit the stop.
	if !looksLikeFailedResume(SendResult{StopReason: StopError}) {
		t.Fatal("an empty result nobody asked to stop must still be retried")
	}
	go func() { r, _ := f.send(context.Background()); done <- r }()
	time.Sleep(50 * time.Millisecond)
	f.turn("hello")
	if r := waitResult(t, done); r.StopReason == StopCancelled || r.Text != "hello" {
		t.Fatalf("next turn: %+v", r)
	}
}
