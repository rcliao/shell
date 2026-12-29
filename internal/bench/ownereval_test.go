package bench

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/store"
)

// Detector patterns must catch owner-correction phrasing SHAPES and stay
// quiet on ordinary chat. Fixtures are SYNTHETIC — no real conversation
// content may appear in this file (repo redaction rule; see Makefile
// verify-no-pii).
func TestOwnerEvalDetectors(t *testing.T) {
	factual := []string{
		"我明明是問窗戶要不要關，你怎麼在講別的",
		"這附近哪有那間餐廳",
		"我說的是這個不是那個",
		"你今天的回答都有點文不對題",
		"你的訊息又太長",
		"你有看仔細嗎",
		"你記錯了吧",
		"no, I meant the other one",
	}
	for _, s := range factual {
		if !factualCorrectionRe.MatchString(s) {
			t.Fatalf("factual detector missed: %q", s)
		}
	}

	delivery := []string{
		"你回答被截掉了",
		"我怎麼沒看到你的回覆",
		"提醒怎麼會重複兩次一樣的訊息？",
		"你的回答怎麼不見了？",
		"常卡 Analyzing 沒回覆",
	}
	for _, s := range delivery {
		if !deliveryComplaintRe.MatchString(s) {
			t.Fatalf("delivery detector missed: %q", s)
		}
	}

	nudges := []string{"pika?", "babies?", "Umbreon?"}
	for _, s := range nudges {
		if !nudgeRe.MatchString(s) {
			t.Fatalf("nudge detector missed: %q", s)
		}
	}

	leaks := []string{
		"This message is directed at the other agent, not me — I'll stay quiet",
		"API Error: 500 internal server error",
		"You've hit your session limit · resets 4:30pm",
		"There's an issue with the selected model",
	}
	for _, s := range leaks {
		if !internalLeakRe.MatchString(s) {
			t.Fatalf("leak detector missed: %q", s)
		}
	}

	// Negative controls: ordinary chat must not trip detectors.
	clean := []string{
		"早餐memo - 鬆餅 + 藍莓 + 一顆水煮蛋",
		"這雙拖鞋耐穿嗎",
		"好的謝謝你們💛",
		"今天天氣不錯，適合澆花",
	}
	for _, s := range clean {
		if factualCorrectionRe.MatchString(s) || deliveryComplaintRe.MatchString(s) ||
			internalLeakRe.MatchString(s) || photoExpiredRe.MatchString(s) {
			t.Fatalf("false positive on clean text: %q", s)
		}
	}

	expired := []string{
		"暫存檔案也已經過期了，讀不到了",
		"圖片載入失敗了，可以再傳一次嗎",
	}
	for _, s := range expired {
		if !photoExpiredRe.MatchString(s) {
			t.Fatalf("photo-expired detector missed: %q", s)
		}
	}
}

// The write_confabulation row names the replies that claimed a save.
func TestOwnerEvalListsFlaggedMessages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shell.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	msg := func(id, session int, role, at string) {
		t.Helper()
		exec(`INSERT INTO messages (id, session_id, role, content, created_at) VALUES (?, ?, ?, 'x', ?)`, id, session, role, "2026-01-02 "+at)
	}
	check := func(session int, class, at string) {
		t.Helper()
		exec(`INSERT INTO write_verifications (chat_id, session_id, classification, claimed, created_at) VALUES (1, ?, ?, 1, ?)`, session, class, at)
	}
	for _, s := range []int{1, 2} {
		exec(`INSERT INTO sessions (id, chat_id, claude_session_id, message_thread_id) VALUES (?, ?, ?, 0)`, s, s, s)
	}
	msg(1, 1, "user", "10:00:00")
	msg(2, 1, "assistant", "10:00:10") // claimed, not saved
	msg(3, 2, "assistant", "10:00:11") // another chat
	msg(4, 1, "user", "10:00:12")
	msg(5, 1, "assistant", "10:05:00") // saved
	msg(6, 2, "assistant", "11:00:00") // claimed, not saved
	check(1, "verbal_save", "2026-01-02 10:00:12")
	check(1, "verified_write", "2026-01-02 10:05:00")
	check(2, "verbal_save", "2026-01-02 11:00:00")
	check(2, "verbal_save", "2025-12-01 09:00:00") // before the window

	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	rep, err := OwnerEval(path, "test", day, day.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range rep.Dimensions {
		want := []int64(nil)
		if d.Name == "write_confabulation" {
			want = []int64{6, 2}
			if d.Count != 2 || d.Total != 3 {
				t.Errorf("write_confabulation = %d/%d, want 2/3", d.Count, d.Total)
			}
		}
		if !reflect.DeepEqual(d.Messages, want) {
			t.Errorf("%s messages = %v, want %v", d.Name, d.Messages, want)
		}
	}
	if out := FormatOwnerEval(rep); !strings.Contains(out, "\n    messages.id: 6, 2\n") {
		t.Errorf("scorecard does not list the messages:\n%s", out)
	}
}
