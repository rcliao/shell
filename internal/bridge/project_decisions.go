package bridge

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// decisionEntry starts a dated entry in a 決定 section: a YYYY-MM-DD at the
// head of a line, bare or after a top-level bullet or bold mark.
var decisionEntry = regexp.MustCompile(`^(?:(?:[-*•]|▫️)\s*)?(?:\*\*)?(\d{4}-\d{2}-\d{2})`)

// CutDecisions fits a 決定 section into max runes without losing the newest
// decisions, whatever order the doc keeps them in. Undated text above the
// first entry is always kept; the rest is filled with whole dated entries,
// newest first. It returns the quote, how many entries were left out, and
// whether anything was cut. A section that fits is returned unchanged.
func CutDecisions(body string, max int) (quote string, dropped int, cut bool) {
	if utf8.RuneCountInString(body) <= max {
		return body, 0, false
	}
	type entry struct{ date, text string }
	var lead []string
	var entries []entry
	for _, line := range strings.Split(body, "\n") {
		if m := decisionEntry.FindStringSubmatch(line); m != nil {
			entries = append(entries, entry{m[1], line})
		} else if len(entries) == 0 {
			lead = append(lead, line)
		} else {
			entries[len(entries)-1].text += "\n" + line
		}
	}
	if len(entries) == 0 {
		return truncateRunesTo(body, max), 0, true
	}
	// An oldest-first doc is turned over first, so that entries of the same
	// day also come out latest first.
	if entries[0].date < entries[len(entries)-1].date {
		slices.Reverse(entries)
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return strings.Compare(b.date, a.date) })

	quote = strings.TrimSpace(strings.Join(lead, "\n"))
	if utf8.RuneCountInString(quote) >= max {
		return truncateRunesTo(quote, max), len(entries), true
	}
	shown := 0
	for _, e := range entries {
		next := strings.TrimRight(e.text, " \t\n")
		if quote != "" {
			next = quote + "\n" + next
		}
		if utf8.RuneCountInString(next) > max {
			if shown == 0 { // a newest entry longer than the room is cut, not lost
				quote = truncateRunesTo(next, max)
				shown = 1
			}
			break
		}
		quote = next
		shown++
	}
	return quote, len(entries) - shown, true
}
