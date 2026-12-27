package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/rcliao/shell/internal/apps"
	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/config"
	"github.com/rcliao/shell/internal/store"
)

// appEventSender names the synthetic turn that reports what people did on an
// app's pages. Like pmExitSender it must not be a system sender: the reply
// goes to the chat.
const appEventSender = "app-event"

var appsAgentRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// checkAppsConfig says what is missing or wrong for apps to work
// (docs/APPS-SETUP.md).
func checkAppsConfig(c config.AppsConfig) error {
	var bad []string
	if strings.TrimSpace(c.Hostname) == "" {
		bad = append(bad, "hostname")
	}
	if u, err := url.Parse(strings.TrimSpace(c.AdminURL)); err != nil || u.Host == "" || (u.Scheme != "https" && !isLoopbackHTTP(u)) {
		bad = append(bad, "admin_url (an https address)")
	}
	if !appsAgentRe.MatchString(c.Agent) {
		bad = append(bad, "agent (a-z, 0-9 and -)")
	}
	if len(strings.TrimSpace(c.AdminToken)) < 24 {
		bad = append(bad, "admin_token (at least 24 characters)")
	}
	if len(c.People) == 0 {
		bad = append(bad, "people")
	}
	if len(bad) > 0 {
		return fmt.Errorf("apps config lacks %s", strings.Join(bad, ", "))
	}
	return nil
}

// isLoopbackHTTP allows plain http only to this machine (a local test host):
// the admin token must never cross a network unencrypted.
func isLoopbackHTTP(u *url.URL) bool {
	h := u.Hostname()
	return u.Scheme == "http" && (h == "127.0.0.1" || h == "localhost" || h == "::1")
}

// appsPeople is the subject → person map sent to the host. Subjects are
// matched lower-case, as the login token's email is.
func appsPeople(c config.AppsConfig) map[string]string {
	people := map[string]string{}
	for subject, person := range c.People {
		people[strings.ToLower(strings.TrimSpace(subject))] = strings.TrimSpace(person)
	}
	return people
}

// newAppsManager builds the agent's apps manager, or returns nil (and says
// why) when the config is incomplete.
func newAppsManager(c config.AppsConfig, st *store.Store, bot outbound, br *bridge.Bridge) *apps.Manager {
	if err := checkAppsConfig(c); err != nil {
		slog.Error("apps: not started", "error", err, "see", "docs/APPS-SETUP.md")
		return nil
	}
	return apps.New(apps.Config{
		Hostname: strings.TrimSpace(c.Hostname),
		Host:     &apps.Host{Base: strings.TrimSpace(c.AdminURL), Agent: c.Agent, Token: strings.TrimSpace(c.AdminToken)},
		Store:    st,
		People:   appsPeople(c),
		Deliver:  newAppEventDeliver(bot, br),
		Quiet:    time.Duration(c.EventQuietSec) * time.Second,
		MaxWait:  time.Duration(c.EventMaxWaitSec) * time.Second,
		Poll:     time.Duration(c.PollSec) * time.Second,
	})
}

// newAppEventDeliver runs the event turn with the same rules as a job exit
// (pmExitTurn): a busy session is waited out, and if the turn still cannot
// run the chat gets the first line of the report. Either way the chat was
// told, so the events count as delivered.
func newAppEventDeliver(bot outbound, br *bridge.Bridge) apps.DeliverFunc {
	return func(chatID, threadID int64, prompt string) error {
		if chatID == 0 {
			return errors.New("event has no chat")
		}
		defer br.HoldRestart()()
		pmExitTurn(bot, chatID, threadID, prompt, func() (bridge.AgentResponse, error) {
			return syntheticTurn(context.Background(), br, chatID, threadID, prompt, appEventSender)
		})
		return nil
	}
}
