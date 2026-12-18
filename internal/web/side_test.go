package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
)

// Every page but the application list asks for the sidebar's dots and counts
// when it opens and every 30 seconds; the list brings them itself (R50).
func TestSideOnEveryPage(t *testing.T) {
	h := pages(t, nil)
	for path, want := range map[string]string{
		"/notifications":                `hx-get="/side" hx-trigger="load, every 30s" hx-swap="innerHTML" hx-sync="this:drop"`,
		"/settings":                     `hx-get="/side" hx-trigger="load, every 30s" hx-swap="innerHTML" hx-sync="this:drop"`,
		"/apps/up/50-apps":              `hx-get="/side?host=up" hx-trigger="load, every 30s" hx-swap="innerHTML" hx-sync="this:drop"`,
		"/apps/up/50-apps/services/web": `hx-get="/side?host=up" hx-trigger="load, every 30s"`,
	} {
		w := get(h, path)
		body := w.Body.String()
		if w.Code != http.StatusOK || strings.Count(body, `hx-get="/side`) != 1 || !strings.Contains(body, want) {
			t.Errorf("%s (%d) does not ask for the sidebar as %q", path, w.Code, want)
		}
		// What the page draws first has the names only.
		nav, _, _ := strings.Cut(body[strings.Index(body, `id="side-hosts"`):], "</nav>")
		// Each link has the id the answer gives it, so the focus stays on it.
		if strings.Contains(nav, `<span class="dot`) || !strings.Contains(nav, `<a href="/?host=down" id="side-host-down"><span class="hn">down</span>`) {
			t.Errorf("%s draws dots before it asked", path)
		}
	}
	for _, path := range []string{"/", "/?host=up"} {
		if body := get(h, path).Body.String(); strings.Contains(body, `/side`) || !strings.Contains(body, `<span class="dot never" aria-hidden="true"></span><span class="hn">up</span>`) {
			t.Errorf("%s asks for the sidebar, which its list brings", path)
		}
	}

	w := get(h, "/side")
	body := w.Body.String()
	for _, want := range []string{
		`<h3>Hosts</h3>`,
		`<a href="/?host=up" id="side-host-up"><span class="dot warn" aria-hidden="true"></span><span class="hn">up</span><span class="count" title="3 applications need a look">3</span></a>`,
		`<a href="/?host=down" id="side-host-down"><span class="dot bad" aria-hidden="true"></span><span class="hn">down</span><span class="count" title="The agent does not answer">!</span></a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/side has no %q:\n%s", want, body)
		}
	}
	// It goes into the sidebar as it is, and neither asks again at once nor
	// takes the place of anything else.
	for _, not := range []string{"<html", "<nav", "hx-swap-oob", "hx-trigger", "aria-current"} {
		if strings.Contains(body, not) {
			t.Errorf("/side has %q:\n%s", not, body)
		}
	}
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
		t.Errorf("/side: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if body := get(h, "/side?host=up").Body.String(); strings.Count(body, `aria-current="true"`) != 1 || !strings.Contains(body, `<a href="/?host=up" id="side-host-up" aria-current="true">`) {
		t.Errorf("/side?host=up does not mark up:\n%s", body)
	}
	if body := get(h, "/side?host=nope").Body.String(); strings.Contains(body, "aria-current") || strings.Contains(body, "nope") {
		t.Errorf("/side?host=nope marks a host or shows the name:\n%s", body)
	}

	// The settings page in Korean gets the sidebar in Korean too.
	r := httptest.NewRequest("GET", "/side", nil)
	r.Header.Set(langHeader, string(korean))
	ko := httptest.NewRecorder()
	h.ServeHTTP(ko, r)
	if b := ko.Body.String(); strings.Contains(b, "The agent does not answer") || strings.Contains(b, "need a look") || strings.Contains(b, ">Hosts<") {
		t.Errorf("/side in Korean:\n%s", b)
	}
}

// The sidebar asks each agent for the last state it worked out, never for one
// worked out now, and a host that does not answer in time shows as such.
func TestSideAsksForTheLast(t *testing.T) {
	saved := askLimit
	askLimit = 100 * time.Millisecond
	t.Cleanup(func() { askLimit = saved })
	var mu sync.Mutex
	var asked []bool
	agent := func(name string, wait time.Duration) *server.Agent {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(protocol.VersionHeader, protocol.Version)
			mu.Lock()
			asked = append(asked, r.URL.Query().Has("last"))
			mu.Unlock()
			time.Sleep(wait)
			json.NewEncoder(w).Encode(report())
		}))
		t.Cleanup(srv.Close)
		a, err := server.NewAgent(name, srv.URL, strings.Repeat("t", 32))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	srv, err := New(Config{Log: slog.New(slog.DiscardHandler), Agents: []*server.Agent{agent("quick", 0), agent("slow", 300*time.Millisecond)}})
	if err != nil {
		t.Fatal(err)
	}
	body := get(srv.Handler(), "/side").Body.String()
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 || !asked[0] || !asked[1] {
		t.Errorf("asked for the last state %v", asked)
	}
	for _, want := range []string{
		`<span class="dot warn" aria-hidden="true"></span><span class="hn">quick</span><span class="count" title="3 applications need a look">3</span>`,
		`<span class="dot bad" aria-hidden="true"></span><span class="hn">slow</span><span class="count" title="The agent does not answer">!</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "dot never") {
		t.Errorf("a host is still asked:\n%s", body)
	}
}
