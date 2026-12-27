package daemon

import (
	"testing"

	"github.com/rcliao/shell/internal/config"
)

func TestTaskAgentsKeepsUndiscoveredPeers(t *testing.T) {
	self := config.AgentIdentity{Name: "alpha", BotUsername: "alpha_bot", PeerBots: []string{"Beta_bot", "gamma_bot"}}
	agents := taskAgents(self, []config.PeerAgent{{Name: "beta", BotUsername: "beta_bot"}})
	if len(agents) != 3 {
		t.Fatalf("got %+v, want alpha, beta and gamma once each", agents)
	}
	for to, want := range map[string]string{"alpha": "alpha_bot", "beta": "beta_bot", "gamma_bot": "gamma_bot"} {
		if got, err := config.ResolveAgent(to, self.BotUsername, agents); err != nil || got != want {
			t.Errorf("%q resolved to %q, %v; want %q", to, got, err, want)
		}
	}
}
