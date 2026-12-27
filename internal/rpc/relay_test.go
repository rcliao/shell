package rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelayReportsRejectedSend(t *testing.T) {
	rejected := errors.New("403 Missing Access")
	img := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(img, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{
		SocketPath: filepath.Join(t.TempDir(), "b.sock"),
		Notify:     func(int64, int64, string) error { return rejected },
		SendPhoto:  func(int64, int64, []byte, string) error { return rejected },
		RelayToBridge: func(context.Context, int64, int64, string) error {
			return rejected
		},
	})
	for name, body := range map[string]string{
		"text":  `{"chat_id":1,"message":"hello"}`,
		"photo": `{"chat_id":1,"image_path":"` + img + `"}`,
	} {
		w := httptest.NewRecorder()
		s.handleRelay(w, httptest.NewRequest(http.MethodPost, "/relay", strings.NewReader(body)))
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"error"`) || !strings.Contains(w.Body.String(), "Missing Access") {
			t.Errorf("%s: status %d body %s, want 502 with the send error", name, w.Code, w.Body.String())
		}
	}
}
