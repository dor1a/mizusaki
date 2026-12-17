package agent

import (
	"context"
	"errors"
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

const (
	protectedPair = `"mizusaki.protected":"true"`
	protectedOne  = "{" + protectedPair + "}"
)

// guardedHost is a host whose 50-apps has web, which is protected as labels
// says, and db. up notes what it was asked, and says how each sync went.
type guardedHost struct {
	*follower
	ups []string
}

func newGuardedHost(t *testing.T, web, db string) *guardedHost {
	h := &guardedHost{follower: newFollower(t)}
	h.services["50-apps"] = []string{"db", "web"}
	h.runs["50-apps"] = []fakeCtr{{id: "web1", service: "web", labels: web}, {id: "db1", service: "db", labels: db}}
	h.api.agent.up = func(_ context.Context, stack string, args ...string) error {
		h.ups = append(h.ups, strings.Join(args, " "))
		return nil
	}
	return h
}

func (h *guardedHost) sync(req protocol.SyncRequest) history.Run {
	h.t.Helper()
	if err := h.api.fetchNow(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	req.User = "tester"
	run, lock, err := h.api.startWith("50-apps", req, false)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.api.finishWith(run, req, lock, h.api.fetchNow)
}

func (h *guardedHost) apps() status.Stack {
	h.t.Helper()
	r, _ := h.report()
	return r.Stacks[slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })]
}

func TestSyncProtected(t *testing.T) {
	yes := true

	t.Run("force leaves it, and its files are noted", func(t *testing.T) {
		h := newGuardedHost(t, protectedPair, "")
		h.binds["50-apps"] = []string{"shared"}
		run := h.sync(protocol.SyncRequest{Force: true})
		if run.Result != history.Succeeded || !slices.Equal(h.ups, []string{"--force-recreate --no-deps db"}) {
			t.Fatalf("%+v, up %q", run, h.ups)
		}
		d, err := h.api.agent.history.Deployed("50-apps")
		if rec, ok := d.Service("web"); err != nil || !ok || !rec.Has("web1") || rec.Files["shared/x"] == "" {
			t.Errorf("noted %+v, %v", d, err)
		}
	})

	// Whatever changes while the sync looks, what it brings up is what its
	// last look at the containers found.
	t.Run("one protected while the sync looks", func(t *testing.T) {
		for at := 1; at <= 6; at++ {
			h := newGuardedHost(t, "", "")
			h.runs["50-apps"] = append(h.runs["50-apps"], fakeCtr{id: "other1", service: "other"})
			n, last := 0, 0
			h.asked = func() error {
				if n++; n == at {
					h.runs["50-apps"][0].labels, h.runs["50-apps"][2].labels = protectedPair, protectedPair
				}
				return nil
			}
			up := h.api.agent.up
			h.api.agent.up = func(ctx context.Context, stack string, args ...string) error {
				last = n
				return up(ctx, stack, args...)
			}
			h.sync(protocol.SyncRequest{Force: true, Prune: &yes})
			// Seen, prune is refused; not seen, nothing was protected yet.
			if at <= n && last >= at || last == 0 && len(h.ups) != 0 {
				t.Errorf("protected at listing %d, up after %d: %q", at, last, h.ups)
			}
		}
	})

	t.Run("one protected while the stack comes up", func(t *testing.T) {
		h := newGuardedHost(t, "", "")
		h.binds["50-apps"] = []string{"shared"}
		h.started["50-apps"] = []time.Time{time.Now().Add(-time.Hour)}
		up := h.api.agent.up
		h.api.agent.up = func(ctx context.Context, stack string, args ...string) error {
			h.runs["50-apps"][0].labels = protectedPair
			return up(ctx, stack, args...)
		}
		h.sync(protocol.SyncRequest{})
		if !slices.Equal(h.ups, []string{"", "--force-recreate --no-deps db"}) {
			t.Errorf("up %q", h.ups)
		}
	})

	t.Run("a file of it goes after a person made it again", func(t *testing.T) {
		h := newGuardedHost(t, protectedPair, "")
		h.binds["50-apps"] = []string{"shared"}
		// What is noted is of the container before, from before the file came.
		d := history.Deployed{Commit: "c", At: time.Now(), Services: map[string]history.Service{"web": {Containers: []string{"web0"}, Files: map[string]string{}}}}
		if err := h.api.agent.history.SetDeployed("50-apps", d); err != nil {
			t.Fatal(err)
		}
		h.git(h.upstream, "rm", "-q", "h1/shared/x")
		h.commit(h.upstream, map[string]string{"h1/shared/y": "a\n"})
		run := h.sync(protocol.SyncRequest{})
		st := h.apps()
		if web := st.Services[1]; run.Result == history.Failed || web.Name != "web" || web.Sync != status.OutOfSync || !web.Mounts {
			t.Errorf("%+v, %+v", run, st)
		}
	})

	t.Run("Docker does not answer before the checkout moves", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			fails int
			ok    bool
		}{{"once", 1, true}, {"twice", 2, false}} {
			h := newGuardedHost(t, protectedPair, "")
			h.binds["50-apps"] = []string{"shared"}
			h.git(h.upstream, "rm", "-q", "h1/shared/x")
			h.commit(h.upstream, map[string]string{"h1/shared/y": "a\n"})
			before := h.git(h.clone, "rev-parse", "HEAD")
			n := 0
			h.asked = func() error {
				// The report, then what the sync notes before it moves it.
				if n++; n >= 2 && n < 2+c.fails {
					return errors.New("no")
				}
				return nil
			}
			run := h.sync(protocol.SyncRequest{})
			if moved := h.git(h.clone, "rev-parse", "HEAD") != before; (run.Result != history.Failed) != c.ok || moved != c.ok {
				t.Errorf("%s: %+v, moved %v", c.name, run, moved)
			}
			// What web lost shows all the same.
			if web := h.apps().Services[1]; c.ok && !web.Mounts {
				t.Errorf("%s: %+v", c.name, web)
			}
		}
	})

	t.Run("prune with a protected one that Git dropped", func(t *testing.T) {
		h := newGuardedHost(t, "", "")
		h.runs["50-apps"] = append(h.runs["50-apps"], fakeCtr{id: "gone1", service: "gone", labels: protectedPair}, fakeCtr{id: "other1", service: "other"})
		h.commit(h.upstream, map[string]string{SettingsFile: `{"auto": ["h1/50-apps"], "prune": ["h1/50-apps"]}`})
		if err := h.api.fetchNow(t.Context()); err != nil {
			t.Fatal(err)
		}
		if st := h.apps(); !st.Auto || !st.Prune || st.Prunable() || wanted(st, "x") {
			t.Errorf("the automatic sync would start: %+v", st)
		}
		// As the setting asks, the services are synced and the rest waits.
		run := h.sync(protocol.SyncRequest{Force: true})
		if run.Result != history.Succeeded || run.Unsettled || run.Options.Prune || !slices.Equal(h.ups, []string{"--force-recreate"}) {
			t.Errorf("by the setting: %+v, up %q", run, h.ups)
		}
		h.ups = nil
		if run = h.sync(protocol.SyncRequest{Prune: &yes}); run.Result != history.Failed || !strings.Contains(run.Err, "prune would remove gone-3, protected") || len(h.ups) != 0 {
			t.Errorf("asked for: %+v, up %q", run, h.ups)
		}
		pl, err := h.api.plan(t.Context(), "50-apps", protocol.SyncRequest{})
		if err != nil || pl.Refused != "" || pl.Prune || len(pl.Removes) != 0 {
			t.Errorf("a dry run by the setting: %+v, %v", pl, err)
		}
		if pl, err = h.api.plan(t.Context(), "50-apps", protocol.SyncRequest{Prune: &yes}); err != nil || !strings.Contains(pl.Refused, "prune would remove gone-3, protected") {
			t.Errorf("a dry run with prune: %+v, %v", pl, err)
		}
	})
}

// What a dry run says of a label only Git has, the sync does before the
// checkout is written (R47, R58).
func TestPlanProtected(t *testing.T) {
	const file = "h1/50-apps/docker-compose.yml"
	service := func(name, label string) string { return "  " + name + ":\n    image: a\n" + label }
	const label = "    labels:\n      mizusaki.protected: \"true\"\n"
	setup := func(t *testing.T, after string) *guardedHost {
		h := newGuardedHost(t, "", "")
		h.commit(h.upstream, map[string]string{file: "services:\n" + service("web", "") + service("db", "")})
		h.git(h.clone, "pull", "-q")
		h.commit(h.upstream, map[string]string{file: "services:\n" + after})
		return h
	}
	plan := func(h *guardedHost, req protocol.SyncRequest) protocol.Plan {
		h.t.Helper()
		pl, err := h.api.plan(h.t.Context(), "50-apps", req)
		if err != nil {
			h.t.Fatal(err)
		}
		return pl
	}
	of := func(pl protocol.Plan, name string) protocol.PlanService {
		i := slices.IndexFunc(pl.Services, func(s protocol.PlanService) bool { return s.Name == name })
		if i < 0 {
			return protocol.PlanService{}
		}
		return pl.Services[i]
	}

	h := setup(t, service("web", label)+service("db", "    user: x\n"))
	if pl := plan(h, protocol.SyncRequest{}); pl.Refused != "" || !of(pl, "web").Protected || of(pl, "web").Recreate || !of(pl, "db").Recreate || of(pl, "db").Protected {
		t.Errorf("web labelled: %+v", pl)
	}
	head := h.git(h.clone, "rev-parse", "HEAD")
	if pl := plan(h, protocol.SyncRequest{Services: []string{"web"}}); !strings.Contains(pl.Refused, "web is protected") {
		t.Errorf("web labelled and chosen: %+v", pl)
	}
	if r, _ := h.report(); !r.Stacks[1].Services[1].Protected || r.Stacks[1].Services[0].Protected {
		t.Errorf("the report of web labelled: %+v", r.Stacks[1].Services)
	}
	if _, _, err := h.api.startWith("50-apps", protocol.SyncRequest{User: "tester", Services: []string{"web"}}, false); err == nil || !strings.Contains(err.Error(), "web is protected") || h.git(h.clone, "rev-parse", "HEAD") != head {
		t.Errorf("a sync of web: %v", err)
	}

	h = setup(t, service("web", label)+service("db", label))
	head = h.git(h.clone, "rev-parse", "HEAD")
	if pl := plan(h, protocol.SyncRequest{}); !strings.Contains(pl.Refused, "every service of 50-apps is protected") {
		t.Errorf("all labelled: %+v", pl)
	}
	if _, _, err := h.api.startWith("50-apps", protocol.SyncRequest{User: "tester"}, false); err == nil || !strings.Contains(err.Error(), "every service of 50-apps is protected") || h.git(h.clone, "rev-parse", "HEAD") != head {
		t.Errorf("a sync with all labelled: %v", err)
	}

	// Git drops a label that no container has yet: it counts no more, in the
	// dry run and in the sync.
	h = setup(t, service("web", "")+service("db", "    user: x\n"))
	h.own["50-apps/web"] = protectedOne
	if pl := plan(h, protocol.SyncRequest{}); pl.Refused != "" || of(pl, "web").Protected {
		t.Errorf("the label dropped: %+v", pl)
	}
	// With one that has it, it does.
	h.runs["50-apps"][0].labels = protectedPair
	if pl := plan(h, protocol.SyncRequest{}); !of(pl, "web").Protected {
		t.Errorf("the label dropped, and on the container: %+v", pl)
	}

	// A service back in Git takes back its container, which is protected.
	h = setup(t, service("web", "")+service("db", "")+service("agent", ""))
	h.runs["50-apps"] = append(h.runs["50-apps"], fakeCtr{id: "agent1", service: "agent", labels: protectedPair})
	if pl := plan(h, protocol.SyncRequest{}); pl.Refused != "" || !of(pl, "agent").New || !of(pl, "agent").Protected || of(pl, "agent").Recreate {
		t.Errorf("agent back in Git: %+v", pl)
	}
}

// An env file Git adds in the same commit as its env_file entry holds values
// as any other, and a dry run only counts it (R27).
func TestNewEnvFileStaysOut(t *testing.T) {
	const file = "h1/50-apps/docker-compose.yml"
	for _, entry := range []string{"env_file: ./runtime.cfg", "env_file:\n    # what it runs with\n    - ./runtime.cfg", "env_file: [\"./runtime.cfg\"]",
		"env_file: [ { path: ./runtime.cfg, required: true } ]", "env_file: ./runtime.cfg\t# what it runs with", "env_file: [\n      ./runtime.cfg\n    ]"} {
		testNewEnvFile(t, file, entry)
	}
}

func testNewEnvFile(t *testing.T, file, entry string) {
	h := newGuardedHost(t, "", "")
	h.binds["50-apps"] = []string{"50-apps"}
	h.commit(h.upstream, map[string]string{file: "services:\n  web:\n    image: a\n"})
	h.git(h.clone, "pull", "-q")
	h.commit(h.upstream, map[string]string{file: "services:\n  web:\n    image: a\n    " + entry + "\n", "h1/50-apps/runtime.cfg": "TOKEN=not-for-the-page\n"})
	pl, err := h.api.plan(t.Context(), "50-apps", protocol.SyncRequest{})
	if err != nil || strings.Contains(pl.Diff.Text, "not-for-the-page") || !strings.Contains(pl.Diff.Text, "env_file") || pl.Diff.EnvFiles != 1 {
		t.Errorf("%+v, %v", pl.Diff, err)
	}
	r, _ := h.report()
	g, err := h.api.agent.ServiceGit(t.Context(), r, "50-apps", "web")
	if err != nil || strings.Contains(g.Diff, "not-for-the-page") || g.EnvFiles != 1 {
		t.Errorf("%+v, %v", g, err)
	}
}

// What a sync brings up and records is the commit it is for: it stops when
// someone works in the checkout after it was brought up to Git.
func TestSyncCheckoutChanged(t *testing.T) {
	const edited = "1 tracked file in the checkout changed during the sync"
	edit := func(h *guardedHost) {
		if err := os.WriteFile(filepath.Join(h.clone, "h1/shared/x"), []byte("mine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// onMerge runs before or after Git brings the checkout forward.
	onMerge := func(h *guardedHost, before, after func()) {
		run := h.api.agent.repo.Run
		h.api.agent.repo.Run = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			if args[0] != "merge" {
				return run(ctx, dir, env, name, args...)
			}
			before()
			defer after()
			return run(ctx, dir, env, name, args...)
		}
	}
	none := func() {}
	for name, c := range map[string]struct {
		commit bool
		during func(*guardedHost)
		ups    []string
		want   string
	}{
		"a commit before the fast-forward": {true, func(h *guardedHost) {
			onMerge(h, func() {
				h.git(h.clone, "pull", "-q")
				h.commit(h.clone, map[string]string{"h1/shared/x": "mine\n"})
			}, none)
		}, nil, "the checkout moved to "},
		"an edit after the fast-forward":  {true, func(h *guardedHost) { onMerge(h, none, func() { edit(h) }) }, nil, edited},
		"an edit with nothing new in Git": {false, func(h *guardedHost) { h.asked = func() error { edit(h); return nil } }, nil, edited},
		"an edit while the stack comes up": {false, func(h *guardedHost) {
			up := h.api.agent.up
			h.api.agent.up = func(ctx context.Context, stack string, args ...string) error {
				edit(h)
				return up(ctx, stack, args...)
			}
		}, []string{""}, edited},
	} {
		for _, force := range []bool{false, true} {
			if force && len(c.ups) > 0 {
				// Force makes every container at once.
				continue
			}
			h := newGuardedHost(t, "", "")
			h.binds["50-apps"] = []string{"shared"}
			if len(c.ups) > 0 {
				h.started["50-apps"] = []time.Time{time.Now().Add(-time.Hour)}
			}
			if c.commit {
				h.commit(h.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
			}
			if err := h.api.fetchNow(t.Context()); err != nil {
				t.Fatal(err)
			}
			req := protocol.SyncRequest{User: "tester", Force: force}
			run, lock, err := h.api.startWith("50-apps", req, false)
			if err != nil {
				t.Fatal(err)
			}
			c.during(h)
			run = h.api.finishWith(run, req, lock, h.api.fetchNow)
			if run.Result != history.Failed || !strings.Contains(run.Err, c.want) || !slices.Equal(h.ups, c.ups) {
				t.Errorf("%s, force %v: %s %q, up %q", name, force, run.Result, run.Err, h.ups)
			}
			if d, err := h.api.agent.history.Deployed("50-apps"); err != nil || d != nil {
				t.Errorf("%s, force %v: recorded %+v, %v", name, force, d, err)
			}
		}
	}
}
