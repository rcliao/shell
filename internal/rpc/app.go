package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rcliao/shell/internal/apps"
)

// AppRequest is the JSON body for POST /app (the shell_app tool).
type AppRequest struct {
	Action   string `json:"action"` // deploy, list, stop, start, remove, data_list, data_get, data_put, data_delete
	Dir      string `json:"dir"`    // deploy
	Name     string `json:"name"`   // everything but deploy and list
	Key      string `json:"key"`    // data_get, data_put, data_delete; a prefix for data_list
	Value    string `json:"value"`  // data_put: JSON text
	ChatID   int64  `json:"chat_id"`
	ThreadID int64  `json:"thread_id"`
}

const appsDisabledMsg = `agent-hosted apps are not enabled for this agent ("apps": {"enabled": true, …} in config; docs/APPS-SETUP.md)`

func (s *Server) handleApp(w http.ResponseWriter, r *http.Request) {
	if s.appsMgr == nil {
		writeError(w, http.StatusServiceUnavailable, appsDisabledMsg)
		return
	}
	var req AppRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	// Not the request's context: the tool's client gives up after a minute,
	// and a deploy cut off there would leave the app half published. The
	// work finishes either way; a late answer is only lost to the caller.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	if req.Action != "deploy" && req.Action != "list" && strings.TrimSpace(req.Name) == "" {
		if strings.HasPrefix(req.Action, "data_") || req.Action == "stop" || req.Action == "start" || req.Action == "remove" {
			writeError(w, http.StatusBadRequest, req.Action+" needs name")
			return
		}
	}
	switch req.Action {
	case "deploy":
		if strings.TrimSpace(req.Dir) == "" {
			writeError(w, http.StatusBadRequest, "deploy needs dir: the absolute path of the folder that holds app.json")
			return
		}
		thread := req.ThreadID
		if s.store != nil && req.ChatID != 0 {
			thread = s.store.RealThread(req.ChatID, req.ThreadID)
		}
		res, err := s.appsMgr.Deploy(ctx, req.Dir, req.ChatID, thread)
		if errors.Is(err, apps.ErrNameTaken) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil && res.Name == "" {
			writeAppError(w, err, http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"result": deployText(res, err), "url": res.URL, "ok": err == nil})
	case "list":
		list, err := s.appsMgr.List()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if len(list) == 0 {
			writeJSON(w, map[string]any{"result": "No apps. Write a folder with app.json and call shell_app(action=\"deploy\", dir=…)."})
			return
		}
		lines := make([]string, 0, len(list))
		for _, st := range list {
			lines = append(lines, appStatusLine(st))
		}
		writeJSON(w, map[string]any{"result": strings.Join(lines, "\n")})
	case "stop":
		if err := s.appsMgr.Stop(ctx, req.Name); err != nil {
			writeAppError(w, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"result": fmt.Sprintf("App %q is stopped: its link answers 503. Files, data and registration are kept; shell_app(action=\"start\") brings it back.", req.Name)})
	case "start":
		if err := s.appsMgr.Start(ctx, req.Name); err != nil {
			writeAppError(w, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"result": fmt.Sprintf("App %q is served again at %s", req.Name, s.appsMgr.URL(req.Name))})
	case "remove":
		if err := s.appsMgr.Remove(ctx, req.Name); err != nil {
			writeAppError(w, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"result": fmt.Sprintf("App %q is removed: its link, published files, stored data and unreported events are gone. The files in its folder on this machine were not touched.", req.Name)})
	case "data_list", "data_get", "data_put", "data_delete":
		op := strings.TrimPrefix(req.Action, "data_")
		if op != "list" && strings.TrimSpace(req.Key) == "" {
			writeError(w, http.StatusBadRequest, req.Action+" needs key")
			return
		}
		if op == "put" && !json.Valid([]byte(req.Value)) {
			writeError(w, http.StatusBadRequest, `data_put needs value as JSON text, e.g. "\"a string\"", "12" or "{\"day\": 1}"`)
			return
		}
		out, err := s.appsMgr.Data(ctx, req.Name, op, req.Key, req.Value)
		if err != nil {
			writeAppError(w, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"result": out})
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown action %q; there are deploy, list, stop, start, remove, data_list, data_get, data_put and data_delete", req.Action))
	}
}

// writeAppError answers with the status that fits err: an unknown app is a
// 404, an answer from the host keeps the host's meaning, anything else gets
// fallback.
func writeAppError(w http.ResponseWriter, err error, fallback int) {
	var he *apps.HostError
	switch {
	case errors.Is(err, apps.ErrNoApp):
		writeError(w, http.StatusNotFound, err.Error()+" (shell_app(action=\"list\") shows what exists)")
	case errors.As(err, &he) && he.Status == http.StatusNotFound:
		writeError(w, http.StatusNotFound, he.Msg)
	case errors.As(err, &he) && he.Status >= 400 && he.Status < 500 && he.Status != http.StatusUnauthorized:
		writeError(w, http.StatusBadRequest, he.Msg)
	case errors.Is(err, apps.ErrHostUnreachable):
		writeError(w, http.StatusBadGateway, err.Error()+" — the apps host could not be reached; try again shortly, and tell the owner if it lasts (docs/APPS-SETUP.md)")
	case errors.As(err, &he):
		writeError(w, http.StatusBadGateway, err.Error()+" — this is a setup problem for the owner (docs/APPS-SETUP.md), not something to fix in the app")
	default:
		writeError(w, fallback, err.Error())
	}
}

// deployText tells the agent what a deploy did and what to do next.
func deployText(res apps.DeployResult, err error) string {
	var sb strings.Builder
	if err != nil {
		fmt.Fprintf(&sb, "App %q is registered at %s, but publishing its files did not finish:\n%s\n", res.Name, res.URL, err)
		fmt.Fprintf(&sb, "%d files were uploaded before that. The link may show an older or incomplete page; deploy again to finish.", res.Uploaded)
		return sb.String()
	}
	verb := "deployed"
	if res.Redeploy {
		verb = "redeployed"
	}
	fmt.Fprintf(&sb, "App %q %s: %s\n", res.Name, verb, res.URL)
	fmt.Fprintf(&sb, "%d files uploaded, %d unchanged, %d removed", res.Uploaded, res.Unchanged, res.Removed)
	if res.Skipped > 0 {
		fmt.Fprintf(&sb, ", %d dotfiles left out", res.Skipped)
	}
	sb.WriteString(".\nThe link is stable and opens only for family members after a login; post it in the chat. ")
	sb.WriteString("It stays up when this machine is off. The page is a copy: after editing files, deploy again. ")
	if res.Restarted {
		sb.WriteString("It was stopped and is served again. ")
	}
	if res.Moved {
		sb.WriteString("Reports of what people do on its pages now come to THIS chat. ")
	}
	if res.KeptChat {
		sb.WriteString("Event reports still go to the chat it was deployed from before.")
		return sb.String()
	}
	sb.WriteString("You get a turn here (\"[App … events …]\") when someone acts on a page that posts events.")
	return sb.String()
}

func appStatusLine(st apps.Status) string {
	state := "served"
	if st.App.Wanted != "running" {
		state = "stopped"
	}
	line := fmt.Sprintf("%s — %s — %s — %s", st.App.Name, st.URL, state, st.App.Dir)
	if len(st.App.Viewers) > 0 {
		line += " — viewers: " + strings.Join(st.App.Viewers, ", ")
	}
	if st.PendingEvents > 0 {
		line += fmt.Sprintf(" — %d events waiting to be reported", st.PendingEvents)
	}
	return line
}
