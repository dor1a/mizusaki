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
		Stacks: []status.Stack{
			{Name: "10-edge", Sync: status.Synced, Health: status.Healthy, Services: []status.Service{
				{Name: "proxy", Sync: status.Synced, Health: status.Healthy},
				{Name: "init", Sync: status.Synced, Health: status.Completed, Why: []string{"finished and removed"}},
			}},
			{Name: "50-apps", Sync: status.OutOfSync, Health: status.Degraded,
				Services: []status.Service{
					{Name: "a", Sync: status.OutOfSync, Health: status.Healthy, Why: []string{"configuration differs"}},
					{Name: "b", Sync: status.Synced, Health: status.Degraded, Why: []string{"its health check fails"}},
					{Name: "c", Sync: status.Synced, Health: status.Progressing, Why: []string{"up for 3s"}},
				},
				Orphans: []status.Orphan{{ID: "0123456789ab", Service: "former"}},
				Pending: &git.Pending{Files: []string{"h/50-apps/x"}, Commits: []git.Commit{{ID: "cccccccccc", Author: "Ann", Time: now, Subject: "feat: <b>x</b>"}}}},
			{Name: "60-new", Sync: status.OutOfSync, Health: status.Missing, New: true, Pending: &git.Pending{Files: []string{"h/60-new/docker-compose.yml"}}},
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

// pages serves a host that answers, up, and one that does not, down.
func pages(t *testing.T, a *auth.Auth) http.Handler {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		switch r.URL.Path {
		case protocol.PathStatus:
			json.NewEncoder(w).Encode(report())
		case "/api/v1/stacks/50-apps/diff":
			json.NewEncoder(w).Encode(protocol.Diff{From: "aaaaaaaaaa", To: "bbbbbbbbbb", Text: diffText})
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
		{"/", 200, []string{`hx-get="/hosts/up"`, `hx-get="/hosts/down"`}, nil},
		{"/hosts/up", 200, []string{"4 applications", "2 OutOfSync", "2 not healthy", "1 Unknown", "2 commits ahead", "3m ago", `href="/apps/up/50-apps"`,
			"1 file changed in Git, not on the host yet", "a: configuration differs", "b: its health check fails", "and 2 more",
			"new in Git, not on the host yet", "no value for HOST"}, []string{"finished and removed", "<html"}},
		{"/hosts/down", 200, []string{"the agent cannot be reached"}, []string{"applications", "checkout"}},
		{"/hosts/nope", 404, []string{"no host of that name"}, nil},
		{"/apps/up/50-apps", 200, []string{`hx-get="/apps/up/50-apps/status"`, `hx-get="/apps/up/50-apps/diff"`}, nil},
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
