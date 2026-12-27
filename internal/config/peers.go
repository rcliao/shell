package config

import (
	"fmt"
	"strings"
)

// ResolveAgent turns what an agent wrote as a task's recipient into a bot
// username: "" and "self" mean self, otherwise a bot username, name or alias
// in any case, with or without a leading "@". Task events are matched on the
// bot username, so a recipient stored under any other name is never woken; an
// unknown or ambiguous name is therefore an error that lists the valid ones.
func ResolveAgent(to, self string, agents []PeerAgent) (string, error) {
	to = strings.TrimSpace(to)
	if to == "" || strings.EqualFold(to, "self") || strings.EqualFold(to, "@"+self) || strings.EqualFold(to, self) {
		return self, nil
	}
	want := strings.TrimPrefix(to, "@")
	valid := []string{"self"}
	named := map[string]bool{}
	for _, a := range agents {
		if a.BotUsername == "" {
			continue
		}
		if strings.EqualFold(want, a.BotUsername) {
			return a.BotUsername, nil
		}
		if !strings.EqualFold(a.BotUsername, self) {
			valid = append(valid, a.BotUsername)
		}
		for _, n := range append([]string{a.Name}, a.Aliases...) {
			if n = strings.TrimSpace(n); n != "" && strings.EqualFold(want, n) {
				named[a.BotUsername] = true
			}
		}
	}
	if len(named) == 1 {
		for bot := range named {
			return bot, nil
		}
	}
	problem := "unknown agent"
	if len(named) > 1 {
		problem = "ambiguous agent name"
	}
	return "", fmt.Errorf("%s %q, use one of: %s", problem, to, strings.Join(valid, ", "))
}
