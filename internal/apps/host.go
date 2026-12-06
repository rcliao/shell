package apps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// Host is the daemon's side of the apps host's admin interface
// (cloud/apps-host). Every call is an outbound HTTPS request that carries
// this agent's token; nothing listens on this machine.
type Host struct {
	Base   string // e.g. https://apps-host.example.workers.dev
	Agent  string // this agent's name on the host
	Token  string
	Client *http.Client // nil = a client with a 5 minute timeout (a large file on a slow link)
}

// ErrHostUnreachable means no answer came from the host at all.
var ErrHostUnreachable = errors.New("apps host unreachable")

// HostError is an answer from the host that was not a success.
type HostError struct {
	Status int
	Msg    string
}

func (e *HostError) Error() string {
	return fmt.Sprintf("apps host answered %d: %s", e.Status, e.Msg)
}

// HostFile is a file the host holds for an app.
type HostFile struct {
	Path string `json:"path"`
	Sha  string `json:"sha"`
	Size int64  `json:"size"`
}

// HostEvent is something a person did on an app's page.
type HostEvent struct {
	ID   int64  `json:"id"`
	UID  string `json:"uid"`
	App  string `json:"app"`
	By   string `json:"by"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// HostApp is an app as the host knows it.
type HostApp struct {
	Name    string   `json:"name"`
	Viewers []string `json:"viewers"`
	Wanted  string   `json:"wanted"`
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// do sends one request. body may be nil. out, when not nil, receives the
// decoded JSON answer.
func (h *Host) do(ctx context.Context, method, path string, body io.Reader, size int64, hdr map[string]string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(h.Base, "/")+"/_admin/"+url.PathEscape(h.Agent)+path, body)
	if err != nil {
		return err
	}
	if size >= 0 && body != nil {
		req.ContentLength = size
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	client := h.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHostUnreachable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("apps host: reading the answer: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e struct {
			Error string `json:"error"`
		}
		msg := ""
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		} else {
			// Not the host's own answer: most likely a login page or an
			// error page in front of it.
			msg = "an answer that is not the host's (is admin_url the host's own address, with no login in front?)"
		}
		return &HostError{Status: resp.StatusCode, Msg: msg}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("apps host: answer is not JSON (is admin_url the host's own address, with no login in front?)")
	}
	return nil
}

func (h *Host) sendJSON(ctx context.Context, method, path string, v, out any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return h.do(ctx, method, path, bytes.NewReader(raw), int64(len(raw)), map[string]string{"Content-Type": "application/json"}, out)
}

// PutPeople replaces this agent's list of who may log in and what apps call them.
func (h *Host) PutPeople(ctx context.Context, people map[string]string) error {
	return h.sendJSON(ctx, "PUT", "/people", people, nil)
}

// PutApp creates an app or updates who may view it and whether it is served.
func (h *Host) PutApp(ctx context.Context, name string, viewers []string, wanted string) error {
	return h.sendJSON(ctx, "PUT", "/apps/"+url.PathEscape(name), map[string]any{"viewers": append([]string{}, viewers...), "wanted": wanted}, nil)
}

// DeleteApp removes an app with its files, data and waiting events.
func (h *Host) DeleteApp(ctx context.Context, name string) error {
	return h.do(ctx, "DELETE", "/apps/"+url.PathEscape(name), nil, 0, nil, nil)
}

// Apps lists the apps the host holds for this agent.
func (h *Host) Apps(ctx context.Context) ([]HostApp, error) {
	var out struct {
		Apps []HostApp `json:"apps"`
	}
	err := h.do(ctx, "GET", "/apps", nil, 0, nil, &out)
	return out.Apps, err
}

// Files lists the files the host holds for an app.
func (h *Host) Files(ctx context.Context, name string) ([]HostFile, error) {
	var out struct {
		Files []HostFile `json:"files"`
	}
	err := h.do(ctx, "GET", "/apps/"+url.PathEscape(name)+"/files", nil, 0, nil, &out)
	return out.Files, err
}

// PutFile uploads one file. The bytes sent are the bytes that were checked:
// the file is opened without following a link, read once, and refused when
// it is no longer the file the scan hashed.
func (h *Host) PutFile(ctx context.Context, name string, f LocalFile) error {
	fh, err := os.OpenFile(f.Abs, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("%s changed while it was being deployed (%v); deploy again", f.Path, err)
	}
	defer fh.Close()
	if fi, err := fh.Stat(); err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is no longer a regular file; deploy again", f.Path)
	}
	raw, err := io.ReadAll(io.LimitReader(fh, MaxFileBytes+1))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != f.Sha {
		return fmt.Errorf("%s changed while it was being deployed; deploy again", f.Path)
	}
	return h.do(ctx, "PUT", "/apps/"+url.PathEscape(name)+"/files/"+escapePath(f.Path), bytes.NewReader(raw), int64(len(raw)),
		map[string]string{"Content-Type": "application/octet-stream", "X-Content-Sha256": f.Sha}, nil)
}

// DeleteFile removes one file.
func (h *Host) DeleteFile(ctx context.Context, name, path string) error {
	return h.do(ctx, "DELETE", "/apps/"+url.PathEscape(name)+"/files/"+escapePath(path), nil, 0, nil, nil)
}

// Events returns the events the host is holding, oldest first (at most a
// page of them).
func (h *Host) Events(ctx context.Context) ([]HostEvent, error) {
	var out struct {
		Events []HostEvent `json:"events"`
	}
	err := h.do(ctx, "GET", "/events", nil, 0, nil, &out)
	return out.Events, err
}

// Ack tells the host that events up to and including id are safely recorded
// here, so it can drop them.
func (h *Host) Ack(ctx context.Context, upto int64) error {
	return h.sendJSON(ctx, "POST", "/events/ack", map[string]int64{"upto": upto}, nil)
}

// DataList returns an app's stored items whose key starts with prefix, as
// the host's JSON.
func (h *Host) DataList(ctx context.Context, name, prefix string) (json.RawMessage, error) {
	var out struct {
		Items json.RawMessage `json:"items"`
	}
	err := h.do(ctx, "GET", "/apps/"+url.PathEscape(name)+"/data?prefix="+url.QueryEscape(prefix), nil, 0, nil, &out)
	return out.Items, err
}

// DataGet returns one stored item as the host's JSON.
func (h *Host) DataGet(ctx context.Context, name, key string) (json.RawMessage, error) {
	var out json.RawMessage
	err := h.do(ctx, "GET", "/apps/"+url.PathEscape(name)+"/data/"+escapePath(key), nil, 0, nil, &out)
	return out, err
}

// DataPut stores one value (JSON text), recorded as written by the agent.
func (h *Host) DataPut(ctx context.Context, name, key string, value json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	err := h.do(ctx, "PUT", "/apps/"+url.PathEscape(name)+"/data/"+escapePath(key), bytes.NewReader(value), int64(len(value)),
		map[string]string{"Content-Type": "application/json"}, &out)
	return out, err
}

// DataDelete removes one stored value.
func (h *Host) DataDelete(ctx context.Context, name, key string) error {
	return h.do(ctx, "DELETE", "/apps/"+url.PathEscape(name)+"/data/"+escapePath(key), nil, 0, nil, nil)
}
