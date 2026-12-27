package daemon

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/rcliao/shell/internal/bridge"
	"github.com/rcliao/shell/internal/process"
)

// pmExitSender names the synthetic turn an agent gets when a process it
// started with notify_on_exit ends. Like browserHandoffSender it must not be
// a system sender: the reply goes to the chat.
const pmExitSender = "pm-exit"

// pmExitBusyWait is how long an exit report waits for a busy session. A job
// that fails at once exits while the turn that started it is still running,
// and a turn may run for 45 minutes (process.maxTurnBusy).
var pmExitBusyWait = 50 * time.Minute

// pmExitTurn runs the exit turn and delivers its reply. A busy session is
// waited out; if the turn still cannot run, the chat gets the bare facts, so
// the exit is never silent.
func pmExitTurn(bot outbound, chatID, threadID int64, prompt string, turn func() (bridge.AgentResponse, error)) {
	deadline := time.Now().Add(pmExitBusyWait)
	resp, err := turn()
	for err != nil && errors.Is(err, process.ErrSessionBusy) && time.Now().Before(deadline) {
		resp, err = turn()
	}
	if err != nil {
		slog.Error("pm exit: turn failed, sending plain notice", "chat_id", chatID, "thread_id", threadID, "error", err)
		bot.SendText(chatID, threadID, pmExitFallback(prompt))
		return
	}
	for _, photo := range resp.Photos {
		bot.SendPhoto(chatID, threadID, photo.Data, photo.Caption)
	}
	// An empty reply is the agent choosing silence ([noop] is stripped to
	// empty by the bridge).
	if strings.TrimSpace(resp.Text) != "" {
		bot.SendText(chatID, threadID, resp.Text)
	}
}

// pmExitFallback is the first line of the exit prompt without its brackets
// and instructions: what ended and how.
func pmExitFallback(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimPrefix(prompt, "["), "\n")
	return line + "\n(I could not look at the result myself; ask me to check it.)"
}

// newPMExitResume is rpc.Config.ResumeTurn.
func newPMExitResume(bot outbound, br *bridge.Bridge) func(chatID, threadID int64, prompt string) {
	return func(chatID, threadID int64, prompt string) {
		defer br.HoldRestart()()
		pmExitTurn(bot, chatID, threadID, prompt, func() (bridge.AgentResponse, error) {
			// syntheticTurn itself retries a busy session for 3.5 minutes.
			return syntheticTurn(context.Background(), br, chatID, threadID, prompt, pmExitSender)
		})
	}
}
