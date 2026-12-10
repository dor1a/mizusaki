package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/auth"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/status"
)

var now = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func report() protocol.Report {
	return protocol.Report{
		Dir: "/docker/compose", Compose: "5.7.1",
		Checkout: git.Checkout{Commit: "aaaaaaaaaa", Branch: "main"},
		Source:   &protocol.Source{Branch: "main", Commit: "bbbbbbbbbb", Behind: 2, Fetched: git.Fetched{Tried: now, At: now.Add(-3 * time.Minute)}},
		Window:   "00:50-01:30 Asia/Seoul",
		Stacks: []status.Stack{
			{Name: "10-edge", Sync: status.Synced, Health: status.Healthy, Manual: true, Services: []status.Service{
				{Name: "proxy", Sync: status.Synced, Health: status.Healthy},
				{Name: "init", Sync: status.Synced, Health: status.Completed, Why: []string{"finished and removed"}},
			}},
			{Name: "50-apps", Sync: status.OutOfSync, Health: status.Degraded,
				Auto: true, Prune: true,
				Services: []status.Service{
					{Name: "a", Sync: status.OutOfSync, Health: status.Healthy, Why: []string{"configuration differs"}},
					{Name: "b", Sync: status.Synced, Health: status.Degraded, Why: []string{"its health check fails"}},
					{Name: "c", Sync: status.Synced, Health: status.Progressing, Why: []string{"up for 3s"}},
				},
				Orphans: []status.Orphan{{ID: "0123456789ab", Service: "former"}},
				Last:    &history.Run{ID: "r2", Stack: "50-apps", Result: history.Failed, Err: "`docker compose -f ./50-apps/docker-compose.yml up -d` exited with code 1"},
				Pending: &git.Pending{Files: []string{"h/50-apps/x"}, Commits: []git.Commit{{ID: "cccccccccc", Author: "Ann", Time: now, Subject: "feat: <b>x</b>"}}}},
			{Name: "60-new", Sync: status.OutOfSync, Health: status.Missing, New: true, Pending: &git.Pending{Files: []string{"h/60-new/docker-compose.yml"}},
				Auto: true, Paused: &history.Pause{User: "Ann", At: now.Add(-time.Hour)}},
			{Name: "70-odd", Sync: status.Unknown, Err: "no value for HOST"},
		},
	}
}

const diffText = `diff --git a/h/50-apps/x b/h/50-apps/x
index 1..2 100644
--- a/h/50-apps/x
+++ b/h/50-apps/x
@@ -1,2 +1,2 @@
 same
--- a <script>
+new
diff --git a/h/y z b/h/y z
new file mode 100644
index 0..1
Binary files /dev/null and b/h/y z differ
diff --git a/h/run.sh b/h/run.sh
old mode 100644
new mode 100755
`

// asked holds the sync requests the fake agent got, and paused the pause
// requests.
var (
	asked  []protocol.SyncRequest
	paused []protocol.PauseRequest
)

// pages serves a host that answers, up, and one that does not, down.
func pages(t *testing.T, a *auth.Auth) http.Handler {
	asked, paused = nil, nil
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		switch r.Method + " " + r.URL.Path {
		case "GET " + protocol.PathStatus:
			json.NewEncoder(w).Encode(report())
		case "GET /api/v1/stacks/50-apps/diff":
			json.NewEncoder(w).Encode(protocol.Diff{From: "aaaaaaaaaa", To: "bbbbbbbbbb", Text: diffText})
		case "POST /api/v1/stacks/50-apps/sync":
			var req protocol.SyncRequest
			json.NewDecoder(r.Body).Decode(&req)
			asked = append(asked, req)
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(history.Run{ID: "r3", Stack: "50-apps", User: req.User, Started: now, Result: history.Running})
		case "POST /api/v1/stacks/50-apps/pause":
			var req protocol.PauseRequest
			json.NewDecoder(r.Body).Decode(&req)
			paused = append(paused, req)
			var p *history.Pause
			if req.Paused {
				p = &history.Pause{User: req.User, At: now}
			}
			json.NewEncoder(w).Encode(p)
		case "POST /api/v1/stacks/60-new/sync":
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(protocol.Error{Error: "a sync of 50-apps is running on this host"})
		case "GET /api/v1/stacks/50-apps/history":
			json.NewEncoder(w).Encode([]history.Run{
				{ID: "r2", Stack: "50-apps", User: "Ann", From: "aaaaaaaaaa", To: "bbbbbbbbbb", Started: now.Add(-time.Hour), Finished: now.Add(-59 * time.Minute), Result: history.Failed, Err: "`docker compose -f ./50-apps/docker-compose.yml up -d` exited with code 1"},
				{ID: "r1", Stack: "50-apps", User: "Bob", From: "9999999999", To: "aaaaaaaaaa", Started: now.Add(-2 * time.Hour), Finished: now.Add(-2*time.Hour + 42*time.Second), Result: history.Succeeded, Recreated: []string{"a", "c"}},
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(agent.Close)
	gone := httptest.NewServer(nil)
	gone.Close()
	var agents []*server.Agent
	for _, h := range []struct{ name, url string }{{"up", agent.URL}, {"down", gone.URL}} {
		ag, err := server.NewAgent(h.name, h.url, "tok")
		if err != nil {
			t.Fatal(err)
		}
		agents = append(agents, ag)
	}
	s, err := New(Config{Agents: agents, Auth: a, Version: "v1", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return now }
	return s.Handler()
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestPages(t *testing.T) {
	h := pages(t, nil)
	for _, c := range []struct {
		path string
		code int
		want []string
		not  []string
	}{
		{"/", 200, []string{`hx-get="/hosts/up"`, `hx-get="/hosts/down"`, `href="/?host=up"><span`, `href="/" aria-current="page"`}, nil},
		{"/?host=up", 200, []string{`hx-get="/hosts/up?services=1"`, `href="/?host=up" aria-current="true"`, "<title>up · mizusaki"}, []string{`hx-get="/hosts/down`, `href="/" aria-current`}},
		{"/hosts/up?services=1", 200, []string{`<tr class="sub">`, "configuration differs", "the last sync failed"}, []string{"a: configuration differs"}},
		{"/?host=nope", 404, []string{"no host of that name"}, nil},
		{"/hosts/up", 200, []string{"4 applications", "2 OutOfSync", "2 not healthy", "1 Unknown", "2 commits ahead", "3m ago", `href="/apps/up/50-apps"`,
			"the last sync failed", "1 file changed in Git, not on the host yet", "a: configuration differs", "and 3 more",
			"new in Git, not on the host yet", "no value for HOST"}, []string{"finished and removed", "<html"}},
		{"/hosts/down", 200, []string{"the agent cannot be reached"}, []string{"applications", "checkout"}},
		{"/hosts/nope", 404, []string{"no host of that name"}, nil},
		{"/apps/up/50-apps", 200, []string{`hx-get="/apps/up/50-apps/status"`, `hx-get="/apps/up/50-apps/diff"`, `<p class="crumb"><a href="/?host=up">`}, nil},
		{"/apps/nope/50-apps", 404, nil, nil},
		{"/apps/up/50-apps/status", 200, []string{"up for 3s", "former", "0123456789ab", "feat: &lt;b&gt;x&lt;/b&gt;", "Ann"}, []string{"<b>x"}},
		{"/apps/up/60-new/status", 200, []string{"in Git only"}, nil},
		{"/apps/up/nope/status", 200, []string{"no such application"}, nil},
		{"/apps/down/50-apps/status", 200, []string{"cannot be reached"}, nil},
		{"/apps/up/50-apps/diff", 200, []string{"h/50-apps/x", `<span class="del">--- a &lt;script&gt;`, "new binary", "mode 100644 to 100755", "have=" + diffKey(diffText)}, []string{"<script>", "index 1..2"}},
		{"/apps/up/50-apps/diff?have=" + diffKey(diffText), 204, nil, nil},
		{"/apps/up/50-apps/diff?have=" + diffKey("another"), 200, []string{"h/50-apps/x"}, nil},
		{"/apps/up/%3Cscript%3E", 200, []string{"&lt;script&gt;"}, []string{"<script>"}},
		{"/nope", 404, nil, nil},
	} {
		t.Run(c.path, func(t *testing.T) {
			w := get(h, c.path)
			if w.Code != c.code {
				t.Fatalf("got %d", w.Code)
			}
			body := w.Body.String()
			for _, s := range c.want {
				if !strings.Contains(body, s) {
					t.Errorf("no %q in\n%s", s, body)
				}
			}
			for _, s := range c.not {
				if strings.Contains(body, s) {
					t.Errorf("%q in\n%s", s, body)
				}
			}
		})
	}
	if w := get(h, "/hosts/up"); w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("headers %v", w.Header())
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/hosts/up", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("a POST got %d", w.Code)
	}
}

// TestSignIn asks for every page without a session.
func TestSignIn(t *testing.T) {
	a := auth.New(auth.Settings{PublicURL: "https://m.example.com", Issuer: "http://127.0.0.1:1", ClientID: "m", ClientSecret: "s", Group: "g",
		GroupsClaim: "groups", Scopes: []string{"openid"}, SessionKey: []byte(strings.Repeat("k", 32))}, nil)
	h := pages(t, a)
	for _, path := range []string{"/", "/hosts/up", "/hosts/nope", "/apps/up/50-apps", "/apps/up/50-apps/status", "/apps/up/50-apps/diff", "/nope"} {
		w := get(h, path)
		if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login?next=") || strings.Contains(w.Body.String(), "applications") {
			t.Errorf("%s: %d to %q\n%s", path, w.Code, w.Header().Get("Location"), w.Body)
		}
	}
	for path, code := range map[string]int{"/healthz": 200, "/static/style.css": 200, "/signed-out": 200, "/login": 502} {
		if w := get(h, path); w.Code != code {
			t.Errorf("%s: %d, want %d", path, w.Code, code)
		}
	}
}

func TestParseDiff(t *testing.T) {
	want := []diffFile{
		{Name: "h/50-apps/x", Lines: []diffLine{{"hunk", "@@ -1,2 +1,2 @@"}, {"", " same"}, {"del", "--- a <script>"}, {"add", "+new"}}},
		{Name: "h/y z", What: "new binary"},
		{Name: "h/run.sh", What: "mode 100644 to 100755"},
	}
	if got := parseDiff(diffText); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	if got := parseDiff(""); got != nil {
		t.Errorf("nothing: %+v", got)
	}
}

func TestSourceIssue(t *testing.T) {
	for _, c := range []struct {
		src  *protocol.Source
		want string
	}{
		{nil, ""},
		{&protocol.Source{Commit: "a"}, ""},
		{&protocol.Source{Err: "not fetched yet"}, "Git: not fetched yet"},
		{&protocol.Source{Err: "not fetched yet", Fetched: git.Fetched{Err: "no route"}}, "The last fetch from Git failed: no route"},
	} {
		if got := sourceIssue(c.src); got != c.want {
			t.Errorf("%+v: got %q", c.src, got)
		}
	}
}

func post(h http.Handler, path, site string) *httptest.ResponseRecorder {
	return postForm(h, path, site, "")
}

func postForm(h http.Handler, path, site, form string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", path, strings.NewReader(form))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", site)
	h.ServeHTTP(w, r)
	return w
}

func TestPause(t *testing.T) {
	h := pages(t, nil)
	body := func(w *httptest.ResponseRecorder) string { return w.Body.String() }
	host := body(get(h, "/hosts/up"))
	for _, want := range []string{"sync window 00:50-01:30 Asia/Seoul", ">auto<", ">prune<", ">paused<", "Automatic sync paused by Ann"} {
		if !strings.Contains(host, want) {
			t.Errorf("host page has no %q: %s", want, host)
		}
	}
	st := body(get(h, "/apps/up/50-apps/status"))
	if !strings.Contains(st, "Pause automatic sync") || !strings.Contains(st, "except in the sync window 00:50-01:30 Asia/Seoul") {
		t.Errorf("an auto application: %s", st)
	}
	if st := body(get(h, "/apps/up/60-new/status")); !strings.Contains(st, "Start automatic sync") || !strings.Contains(st, "Automatic sync paused by Ann") {
		t.Errorf("a paused application: %s", st)
	}
	if st := body(get(h, "/apps/up/10-edge/status")); strings.Contains(st, "automatic sync") {
		t.Errorf("a manual application offers automatic sync: %s", st)
	}

	w := postForm(h, "/apps/up/50-apps/pause", "same-origin", "paused=1")
	if w.Code != 200 || !strings.Contains(body(w), "The automatic sync of 50-apps is paused.") || w.Header().Get("HX-Trigger") != "synced" {
		t.Errorf("pause: %d %s", w.Code, body(w))
	}
	w = postForm(h, "/apps/up/50-apps/pause", "same-origin", "paused=0")
	if !strings.Contains(body(w), "The automatic sync of 50-apps started again.") {
		t.Errorf("start again: %s", body(w))
	}
	if len(paused) != 2 || !paused[0].Paused || paused[1].Paused || paused[0].User != "anonymous" {
		t.Errorf("the agent was asked %+v", paused)
	}
	if w := postForm(h, "/apps/up/50-apps/pause", "cross-site", "paused=1"); w.Code != http.StatusForbidden || len(paused) != 2 {
		t.Errorf("a POST from another site: %d, asked %d times", w.Code, len(paused))
	}
	if w := postForm(h, "/apps/up/60-new/pause", "same-origin", "paused=0"); !strings.Contains(body(w), "The automatic sync did not start again") {
		t.Errorf("refused: %s", body(w))
	}
}

func TestSync(t *testing.T) {
	h := pages(t, nil)
	body := func(w *httptest.ResponseRecorder) string { return w.Body.String() }
	st := body(get(h, "/apps/up/50-apps/status"))
	if !strings.Contains(st, `hx-post="/apps/up/50-apps/sync"`) {
		t.Errorf("no sync button: %s", st)
	}
	if st := body(get(h, "/apps/up/10-edge/status")); strings.Contains(st, "hx-post") || !strings.Contains(st, "synced by hand only") {
		t.Errorf("a manual application: %s", st)
	}
	if host := body(get(h, "/hosts/up")); !strings.Contains(host, "the last sync failed: `docker compose -f ./50-apps/docker-compose.yml up -d` exited with code 1") || !strings.Contains(host, ">by hand<") {
		t.Errorf("host page: %s", host)
	}

	w := post(h, "/apps/up/50-apps/sync", "same-origin")
	if w.Code != 200 || !strings.Contains(body(w), "The sync of 50-apps started") || w.Header().Get("HX-Trigger") != "synced" {
		t.Errorf("sync: %d %v %s", w.Code, w.Header(), body(w))
	}
	if len(asked) != 1 || asked[0].User != "anonymous" {
		t.Errorf("the agent was asked %+v", asked)
	}
	if w := post(h, "/apps/up/50-apps/sync", "cross-site"); w.Code != http.StatusForbidden || len(asked) != 1 {
		t.Errorf("a POST from another site: %d, asked %d times", w.Code, len(asked))
	}
	if w := post(h, "/apps/up/60-new/sync", "same-origin"); !strings.Contains(body(w), "The sync did not start: a sync of 50-apps is running on this host") {
		t.Errorf("refused: %s", body(w))
	}
	if w := post(h, "/apps/down/50-apps/sync", "same-origin"); !strings.Contains(body(w), "The sync did not start: the agent cannot be reached") {
		t.Errorf("a host that is down: %s", body(w))
	}

	hist := body(get(h, "/apps/up/50-apps/history"))
	for _, want := range []string{"Failed", "exited with code 1", "<code>aaaaaaa</code> → <code>bbbbbbb</code>", "<div>a</div><div>c</div>", "Bob", "42s"} {
		if !strings.Contains(hist, want) {
			t.Errorf("history has no %q: %s", want, hist)
		}
	}
	if hist := body(get(h, "/apps/up/10-edge/history")); !strings.Contains(hist, "No syncs yet.") {
		t.Errorf("no history: %s", hist)
	}
}
