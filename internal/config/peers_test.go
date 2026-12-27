package config

import (
	"strings"
	"testing"
)

func TestResolveAgent(t *testing.T) {
	agents := []PeerAgent{
		{Name: "alpha", Aliases: []string{"al", "shared"}, BotUsername: "Alpha_bot"},
		{Name: "beta", Aliases: []string{"bee", "阿貝", "shared", ""}, BotUsername: "beta_bot"},
		{BotUsername: "gamma_bot"}, // listed as a peer, config not readable
	}
	for in, want := range map[string]string{
		"":           "Alpha_bot",
		"self":       "Alpha_bot",
		"Self":       "Alpha_bot",
		"al":         "Alpha_bot",
		"ALPHA_BOT":  "Alpha_bot",
		"beta":       "beta_bot",
		"Beta":       "beta_bot",
		" @beta_bot": "beta_bot",
		"BEE":        "beta_bot",
		"阿貝":         "beta_bot",
		"gamma_bot":  "gamma_bot",
	} {
		got, err := ResolveAgent(in, "Alpha_bot", agents)
		if err != nil || got != want {
			t.Errorf("ResolveAgent(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"betta", "beta_bott", "shared", "@", "   x"} {
		got, err := ResolveAgent(in, "Alpha_bot", agents)
		if err == nil {
			t.Errorf("ResolveAgent(%q) = %q, want an error", in, got)
			continue
		}
		for _, name := range []string{"self", "beta_bot", "gamma_bot"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("ResolveAgent(%q) error %q does not list %q", in, err, name)
			}
		}
	}
	// A bot username always wins over another agent's alias.
	clash := []PeerAgent{{Name: "one", BotUsername: "one_bot"}, {Name: "two", Aliases: []string{"one_bot"}, BotUsername: "two_bot"}}
	if got, err := ResolveAgent("one_bot", "two_bot", clash); err != nil || got != "one_bot" {
		t.Errorf("username vs alias: got %q, %v; want one_bot", got, err)
	}
}
