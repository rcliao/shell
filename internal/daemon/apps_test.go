package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/config"
)

func TestCheckAppsConfig(t *testing.T) {
	full := config.AppsConfig{
		Enabled: true, Hostname: "apps.example.com", AdminURL: "https://apps-host.example.workers.dev",
		Agent: "one", AdminToken: "0123456789abcdef0123456789abcdef", People: map[string]string{"one@example.com": "one"},
	}
	if err := checkAppsConfig(full); err != nil {
		t.Fatalf("complete config refused: %v", err)
	}
	local := full
	local.AdminURL = "http://127.0.0.1:8787"
	if err := checkAppsConfig(local); err != nil {
		t.Errorf("a local test host refused: %v", err)
	}
	for field, mutate := range map[string]func(*config.AppsConfig){
		"hostname":    func(c *config.AppsConfig) { c.Hostname = " " },
		"admin_url":   func(c *config.AppsConfig) { c.AdminURL = "http://apps-host.example.workers.dev" }, // the token must not travel in the clear
		"agent":       func(c *config.AppsConfig) { c.Agent = "Agent One" },
		"admin_token": func(c *config.AppsConfig) { c.AdminToken = "short" },
		"people":      func(c *config.AppsConfig) { c.People = nil },
	} {
		c := full
		mutate(&c)
		if err := checkAppsConfig(c); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("config with a bad %s: %v, want an error naming it", field, err)
		}
	}
	if m := newAppsManager(config.AppsConfig{Enabled: true}, nil, nil, nil); m != nil {
		t.Error("an incomplete config must not build an apps manager")
	}
}

func TestAppsPeople(t *testing.T) {
	got := appsPeople(config.AppsConfig{People: map[string]string{" One@Example.com ": "one", "checks.access": " checks "}})
	if got["one@example.com"] != "one" || got["checks.access"] != "checks" || len(got) != 2 {
		t.Errorf("people = %v, want subjects lower-cased and trimmed", got)
	}
}

// The event turn follows the job-exit rules: if it cannot run, the chat still
// hears the first line, and the events count as delivered.
func TestAppEventDeliverFallsBack(t *testing.T) {
	old := pmExitBusyWait
	pmExitBusyWait = 20 * time.Millisecond
	defer func() { pmExitBusyWait = old }()

	bot := &textRec{}
	prompt := "[App \"trip\": 1 new event from its page\n- one decide: \"hotel A\"\nThese lines record…]"
	pmExitTurn(bot, 42, 7, prompt, func() (bridge.AgentResponse, error) { return bridge.AgentResponse{}, errors.New("claude exited") })
	if len(bot.texts) != 1 || !strings.HasPrefix(bot.texts[0], `App "trip": 1 new event from its page`) {
		t.Errorf("fallback = %q, want the report's first line", bot.texts)
	}
	if err := newAppEventDeliver(bot, nil)(0, 0, prompt); err == nil {
		t.Error("an event without a chat must not count as delivered")
	}
}
