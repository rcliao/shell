package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
)

type textRec struct {
	headlessOutbound
	texts []string
}

func (r *textRec) SendText(_, _ int64, text string) { r.texts = append(r.texts, text) }

const pmTestPrompt = "[Background process \"job\" exited: failed (exit code 3: exit status 3) after 2s. You started it in this chat with: ./run.sh\nlog\nDecide what follows.]"

func TestPMExitTurnWaitsOutABusySession(t *testing.T) {
	bot := &textRec{}
	n := 0
	pmExitTurn(bot, 42, 7, pmTestPrompt, func() (bridge.AgentResponse, error) {
		n++
		if n < 4 {
			return bridge.AgentResponse{}, fmt.Errorf("turn: %w", process.ErrSessionBusy)
		}
		return bridge.AgentResponse{Text: "The build failed."}, nil
	})
	if n != 4 || len(bot.texts) != 1 || bot.texts[0] != "The build failed." {
		t.Fatalf("tries %d, sent %q", n, bot.texts)
	}
}

func TestPMExitTurnFallsBackToPlainNotice(t *testing.T) {
	old := pmExitBusyWait
	pmExitBusyWait = 20 * time.Millisecond
	defer func() { pmExitBusyWait = old }()

	for name, err := range map[string]error{
		"still busy":  fmt.Errorf("turn: %w", process.ErrSessionBusy),
		"other error": errors.New("claude exited"),
	} {
		bot := &textRec{}
		pmExitTurn(bot, 42, 7, pmTestPrompt, func() (bridge.AgentResponse, error) {
			time.Sleep(5 * time.Millisecond)
			return bridge.AgentResponse{}, err
		})
		if len(bot.texts) != 1 || !strings.HasPrefix(bot.texts[0], `Background process "job" exited: failed (exit code 3`) ||
			strings.Contains(bot.texts[0], "Decide what follows") {
			t.Fatalf("%s: sent %q", name, bot.texts)
		}
	}
}

func TestPMExitTurnSilentReplySendsNothing(t *testing.T) {
	bot := &textRec{}
	pmExitTurn(bot, 42, 7, pmTestPrompt, func() (bridge.AgentResponse, error) {
		return bridge.AgentResponse{Text: "  "}, nil
	})
	if len(bot.texts) != 0 {
		t.Fatalf("sent %q", bot.texts)
	}
}
