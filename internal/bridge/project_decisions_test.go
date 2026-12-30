package bridge

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func decisionEntries(n int) []string {
	var out []string
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("- 2026-11-%02d entry%02d %s", i, i, strings.Repeat("字", 40)))
	}
	return out
}

func TestCutDecisionsKeepsNewestInEitherOrder(t *testing.T) {
	old := decisionEntries(20)
	var newest []string
	for i := len(old) - 1; i >= 0; i-- {
		newest = append(newest, old[i])
	}
	lead := "what holds now\n\n"
	a, da, cutA := CutDecisions(lead+strings.Join(old, "\n"), 300)
	b, db, cutB := CutDecisions(lead+strings.Join(newest, "\n"), 300)
	if a != b || da != db || !cutA || !cutB {
		t.Fatalf("order changed the quote:\n%s\n---\n%s", a, b)
	}
	if !strings.HasPrefix(a, "what holds now") || !strings.Contains(a, "entry20") || strings.Contains(a, "entry01") {
		t.Errorf("want lead and newest, not oldest:\n%s", a)
	}
	if strings.Index(a, "entry20") > strings.Index(a, "entry19") {
		t.Errorf("newest must come first:\n%s", a)
	}
	if shown := strings.Count(a, "entry"); da != 20-shown {
		t.Errorf("dropped = %d with %d shown", da, shown)
	}
	if utf8.RuneCountInString(a) > 300 {
		t.Errorf("over cap: %d", utf8.RuneCountInString(a))
	}
}

func TestCutDecisionsSameDayLaterEntryIsNewer(t *testing.T) {
	doc := "- 2026-11-01 first " + strings.Repeat("x", 80) + "\n- 2026-11-02 morning " + strings.Repeat("x", 80) + "\n- 2026-11-02 evening " + strings.Repeat("x", 80)
	got, _, _ := CutDecisions(doc, 120)
	if !strings.Contains(got, "evening") || strings.Contains(got, "morning") {
		t.Errorf("got:\n%s", got)
	}
}

func TestCutDecisionsShortAndOversized(t *testing.T) {
	short := "- 2026-11-01 a\n- 2026-11-02 b"
	if got, d, cut := CutDecisions(short, 300); got != short || d != 0 || cut {
		t.Errorf("short section changed: %q %d %v", got, d, cut)
	}
	long := "▫️ 2026-11-01: " + strings.Repeat("y", 500)
	got, d, cut := CutDecisions(long, 100)
	if !cut || d != 0 || !strings.HasPrefix(got, "▫️ 2026-11-01") || utf8.RuneCountInString(got) > 101 {
		t.Errorf("one long entry: %q %d %v", got, d, cut)
	}
	undated := strings.Repeat("z", 500)
	if got, _, cut := CutDecisions(undated, 100); !cut || got != strings.Repeat("z", 100)+"…" {
		t.Errorf("undated section: %q", got)
	}
}
