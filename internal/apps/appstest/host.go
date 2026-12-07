// Package appstest runs a local copy of the apps host (the Worker's own code
// on Node, cloud/apps-host/test/serve.mjs) for tests of the daemon's side.
package appstest

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Agent and Token are the one agent the local host knows.
const (
	Agent = "one"
	Token = "admin-token-for-agent-one-0123456789"
)

// Host is a running local apps host.
type Host struct {
	URL string // http://127.0.0.1:<port>
}

// Start runs the local host until the test ends. The test is skipped when
// Node (22.5 or later, for node:sqlite) is not installed.
func Start(t *testing.T) *Host {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the apps host tests need it")
	}
	if out, err := exec.Command(node, "-e", "require('node:sqlite')").CombinedOutput(); err != nil {
		t.Skipf("this node has no node:sqlite (needs 22.5 or later): %s", bytes.TrimSpace(out))
	}
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("go.mod not found above the test's folder")
		}
		dir = up
	}
	cmd := exec.Command(node, filepath.Join(dir, "cloud", "apps-host", "test", "serve.mjs"), "0")
	cmd.Env = append(os.Environ(), `ADMIN_TOKENS={"`+Agent+`":"`+Token+`"}`, "NODE_NO_WARNINGS=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		if sc.Scan() {
			line <- sc.Text()
		}
		close(line)
		io.Copy(io.Discard, stdout)
	}()
	select {
	case l := <-line:
		port, ok := strings.CutPrefix(l, "listening ")
		if !ok {
			t.Fatalf("local apps host did not start: %q %s", l, stderr.String())
		}
		return &Host{URL: "http://127.0.0.1:" + port}
	case <-time.After(20 * time.Second):
		t.Fatalf("local apps host did not start in time: %s", stderr.String())
	}
	return nil
}

// Do sends a request the way a logged-in person's browser would: as is the
// login email ("" = not logged in). body "" sends none; otherwise it is sent
// as JSON. extra holds header pairs.
func (h *Host) Do(t *testing.T, as, method, path, body string, extra ...string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if as != "" {
		req.Header.Set("X-Dev-User", as)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}
