package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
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
				{Name: "init", Sync: status.Synced, Health: status.Completed, Why: []string{"finished and removed"},
					Containers: []status.Container{{ID: "dddddddddddd", Number: 1, State: "exited", Health: status.Completed, Started: now.Add(-time.Hour)}}},
			}},
			{Name: "50-apps", Sync: status.OutOfSync, Health: status.Degraded,
				Auto: true, Prune: true,
				Services: []status.Service{
					{Name: "a", Sync: status.OutOfSync, Health: status.Healthy, Why: []string{"configuration differs"},
						Containers: []status.Container{{ID: "aaaaaaaaaaaa", Number: 1, State: "running", Sync: status.OutOfSync, Health: status.Healthy, Started: now.Add(-4 * 24 * time.Hour)}}},
					{Name: "b", Sync: status.Synced, Health: status.Degraded, Why: []string{"its health check fails"}},
					{Name: "c", Sync: status.Synced, Health: status.Progressing, Why: []string{"up for 3s"}, Git: []string{"its block in docker-compose.yml changes"},
						Containers: []status.Container{{ID: "cccccccccccc", State: "running", Health: status.Progressing, Restarts: 2, Started: now.Add(-3 * time.Second)}}},
				},
				Orphans: []status.Orphan{{ID: "0123456789ab", Service: "former",
					Container: status.Container{ID: "0123456789ab", Number: 1, State: "running", Health: status.Healthy, Started: now.Add(-2 * time.Hour)}}},
				Last: &history.Run{ID: "r2", Stack: "50-apps", User: "Ann", To: "bbbbbbbbbb", Started: now.Add(-time.Hour), Finished: now.Add(-59 * time.Minute),
					Result: history.Failed, Err: "`docker compose -f ./50-apps/docker-compose.yml up -d` exited with code 1"},
				Pending: &git.Pending{Files: []string{"h/50-apps/x"}, Commits: []git.Commit{{ID: "cccccccccc", Author: "Ann", Time: now, Subject: "feat: <b>x</b>"}}}},
			{Name: "60-new", Sync: status.OutOfSync, Health: status.Missing, New: true, Pending: &git.Pending{Files: []string{"h/60-new/docker-compose.yml"}},
				Auto: true, Paused: &history.Pause{User: "Ann", At: now.Add(-time.Hour)}},
			{Name: "70-odd", Sync: status.Unknown, Err: "no value for HOST"},
		},
		Commits: map[string]git.Commit{"bbbbbbbbbb": {ID: "bbbbbbbbbb", Author: "Bob", Time: now.Add(-2 * time.Hour), Subject: "fix: <i>y</i>"}},
	}
}

// gone is set when Git of the fake agent has no service any more.
var gone bool

// edit changes the report the fake agent sends, and editPlan its dry run,
// when a test sets them.
var (
	edit     func(*protocol.Report)
	editPlan func(*protocol.Plan)
)

var fakeDiff = protocol.Diff{From: "aaaaaaaaaa", To: "bbbbbbbbbb", Text: diffText, Elsewhere: 2}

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
	asked, paused, edit, editPlan = nil, nil, nil, nil
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		switch r.Method + " " + r.URL.Path {
		case "GET " + protocol.PathStatus:
			r := report()
			if edit != nil {
				edit(&r)
			}
			json.NewEncoder(w).Encode(r)
		case "GET /api/v1/stacks/50-apps/containers/0123456789ab":
			json.NewEncoder(w).Encode(protocol.Container{ID: "0123456789abcdef", Number: 1, State: "exited", ExitCode: 3, Restarts: 1, StartedAt: now.Add(-2 * time.Hour),
				FinishedAt: now.Add(-time.Hour), Image: "sha256:9999888877776666", Events: []protocol.Event{{Time: now.Add(-time.Hour), Action: "die"}}})
		case "GET /api/v1/stacks/50-apps/mounts":
			json.NewEncoder(w).Encode(protocol.Mounts{
				"a": {{Type: "bind", Source: "./conf", Target: "/etc/a", Tracked: 3, Changed: 1, Dir: true}, {Type: "volume", Source: "data", Target: "/d", Tracked: -1, Changed: -1}},
				"b": {{Type: "bind", Source: "./b.yml", Target: "/b.yml", ReadOnly: true, Tracked: 1, Changed: 0}, {Type: "bind", Source: "/srv/b", Target: "/srv", Tracked: 0, Changed: 0},
					{Type: "bind", Source: "/repo", Target: "/repo", Tracked: 9, Changed: 2, Dir: true, Ignored: true}},
			})
		case "GET /api/v1/stacks/50-apps/diff":
			json.NewEncoder(w).Encode(fakeDiff)
		case "GET /api/v1/stacks/50-apps/services/web":
			code := 137
			json.NewEncoder(w).Encode(protocol.Service{Stack: "50-apps", Name: "web", Image: "app:${TAG}",
				EnvFiles:  []protocol.EnvFile{{Path: "./.env", Host: true, Optional: true}, {Path: "../.env.web", Missing: true}},
				Variables: []string{"TAG", "TOKEN"}, Environment: []string{"PLAIN"}, Ports: []string{"${PORT}:80"}, Networks: []string{"front"},
				Mounts: []protocol.Mount{{Type: "bind", Source: "../deploy/${TOKEN}", Target: "/x", Tracked: 2, Changed: 1}, {Type: "volume", Source: "data", Target: "/d", Tracked: -1, Changed: -1}},
				Containers: []protocol.Container{{ID: "0123456789abcdef", Number: 2, State: "exited", ExitCode: 137, OOMKilled: true, Restarts: 2, StartedAt: now.Add(-time.Hour),
					FinishedAt: now.Add(-time.Minute), Health: "unhealthy", Image: "sha256:fedcba9876543210", Digest: "sha256:aaaabbbbccccdddd",
					Checks: []protocol.Check{{Start: now.Add(-2 * time.Minute), End: now.Add(-2*time.Minute + 1500*time.Millisecond), ExitCode: 1}},
					Events: []protocol.Event{{Time: now.Add(-time.Minute), Action: "die", ExitCode: &code}, {Time: now.Add(-3 * time.Minute), Action: "health_status: unhealthy"}}}}})
		case "POST /api/v1/stacks/50-apps/sync":
			var req protocol.SyncRequest
			json.NewDecoder(r.Body).Decode(&req)
			asked = append(asked, req)
			if req.DryRun {
				plan := protocol.Plan{From: "aaaaaaaaaa", To: "bbbbbbbbbb", Prune: req.Prune != nil && *req.Prune, Force: req.Force, Diff: fakeDiff,
					Commits:  []git.Commit{{ID: "ccccccccc", Subject: "feat: x", Author: "Ann"}},
					Services: []protocol.PlanService{{Name: "a", Recreate: true, Why: []string{"its block in docker-compose.yml changes"}}, {Name: "b"}, {Name: "c", Skip: true}}}
				if plan.Prune {
					plan.Removes = []string{"former-1"}
				}
				if editPlan != nil {
					editPlan(&plan)
				}
				json.NewEncoder(w).Encode(plan)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(history.Run{ID: "r3", Stack: "50-apps", User: req.User, Started: now, Result: history.Running,
				Steps: []history.Step{{Name: history.StepLock, State: history.StepDone, Started: now, Finished: now}}})
		case "GET /api/v1/stacks/50-apps/services/web/git":
			json.NewEncoder(w).Encode(protocol.ServiceGit{Gone: gone, File: "50-apps/docker-compose.yml", Commit: "bbbbbbbbbb", From: "aaaaaaaaaa",
				Desired: "  web:\n    image: app:${TAG}\n",
				Diff:    "diff --git a/h/50-apps/docker-compose.yml b/h/50-apps/docker-compose.yml\n--- a/h/50-apps/docker-compose.yml\n+++ b/h/50-apps/docker-compose.yml\n@@ -1,2 +1,2 @@\n   web:\n-    image: app:1\n+    image: app:${TAG}\n"})
		case "POST /api/v1/stacks/50-apps/pause":
			var req protocol.PauseRequest
			json.NewDecoder(r.Body).Decode(&req)
			paused = append(paused, req)
			var p *history.Pause
			if req.Paused {
				p = &history.Pause{User: req.User, At: now}
			}
			json.NewEncoder(w).Encode(p)
		case "GET " + protocol.PathMessages:
			json.NewEncoder(w).Encode(protocol.Messages{Discord: true, List: []history.Message{
				{ID: 3, At: now.Add(-time.Minute), Stack: "50-apps", Title: "h1/50-apps synced <b>", Text: "\n`abc1234` fix \\_x\\_ (Ann)", Footer: "automatic sync", Tone: "good", State: history.Sent},
				{ID: 2, At: now.Add(-2 * time.Minute), Title: "h1: the state of its applications cannot be read", Tone: "bad", State: history.NotSent, Err: "Discord answered 500"},
				{ID: 1, At: now.Add(-3 * time.Minute), Stack: "10-edge", Title: "h1/10-edge drifted from Git", Tone: "warn", State: history.Waiting},
			}})
		case "GET " + protocol.PathSettings:
			json.NewEncoder(w).Encode(protocol.Settings{Agent: "v1", Compose: "5.0.1", Dir: "/docker/compose", Data: "/data", Branch: "main", Poll: "1m0s", Discord: true,
				WebURL: "https://cd.example.com/apps/up", File: protocol.SettingsFile{Path: ".cd/mizusaki.json", Commit: "abcdef1234567",
					Manual: []protocol.Pattern{{Pattern: "*/10-*", Stacks: []string{"10-edge"}}}, Auto: []protocol.Pattern{{Pattern: "up/90-*"}},
					Windows: []protocol.Window{{From: "00:50", To: "01:30", Zone: "Asia/Seoul", On: true}}}})
		case "POST /api/v1/stacks/60-new/sync":
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(protocol.Error{Error: "a sync of 50-apps is running on this host"})
		case "GET /api/v1/stacks/50-apps/history":
			json.NewEncoder(w).Encode([]history.Run{
				{ID: "r2", Stack: "50-apps", User: "Ann", From: "aaaaaaaaaa", To: "bbbbbbbbbb", Started: now.Add(-time.Hour), Finished: now.Add(-59 * time.Minute), Result: history.Failed, Err: "`docker compose -f ./50-apps/docker-compose.yml up -d` exited with code 1"},
				{ID: "r1", Stack: "50-apps", User: "Bob", From: "9999999999", To: "aaaaaaaaaa", Target: "aaaaaaaaaa", Started: now.Add(-2 * time.Hour), Finished: now.Add(-2*time.Hour + 42*time.Second), Result: history.Succeeded, Recreated: []string{"a", "c"},
					Commit: &history.Commit{ID: "aaaaaaaaaa", Author: "Ann <ann>", Time: now.Add(-3 * time.Hour), Subject: "feat: <b>x</b>"}},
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
		{"/", 200, []string{`hx-get="/list" hx-include="#filters"`, `id="filters"`, `<option value="">All</option><option>up</option><option>down</option>`, `value="list" checked`,
			`href="/?host=up" id="side-host-up"><span`, `href="/" aria-current="page"`, "/static/home.js?v=v1", `id="cards"`, `id="side-hosts"`}, []string{"selected", "Asking…</span>"}},
		{"/?host=up&sync=OutOfSync&health=Degraded&auto=On&look=1&q=a%20b&view=tiles", 200, []string{`<option selected>up</option>`, `<option selected>OutOfSync</option>`,
			`<option selected>Degraded</option>`, `<option value="On" selected>On</option>`, `name="look" value="1" checked`, `value="a b"`, `value="tiles" checked`,
			`href="/?host=up" id="side-host-up" aria-current="true"`, "<title>up · mizusaki", `href="/?auto=On&amp;health=Degraded&amp;host=up&amp;look=1&amp;q=a&#43;b&amp;sync=OutOfSync&amp;view=tiles"`},
			[]string{`href="/" aria-current`, `value="list" checked`}},
		{"/?sync=nope&view=nope", 200, []string{`value="list" checked`}, []string{"selected"}},
		{"/?host=nope", 404, []string{"no host of that name"}, nil},
		{"/list", 200, []string{
			// up answers; down does not.
			"<h2>up</h2>", "checkout <code>aaaaaaa</code>", "2 behind main", "Compose 5.7.1", "4 apps", "sync window 00:50-01:30 Asia/Seoul",
			"<h2>down</h2>", "not answering", "the agent cannot be reached",
			// The rows.
			`<a href="/apps/up/50-apps">50-apps</a>`, "the last sync failed", "1 file changed in Git, not on the host yet", "a: configuration differs", "and 3 more",
			"new in Git, not on the host yet", "no value for HOST", `&#43;1 not in Git`, "<code>bbbbbbb</code> <span class=\"muted small\" title=\"fix: &lt;i&gt;y&lt;/i&gt;\">fix: &lt;i&gt;y&lt;/i&gt;</span>",
			"1h ago", "Failed by Ann", ">prune<", ">manual<", "Automatic sync paused by Ann 1h ago", ">Paused<", "never synced",
			// The summary, the tip of Git and the sidebar, out of band.
			`id="cards" hx-swap-oob="true"`, `<div class="big">4</div>`, "5 services on 1 host", "1 host not answering", `Needs a look <span class="badge bad">3</span>`,
			`href="/?sync=OutOfSync" data-f="sync" data-v="OutOfSync" class=""><span class="sw k-warn"></span>OutOfSync <b>2</b>`,
			`<rect class="k-warn" x="0.000" width="50.000" height="8"><title>2 OutOfSync</title></rect><rect class="k-good" x="50.000" width="25.000"`,
			`data-v="Missing" class=""><span class="sw k-warn"></span>Missing <b>1</b>`, `data-v="Completed" class=" zero">`, `data-v="Paused" class=""><span class="sw k-warn"></span>Paused <b>1</b>`,
			`data-v="Off" class=""><span class="sw k-none"></span>Off <b>2</b>`,
			`id="git-tip" hx-swap-oob="true"><span class="chip" title="Bob: fix: &lt;i&gt;y&lt;/i&gt;">Git main <code>bbbbbbb</code> 2h ago`,
			`id="side-hosts" aria-label="Hosts" hx-swap-oob="true"`, `<span class="dot warn" aria-hidden="true"></span><span class="hn">up</span><span class="count" title="3 applications need a look">3</span>`,
			`<span class="dot bad" aria-hidden="true"></span><span class="hn">down</span><span class="count" title="The agent does not answer">!</span>`},
			[]string{"finished and removed", "<html", "class=\"tiles\"", "No application matches", " shown</p>"}},
		{"/list?view=tiles", 200, []string{`<div class="tiles">`, `<article class="tile t-bad">`, `<article class="tile t-good">`, `<article class="tile t-warn">`, `<article class="tile t-none">`,
			`href="/apps/up/50-apps?node=sync"`, `<dt>Target</dt><dd>main <code>bbbbbbb</code></dd>`}, []string{`href="/apps/up/10-edge?node=sync"`, "<table"}},
		{"/list?sync=OutOfSync", 200, []string{"2 of 4 apps", `<div class="big">4</div>`, "5 services on 1 host, 2 shown", `href="/" data-f="sync" data-v="OutOfSync" class="on" aria-current="true"`,
			`data-v="Synced" class=""><span class="sw k-good"></span>Synced <b>1</b>`, `data-v="Degraded" class=""><span class="sw k-bad"></span>Degraded <b>1</b>`,
			`data-v="Healthy" class=" zero"><span class="sw k-good"></span>Healthy <b>0</b>`, `Needs a look <span class="badge bad">3</span>`},
			[]string{`<a href="/apps/up/10-edge">`, `<a href="/apps/up/70-odd">`}},
		{"/list?q=PROXY", 200, []string{`<a href="/apps/up/10-edge">`, "1 of 4 apps"}, []string{`<a href="/apps/up/50-apps">`}},
		{"/list?look=1", 200, []string{"3 of 4 apps", `class="btn small on" href="/" data-f="look"`}, []string{`<a href="/apps/up/10-edge">`}},
		{"/list?host=up&sync=Synced&health=Degraded&view=tiles", 200, []string{"No application matches these filters", `<a href="/?view=tiles" data-clear>`,
			`href="/?host=up" id="side-host-up" aria-current="true"`}, []string{"<h2>down</h2>", "<h2>up</h2>"}},
		{"/list?host=down", 200, []string{"<h2>down</h2>", "1 host not answering", `<div class="big">0</div>`}, []string{"<h2>up</h2>", "No application matches"}},
		{"/list?sync=nope&host=nope&health=nope&auto=nope", 200, []string{`<div class="big">4</div>`, "<h2>up</h2>", "<h2>down</h2>"}, nil},
		{"/apps/up/50-apps", 200, []string{`hx-get="/apps/up/50-apps/status"`, `hx-get="/apps/up/50-apps/diff"`, `<a href="/?host=up">up</a>`, `data-base="/apps/up/50-apps"`,
			`id="tree-pane"`, `id="drawer"`, "/static/tree.js?v=v1"}, nil},
		{"/", 200, nil, []string{"tree.js"}},
		{"/apps/nope/50-apps", 404, nil, nil},
		{"/apps/up/50-apps/status", 200, []string{"up for 3s", "former", "0123456789ab", "feat: &lt;b&gt;x&lt;/b&gt;", "Ann", `data-node="svc/a"`,
			// The status panel: what is not healthy, the commit Git has and the last sync.
			"<b>b</b>: Degraded, its health check fails", "from main (<code>bbbbbbb</code>)", "Automatic sync is on", "Prune is on.",
			"<b>Bob</b>: fix: &lt;i&gt;y&lt;/i&gt;", "Sync failed", "to <code>bbbbbbb</code>", "asked by Ann", "<code>r2</code>",
			// The tree, out of band.
			`id="tree-src" hidden hx-swap-oob="true"`, `data-key="app" data-parent=""`, `data-key="svc/a" data-parent="app"`,
			`data-key="ctr/a/aaaaaaaaaaaa" data-parent="svc/a" data-name="a-1"`, `data-name="cccccccccccc"`, ">2 restarts<", ">4d<",
			`data-key="file/a//etc/a" data-parent="svc/a" data-name="conf"`, ">3 files<", ">1 changed<", `data-key="file/b//b.yml" data-parent="svc/b" data-name="b.yml"`,
			`data-key="orphan/0123456789ab" data-parent="app" data-name="former-1"`, ">not in Git<", `id="svc-list" class="list-only" hx-swap-oob="true"`},
			[]string{"<b>x", "<i>y", `data-key="file/a//d"`, `data-key="file/b//srv"`, `data-key="file/b//repo"`}},
		{"/apps/up/50-apps/node?key=app", 200, []string{"Application", "<h2>50-apps</h2>", "itself after each fetch, with prune", "the last sync failed"}, nil},
		{"/apps/up/50-apps/node?key=svc/web", 200, []string{"<h2>web</h2>", `data-tab="Events"`, `data-pane="Events" hidden`, "app:${TAG}", "health_status: unhealthy",
			"<code>0123456789ab</code>", "docker logs 0123456789ab"}, nil},
		{"/apps/up/50-apps/node?key=ctr/web/0123456789ab", 200, []string{"Container of web", "<h2>web-2</h2>", "ran out of memory", "exit code 137"}, nil},
		{"/apps/up/50-apps/node?key=ctr/web/ffffffffffff", 200, []string{"That container is gone."}, nil},
		{"/apps/up/50-apps/node?key=file/web//x", 200, []string{"File mounted by web", "<code>../deploy/${TOKEN}</code>", "<span class=\"badge warn\">1 file</span>"}, []string{`data-tab=`}},
		{"/apps/up/50-apps/node?key=file/web//nope", 200, []string{"That mount is gone."}, nil},
		{"/apps/up/50-apps/node?key=orphan/0123456789ab", 200, []string{"Container of no service", "<h2>former-1</h2>", "The next sync removes it"}, nil},
		{"/apps/up/50-apps/node?key=svc/nope", 200, []string{"no such application or service"}, nil},
		{"/apps/up/50-apps/node?key=nope", 200, []string{"Nothing in the tree goes by that name."}, nil},
		{"/apps/down/50-apps/node?key=app", 200, []string{"cannot be reached"}, nil},
		{"/apps/up/50-apps/services/web", 200, []string{`hx-get="/apps/up/50-apps/services/web/detail"`, `<a href="/apps/up/50-apps">50-apps</a>`}, nil},
		{"/apps/up/50-apps/services/web/detail", 200, []string{"app:${TAG}", "../deploy/${TOKEN}", "2 files", "1 file", "ran out of memory", "docker logs 0123456789ab",
			"exit code 137", "health_status: unhealthy", "not there", "sha256:aaaabbbbcccc", "took 1.5s", "<code>TOKEN</code>"}, nil},
		{"/apps/up/50-apps/services/nope/detail", 200, []string{"no such application or service"}, nil},
		{"/apps/up/10-edge/status", 200, []string{`data-name="init-1"`, ">completed<"}, []string{">exited<"}},
		{"/apps/up/60-new/status", 200, []string{"in Git only"}, nil},
		{"/apps/up/nope/status", 200, []string{"no such application"}, nil},
		{"/apps/down/50-apps/status", 200, []string{"cannot be reached"}, nil},
		{"/apps/up/50-apps/diff", 200, []string{"h/50-apps/x", `<span class="del">--- a &lt;script&gt;`, "new binary", "mode 100644 to 100755", "2 more files changed too", "have=" + diffKey(fakeDiff)}, []string{"<script>", "index 1..2"}},
		{"/apps/up/50-apps/diff?have=" + diffKey(fakeDiff), 204, nil, nil},
		{"/apps/up/50-apps/diff?have=" + diffKey(protocol.Diff{Text: diffText}), 200, []string{"h/50-apps/x"}, nil},
		{"/apps/up/%3Cscript%3E", 200, []string{"&lt;script&gt;"}, []string{"<script>"}},
		{"/notifications", 200, []string{`hx-get="/notifications/up"`, `hx-get="/notifications/down"`, `href="/notifications" aria-current="page"`}, []string{`href="/" aria-current`}},
		{"/notifications/up", 200, []string{"3 messages", `href="/apps/up/50-apps">h1/50-apps synced &lt;b&gt;</a>`, "<br><code>abc1234</code> fix _x_ (Ann)", "automatic sync",
			`class="badge good">sent`, `class="badge bad">not sent`, "Discord answered 500", `class="message warn"`, "waiting", "1m ago"}, []string{"<b>", `\_`, "Discord off"}},
		{"/notifications/down", 200, []string{"the agent cannot be reached"}, []string{"message"}},
		{"/settings", 200, []string{`href="/settings" aria-current="page"`, "none: anyone who reaches", `hx-get="/settings/parts"`, `<section class="group" id="host-up">`,
			`<td>up</td><td><code>http://127.0.0.1`}, []string{`hx-get="/settings/up"`}},
		// One answer of each agent shows the repository's part and, out of
		// band, every host's part.
		{"/settings/parts", 200, []string{"Repository", "<code>.cd/mizusaki.json</code> at <code>abcdef1</code>", "<code>*/10-*</code>", "<code>up/10-edge</code>",
			"<code>up/90-*</code>", "on now", "down: the agent cannot be reached", "read by up",
			`<section class="group" id="host-up" hx-swap-oob="true">`, "follows <code>main</code>", "every 1m0s", "Compose 5.0.1",
			"the <code>.env</code> in each application", "https://cd.example.com/apps/up",
			`<section class="group" id="host-down" hx-swap-oob="true">`}, nil},
		{"/settings/up", 404, nil, nil},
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
	if w := get(h, "/list"); w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" || w.Header().Get("HX-Replace-Url") != "" {
		t.Errorf("headers %v", w.Header())
	}
	// From the page, the list puts its filters in the address (R51).
	r := httptest.NewRequest("GET", "/list?sync=OutOfSync&q=x&view=list&host=", nil)
	r.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if got := w.Header().Get("HX-Replace-Url"); got != "/?q=x&sync=OutOfSync" {
		t.Errorf("HX-Replace-Url %q", got)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/list", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("a POST got %d", w.Code)
	}
}

// TestSignIn asks for every page without a session.
func TestSignIn(t *testing.T) {
	a := auth.New(auth.Settings{PublicURL: "https://m.example.com", Issuer: "http://127.0.0.1:1", ClientID: "m", ClientSecret: "s", Group: "g",
		GroupsClaim: "groups", Scopes: []string{"openid"}, SessionKey: []byte(strings.Repeat("k", 32))}, nil)
	h := pages(t, a)
	for _, path := range []string{"/", "/list", "/list?host=nope", "/side", "/side?host=up", "/apps/up/50-apps", "/apps/up/50-apps/status", "/apps/up/50-apps/diff", "/nope",
		"/notifications", "/notifications/up", "/settings", "/settings/parts"} {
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

// The settings page shows how people sign in, and no secret of it (R43).
func TestSettingsSignIn(t *testing.T) {
	a := auth.New(auth.Settings{PublicURL: "https://m.example.com", Issuer: "https://id.example.com/app", ClientID: "m", ClientSecret: "clientsecretvalue", Group: "admins",
		GroupsClaim: "groups", Scopes: []string{"openid"}, SessionKey: []byte(strings.Repeat("sessionkey", 4))}, nil)
	ag, err := server.NewAgent("up", "http://192.0.2.1:7788", "agenttokenvalue0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Agents: []*server.Agent{ag}, Auth: a, Version: "v1", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.settings(w, httptest.NewRequest("GET", "/settings", nil))
	body := w.Body.String()
	for _, want := range []string{`Issuer</th><td><code>https://id.example.com/app</code>`, `Allowed group</th><td><code>admins</code>`, "<code>https://m.example.com</code>", "<td>up</td><td><code>http://192.0.2.1:7788</code>"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q", want)
		}
	}
	for _, secret := range []string{"clientsecretvalue", "sessionkey", "agenttokenvalue"} {
		if strings.Contains(body, secret) {
			t.Errorf("%q shows", secret)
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
	host := body(get(h, "/list"))
	for _, want := range []string{"sync window 00:50-01:30 Asia/Seoul", ">On<", ">prune<", ">Paused<", "Automatic sync paused by Ann"} {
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
	if !strings.Contains(st, `data-node="sync"`) || !strings.Contains(st, `data-node="op"`) {
		t.Errorf("no sync button: %s", st)
	}
	if st := body(get(h, "/apps/up/10-edge/status")); strings.Contains(st, `data-node="sync"`) || !strings.Contains(st, "is manual: bring it up on the host") {
		t.Errorf("a manual application: %s", st)
	}
	if host := body(get(h, "/list")); !strings.Contains(host, "the last sync failed: `docker compose -f ./50-apps/docker-compose.yml up -d` exited with code 1") || !strings.Contains(host, ">manual<") {
		t.Errorf("host page: %s", host)
	}

	// A sync is asked from the Sync panel. A POST without it, or with a form
	// that cannot be read whole, syncs nothing: what it leaves out can be
	// what keeps it a dry run.
	if w := post(h, "/apps/up/50-apps/sync", "same-origin"); w.Code != http.StatusBadRequest || len(asked) != 0 {
		t.Errorf("a POST without the panel: %d, asked %+v", w.Code, asked)
	}
	big := "panel=1&dry_run=1&shown=a&services=a&x=" + strings.Repeat("a", 70<<10)
	if w := postForm(h, "/apps/up/50-apps/sync", "same-origin", big); w.Code != http.StatusRequestEntityTooLarge || len(asked) != 0 {
		t.Errorf("a form too big: %d, asked %+v", w.Code, asked)
	}
	form := "panel=1&shown=a&shown=b&shown=c&services=a&services=b&services=c"
	w := postForm(h, "/apps/up/50-apps/sync", "same-origin", form)
	if w.Code != 200 || !strings.Contains(body(w), "Sync status") || w.Header().Get("HX-Trigger") != "synced" {
		t.Errorf("sync: %d %v %s", w.Code, w.Header(), body(w))
	}
	if len(asked) != 1 || asked[0].User != "anonymous" || asked[0].Services != nil {
		t.Errorf("the agent was asked %+v", asked)
	}
	if w := postForm(h, "/apps/up/50-apps/sync", "cross-site", form); w.Code != http.StatusForbidden || len(asked) != 1 {
		t.Errorf("a POST from another site: %d, asked %d times", w.Code, len(asked))
	}
	if w := postForm(h, "/apps/up/60-new/sync", "same-origin", "panel=1"); !strings.Contains(body(w), "The sync did not start: a sync of 50-apps is running on this host") {
		t.Errorf("refused: %s", body(w))
	}
	if w := postForm(h, "/apps/down/50-apps/sync", "same-origin", form); !strings.Contains(body(w), "cannot be reached") {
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

// History lists the syncs the agent keeps, with the commit each deployed and
// the command that rolls the stack back, and opens one in Sync status (R52,
// R53).
func TestHistoryPanel(t *testing.T) {
	h := pages(t, nil)
	body := func(w *httptest.ResponseRecorder) string { return w.Body.String() }
	if st := body(get(h, "/apps/up/50-apps/status")); !strings.Contains(st, `data-node="history"`) {
		t.Errorf("no History button: %s", st)
	}
	hist := body(get(h, "/apps/up/50-apps/node?key=history"))
	for _, want := range []string{
		"History and rollback", `data-node="op/r2"`, `data-node="op/r1"`, "Failed", "Succeeded",
		"<code>aaaaaaa</code> → <code>bbbbbbb</code>", "<code>9999999</code> → <code>aaaaaaa</code>",
		"Ann &lt;ann&gt;", "feat: &lt;b&gt;x&lt;/b&gt;", "No author and message were kept for this sync.",
		// r1 deployed aaaaaaa until r2 moved the checkout, an hour later.
		"Active for</span><span>1h 59m</span>",
		"git restore --source=9999999999 --staged --worktree -- 50-apps &amp;&amp;\n  git commit -m &#39;Roll 50-apps back to 9999999&#39; -- 50-apps",
		`data-copy="restore-r1"`, `data-poll="0"`,
	} {
		if !strings.Contains(hist, want) {
			t.Errorf("History has no %q: %s", want, hist)
		}
	}
	// A failed sync deploys nothing and offers no roll back.
	if n := strings.Count(hist, "Roll back to"); n != 1 {
		t.Errorf("%d roll backs, want 1: %s", n, hist)
	}
	op := body(get(h, "/apps/up/50-apps/node?key=op/r1"))
	for _, want := range []string{"Sync status", `data-node="history"`, "Bob", "<code>9999999</code> → <code>aaaaaaa</code>", "Succeeded"} {
		if !strings.Contains(op, want) {
			t.Errorf("Sync status of r1 has no %q: %s", want, op)
		}
	}
	if op := body(get(h, "/apps/up/50-apps/node?key=op/gone")); !strings.Contains(op, "The agent no longer keeps that sync") {
		t.Errorf("a sync no longer kept: %s", op)
	}
	if hist := body(get(h, "/apps/up/10-edge/node?key=history")); !strings.Contains(hist, "10-edge was never synced.") {
		t.Errorf("no syncs: %s", hist)
	}
}

func TestHistoryEntries(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	runs := []history.Run{
		{ID: "4", Stack: "s", From: "c", Started: now.Add(-time.Minute), Result: history.Running},
		{ID: "3", Stack: "s", From: "b", To: "c", Started: now.Add(-3 * time.Hour), Finished: now.Add(-2 * time.Hour), Result: history.Succeeded},
		{ID: "2", Stack: "s", From: "b", To: "b", Started: now.Add(-5 * time.Hour), Finished: now.Add(-4 * time.Hour), Result: history.Unchanged},
		{ID: "1", Stack: "s", From: "a", To: "b", Started: now.Add(-50 * time.Hour), Finished: now.Add(-49 * time.Hour), Result: history.Succeeded},
	}
	got := historyEntries(runs, "h1/s", now)
	if got[0].Deployed || got[0].Restore != "" || got[0].Took != time.Minute {
		t.Errorf("a sync that runs: %+v", got[0])
	}
	// The newest that moved the checkout is deployed until now, the one
	// before until the next moved it.
	if !got[1].Deployed || got[1].Active != 2*time.Hour || got[2].Deployed || !got[3].Deployed || got[3].Active != 47*time.Hour {
		t.Errorf("active: %+v", got)
	}
	if got[3].Restore != "git restore --source=a --staged --worktree -- h1/s &&\n  git commit -m 'Roll s back to a' -- h1/s" {
		t.Errorf("restore: %q", got[3].Restore)
	}
	for in, want := range map[string]string{"h1/50-apps": "h1/50-apps", "my stack": "'my stack'", "it's": `'it'\''s'`, "": "''"} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
	for d, want := range map[time.Duration]string{42 * time.Second: "42s", 59 * time.Minute: "59m", 3*time.Hour + 4*time.Minute: "3h 4m", 50 * time.Hour: "2d 2h"} {
		if got := spell(d); got != want {
			t.Errorf("spell(%v) = %q, want %q", d, got, want)
		}
	}
}

// The notifications page shows every message an agent keeps.
func TestNotificationsAll(t *testing.T) {
	var list []history.Message
	for i := history.KeepMessages; i > 0; i-- {
		list = append(list, history.Message{ID: int64(i), Title: "m", Tone: "warn", State: history.Kept})
	}
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		json.NewEncoder(w).Encode(protocol.Messages{List: list})
	}))
	t.Cleanup(agent.Close)
	ag, err := server.NewAgent("up", agent.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Agents: []*server.Agent{ag}, Version: "v1", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	body := get(s.Handler(), "/notifications/up").Body.String()
	if n := strings.Count(body, `class="message warn"`); n != len(list) || !strings.Contains(body, "200 messages") {
		t.Errorf("shown %d of %d", n, len(list))
	}
}

// TestReview1 holds what the first cross-verification of U1 found.
func TestReview1(t *testing.T) {
	h := pages(t, nil)
	body := func(path string) string { return get(h, path).Body.String() }

	// 1: a sync that changed nothing is done.
	edit = func(r *protocol.Report) {
		r.Stacks[1].Last = &history.Run{ID: "r3", Stack: "50-apps", User: "Ann", To: "bbbbbbbbbb", Started: now.Add(-time.Minute), Finished: now, Result: history.Unchanged}
	}
	if st := body("/apps/up/50-apps/status"); !strings.Contains(st, "Sync OK") || strings.Contains(st, ">Syncing<") || !strings.Contains(st, "Nothing had to change.") {
		t.Errorf("1: an unchanged sync: %s", st)
	}
	edit = nil

	// 5: a file goes by the target it is mounted on, not by its place in the list.
	st := body("/apps/up/50-apps/status")
	if !strings.Contains(st, `data-key="file/a//etc/a"`) || !strings.Contains(st, `data-key="file/b//b.yml"`) {
		t.Errorf("5: file keys: %s", st)
	}
	if p := body("/apps/up/50-apps/node?key=" + url.QueryEscape("file/web//x")); !strings.Contains(p, "<code>../deploy/${TOKEN}</code>") {
		t.Errorf("5: the panel of a file by its target: %s", p)
	}

	// 8: an application that is gone takes its tree and list with it.
	if st := body("/apps/up/nope/status"); !strings.Contains(st, `<div id="tree-src" hidden hx-swap-oob="true"></div>`) || !strings.Contains(st, `<div id="svc-list" class="list-only" hx-swap-oob="true"></div>`) {
		t.Errorf("8: a gone application: %s", st)
	}
	if st := body("/apps/down/50-apps/status"); strings.Contains(st, "hx-swap-oob") {
		t.Errorf("8: a host that does not answer keeps what the page shows: %s", st)
	}

	// 12: a container shows whether it is the one the files describe.
	if !strings.Contains(st, `data-name="a-1"`) || !regexp.MustCompile(`data-name="a-1"[^>]*>.*?class="ico s-out"`).MatchString(st) {
		t.Errorf("12: the sync of a container: %s", st)
	}

	// 13: a container's panel goes by the same name as its node.
	if p := body("/apps/up/50-apps/node?key=ctr/web/0123456789ab"); !strings.Contains(p, "<h2>web-2</h2>") {
		t.Errorf("13: the title of a container's panel: %s", p)
	}

	// 14: a container of no service shows what Docker says of it, and its events.
	p := body("/apps/up/50-apps/node?key=orphan/0123456789ab")
	for _, want := range []string{"<h2>former-1</h2>", "exit code 3", "sha256:999988887777", `data-tab="Events"`, ">die<"} {
		if !strings.Contains(p, want) {
			t.Errorf("14: the panel of a container of no service has no %q: %s", want, p)
		}
	}
	if p := body("/apps/up/50-apps/node?key=ctr/web/0123456789ab"); !strings.Contains(p, `data-node="svc/web"`) {
		t.Errorf("14: a container's panel leads to its service: %s", p)
	}

	// 16: the whole message of a commit is at hand.
	edit = func(r *protocol.Report) {
		r.Commits["bbbbbbbbbb"] = git.Commit{ID: "bbbbbbbbbb", Author: "Bob", Time: now, Subject: "fix: y", Body: "Why it had to change."}
	}
	if st := body("/apps/up/50-apps/status"); !strings.Contains(st, "Why it had to change.") {
		t.Errorf("16: the body of a commit: %s", st)
	}
	edit = nil
}

// TestReview2 holds what the second cross-verification of U1 found.
func TestReview2(t *testing.T) {
	h := pages(t, nil)
	// 14: a container's Summary has what its service is wired to as well.
	if p := get(h, "/apps/up/50-apps/node?key=ctr/web/0123456789ab").Body.String(); !strings.Contains(p, "app:${TAG}") || !strings.Contains(p, "../deploy/${TOKEN}") {
		t.Errorf("14: %s", p)
	}
}

// The Sync panel takes options (R45), runs a dry run (R47), asks to confirm
// prune and force, and opens Sync status once the sync started (R46).
func TestSyncPanel(t *testing.T) {
	h := pages(t, nil)
	body := func(w *httptest.ResponseRecorder) string { return w.Body.String() }
	has := func(what, text string, want ...string) {
		t.Helper()
		for _, s := range want {
			if !strings.Contains(text, s) {
				t.Errorf("%s has no %q: %s", what, s, text)
			}
		}
	}
	all := "panel=1&shown=a&shown=b&shown=c&services=a&services=b&services=c"

	panel := body(get(h, "/apps/up/50-apps/node?key=sync"))
	has("panel", panel, "Synchronizing up/50-apps from main in Git", `name="prune" value="1" checked`, `value="a" data-out="1" checked`, `value="b" checked`,
		`name="shown" value="c"`, `name="commit" value="`,
		`value="c" data-out="1" checked`, "changes in Git", `data-pick="out"`, `data-poll="0"`, `name="dry_run"`, `name="force"`)
	one := body(get(h, "/apps/up/50-apps/node?key=sync/a"))
	has("panel for a", one, `value="a" data-out="1" checked`, "Only the chosen services are synced.")
	if strings.Contains(one, `value="b" checked`) {
		t.Errorf("b is ticked in the panel for a: %s", one)
	}
	if manual := body(get(h, "/apps/up/10-edge/node?key=sync")); !strings.Contains(manual, "is manual: bring it up on the host") || strings.Contains(manual, "<form") {
		t.Errorf("the panel of a manual application: %s", manual)
	}

	if w := postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&prune=1"); !strings.Contains(body(w), "Choose at least one service.") || len(asked) != 0 {
		t.Errorf("no service: %s, asked %+v", body(w), asked)
	}
	if w := postForm(h, "/apps/up/50-apps/sync", "cross-site", all); w.Code != http.StatusForbidden || len(asked) != 0 {
		t.Errorf("a POST from another site: %d", w.Code)
	}

	dry := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1&dry_run=1"))
	has("dry run", dry, "Dry run", "Nothing was changed.", "<b>recreate it</b>", "leave it: not chosen", "Prune removes", "former-1", "feat: x", "h/50-apps/x",
		"2 more files changed too", `<input type="hidden" name="prune" value="1">`, `<input type="hidden" name="commit" value="bbbbbbbbbb">`, `name="shown" value="b"`)
	if r := asked[len(asked)-1]; !r.DryRun || r.Prune == nil || !*r.Prune || r.Services != nil || r.User != "anonymous" {
		t.Errorf("dry run asked %+v", r)
	}

	n := len(asked)
	confirm := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1"))
	has("prune to confirm", confirm, "Prune 1 container?", "former-1", `name="confirm"`)
	if len(asked) != n+1 || !asked[n].DryRun {
		t.Errorf("confirming prune asked %+v", asked[n:])
	}
	if wrong := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1&confirm=yes")); !strings.Contains(wrong, "Type prune to remove them.") {
		t.Errorf("a wrong word: %s", wrong)
	}
	// A form that did not come from the question gets it: one with no
	// commit, or that does not name what prune removes.
	n = len(asked)
	for _, form := range []string{all + "&prune=1&confirm=prune", all + "&prune=1&confirm=prune&commit=bbbbbbbbbb", all + "&prune=1&confirm=prune&removes=former-1"} {
		if again := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", form)); !strings.Contains(again, "Prune 1 container?") {
			t.Errorf("%s: %s", form, again)
		}
	}
	if slices.ContainsFunc(asked[n:], func(r protocol.SyncRequest) bool { return !r.DryRun }) {
		t.Errorf("a sync started without the question: %+v", asked[n:])
	}
	w := postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1&confirm=prune&commit=bbbbbbbbbb&removes=former-1")
	has("started", body(w), "Sync status", "Take the host&#39;s lock", `data-poll="1000"`)
	if !strings.Contains(w.Header().Get("HX-Trigger-After-Swap"), `"mizusaki-open": "op"`) || w.Header().Get("HX-Trigger") != "synced" {
		t.Errorf("HX-Trigger %q, after the swap %q", w.Header().Get("HX-Trigger"), w.Header().Get("HX-Trigger-After-Swap"))
	}
	if r := asked[len(asked)-1]; r.DryRun || r.Prune == nil || !*r.Prune || r.Force || r.Services != nil || !r.Checked || !slices.Equal(r.Removes, []string{"former-1"}) || r.Commit != "bbbbbbbbbb" {
		t.Errorf("sync asked %+v", r)
	}

	n = len(asked)
	if force := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&force=1&services=a")); !strings.Contains(force, "Synchronize with force?") || len(asked) != n {
		t.Errorf("force to confirm: %s, asked %+v", force, asked[n:])
	}
	if again := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&force=1&forced=1&services=a")); !strings.Contains(again, "Synchronize with force?") || len(asked) != n {
		t.Errorf("force with no commit: %s, asked %+v", again, asked[n:])
	}
	postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&force=1&forced=1&services=a&commit=bbbbbbbbbb")
	if r := asked[len(asked)-1]; !r.Force || r.Prune == nil || *r.Prune || !slices.Equal(r.Services, []string{"a"}) || r.Checked {
		t.Errorf("forced sync of a asked %+v", r)
	}
	// What the panel showed decides what all is, not the status of now: with
	// no service in it, a sync of a is still a sync of a alone.
	edit = func(r *protocol.Report) {
		for i := range r.Stacks {
			if r.Stacks[i].Name == "50-apps" {
				r.Stacks[i].Services = nil
			}
		}
	}
	postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&force=1&forced=1&shown=a&shown=b&shown=c&services=a&commit=bbbbbbbbbb")
	if r := asked[len(asked)-1]; !r.Force || !slices.Equal(r.Services, []string{"a"}) || r.Commit != "bbbbbbbbbb" {
		t.Errorf("forced sync of a, with no service in the status, asked %+v", r)
	}
	edit = nil

	// When the services in Git cannot be cut out, prune asks to confirm
	// even with nothing it is known to remove.
	editPlan = func(p *protocol.Plan) { p.Removes, p.Unsure = nil, true }
	n = len(asked)
	unsure := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1"))
	has("prune, unsure", unsure, "Prune?", "which more containers prune removes is not known", `name="confirm"`, `name="unsure" value="1"`)
	if len(asked) != n+1 || !asked[n].DryRun {
		t.Errorf("prune, unsure, asked %+v", asked[n:])
	}
	if again := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1&confirm=prune&commit=bbbbbbbbbb")); !strings.Contains(again, "Prune?") {
		t.Errorf("unsure, not said so: %s", again)
	}
	postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&prune=1&confirm=prune&commit=bbbbbbbbbb&unsure=1")
	if r := asked[len(asked)-1]; r.DryRun || r.Checked {
		t.Errorf("unsure, confirmed, asked %+v", r)
	}
	editPlan = nil

	// Git moved since the panel showed its commit: the question to confirm
	// says so, and goes by the new one.
	editPlan = func(p *protocol.Plan) { p.To, p.Removes = "cccccccccc", nil }
	moved := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&force=1&prune=1&shown=a&shown=b&shown=c&services=a&commit=bbbbbbbbbb"))
	has("Git moved", moved, "Synchronize with force?", "Git has <code>ccccccc</code> now, not <code>bbbbbbb</code>", `name="commit" value="cccccccccc"`)
	// Commits that leave the application as it was are not said to change
	// nothing.
	editPlan = func(p *protocol.Plan) { p.Commits, p.Behind = nil, 2 }
	none := body(postForm(h, "/apps/up/50-apps/sync", "same-origin", all+"&dry_run=1"))
	has("commits that add up to nothing", none, "Together they leave the files of 50-apps as they are")
	editPlan = nil

	op := body(get(h, "/apps/up/50-apps/node?key=op"))
	has("Sync status", op, "Sync status", "Failed", "This sync ran before mizusaki kept the steps of a sync.", `data-poll="10000"`)
	edit = func(r *protocol.Report) {
		r.Syncing = &history.Run{ID: "r4", Stack: "50-apps", User: "Ann", Started: now.Add(-3 * time.Second), Result: history.Running,
			Options: history.Options{Prune: true, Services: []string{"a"}},
			Steps: []history.Step{{Name: history.StepLock, State: history.StepDone, Started: now.Add(-3 * time.Second), Finished: now.Add(-3 * time.Second)},
				{Name: history.StepFetch, State: history.StepRunning, Started: now.Add(-2 * time.Second)}}}
	}
	running := body(get(h, "/apps/up/50-apps/node?key=op"))
	has("Sync status while it runs", running, `data-poll="1000"`, "Fetch from Git", "Take the host&#39;s lock", "prune, a")

	svc := body(get(h, "/apps/up/50-apps/node?key=svc/web"))
	has("a service's tabs", svc, `data-subtab="Live"`, `data-subpane="Desired" hidden`, "image: app:${TAG}", `<span class="del">-    image: app:1`, "<code>h/50-apps/docker-compose.yml</code>",
		"<code>50-apps/docker-compose.yml</code> at <code>bbbbbbb</code>", "web-2", "not known")
}

// A protected service (R58) shows as such, and the panel of a sync of all
// does not offer it.
func TestProtected(t *testing.T) {
	h := pages(t, nil)
	edit = func(r *protocol.Report) {
		r.Stacks[0].Manual, r.Stacks[0].Auto = false, true
		for i := range r.Stacks[0].Services {
			r.Stacks[0].Services[i].Protected = true
		}
		r.Stacks[1].Services[1].Protected = true
	}
	editPlan = func(p *protocol.Plan) { p.Services[1].Protected = true }
	body := func(path string) string { return get(h, path).Body.String() }

	panel := body("/apps/up/50-apps/node?key=sync")
	for _, want := range []string{`<input type="checkbox" disabled>`, `<span>b</span> <span class="tag">protected</span>`, `value="a" data-out="1" checked`, `value="c" data-out="1" checked`} {
		if !strings.Contains(panel, want) {
			t.Errorf("the panel has no %q: %s", want, panel)
		}
	}
	if strings.Contains(panel, `value="b"`) || strings.Contains(panel, "Only the chosen services are synced.") {
		t.Errorf("the panel offers b, or says that some are left out: %s", panel)
	}
	// All that the panel offers is a sync of all.
	postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&shown=a&shown=c&services=a&services=c")
	if len(asked) != 1 || len(asked[0].Services) != 0 {
		t.Errorf("asked %+v", asked)
	}
	if w := postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&dry_run=1&shown=a&shown=c&services=a&services=c"); !strings.Contains(w.Body.String(), "leave it: protected") {
		t.Errorf("dry run: %s", w.Body.String())
	}
	before := edit
	edit = func(r *protocol.Report) { before(r); r.Stacks[1].Services[1].Name = "web" }
	if node := body("/apps/up/50-apps/node?key=svc/web"); strings.Contains(node, `data-node="sync/web"`) || !strings.Contains(node, ">protected</span>") {
		t.Errorf("the panel of web: %s", node)
	}
	edit = before
	// With every service protected, the application is manual.
	if st := body("/apps/up/10-edge/status"); strings.Contains(st, `data-node="sync"`) || strings.Contains(st, "/pause") || !strings.Contains(st, "is manual: bring it up on the host") {
		t.Errorf("protected whole: %s", st)
	}
	s := &Server{now: func() time.Time { return now }}
	r := report()
	edit(&r)
	var tags []string
	for _, n := range s.tree(appView{Stack: r.Stacks[1]}, nil) {
		for _, tag := range n.Tags {
			if tag.Text == "protected" {
				tags = append(tags, n.Key)
			}
		}
	}
	if !slices.Equal(tags, []string{"svc/b"}) {
		t.Errorf("the tree tags %v", tags)
	}

	// The lists say so too, and a stack protected whole is not automatic.
	if list := body("/apps/up/50-apps/status"); !strings.Contains(list, `data-node="svc/b">b</a> <span class="tag"`) || strings.Contains(list, `data-node="svc/a">a</a> <span class="tag"`) {
		t.Errorf("the list of services: %s", list)
	}
	// The map shows it dimmed, as what the filter leaves out.
	if on := body("/list?auto=On"); !strings.Contains(on, ` dim" href="/apps/up/10-edge"`) || strings.Count(on, `"/apps/up/10-edge"`) != 1 {
		t.Errorf("10-edge is listed as automatic: %s", on)
	}

	// A protected container that Git dropped: prune is off in the panel, and
	// asking for it says why it is refused in place of a question.
	edit = func(r *protocol.Report) { r.Stacks[1].Orphans[0].Protected = true }
	editPlan = func(p *protocol.Plan) { p.Refused = "prune would remove former-1, protected" }
	if panel := body("/apps/up/50-apps/node?key=sync"); strings.Contains(panel, `name="prune" value="1" checked`) {
		t.Errorf("prune is ticked: %s", panel)
	}
	asked = nil
	w := postForm(h, "/apps/up/50-apps/sync", "same-origin", "panel=1&prune=1&shown=a&services=a").Body.String()
	if !strings.Contains(w, "Refused: prune would remove former-1, protected") || strings.Contains(w, `name="confirm"`) || len(asked) != 1 || !asked[0].DryRun {
		t.Errorf("prune asked for: %s, asked %+v", w, asked)
	}
	if node := body("/apps/up/50-apps/node?key=orphan/0123456789ab"); !strings.Contains(node, "Prune removes nothing of this application while") {
		t.Errorf("the panel of the container: %s", node)
	}

	// Nor does the rest of the pages say that prune removes one.
	const removes, keeps = "A sync with prune removes its containers.", "It is protected, so prune does not remove its containers"
	const all, not = "A sync removes the containers of services gone from Git", "Prune is on, but a sync removes no container while a protected one"
	for _, protected := range []bool{true, false} {
		edit = func(r *protocol.Report) {
			r.Stacks[1].Prune, r.Stacks[1].Orphans[0].Protected = true, protected
			r.Stacks[1].Services[0].Name, r.Stacks[1].Services[0].Protected = "web", protected
		}
		gone = true
		node, list := body("/apps/up/50-apps/node?key=svc/web"), body("/list")
		gone = false
		if strings.Contains(node, keeps) != protected || strings.Contains(node, removes) == protected {
			t.Errorf("protected %v, Desired: %s", protected, node)
		}
		if strings.Contains(list, not) != protected || strings.Contains(list, all) == protected {
			t.Errorf("protected %v, the list: %s", protected, list)
		}
	}
}
