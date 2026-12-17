package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/run"
	"github.com/dor1a/mizusaki/internal/status"
)

// follower is a host with a real checkout and a Docker that says each stack
// runs one container just as its files want it.
type follower struct {
	t               *testing.T
	upstream, clone string
	binds           map[string][]string    // of each stack, under the host's directory
	written         map[string][]string    // the binds as the files have them, when not as in binds
	gone            map[string]bool        // stacks whose container was removed by hand
	targets         map[string][]string    // the targets of the binds as the files have them, when not /m0, /m1, ...
	started         map[string][]time.Time // when the containers of a stack started, when not one an hour from now
	broken          map[string]bool        // stacks whose files Compose cannot read
	services        map[string][]string    // the services of a stack in its default profiles, when not web alone
	profiled        map[string][]string    // the services of a stack in its other profiles
	labels          map[string]string      // the labels of every service, as JSON, when not none
	own             map[string]string      // the labels of one service, by stack/service, when not as in labels
	runs            map[string][]fakeCtr   // the containers of a stack, when not one of web
	asked           func() error           // called each time the containers are listed
	api             *API
}

// fakeCtr is a container of service that runs with labels, as JSON pairs, and
// the hash the files give unless another is set.
type fakeCtr struct{ id, service, labels, hash string }

func newFollower(t *testing.T) *follower {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	f := &follower{t: t, upstream: filepath.Join(t.TempDir(), "upstream"), clone: filepath.Join(t.TempDir(), "clone"),
		binds: map[string][]string{}, written: map[string][]string{}, gone: map[string]bool{}, targets: map[string][]string{}, started: map[string][]time.Time{},
		broken: map[string]bool{}, services: map[string][]string{}, profiled: map[string][]string{}, labels: map[string]string{},
		own: map[string]string{}, runs: map[string][]fakeCtr{}}
	f.git(t.TempDir(), "init", "-q", "-b", "main", f.upstream)
	f.commit(f.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "a\n", "h1/50-apps/docker-compose.yml": "a\n", "h1/shared/x": "a\n"})
	if err := os.Symlink("shared", filepath.Join(f.upstream, "h1/link")); err != nil {
		t.Fatal(err)
	}
	f.commit(f.upstream, nil)
	f.git(t.TempDir(), "clone", "-q", f.upstream, f.clone)
	c := Config{Dir: filepath.Join(f.clone, "h1"), CloneDir: filepath.Join(f.clone, "h1"), Repo: f.upstream, Branch: "main", Data: t.TempDir(), Poll: time.Hour}
	a, err := New(c, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	a.compose.Run, a.docker.Run = f.docker, f.docker
	if f.api, err = NewAPI(a, c, strings.Repeat("t", 32), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *follower) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %q: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *follower) commit(dir string, files map[string]string) string {
	f.t.Helper()
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git(dir, "add", "-A")
	f.git(dir, "commit", "-q", "--allow-empty", "-m", "change")
	return f.git(dir, "rev-parse", "HEAD")
}

var stacks = []string{"10-edge", "50-apps"}

func (f *follower) docker(_ context.Context, dir string, _ []string, _ string, args ...string) ([]byte, string, error) {
	var out string
	switch {
	case slices.Contains(args, "version"):
		out = "5.7.1\n"
	case args[0] == "ps" && f.asked != nil && f.asked() != nil:
		return nil, "no answer", fmt.Errorf("exit status 1")
	case args[0] == "ps":
		out = strings.Join(slices.DeleteFunc(slices.Clone(stacks), func(st string) bool { return f.gone[st] }), "\n")
	case args[0] == "image":
		out = `["registry.example.com/x@sha256:dig"]`
	case args[0] == "events":
		out = `{"Action":"die","Actor":{"Attributes":{"exitCode":"1","name":"x"}},"timeNano":1765414800000000000}` + "\n"
	case args[0] == "inspect":
		var list []string
		for _, st := range stacks {
			times := f.started[st]
			if len(times) == 0 {
				times = []time.Time{time.Now().Add(time.Hour)}
			}
			for i, c := range f.runs[st] {
				labels := c.labels
				if labels != "" {
					labels = "," + labels
				}
				if c.hash == "" {
					c.hash = "h"
				}
				list = append(list, fmt.Sprintf(`{"ID":%q,"Name":"/x","State":{"Status":"running","StartedAt":%q,"Health":{"Status":"healthy"}},"Config":{"Labels":{"com.docker.compose.project":%q,
				"com.docker.compose.service":%q,"com.docker.compose.config-hash":%q,"com.docker.compose.project.working_dir":%q,"com.docker.compose.version":"5.7.1","com.docker.compose.container-number":"%d"%s}}}`,
					c.id, times[0].Format(time.RFC3339), st, c.service, c.hash, filepath.Join(f.clone, "h1", st), i+1, labels))
			}
			for i, at := range times {
				if len(f.runs[st]) > 0 {
					break
				}
				id := st
				if i > 0 {
					id = fmt.Sprintf("%s-%d", st, i+1)
				}
				// One container asked for after --, or all.
				if f.gone[st] || slices.Contains(args, "--") && args[len(args)-1] != id {
					continue
				}
				list = append(list, fmt.Sprintf(`{"ID":%q,"Name":"/x","State":{"Status":"running","StartedAt":%q,"Health":{"Status":"healthy"}},"Config":{"Labels":{"com.docker.compose.project":%q,
				"com.docker.compose.service":"web","com.docker.compose.config-hash":"h","com.docker.compose.project.working_dir":%q,"com.docker.compose.version":"5.7.1","com.docker.compose.container-number":"%d"}}}`,
					id, at.Format(time.RFC3339), st, filepath.Join(f.clone, "h1", st), i+1))
			}
		}
		out = "[" + strings.Join(list, ",") + "]"
	case slices.Contains(args, "--hash"):
		name := strings.Split(args[2], "/")[1]
		for _, svc := range f.serviceNames(name) {
			out += svc + " h\n"
		}
	case slices.Contains(args, "--services"):
		name := strings.Split(args[2], "/")[1]
		out = strings.Join(slices.Concat(f.serviceNames(name), f.profiled[name]), "\n") + "\n"
	default:
		name := strings.Split(args[2], "/")[1]
		if f.broken[name] {
			return nil, "services must be a mapping", fmt.Errorf("exit status 15")
		}
		list := f.binds[name]
		if w, ok := f.written[name]; ok && slices.Contains(args, "--no-interpolate") {
			list = w
		}
		var binds []string
		for i, b := range list {
			target := fmt.Sprintf("/m%d", i)
			if t := f.targets[name]; i < len(t) && slices.Contains(args, "--no-interpolate") {
				target = t[i]
			}
			binds = append(binds, fmt.Sprintf(`{"type":"bind","source":%q,"target":%q}`, filepath.Join(dir, b), target))
		}
		labels := f.labels[name]
		if labels == "" {
			labels = "{}"
		}
		var services []string
		for _, svc := range f.serviceNames(name) {
			mine := labels
			if own, ok := f.own[name+"/"+svc]; ok {
				mine = own
			}
			services = append(services, fmt.Sprintf(`%q:{"restart":"always","labels":%s,"volumes":[%s]}`, svc, mine, strings.Join(binds, ",")))
		}
		out = fmt.Sprintf(`{"name":%q,"services":{%s}}`, name, strings.Join(services, ","))
	}
	return []byte(out), "", nil
}

// serviceNames are the services of a stack in its default profiles.
func (f *follower) serviceNames(stack string) []string {
	if names, ok := f.services[stack]; ok {
		return names
	}
	return []string{"web"}
}

// report asks for a new report and returns it with "stack: files" for each
// stack that Git has changes for.
func (f *follower) report() (protocol.Report, string) {
	f.t.Helper()
	f.api.age(keep)
	r, err := f.api.report()
	if err != nil {
		f.t.Fatal(err)
	}
	var pending []string
	for _, st := range r.Stacks {
		if st.Pending != nil {
			pending = append(pending, st.Name+": "+strings.Join(st.Pending.Files, " "))
		}
	}
	return r, strings.Join(pending, ", ")
}

func TestFollowLink(t *testing.T) {
	f := newFollower(t)
	f.binds["50-apps"] = []string{"link"}
	if r, pending := f.report(); pending != "" || r.Source.Err != "" {
		t.Fatalf("at first: %q, %+v", pending, r.Source)
	}
	f.commit(f.upstream, map[string]string{"h1/shared/x": "b\n"})
	f.api.fetch(context.Background())
	r, pending := f.report()
	if pending != "50-apps: h1/shared/x" {
		t.Errorf("what a mounted link leads to changed: %q", pending)
	}
	// The commit Git has and the checkout's are described.
	if tip, own := r.Commits[r.Source.Commit], r.Commits[r.Checkout.Commit]; len(r.Commits) != 2 || tip.Subject != "change" || tip.Author != "t" || own.ID != r.Checkout.Commit {
		t.Errorf("commits %+v", r.Commits)
	}
}

// TestFollowValueInBind has a stack mount a directory that a value from .env
// picks: no report or diff names it (R27).
func TestFollowValueInBind(t *testing.T) {
	f := newFollower(t)
	f.commit(f.upstream, map[string]string{"h1/deploy/secretvalue/x": "a\n", "h1/deploy/fixed/y": "a\n"})
	f.git(f.clone, "pull", "-q")
	f.binds["50-apps"] = []string{"deploy/secretvalue", "deploy/fixed"}
	f.written["50-apps"] = []string{"deploy/${TOKEN}", "deploy/fixed"}
	f.commit(f.upstream, map[string]string{"h1/deploy/secretvalue/x": "b\n", "h1/deploy/fixed/y": "b\n"})
	f.api.fetch(context.Background())
	r, pending := f.report()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("secretvalue")) {
		t.Errorf("the report has the value: %s", data)
	}
	if pending != "50-apps: h1/deploy/fixed/y" {
		t.Errorf("got %q", pending)
	}
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })
	if st := r.Stacks[i]; st.Sync != status.OutOfSync || st.Pending.Elsewhere != 1 {
		t.Errorf("got %s, %+v", st.Sync, st.Pending)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks/50-apps/diff", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	f.api.Handler().ServeHTTP(rec, req)
	if body := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(body, "secretvalue") || !strings.Contains(body, "deploy/fixed/y") {
		t.Errorf("the diff: %d %s", rec.Code, body)
	}

	// The mounts go as written, with counts.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/stacks/50-apps/mounts", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	f.api.Handler().ServeHTTP(rec, req)
	var mounts protocol.Mounts
	if err := json.Unmarshal(rec.Body.Bytes(), &mounts); err != nil || rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secretvalue") {
		t.Fatalf("the mounts: %d %s, %v", rec.Code, rec.Body, err)
	}
	if web := mounts["web"]; len(web) != 2 || !strings.Contains(web[0].Source, "${TOKEN}") || !strings.HasSuffix(web[1].Source, "deploy/fixed") ||
		web[1].Tracked != 1 || !web[1].Dir {
		t.Errorf("the mounts: %+v", mounts)
	}
}

// TestFollowFirstStack has Git give a host with no stack its first one.
func TestFollowFirstStack(t *testing.T) {
	f := newFollower(t)
	f.git(f.upstream, "rm", "-q", "-r", "h1/10-edge", "h1/50-apps")
	f.commit(f.upstream, map[string]string{".cd/mizusaki.json": `{"auto": ["h1/*"]}`})
	f.git(f.clone, "pull", "-q")
	if r, pending := f.report(); len(r.Stacks) != 0 || pending != "" {
		t.Fatalf("at first: %+v, %q", r.Stacks, pending)
	}
	tip := f.commit(f.upstream, map[string]string{"h1/60-new/docker-compose.yml": "a\n"})
	f.api.fetch(context.Background())
	r, pending := f.report()
	if pending != "60-new: h1/60-new/docker-compose.yml" || !r.Stacks[0].New || !r.Stacks[0].Auto {
		t.Fatalf("got %q, %+v", pending, r.Stacks)
	}
	f.api.auto(context.Background())
	if head := f.git(f.clone, "rev-parse", "HEAD"); head != tip {
		t.Errorf("the checkout is at %s, not %s", head, tip)
	}
	if last, err := f.api.agent.history.Last("60-new"); err != nil || last == nil || last.User != AutoUser {
		t.Errorf("the sync: %+v, %v", last, err)
	}
}

func TestFollowOwnCommits(t *testing.T) {
	f := newFollower(t)
	f.commit(f.clone, map[string]string{"h1/10-edge/own": "x\n"})
	f.commit(f.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	f.api.fetch(context.Background())
	r, pending := f.report()
	if pending != "50-apps: h1/50-apps/docker-compose.yml" || r.Source.Behind != 1 {
		t.Errorf("got %q, %+v", pending, r.Source)
	}
	if !strings.Contains(r.Source.Err, "that main does not have") {
		t.Errorf("the host's own commit is not mentioned: %+v", r.Source)
	}
}

// TestCatchUp has a report come in while the fetch on schedule is slow.
func TestCatchUp(t *testing.T) {
	f := newFollower(t)
	f.api.catchUpLimit = 200 * time.Millisecond
	started, release := make(chan struct{}, 2), make(chan struct{})
	f.api.agent.source.Run = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
		if slices.Contains(args, "fetch") {
			started <- struct{}{}
			<-release
		}
		return run.Command(ctx, dir, env, name, args...)
	}
	done := make(chan struct{})
	go func() {
		f.api.fetch(context.Background())
		close(done)
	}()
	<-started
	reported := make(chan struct{})
	go func() {
		f.report()
		close(reported)
	}()
	select {
	case <-reported:
	case <-time.After(5 * time.Second):
		t.Error("the report waits for the slow fetch")
	}
	close(release)
	<-done
	<-reported
	time.Sleep(100 * time.Millisecond)
	if note, err := f.api.agent.source.Fetched(); err != nil || note.Err != "" || note.At.IsZero() {
		t.Errorf("the fetch that worked is noted as %+v, %v", note, err)
	}
	if r, _ := f.report(); r.Source.Err != "" || r.Source.Commit != r.Checkout.Commit {
		t.Errorf("after it: %+v", r.Source)
	}
}

// get asks the agent's API for path and decodes the answer into out.
func (f *follower) get(path string, out any) int {
	f.t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	f.api.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			f.t.Fatalf("%s: %v", path, err)
		}
	}
	return rec.Code
}

// TestReview1Agent holds what the first cross-verification of U1 found in
// the agent.
func TestReview1Agent(t *testing.T) {
	f := newFollower(t)
	f.binds["50-apps"] = []string{"shared"}

	// 3: a bind whose target a variable picks is still counted.
	f.targets["50-apps"] = []string{"${TARGET}"}
	var m protocol.Mounts
	if f.get("/api/v1/stacks/50-apps/mounts", &m); len(m["web"]) != 1 || m["web"][0].Target != "${TARGET}" || m["web"][0].Tracked != 1 {
		t.Errorf("3: %+v", m)
	}
	f.targets["50-apps"] = nil

	// 4: a file changed since the older of two running containers started.
	f.started["50-apps"] = []time.Time{time.Now().Add(-2 * time.Hour), time.Now().Add(time.Hour)}
	m = nil
	if f.get("/api/v1/stacks/50-apps/mounts", &m); len(m["web"]) != 1 || m["web"][0].Changed != 1 {
		t.Errorf("4: %+v", m)
	}

	// 13: the containers of a service go with their numbers.
	var sv protocol.Service
	if f.get("/api/v1/stacks/50-apps/services/web", &sv); len(sv.Containers) != 2 || sv.Containers[0].Number == 0 || sv.Containers[1].Number == 0 {
		t.Errorf("13: %+v", sv.Containers)
	}

	// 14: one container of a stack by its short ID, and none of another stack.
	var c protocol.Container
	if code := f.get("/api/v1/stacks/50-apps/containers/50-apps-2", &c); code != http.StatusOK || c.ID != "50-apps-2" || c.Number != 2 || c.State != "running" || len(c.Events) == 0 {
		t.Errorf("14: %d %+v", code, c)
	}
	if code := f.get("/api/v1/stacks/50-apps/containers/10-edge", &c); code != http.StatusNotFound {
		t.Errorf("14: a container of another stack: %d", code)
	}
}

// TestReview2Agent holds what the second cross-verification of U1 found in
// the agent.
func TestReview2Agent(t *testing.T) {
	f := newFollower(t)
	f.commit(f.upstream, map[string]string{"h1/new.yml": "a\n"})
	f.git(f.clone, "pull", "-q")
	// 18: two binds land on one target; Compose keeps the one a variable
	// picks. The written one with a plain target is not the one mounted.
	f.written["50-apps"] = []string{"old.yml", "new.yml"}
	f.targets["50-apps"] = []string{"/m0", "${TARGET}"}
	f.binds["50-apps"] = []string{"new.yml"}
	var m protocol.Mounts
	if f.get("/api/v1/stacks/50-apps/mounts", &m); len(m["web"]) != 2 || m["web"][0].Tracked != -1 || m["web"][1].Tracked != 1 {
		t.Errorf("18: %+v", m)
	}
	// Only the mounts of a service with the label are marked as ignored.
	if m["web"][1].Ignored {
		t.Errorf("ignored without the label: %+v", m)
	}
	f.labels["50-apps"] = `{"mizusaki.files":"ignore"}`
	m = nil
	if f.get("/api/v1/stacks/50-apps/mounts", &m); len(m["web"]) != 2 || !m["web"][1].Ignored || m["web"][1].Tracked != 1 {
		t.Errorf("with the label: %+v", m)
	}
}

// TestMountRecord has a file a container mounts go, when what the last sync
// noted is of other containers, or of none.
func TestMountRecord(t *testing.T) {
	ctx := context.Background()
	web := func(t *testing.T, f *follower) status.Service {
		t.Helper()
		r, _ := f.report()
		i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })
		if i < 0 || len(r.Stacks[i].Services) == 0 {
			t.Fatalf("no web in %+v", r.Stacks)
		}
		return r.Stacks[i].Services[0]
	}

	t.Run("a container made again by hand", func(t *testing.T) {
		f := newFollower(t)
		f.binds["50-apps"] = []string{"shared"}
		d := history.Deployed{Commit: "c", At: time.Now(), Services: map[string]history.Service{
			"web": {Containers: []string{"made-before"}, Files: map[string]string{"shared/x": "sum"}}}}
		if err := f.api.agent.history.SetDeployed("50-apps", d); err != nil {
			t.Fatal(err)
		}
		if s := web(t, f); s.Sync != status.Synced {
			t.Fatalf("before: %+v", s)
		}
		f.git(f.upstream, "rm", "-q", "h1/shared/x")
		f.commit(f.upstream, nil)
		f.git(f.clone, "pull", "-q")
		if s := web(t, f); s.Sync != status.OutOfSync || !s.Mounts {
			t.Errorf("with shared/x gone: %+v", s)
		}
	})

	t.Run("one left alone with files changed", func(t *testing.T) {
		f := newFollower(t)
		f.binds["50-apps"] = []string{"shared"}
		f.started["50-apps"] = []time.Time{time.Now().Add(-time.Hour)}
		f.commit(f.upstream, map[string]string{"h1/shared/x": "b\n"})
		f.git(f.clone, "pull", "-q")
		kept, err := f.api.agent.unrecorded(ctx, "50-apps", "", "", []string{"db"})
		if err != nil || kept["web"].Files["shared/x"] != changedFile {
			t.Errorf("noted: %+v, %v", kept, err)
		}
	})
}
