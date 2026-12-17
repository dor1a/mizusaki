//go:build e2e

package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// TestE2ESyncOptions syncs with what the Sync panel asks (U2): a dry run
// (R47), one service alone, force and prune (R45), and the steps of each
// (R46).
func TestE2ESyncOptions(t *testing.T) {
	tooOld(t)
	h := newHost(t)
	h.sh("rm -rf /srv/repo.git /tmp/work /data && mkdir -p /srv /data")
	h.sh("git init -q --bare -b main /srv/repo.git && git -C .. remote add origin /srv/repo.git && git -C .. push -qu origin main")
	h.up()
	h.sh("rm -f 50-apps/.env")

	c := h.config()
	c.Repo, c.Branch, c.Data, c.Poll = "/srv/repo.git", "main", "/data", time.Hour
	c.EnvFile = filepath.Join(c.Dir, ".env")
	a, err := New(c, h.lookup)
	if err != nil {
		t.Fatal(err)
	}
	api, err := NewAPI(a, c, testToken, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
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
		if out != nil {
			json.Unmarshal(data, out)
		}
		return resp.StatusCode
	}
	report := func() protocol.Report {
		t.Helper()
		api.changes.Add(1)
		var r protocol.Report
		if code := call("GET", protocol.PathStatus, nil, &r); code != 200 {
			t.Fatalf("status: %d", code)
		}
		return r
	}
	apps := func() status.Stack {
		t.Helper()
		r := report()
		i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })
		if i < 0 {
			t.Fatalf("no 50-apps in %+v", r.Stacks)
		}
		return r.Stacks[i]
	}
	service := func(st status.Stack, name string) status.Service {
		i := slices.IndexFunc(st.Services, func(s status.Service) bool { return s.Name == name })
		if i < 0 {
			return status.Service{}
		}
		return st.Services[i]
	}
	inGit := func(script string) {
		t.Helper()
		h.sh("rm -rf /tmp/work && git clone -q /srv/repo.git /tmp/work && cd /tmp/work/h1 && " + script +
			" && git add -A && git -c user.name=t -c user.email=t@example.com commit -qm change && git push -q origin main")
	}
	ids := func(svc string) string {
		return strings.TrimSpace(h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps --filter label=com.docker.compose.service=" + svc))
	}
	runs := func() []history.Run {
		var out []history.Run
		call("GET", "/api/v1/stacks/50-apps/history", nil, &out)
		return out
	}
	sync := func(what string, req protocol.SyncRequest) history.Run {
		t.Helper()
		req.User = "tester"
		var run history.Run
		if code := call("POST", "/api/v1/stacks/50-apps/sync", req, &run); code != http.StatusAccepted {
			t.Fatalf("%s: answered %d", what, code)
		}
		for range 600 {
			if api.syncing.TryLock() {
				api.syncing.Unlock()
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		got := runs()
		if len(got) == 0 || got[0].ID != run.ID {
			t.Fatalf("%s: the history has %+v", what, got)
		}
		return got[0]
	}
	steps := func(run history.Run) map[string]history.StepState {
		out := map[string]history.StepState{}
		for _, s := range run.Steps {
			out[s.Name] = s.State
		}
		return out
	}
	did := func(run history.Run, svc string) history.Action {
		for _, d := range run.Done {
			if d.Service == svc {
				return d.Action
			}
		}
		return ""
	}
	checkout := func() string { return strings.TrimSpace(h.sh("git -C .. rev-parse HEAD")) }

	// 1. A dry run changes nothing, and names what a sync would do.
	// A file web mounts goes: what the times of the files cannot tell.
	inGit("sed -i 's/retries: 1/retries: 2/' 50-apps/docker-compose.yml && rm 50-apps/web/b.conf")
	head, all := checkout(), h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps | sort")
	var plan protocol.Plan
	if code := call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", DryRun: true}, &plan); code != http.StatusOK {
		t.Fatalf("dry run: answered %d", code)
	}
	why := map[string]protocol.PlanService{}
	for _, s := range plan.Services {
		why[s.Name] = s
	}
	if plan.Refused != "" || len(plan.Commits) != 1 || !strings.Contains(plan.Diff.Text, "retries: 2") ||
		!why["checked"].Recreate || !slices.Contains(why["checked"].Why, "its block in docker-compose.yml changes") ||
		!why["web"].Recreate || !slices.Contains(why["web"].Why, "mounts h1/50-apps/web/b.conf, which changes") || why["watcher"].Recreate {
		t.Errorf("dry run: %+v", plan)
	}
	if checkout() != head || h.sh("docker ps -q --filter label=com.docker.compose.project=50-apps | sort") != all || len(runs()) != 0 {
		t.Error("the dry run changed something")
	}
	// The status names the same for each service, without a fetch of its own.
	if st := apps(); !slices.Contains(service(st, "checked").Git, "its block in docker-compose.yml changes") ||
		!slices.Contains(service(st, "web").Git, "mounts h1/50-apps/web/b.conf, which changes") || service(st, "watcher").Git != nil {
		t.Errorf("the status: %+v", st.Services)
	}

	// 2. One service alone: the other that Git changes keeps its container,
	// and stays OutOfSync for the file it lost, with nothing noted of it
	// before.
	web := ids("web")
	run := sync("checked alone", protocol.SyncRequest{Services: []string{"checked"}})
	if run.Result != history.Succeeded || !slices.Equal(run.Recreated, []string{"checked"}) || ids("web") != web || run.Unsettled ||
		!slices.Equal(run.Options.Services, []string{"checked"}) || did(run, "web") != history.NotChosen || did(run, "checked") != history.Recreated {
		t.Errorf("checked alone: %+v", run)
	}
	want := map[string]history.StepState{history.StepLock: history.StepDone, history.StepFetch: history.StepDone, history.StepSettings: history.StepDone,
		history.StepCheckout: history.StepDone, history.StepFastForward: history.StepDone, history.StepEnv: history.StepDone,
		history.StepUp: history.StepDone, history.StepMounts: history.StepSkipped, history.StepRecord: history.StepDone}
	if got := steps(run); len(run.Steps) != len(want) || !maps.Equal(got, want) {
		t.Errorf("steps: %+v", run.Steps)
	}
	if st := apps(); service(st, "web").Sync != status.OutOfSync || service(st, "checked").Sync != status.Synced {
		t.Errorf("after checked alone: %+v", st)
	}

	// 3. Force makes a Synced service again, and leaves the others.
	watcher := ids("watcher")
	run = sync("force on watcher", protocol.SyncRequest{Force: true, Services: []string{"watcher"}})
	if run.Result != history.Succeeded || !slices.Equal(run.Recreated, []string{"watcher"}) || ids("watcher") == watcher || ids("web") != web ||
		!run.Options.Force || steps(run)[history.StepMounts] != history.StepSkipped {
		t.Errorf("force on watcher: %+v", run)
	}

	// 4. Prune as asked: off leaves the container of a service gone from Git,
	// on removes it.
	inGit(`sed -i '/^  watcher:/,/^  init:/{/^  init:/!d}' 50-apps/docker-compose.yml`)
	off, on := false, true
	run = sync("prune off", protocol.SyncRequest{Prune: &off})
	if run.Result != history.Succeeded || run.Options.Prune || ids("watcher") == "" || did(run, "watcher") != "" || did(run, "web") != history.Recreated {
		t.Errorf("prune off: %+v", run)
	}
	// Git has watcher again: prune leaves its container to it.
	inGit("git checkout -q HEAD~1 -- 50-apps/docker-compose.yml")
	plan = protocol.Plan{}
	call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", DryRun: true, Prune: &on}, &plan)
	if back := slices.IndexFunc(plan.Services, func(s protocol.PlanService) bool { return s.Name == "watcher" }); back < 0 || !plan.Services[back].New || len(plan.Removes) != 0 {
		t.Errorf("dry run with watcher back: %+v", plan)
	}
	inGit("git checkout -q HEAD~1 -- 50-apps/docker-compose.yml")
	plan = protocol.Plan{}
	call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", DryRun: true, Prune: &on}, &plan)
	if !plan.Prune || !slices.Equal(plan.Removes, []string{"watcher-1"}) {
		t.Errorf("dry run with prune: %+v", plan)
	}
	run = sync("prune on", protocol.SyncRequest{Prune: &on})
	if run.Result != history.Succeeded || !run.Options.Prune || ids("watcher") != "" || did(run, "watcher") != history.Removed {
		t.Errorf("prune on: %+v", run)
	}

	// 5. A service outside the default profiles that Git no longer has:
	// prune names its container, and removes no more than it was shown.
	h.sh("docker compose --env-file .env -f ./50-apps/docker-compose.yml --profile batch up -d batch")
	batch := func() string {
		return strings.TrimSpace(h.sh("docker ps -aq --filter label=com.docker.compose.project=50-apps --filter label=com.docker.compose.service=batch"))
	}
	if batch() == "" {
		t.Fatal("batch did not run")
	}
	inGit(`sed -i '/^  batch:/,/^volumes:/{/^volumes:/!d}' 50-apps/docker-compose.yml`)
	plan = protocol.Plan{}
	call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", DryRun: true, Prune: &on}, &plan)
	if !slices.Equal(plan.Removes, []string{"batch-1"}) || plan.Unsure {
		t.Errorf("dry run with batch gone: %+v", plan)
	}
	var no protocol.Error
	if code := call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", Prune: &on, Checked: true, Commit: plan.To}, &no); code != http.StatusConflict ||
		!strings.Contains(no.Error, "prune would remove batch-1") || batch() == "" {
		t.Errorf("a sync not shown batch-1: %d %+v", code, no)
	}
	run = sync("prune shown batch-1", protocol.SyncRequest{Prune: &on, Checked: true, Removes: plan.Removes, Commit: plan.To})
	if run.Result != history.Succeeded || batch() != "" {
		t.Errorf("prune shown batch-1: %+v, batch %q", run, batch())
	}

	// 6. Git protects web and changes it (R58), in the same commit that
	// changes another: a sync of all makes the other again, and leaves web
	// as it runs, files and all.
	label := `awk '{print} /^  web:/{print "    labels:\n      mizusaki.protected: \"true\""}' 50-apps/docker-compose.yml > /tmp/y && cat /tmp/y > 50-apps/docker-compose.yml`
	inGit(label + " && echo three > 50-apps/web/a.conf && sed -i 's/retries: 2/retries: 3/' 50-apps/docker-compose.yml")
	plan = protocol.Plan{}
	call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", DryRun: true}, &plan)
	clear(why)
	for _, s := range plan.Services {
		why[s.Name] = s
	}
	if w, c := why["web"], why["checked"]; plan.Refused != "" || !w.Protected || w.Recreate || len(w.Why) == 0 || c.Protected || !c.Recreate {
		t.Errorf("dry run with web protected: %+v", plan)
	}
	// since is when a container started: one stopped and started again keeps
	// its ID.
	since := func() string {
		return strings.TrimSpace(h.sh("docker inspect --format '{{.State.StartedAt}}' " + ids("web")))
	}
	web, checked := ids("web"), ids("checked")
	started := since()
	run = sync("web protected", protocol.SyncRequest{})
	if run.Result != history.Succeeded || ids("web") != web || ids("checked") == checked || run.Unsettled || did(run, "web") != history.Protected ||
		did(run, "checked") != history.Recreated || !slices.Equal(run.Recreated, []string{"checked"}) || len(run.Options.Services) != 0 {
		t.Errorf("web protected: %+v", run)
	}
	st := apps()
	if sv := service(st, "web"); !sv.Protected || sv.Sync != status.OutOfSync || !sv.Mounts || st.Sync != status.OutOfSync || st.Drifted() || st.OnHost() {
		t.Errorf("after web was protected: %+v", st)
	}
	if st.Auto = true; wanted(st, checkout()) {
		t.Error("the automatic sync goes on for a protected service")
	}
	if code := call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", Services: []string{"web"}}, &no); code != http.StatusConflict ||
		!strings.Contains(no.Error, "web is protected") {
		t.Errorf("web asked for: %d %+v", code, no)
	}
	checked = ids("checked")
	run = sync("force with web protected", protocol.SyncRequest{Force: true})
	if run.Result != history.Succeeded || ids("web") != web || ids("checked") == checked {
		t.Errorf("force with web protected: %+v", run)
	}
	// A sync that has nothing to do leaves it too.
	if run = sync("again", protocol.SyncRequest{}); run.Result != history.Unchanged || run.Unsettled || did(run, "web") != history.Protected || ids("web") != web {
		t.Errorf("again: %+v", run)
	}

	if since() != started {
		t.Errorf("web started again: %s, not %s", since(), started)
	}

	// 7. A person brings it up on the host.
	h.sh("docker compose --env-file .env -f ./50-apps/docker-compose.yml up -d")
	if st = apps(); ids("web") == web || !service(st, "web").Protected || service(st, "web").Sync != status.Synced || st.Sync != status.Synced {
		t.Errorf("brought up on the host: %+v", st)
	}

	// 8. Git drops the label and changes web: the container that runs still
	// has it.
	web, started = ids("web"), since()
	inGit(`sed -i -e '/mizusaki.protected/d' -e '/^  web:/,/^    image:/{/labels:/d}' -e 's/TOKEN: .*/TOKEN: "x"/' 50-apps/docker-compose.yml`)
	run = sync("the label dropped", protocol.SyncRequest{})
	if run.Result != history.Unchanged || ids("web") != web || did(run, "web") != history.Protected || !service(apps(), "web").Protected {
		t.Errorf("the label dropped: %+v", run)
	}

	// 9. Git drops web: prune refuses to remove it, and a sync without prune
	// leaves it running.
	inGit(`sed -i '/^  web:/,/^  checked:/{/^  checked:/!d}' 50-apps/docker-compose.yml`)
	plan = protocol.Plan{}
	call("POST", "/api/v1/stacks/50-apps/sync", protocol.SyncRequest{User: "tester", DryRun: true, Prune: &on}, &plan)
	if !slices.Equal(plan.Removes, []string{"web-1"}) || !strings.Contains(plan.Refused, "prune would remove web-1, protected") {
		t.Errorf("dry run with a protected service gone: %+v", plan)
	}
	run = sync("prune with web protected", protocol.SyncRequest{Prune: &on})
	if run.Result != history.Failed || !strings.Contains(run.Err, "prune would remove web-1, protected") || ids("web") != web {
		t.Errorf("prune with web protected: %+v", run)
	}
	run = sync("no prune with web protected", protocol.SyncRequest{Prune: &off})
	if run.Result == history.Failed || ids("web") != web || since() != started {
		t.Errorf("no prune with web protected: %+v", run)
	}
}
