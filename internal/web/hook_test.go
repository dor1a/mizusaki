package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The webhook is reached without signing in, since it checks a signature of
// its own (R60), and only at its path and with POST. Without it, the path is
// behind sign-in like any other.
func TestWebhookRoute(t *testing.T) {
	reached := 0
	gh := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		w.WriteHeader(http.StatusAccepted)
	})
	s, err := New(Config{Auth: signInFor(t), Version: "v1", GitHub: gh, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	post := func(h http.Handler, method, path string) int {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w.Code
	}
	if code := post(h, http.MethodPost, "/hooks/github"); code != http.StatusAccepted || reached != 1 {
		t.Errorf("POST: %d, reached %d", code, reached)
	}
	if code := post(h, http.MethodGet, "/hooks/github"); code == http.StatusAccepted || reached != 1 {
		t.Errorf("GET: %d, reached %d", code, reached)
	}
	if code := post(h, http.MethodPost, "/hooks/github/x"); code == http.StatusAccepted || reached != 1 {
		t.Errorf("another path: %d, reached %d", code, reached)
	}

	off := linkPages(t, signInFor(t), LinkPreview{})
	if code := post(off, http.MethodPost, "/hooks/github"); code == http.StatusAccepted || code/100 == 2 {
		t.Errorf("without a webhook: %d", code)
	}
}

// The settings page says whether the webhook is on, and nothing of its secret.
func TestSettingsWebhook(t *testing.T) {
	for _, c := range []struct {
		name string
		gh   http.Handler
		want string
	}{
		{"on", http.NotFoundHandler(), "<code>POST /hooks/github</code> takes the push events signed with the secret"},
		{"off", nil, "off: the agents fetch at their poll"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := New(Config{Version: "v1", GitHub: c.gh, Log: slog.New(slog.DiscardHandler)})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.settings(w, httptest.NewRequest(http.MethodGet, "/settings", nil))
			if body := w.Body.String(); !strings.Contains(body, "GitHub webhook</th>") || !strings.Contains(body, c.want) {
				t.Errorf("no %q", c.want)
			}
		})
	}
}
