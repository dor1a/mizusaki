//go:build e2e

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// TestE2EAuto syncs stacks on their own after each fetch (M4): each case of
// its Done when that a machine can check.
func TestE2EAuto(t *testing.T) {
	tooOld(t)
	h := newHost(t)
	const secret = "hunter2-in-env"
	h.write(".env", "TAG=1.37\nTOKEN="+secret+"\n")
	h.write("60-other/docker-compose.yml", "services:\n  a:\n    image: busybox:1.37\n    command: [\"sleep\", \"100000\"]\n    stop_grace_period: 0s\n")
	h.sh("rm -rf /srv/repo.git /tmp/work /data && mkdir -p /srv /data")
	h.sh("git -C .. config user.name t && git -C .. config user.email t@example.com && git -C .. add -A && git -C .. commit -qm two")
	h.sh("git init -q --bare -b main /srv/repo.git && git -C .. remote add origin /srv/repo.git && git -C .. push -qu origin main")
	h.up()
	h.sh("docker compose -f ./60-other/docker-compose.yml up -d")
	h.sh("rm -f 50-apps/.env")

	var logs bytes.Buffer
	c := h.config()
	c.Repo, c.Branch, c.Data, c.Poll = "/srv/repo.git", "main", "/data", time.Hour
	c.EnvFile = filepath.Join(c.Dir, ".env")
	newAPI := func() *API {
		a, err := New(c, h.lookup)
		if err != nil {
			t.Fatal(err)
		}
		api, err := NewAPI(a, c, testToken, slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return api
	}
	api := newAPI()
	srv := httptest.NewServer(api.Handler())
	defer func() { srv.Close() }()
	var said strings.Builder
	call := func(method, path string, in, out any) int {
		t.Helper()
		var body io.Reader
		if in != nil {
			data, _ := json.Marshal(in)
			body = bytes.NewReader(data)
		}
		req, _ := http.NewRequest(method, srv.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set(protocol.VersionHeader, protocol.Version)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		said.Write(data)
		if out != nil {
			json.Unmarshal(data, out)
		}
		return resp.StatusCode
	}
	report := func() protocol.Report {
		t.Helper()
		api.stale.Store(true)
		var r protocol.Report
		if code := call("GET", protocol.PathStatus, nil, &r); code != 200 {
			t.Fatalf("status: %d", code)
		}
		return r
	}
	stack := func(r protocol.Report, name string) status.Stack {
		t.Helper()
		i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == name })
		if i < 0 {
			t.Fatalf("no %s in %+v", name, r.Stacks)
		}
		return r.Stacks[i]
	}
	inGit := func(script string) {
		t.Helper()
		h.sh("rm -rf /tmp/work && git clone -q /srv/repo.git /tmp/work && cd /tmp/work/h1 && " + script +
			" && git add -A && git -c user.name=t -c user.email=t@example.com commit -qm change && git push -q origin main")
	}
	// poll is what the agent does on schedule: fetch, then sync on its own.
	poll := func() {
		t.Helper()
		api.fetch(context.Background())
		api.auto(context.Background())
	}
	runs := func(name string) []history.Run {
		t.Helper()
		var list []history.Run
		call("GET", "/api/v1/stacks/"+name+"/history", nil, &list)
		return list
	}
	tip := func() string { return strings.TrimSpace(h.sh("git --git-dir=/srv/repo.git rev-parse main")) }
	settings := func(json string) string {
		return "mkdir -p ../.cd && echo '" + json + "' > ../.cd/mizusaki.json"
	}
	const auto = `{"auto": ["h1/*"], "manual": ["h1/60-other"], "prune": ["h1/50-apps"]}`
	early := `mkdir -p 40-early && printf 'services:\n  e:\n    image: busybox:1.37\n    command: ["sleep", "100000"]\n    stop_grace_period: 0s\n' > 40-early/docker-compose.yml`

	// 1, 2 and 8. A commit to auto stacks is deployed at the next poll, a new
	// stack included, in the order of the tiers; the manual-only stack only
	// shows OutOfSync.
	inGit(settings(auto) + " && sed -i 's/retries: 1/retries: 2/' 50-apps/docker-compose.yml && " + early +
		" && sed -i 's/100000/100001/' 60-other/docker-compose.yml")
	poll()
	r := report()
	e, apps, other := stack(r, "40-early"), stack(r, "50-apps"), stack(r, "60-other")
	if e.Sync != status.Synced || apps.Sync != status.Synced || !apps.Auto || !apps.Prune {
		t.Fatalf("after a poll: %+v\n%+v", e, apps)
	}
	if e.Last == nil || apps.Last == nil || e.Last.User != AutoUser || apps.Last.User != AutoUser || apps.Last.Target != tip() ||
		!e.Last.Started.Before(apps.Last.Started) || apps.Last.Unsettled {
		t.Errorf("the automatic syncs: %+v\n%+v", e.Last, apps.Last)
	}
	// The run keeps the commit it deployed as Git describes it (R52).
	if c := apps.Last.Commit; c == nil || c.ID != tip() || c.Author != "t" || c.Subject != "change" || c.Time.IsZero() {
		t.Errorf("the commit of the sync: %+v", apps.Last.Commit)
	}
	if other.Sync != status.OutOfSync || !other.Manual || other.Auto || len(runs("60-other")) != 0 {
		t.Errorf("the manual-only stack: %+v", other)
	}

	// 2. A sync that fails is recorded and not started again for that commit.
	inGit("sed -i 's/image: busybox:${TAG}/image: busybox:no-such-tag/' 50-apps/docker-compose.yml")
	poll()
	failed := runs("50-apps")
	if len(failed) == 0 || failed[0].Result != history.Failed || failed[0].Target != tip() || failed[0].User != AutoUser {
		t.Fatalf("a broken image: %+v", failed)
	}
	poll()
	if again := runs("50-apps"); len(again) != len(failed) {
		t.Errorf("a failed sync started again for the same commit: %+v", again[0])
	}
	inGit("sed -i 's/image: busybox:no-such-tag/image: busybox:${TAG}/' 50-apps/docker-compose.yml")
	poll()
	if st := stack(report(), "50-apps"); st.Sync != status.Synced || st.Last.Result == history.Failed {
		t.Errorf("fixed: %+v", st)
	}

	// 3. A container removed by hand comes back.
	gone := h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps --filter label=com.docker.compose.service=checked")
	h.sh("docker rm -f " + gone)
	if st := stack(report(), "50-apps"); st.Sync != status.OutOfSync {
		t.Fatalf("removed by hand: %+v", st)
	}
	poll()
	back := h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps --filter label=com.docker.compose.service=checked")
	if back == "" || back == gone {
		t.Errorf("the container did not come back: %q", back)
	}

	// 4. No automatic sync within a sync window; a manual one works; it starts
	// once the window ends.
	now := time.Now().UTC()
	window := `{"from": "` + now.Add(-time.Hour).Format("15:04") + `", "to": "` + now.Add(time.Hour).Format("15:04") + `", "zone": "UTC"}`
	inGit(settings(`{"auto": ["h1/*"], "manual": ["h1/60-other"], "prune": ["h1/50-apps"], "windows": [`+window+`]}`) +
		" && sed -i 's/retries: 2/retries: 3/' 50-apps/docker-compose.yml")
	before := len(runs("50-apps"))
	poll()
	r = report()
	if r.Window == "" || len(runs("50-apps")) != before || stack(r, "50-apps").Sync != status.OutOfSync {
		t.Errorf("within a window: %q, %d runs", r.Window, len(runs("50-apps")))
	}
	var run history.Run
	if code := call("POST", "/api/v1/stacks/40-early/sync", protocol.SyncRequest{User: "tester"}, &run); code != http.StatusAccepted {
		t.Errorf("a manual sync within a window: %d", code)
	}
	for range 600 {
		if api.syncing.TryLock() {
			api.syncing.Unlock()
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	inGit(settings(auto))
	poll()
	if st := stack(report(), "50-apps"); st.Sync != status.Synced || st.Last.User != AutoUser {
		t.Errorf("after the window: %+v", st)
	}

	// 5. With prune on, the container of a service removed from Git goes.
	inGit("sed -i '/^  watcher:/,/^  init:/{/^  init:/!d}' 50-apps/docker-compose.yml")
	poll()
	if left := h.sh("docker ps -aq --filter label=com.docker.compose.project=50-apps --filter label=com.docker.compose.service=watcher"); left != "" {
		t.Errorf("pruned: the container is still there")
	}
	// With prune off, it stays and shows as a container of no service.
	inGit(settings(`{"auto": ["h1/*"], "manual": ["h1/60-other"]}`) + " && sed -i '/^  checked:/,/^  init:/{/^  init:/!d}' 50-apps/docker-compose.yml")
	poll()
	if st := stack(report(), "50-apps"); st.Sync != status.Synced || len(st.Orphans) != 1 || st.Orphans[0].Service != "checked" {
		t.Errorf("not pruned: %+v", st)
	}
	// With prune on again, a container Compose does not take for one of its
	// own stays; the sync says so and is not started again for the commit.
	h.sh("docker run -d --label com.docker.compose.project=50-apps --label com.docker.compose.service=stray --label com.docker.compose.oneoff=False busybox:1.37 sleep 100000")
	inGit(settings(auto))
	poll()
	st := stack(report(), "50-apps")
	if st.Last == nil || !st.Last.Unsettled || st.Last.User != AutoUser {
		t.Errorf("a stray container: %+v", st.Last)
	}
	before = len(runs("50-apps"))
	poll()
	if len(runs("50-apps")) != before {
		t.Error("a sync that left the stack unsettled started again for the same commit")
	}
	h.sh("docker rm -f $(docker ps -q --filter label=com.docker.compose.service=stray) $(docker ps -aq --filter label=com.docker.compose.service=checked)")

	// 6. A pause outlasts a restart; once started again the stack is synced.
	var pause *history.Pause
	if code := call("POST", "/api/v1/stacks/50-apps/pause", protocol.PauseRequest{Paused: true, User: "tester"}, &pause); code != 200 || pause == nil || pause.User != "tester" {
		t.Fatalf("pause: %d %+v", code, pause)
	}
	inGit("sed -i 's/100000/100002/' 50-apps/docker-compose.yml")
	before = len(runs("50-apps"))
	poll()
	srv.Close()
	api = newAPI()
	srv = httptest.NewServer(api.Handler())
	poll()
	if st := stack(report(), "50-apps"); st.Paused == nil || st.Sync != status.OutOfSync || len(runs("50-apps")) != before {
		t.Errorf("paused: %+v", st)
	}
	if code := call("POST", "/api/v1/stacks/50-apps/pause", protocol.PauseRequest{Paused: false, User: "tester"}, &pause); code != 200 || pause != nil {
		t.Errorf("start again: %d %+v", code, pause)
	}
	poll()
	if st := stack(report(), "50-apps"); st.Paused != nil || st.Sync != status.Synced {
		t.Errorf("started again: %+v", st)
	}

	// 7. An env file that lacks a key of its example: nothing is synced, and
	// the key is named.
	inGit(`printf 'TAG=\nTOKEN=\nNEW_KEY=example-value\n' > .env.example && sed -i 's/100002/100003/' 50-apps/docker-compose.yml`)
	before = len(runs("50-apps"))
	poll()
	r = report()
	if !strings.Contains(r.Env, "NEW_KEY") || len(runs("50-apps")) != before {
		t.Errorf("a key missing: %q", r.Env)
	}
	var refused protocol.Error
	if code := call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester"}, &refused); code != http.StatusConflict || !strings.Contains(refused.Error, "NEW_KEY") {
		t.Errorf("a manual sync with a key missing: %d %q", code, refused.Error)
	}
	h.sh("echo NEW_KEY=set-on-host >> .env")
	poll()
	if st := stack(report(), "50-apps"); st.Sync != status.Synced {
		t.Errorf("the key added: %+v", st)
	}

	data, err := os.ReadFile("/data/stacks/50-apps.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{secret, "example-value", "set-on-host"} {
		if strings.Contains(said.String()+logs.String()+string(data), value) {
			t.Errorf("the value %q got out", value)
		}
	}
}
