package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
)

// A page that opens asks for the last state, which an agent has at once, and
// then for the state now. A host that has nothing in a moment is still asked,
// not down, and the others show meanwhile.
func TestQuickLook(t *testing.T) {
	saved := quickLimit
	quickLimit = 100 * time.Millisecond
	t.Cleanup(func() { quickLimit = saved })
	agent := func(name string, wait func(last bool)) *server.Agent {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(protocol.VersionHeader, protocol.Version)
			wait(r.URL.Query().Has("last"))
			if r.URL.Path == protocol.PathStatus {
				json.NewEncoder(w).Encode(report())
				return
			}
			if name == "mounts" {
				time.Sleep(300 * time.Millisecond)
			}
			json.NewEncoder(w).Encode(protocol.Mounts{})
		}))
		t.Cleanup(srv.Close)
		a, err := server.NewAgent(name, srv.URL, strings.Repeat("t", 32))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	down, err := server.NewAgent("down", "http://127.0.0.1:1", strings.Repeat("t", 32))
	if err != nil {
		t.Fatal(err)
	}
	var asked []bool
	srv, err := New(Config{Log: slog.New(slog.DiscardHandler), Agents: []*server.Agent{
		agent("quick", func(last bool) { asked = append(asked, last) }),
		agent("slow", func(bool) { time.Sleep(300 * time.Millisecond) }),
		agent("mounts", func(bool) {}),
		down,
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	body := get("/list?quick").Body.String()
	if len(asked) != 1 || !asked[0] || strings.Count(body, `"chip">Asking…`) != 1 || strings.Count(body, `"map-sub">Asking…`) != 1 || strings.Count(body, `"chip bad">not answering`) != 1 || !strings.Contains(body, "/apps/quick/50-apps") {
		t.Errorf("the first look, last asked %v:\n%s", asked, body)
	}
	// Each first look has the page ask on, as the list does not.
	for path, next := range map[string]string{
		"/list?quick":             "/list?quick=2",
		"/list?quick=2":           "/list?quick=3",
		"/list?quick=3":           "/list",
		"/list?quick&host=quick":  "/list",
		"/list?quick=x&host=slow": "/list?quick=2",
		"/list":                   "",
	} {
		body := get(path).Body.String()
		if n := strings.Count(body, `hx-trigger="load"`); (next != "") != (n == 1) || next != "" && !strings.Contains(body, `<span hidden hx-get="`+next+`" hx-trigger="load" hx-target="#apps">`) {
			t.Errorf("%s asks on %d times, want %q", path, n, next)
		}
	}
	if body := get("/list?quick&host=slow&q=50-apps").Body.String(); strings.Contains(body, "No application matches") {
		t.Error("nothing is said to match while a host is still asked")
	}
	if body := get("/list?quick&host=quick&q=none").Body.String(); !strings.Contains(body, "No application matches") {
		t.Error("nothing matches, and the first look does not say so")
	}
	if strings.Contains(body, "No applications on this host") {
		t.Error("a host that is still asked is said to have no applications")
	}
	asked = nil
	if body = get("/list").Body.String(); len(asked) != 1 || asked[0] || strings.Contains(body, "Asking…") {
		t.Errorf("the list, last asked %v", asked)
	}
	if body := get("/apps/slow/50-apps/status?quick").Body.String(); body != `<p class="muted" hx-get="/apps/slow/50-apps/status" hx-trigger="load" hx-target="#app-status">Asking slow…</p>` {
		t.Errorf("the first look at an application of a slow host: %s", body)
	}
	for _, host := range []string{"quick", "mounts"} {
		began := time.Now()
		body := get("/apps/" + host + "/50-apps/status?quick").Body.String()
		if took := time.Since(began); took > 250*time.Millisecond {
			t.Errorf("the first look at an application of %s took %v", host, took)
		}
		if !strings.Contains(body, `<span hidden hx-get="/apps/`+host+`/50-apps/status" hx-trigger="load"`) || !strings.Contains(body, "Sync status") || strings.Contains(body, "are not in the tree") {
			t.Errorf("the first look at an application of %s:\n%s", host, body)
		}
	}
	if body := get("/apps/quick/50-apps/status").Body.String(); strings.Contains(body, `hx-trigger="load"`) {
		t.Error("the status asks on at once")
	}
}

// What a button of the status asks for would be lost with the button when the
// next status takes its place, or wait for it, so the box asks for a refresh
// and the pause has its own turn.
func TestStatusButtonsAreNotLost(t *testing.T) {
	s, err := New(Config{Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	st := report().Stacks[0]
	st.Auto, st.Manual = true, false
	for _, paused := range []*history.Pause{nil, {User: "Ann"}} {
		st.Paused = paused
		if err := s.tpls[english].ExecuteTemplate(&b, "app-status", appView{Host: "up", Stack: st, Report: report()}); err != nil {
			t.Fatal(err)
		}
	}
	body := b.String()
	if n := strings.Count(body, `/pause" hx-vals=`); n != 2 || strings.Count(body, `hx-sync="this:drop" hx-target="#pause-msg"`) != n {
		t.Errorf("the pause buttons wait for the status:\n%s", body)
	}
	if strings.Count(body, "data-refresh") != 2 || strings.Contains(body, "hx-get") {
		t.Errorf("a button asks for the status itself:\n%s", body)
	}
}

// The language menu is over the light and dark switch on every page, and
// nowhere else.
func TestLangMenuOnEveryPage(t *testing.T) {
	h := pages(t, nil)
	for _, path := range []string{"/", "/apps/up/50-apps", "/notifications", "/settings", "/apps/none/x"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		body := w.Body.String()
		if n := strings.Count(body, `action="/lang"`); n != 1 {
			t.Errorf("%s (%d) has %d language menus", path, w.Code, n)
		}
		if fabs, menu, mode := strings.Index(body, `class="fabs"`), strings.Index(body, `id="lang-menu"`), strings.Index(body, `id="mode-toggle"`); fabs < strings.Index(body, "</main>") || menu < fabs || mode < menu {
			t.Errorf("%s: the menu is not over the switch", path)
		}
	}
}
