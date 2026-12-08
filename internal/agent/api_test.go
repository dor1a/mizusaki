package agent

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/protocol"
)

func TestGuard(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	if _, err := NewAPI(nil, Config{}, token[1:], slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a short token is taken")
	}
	// Without an agent, a request that gets past the guard would panic.
	api, err := NewAPI(nil, Config{}, token, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, path, auth, version string
		code                      int
	}{
		{"health needs nothing", "/healthz", "", "", 200},
		{"no token", protocol.PathStatus, "", protocol.Version, 401},
		{"another token", protocol.PathStatus, "Bearer " + strings.Repeat("x", 32), protocol.Version, 401},
		{"the start of the token", protocol.PathStatus, "Bearer " + token[:31], protocol.Version, 401},
		{"not a bearer", protocol.PathStatus, token, protocol.Version, 401},
		{"no token for a diff", "/api/v1/stacks/50-apps/diff", "", protocol.Version, 401},
		{"no token for a path that is not there", "/nope", "", protocol.Version, 401},
		{"another protocol", protocol.PathStatus, "Bearer " + token, "0", 412},
		{"no protocol", protocol.PathStatus, "Bearer " + token, "", 412},
		{"a path that is not there", "/nope", "Bearer " + token, protocol.Version, 404},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", c.path, nil)
			req.Header.Set("Authorization", c.auth)
			req.Header.Set(protocol.VersionHeader, c.version)
			w := httptest.NewRecorder()
			api.Handler().ServeHTTP(w, req)
			if w.Code != c.code || strings.Contains(w.Body.String(), token) {
				t.Errorf("got %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestCut(t *testing.T) {
	for _, c := range []struct {
		text, want string
		cut        bool
	}{
		{"ab\ncd\n", "ab\ncd\n", false},
		{"ab\ncd\nef\n", "ab\ncd\n", true},
		{"abcdefghi", "", true},
	} {
		if got, cut := cut(c.text, 7); got != c.want || cut != c.cut {
			t.Errorf("%q: got %q, %t", c.text, got, cut)
		}
	}
}
