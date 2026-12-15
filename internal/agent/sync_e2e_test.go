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

// TestE2ESync syncs stacks through the API (M3): each case of its Done when
// that a machine can check.
func TestE2ESync(t *testing.T) {
	tooOld(t)
	h := newHost(t)
	const secret = "hunter2-in-env"
	h.write(".env", "TAG=1.37\nTOKEN="+secret+"\n")
	h.write("60-other/docker-compose.yml", "services:\n  a:\n    image: busybox:1.37\n    command: [\"sleep\", \"100000\"]\n    stop_grace_period: 0s\n    restart: always\n")
	h.sh("rm -rf /srv/repo.git /tmp/work /data && mkdir -p /srv /data")
	h.sh("git -C .. config user.name t && git -C .. config user.email t@example.com && git -C .. add -A && git -C .. commit -qm two")
	h.sh("git init -q --bare -b main /srv/repo.git && git -C .. remote add origin /srv/repo.git && git -C .. push -qu origin main")
	h.up()
	h.sh("docker compose -f ./60-other/docker-compose.yml up -d")
	other := h.sh("docker ps -q --filter label=com.docker.compose.project=60-other")
	// A person brought the stacks up with the host's .env linked into them.
	// The agent goes by the host's .env as its env file, as it is set up on a
	// real host, so the link goes.
	h.sh("rm -f 50-apps/.env")

	var logs bytes.Buffer
	c := h.config()
	c.Repo, c.Branch, c.Data, c.Poll = "/srv/repo.git", "main", "/data", time.Hour
	c.EnvFile = filepath.Join(c.Dir, ".env")
	newAPI := func() (*Agent, *API) {
		a, err := New(c, h.lookup)
		if err != nil {
			t.Fatal(err)
		}
		a.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
		api, err := NewAPI(a, c, testToken, slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return a, api
	}
	a, api := newAPI()
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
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
	// inGit commits a change to Git that the agent has not fetched yet.
	inGit := func(script string) {
		t.Helper()
		h.sh("rm -rf /tmp/work && git clone -q /srv/repo.git /tmp/work && cd /tmp/work/h1 && " + script +
			" && git add -A && git -c user.name=t -c user.email=t@example.com commit -qm change && git push -q origin main")
	}
	someone := func(script string) {
		t.Helper()
		inGit(script)
		api.fetch(context.Background())
	}
	// sync asks for a sync of 50-apps and, when it starts, waits for it.
	sync := func(what string, wantCode int) history.Run {
		t.Helper()
		var raw json.RawMessage
		code := call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester"}, &raw)
		if code != wantCode {
			t.Fatalf("%s: answered %d, want %d: %s", what, code, wantCode, raw)
		}
		if code != http.StatusAccepted {
			var refused protocol.Error
			json.Unmarshal(raw, &refused)
			return history.Run{Err: refused.Error}
		}
		var run history.Run
		json.Unmarshal(raw, &run)
		for range 600 {
			if api.syncing.TryLock() {
				api.syncing.Unlock()
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		var runs []history.Run
		call("GET", "/api/v1/stacks/50-apps/history", nil, &runs)
		if len(runs) == 0 || runs[0].ID != run.ID {
			t.Fatalf("%s: the history has %+v", what, runs)
		}
		return runs[0]
	}
	checkout := func() string { return strings.TrimSpace(h.sh("git -C .. rev-parse HEAD")) }
	tip := func() string { return strings.TrimSpace(h.sh("git --git-dir=/srv/repo.git rev-parse main")) }

	// 1. A change in Git: the checkout comes up to it and only the service
	// that changed is made again; another stack is left alone.
	someone("sed -i 's/retries: 1/retries: 2/' 50-apps/docker-compose.yml")
	if st := stack(report(), "50-apps"); st.Sync != status.OutOfSync {
		t.Fatalf("before: %+v", st)
	}
	run := sync("a change in Git", http.StatusAccepted)
	if run.Result != history.Succeeded || !slices.Equal(run.Recreated, []string{"checked"}) || run.To != tip() || checkout() != tip() || run.User != "tester" {
		t.Errorf("a change in Git: %+v", run)
	}
	r := report()
	if st := stack(r, "50-apps"); st.Sync != status.Synced || st.Last == nil || st.Last.ID != run.ID {
		t.Errorf("after: %+v", st)
	}
	if now := h.sh("docker ps -q --filter label=com.docker.compose.project=60-other"); now != other {
		t.Error("the other stack's container changed")
	}
	if up := h.sh("git -C .. status -sb | head -1"); strings.Contains(up, "ahead") || strings.Contains(up, "behind") {
		t.Errorf("the checkout and its upstream: %s", up)
	}
	// A person brings it up by hand the usual way, with the .env linked into
	// the stack: nothing is made again (R1).
	ids := h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps | sort")
	h.sh("ln -s ../.env 50-apps/.env && docker compose -f ./50-apps/docker-compose.yml up -d 2>/dev/null && rm 50-apps/.env")
	if now := h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps | sort"); now != ids {
		t.Error("bringing the stack up by hand made containers again")
	}

	// 2. Only a mounted file changed: the service that mounts it is made again,
	// not the one labelled to read it again by itself.
	someone("echo two > 50-apps/web/a.conf")
	run = sync("a mounted file", http.StatusAccepted)
	if run.Result != history.Succeeded || !slices.Equal(run.Recreated, []string{"web"}) {
		t.Errorf("a mounted file: %+v", run)
	}
	if st := stack(report(), "50-apps"); st.Sync != status.Synced {
		t.Errorf("after the file: %+v", st)
	}
	// A pull that deletes a mounted file shows, by the hashes the sync kept.
	someone("git rm -q 50-apps/web/b.conf")
	h.sh("git -C .. pull -q --ff-only")
	if st := stack(report(), "50-apps"); st.Sync != status.OutOfSync || !slices.ContainsFunc(st.Services, func(s status.Service) bool { return s.Name == "web" && s.Mounts }) {
		t.Errorf("a deleted file: %+v", st)
	}
	run = sync("a deleted file", http.StatusAccepted)
	if run.Result != history.Succeeded || !slices.Equal(run.Recreated, []string{"web"}) {
		t.Errorf("a deleted file: %+v", run)
	}

	// 3. Nothing to do, and one sync at a time.
	if run = sync("again", http.StatusAccepted); run.Result != history.Unchanged || run.Recreated != nil {
		t.Errorf("again: %+v", run)
	}
	api.syncing.Lock()
	if run = sync("while one runs", http.StatusConflict); !strings.Contains(run.Err, "is running on this host") {
		t.Errorf("while one runs: %q", run.Err)
	}
	api.syncing.Unlock()

	// 4. A checkout that is not as Git has it is refused and left alone.
	h.sh("echo edited >> 50-apps/web/a.conf")
	before := h.sh("git -C .. status --porcelain && git -C .. rev-parse HEAD")
	if run = sync("an uncommitted change", http.StatusConflict); !strings.Contains(run.Err, "1 tracked file changed and not committed") {
		t.Errorf("an uncommitted change: %q", run.Err)
	}
	if after := h.sh("git -C .. status --porcelain && git -C .. rev-parse HEAD"); after != before {
		t.Error("a refused sync changed the checkout")
	}
	h.sh("git -C .. checkout -q -- .")
	// An edit git status does not show, in a file marked assume-unchanged.
	h.sh("git -C .. update-index --assume-unchanged h1/50-apps/web/a.conf && echo hidden >> 50-apps/web/a.conf")
	if run = sync("an edit git status hides", http.StatusConflict); !strings.Contains(run.Err, "1 tracked file changed and not committed") {
		t.Errorf("an edit git status hides: %q", run.Err)
	}
	h.sh("git -C .. update-index --no-assume-unchanged h1/50-apps/web/a.conf && git -C .. checkout -q -- .")
	// A file marked so and not edited is no change.
	h.sh("git -C .. update-index --assume-unchanged h1/50-apps/web/a.conf")
	if run = sync("a file marked and not edited", http.StatusAccepted); run.Result != history.Unchanged {
		t.Errorf("a file marked and not edited: %+v", run)
	}
	h.sh("git -C .. update-index --no-assume-unchanged h1/50-apps/web/a.conf")

	// 7. A stack listed as manual only.
	someone("mkdir -p ../.cd && echo '{\"manual\": [\"h1/50-apps\"]}' > ../.cd/mizusaki.json")
	if st := stack(report(), "50-apps"); !st.Manual {
		t.Errorf("manual: %+v", st)
	}
	if run = sync("manual", http.StatusConflict); !strings.Contains(run.Err, "synced by hand only") {
		t.Errorf("manual: %q", run.Err)
	}
	someone("echo '{\"manual\": [\"h1/[\"]}' > ../.cd/mizusaki.json")
	if r := report(); r.Settings == "" || !strings.Contains(sync("settings broken", http.StatusConflict).Err, "settings in Git cannot be read") {
		t.Errorf("settings that cannot be read: %q", r.Settings)
	}
	someone("git rm -q ../.cd/mizusaki.json")
	// The commit that makes it manual comes in with the sync's own fetch: the
	// sync stops before it touches the checkout.
	at := checkout()
	inGit("mkdir -p ../.cd && echo '{\"manual\": [\"h1/50-apps\"]}' > ../.cd/mizusaki.json")
	if run = sync("made manual by the fetch", http.StatusAccepted); run.Result != history.Failed || !strings.Contains(run.Err, "synced by hand only") || checkout() != at {
		t.Errorf("made manual by the fetch: %+v", run)
	}
	someone("git rm -q ../.cd/mizusaki.json")
	// A commit that adds the host's .env, which the checkout ignores, does not
	// overwrite it: the fast-forward would stop there, so the sync is refused
	// before it starts.
	env := h.sh("cat .env")
	at = checkout()
	someone("echo TOKEN=from-git > .env && git add -f .env")
	if run = sync("an ignored file in Git", http.StatusConflict); !strings.Contains(run.Err, "does not track at h1/.env") || checkout() != at || h.sh("cat .env") != env {
		t.Errorf("an ignored file in Git: %+v", run)
	}
	someone("git rm -q --cached .env")

	// 6. A sync that fails is recorded with its reason.
	someone("sed -i 's/image: busybox:${TAG}/image: busybox:no-such-tag/' 50-apps/docker-compose.yml")
	run = sync("a broken image", http.StatusAccepted)
	if run.Result != history.Failed || !strings.Contains(run.Err, "-f ./50-apps/docker-compose.yml up -d` exited with code") || checkout() != tip() {
		t.Errorf("a broken image: %+v", run)
	}
	if st := stack(report(), "50-apps"); st.Last == nil || st.Last.Result != history.Failed {
		t.Errorf("the last sync: %+v", st.Last)
	}
	someone("sed -i 's/image: busybox:no-such-tag/image: busybox:${TAG}/' 50-apps/docker-compose.yml")
	// The failed sync made no container, so they may still be what Git has
	// again.
	if run = sync("fixed", http.StatusAccepted); run.Result == history.Failed {
		t.Errorf("fixed: %+v", run)
	}

	// 5. The history survives a restart, and a sync it cut short is failed.
	srv.Close()
	runs, err := a.history.Runs("50-apps")
	if err != nil || len(runs) < 6 {
		t.Fatalf("history: %d, %v", len(runs), err)
	}
	running := history.Run{ID: "cut", Stack: "50-apps", User: "tester", Started: time.Now(), Result: history.Running}
	if err := a.history.Put(running); err != nil {
		t.Fatal(err)
	}
	b, _ := newAPI()
	if last, err := b.history.Last("50-apps"); err != nil || last.ID != "cut" || last.Result != history.Failed {
		t.Errorf("after a restart: %+v, %v", last, err)
	}
	a, api = newAPI()
	srv = httptest.NewServer(api.Handler())
	defer srv.Close()

	// 4. A commit of the host's own.
	h.sh("git -C .. commit -q --allow-empty -m local")
	if run = sync("a commit of the host's own", http.StatusConflict); !strings.Contains(run.Err, "commits that main in Git does not have") {
		t.Errorf("a commit of the host's own: %q", run.Err)
	}

	data, err := os.ReadFile("/data/stacks/50-apps.json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(said.String()+logs.String()+string(data), secret) {
		t.Error("a value from .env got out")
	}
	if !strings.Contains(h.sh("docker compose --env-file ./.env -f ./50-apps/docker-compose.yml config"), secret) {
		t.Error("the stack does not use the secret, so the test shows nothing")
	}
}
