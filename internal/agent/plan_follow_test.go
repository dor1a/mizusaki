package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// TestPlanGit has a dry run go by what Git has (R47), and a sync refuse
// what the dry run says it would, before the checkout is written.
func TestPlanGit(t *testing.T) {
	ctx := context.Background()
	two := "services:\n  web:\n    image: a\n  db:\n    image: b\n"
	file := "h1/50-apps/docker-compose.yml"
	setup := func(t *testing.T) *follower {
		f := newFollower(t)
		f.commit(f.upstream, map[string]string{file: two})
		f.git(f.clone, "pull", "-q")
		return f
	}
	plan := func(t *testing.T, f *follower, stack string, req protocol.SyncRequest) protocol.Plan {
		t.Helper()
		pl, err := f.api.plan(ctx, stack, req)
		if err != nil {
			t.Fatal(err)
		}
		return pl
	}
	service := func(pl protocol.Plan, name string) protocol.PlanService {
		i := slices.IndexFunc(pl.Services, func(s protocol.PlanService) bool { return s.Name == name })
		if i < 0 {
			return protocol.PlanService{}
		}
		return pl.Services[i]
	}
	why := func(ps protocol.PlanService, part string) bool {
		return slices.ContainsFunc(ps.Why, func(w string) bool { return strings.Contains(w, part) })
	}
	head := func(f *follower) string { return f.git(f.clone, "rev-parse", "HEAD") }
	yes := true

	t.Run("the stack gone from Git", func(t *testing.T) {
		f := setup(t)
		f.git(f.upstream, "rm", "-q", file)
		f.commit(f.upstream, nil)
		pl := plan(t, f, "50-apps", protocol.SyncRequest{})
		if !strings.Contains(pl.Refused, "Git has no h1/50-apps any more") || !service(pl, "web").Gone {
			t.Errorf("plan: %+v", pl)
		}
		r, _ := f.report()
		if sg, err := f.api.agent.ServiceGit(ctx, r, "50-apps", "web"); err != nil || !sg.Gone || sg.Whole {
			t.Errorf("what Git has for web: %+v, %v", sg, err)
		}
		before := head(f)
		req := protocol.SyncRequest{User: "t"}
		run, lock, err := f.api.startWith("50-apps", req, false)
		if err != nil {
			t.Fatal(err)
		}
		if run = f.api.finishWith(run, req, lock, f.api.fetch); run.Result != history.Failed || head(f) != before {
			t.Errorf("the sync: %+v, the checkout at %s", run, head(f))
		}
	})

	t.Run("a chosen service gone from Git", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: "services:\n  db:\n    image: b\n"})
		req := protocol.SyncRequest{User: "t", Services: []string{"web"}}
		if pl := plan(t, f, "50-apps", req); !strings.Contains(pl.Refused, "Git has no service web in 50-apps any more") {
			t.Errorf("plan: %+v", pl)
		}
		before := head(f)
		run, lock, err := f.api.startWith("50-apps", req, false)
		if err != nil {
			t.Fatal(err)
		}
		run = f.api.finishWith(run, req, lock, f.api.fetch)
		if run.Result != history.Failed || !strings.Contains(run.Err, "no service web") || head(f) != before {
			t.Errorf("the sync: %+v, the checkout at %s", run, head(f))
		}
	})

	t.Run("a new stack", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{"h1/60-new/docker-compose.yml": "services:\n  web:\n    image: a\n"})
		if ps := service(plan(t, f, "60-new", protocol.SyncRequest{}), "web"); !ps.New || !why(ps, "new in Git") {
			t.Errorf("web: %+v", ps)
		}
	})

	t.Run("services that cannot be cut out", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: "services: {db: {image: b}}\n"})
		if pl := plan(t, f, "50-apps", protocol.SyncRequest{Prune: &yes}); !pl.Unsure || !pl.Prune {
			t.Errorf("plan: %+v", pl)
		}
	})

	t.Run("the lock taken", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: two + "  x:\n    image: c\n"})
		lock, err := f.api.agent.lock()
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if pl := plan(t, f, "50-apps", protocol.SyncRequest{}); pl.Refused != errLocked.Error() {
			t.Errorf("plan: %+v", pl)
		}
	})

	t.Run("an untracked file where Git adds one", func(t *testing.T) {
		write := func(t *testing.T, f *follower, name string) {
			t.Helper()
			path := filepath.Join(f.clone, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range []struct{ what, git, mine, want string }{
			{"a file", "h1/50-apps/new.conf", "h1/50-apps/new.conf", "at h1/50-apps/new.conf, where"},
			// The fast-forward stops for one Git ignores as well.
			{"an ignored file", "h1/50-apps/ignored.conf", "h1/50-apps/ignored.conf", "at h1/50-apps/ignored.conf, where"},
			{"a file where Git has a directory", "h1/50-apps/conf.d/x", "h1/50-apps/conf.d", "at h1/50-apps/conf.d, where"},
			// What the checkout has under the path can be named by a value
			// from an env file: only the path in Git is said.
			{"a directory where Git has a file", "h1/cache", "h1/cache/localOnly900/x", "at h1/cache, where"},
		} {
			t.Run(c.what, func(t *testing.T) {
				f := setup(t)
				f.commit(f.upstream, map[string]string{c.git: "git\n"})
				write(t, f, c.mine)
				if err := os.WriteFile(filepath.Join(f.clone, ".git/info/exclude"), []byte("ignored.conf\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				pl := plan(t, f, "50-apps", protocol.SyncRequest{})
				if !strings.Contains(pl.Refused, "the checkout has something Git does not track "+c.want) || strings.Contains(pl.Refused, "localOnly900") {
					t.Errorf("plan: %+v", pl)
				}
			})
		}
	})

	t.Run("commits of other stacks", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "b\n"})
		if pl := plan(t, f, "50-apps", protocol.SyncRequest{}); pl.Behind != 1 || len(pl.Commits) != 0 || pl.From == pl.To {
			t.Errorf("plan: %+v", pl)
		}
	})

	t.Run("a mount a variable picks", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{"h1/deploy/secretvalue/x": "a\n"})
		f.git(f.clone, "pull", "-q")
		f.binds["50-apps"] = []string{"deploy/secretvalue"}
		f.written["50-apps"] = []string{"deploy/${TOKEN}"}
		f.commit(f.upstream, map[string]string{"h1/deploy/secretvalue/x": "b\n"})
		pl := plan(t, f, "50-apps", protocol.SyncRequest{})
		if ps := service(pl, "web"); !ps.Recreate || !why(ps, "a file that changes, at a path a variable picks") {
			t.Errorf("web: %+v", ps)
		}
		r, _ := f.report()
		sg, err := f.api.agent.ServiceGit(ctx, r, "50-apps", "web")
		if err != nil || sg.Hidden != 1 {
			t.Errorf("what Git has for web: %+v, %v", sg, err)
		}
		for what, v := range map[string]any{"plan": pl, "service": sg, "report": r} {
			if data, _ := json.Marshal(v); bytes.Contains(data, []byte("secretvalue")) {
				t.Errorf("the %s has the value: %s", what, data)
			}
		}
	})

	t.Run("a mount of the host's directory", func(t *testing.T) {
		f := setup(t)
		f.binds["50-apps"] = []string{"."}
		f.commit(f.upstream, map[string]string{"h1/shared/x": "b\n"})
		if ps := service(plan(t, f, "50-apps", protocol.SyncRequest{}), "web"); !why(ps, "mounts h1/shared/x, which changes") {
			t.Errorf("web: %+v", ps)
		}
	})

	t.Run("Git moved since", func(t *testing.T) {
		f := setup(t)
		seen := f.commit(f.upstream, map[string]string{file: two + "  x:\n    image: c\n"})
		f.api.fetch(ctx)
		f.commit(f.upstream, map[string]string{file: two + "  y:\n    image: d\n"})
		f.api.fetch(ctx)
		var no *refusal
		if _, _, err := f.api.startWith("50-apps", protocol.SyncRequest{User: "t", Commit: seen}, false); !errors.As(err, &no) || !strings.Contains(no.msg, "nothing was changed") {
			t.Errorf("a sync of what Git no longer has: %v", err)
		}
		// Git moves once the sync started: it stops at the fetch.
		r, _ := f.report()
		req := protocol.SyncRequest{User: "t", Commit: r.Source.Commit}
		run, lock, err := f.api.startWith("50-apps", req, false)
		if err != nil {
			t.Fatal(err)
		}
		f.commit(f.upstream, map[string]string{file: two + "  z:\n    image: e\n"})
		before := head(f)
		run = f.api.finishWith(run, req, lock, f.api.fetch)
		// It counts against the commit asked for, not the one it did not try.
		if run.Result != history.Failed || !strings.Contains(run.Err, "nothing was changed") || head(f) != before || run.Target != req.Commit {
			t.Errorf("the sync: %+v, the checkout at %s", run, head(f))
		}
		if i := slices.IndexFunc(run.Steps, func(s history.Step) bool { return s.Name == history.StepFetch }); i < 0 || run.Steps[i].State != history.StepFailed {
			t.Errorf("steps: %+v", run.Steps)
		}
	})

	t.Run("two services changed in one hunk", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: "services:\n  web:\n    image: a2\n  db:\n    image: b2\n"})
		f.api.fetch(ctx)
		r, _ := f.report()
		sg, err := f.api.agent.ServiceGit(ctx, r, "50-apps", "web")
		if err != nil || !strings.Contains(sg.Diff, "+    image: a2") || strings.Contains(sg.Diff, "image: b2") || !strings.Contains(sg.Diff, "diff --git a/"+file) {
			t.Errorf("web's diff: %v\n%s", err, sg.Diff)
		}
	})

	t.Run("the checkout's files broken", func(t *testing.T) {
		f := setup(t)
		f.broken["50-apps"] = true
		f.commit(f.upstream, map[string]string{file: two + "  x:\n    image: c\n"})
		pl, err := f.api.plan(ctx, "50-apps", protocol.SyncRequest{Prune: &yes})
		if err != nil || !strings.Contains(pl.Diff.Text, "image: c") || !pl.Unsure {
			t.Errorf("plan: %+v, %v", pl, err)
		}
	})

	t.Run("the result comes with the end", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: two + "  x:\n    image: c\n"})
		req := protocol.SyncRequest{User: "t"}
		run, lock, err := f.api.startWith("50-apps", req, false)
		if err != nil {
			t.Fatal(err)
		}
		var seen []history.Run
		f.api.agent.deploy(withLock(ctx, lock), &run, req, f.api.fetch, func(r history.Run) { seen = append(seen, r) })
		lock.Close()
		f.api.syncing.Unlock()
		for _, r := range seen {
			if r.Result != history.Running {
				t.Errorf("shown as %s before it ended: %+v", r.Result, r.Steps)
			}
		}
		if run.Result == history.Running || run.Finished.IsZero() || slices.ContainsFunc(run.Steps, func(s history.Step) bool { return s.State == history.StepRunning }) {
			t.Errorf("at the end: %+v", run)
		}
	})

	t.Run("an env file Git tracks", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{"h1/50-apps/.env": "TAG=markerABC\n", "h1/50-apps/app.env": "KEY=markerKEY1\n"})
		f.git(f.clone, "pull", "-q")
		f.binds["50-apps"] = []string{"50-apps"}
		f.commit(f.upstream, map[string]string{"h1/50-apps/.env": "TAG=markerDEF\n", "h1/50-apps/app.env": "KEY=markerKEY2\n", "h1/50-apps/web.conf": "a\n"})
		pl := plan(t, f, "50-apps", protocol.SyncRequest{})
		r, _ := f.report()
		sg, err := f.api.agent.ServiceGit(ctx, r, "50-apps", "web")
		d, derr := f.api.stackDiff(ctx, r, r.Stacks[slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })])
		if err != nil || derr != nil || pl.Diff.EnvFiles != 2 || sg.EnvFiles != 2 || d.EnvFiles != 2 || !strings.Contains(pl.Diff.Text, "web.conf") || !strings.Contains(sg.Diff, "web.conf") {
			t.Errorf("plan %+v, service %+v %v, diff %+v %v", pl.Diff, sg, err, d, derr)
		}
		for what, v := range map[string]any{"plan": pl, "service": sg, "diff": d} {
			if data, _ := json.Marshal(v); bytes.Contains(data, []byte("marker")) {
				t.Errorf("the %s has a value: %s", what, data)
			}
		}
	})

	t.Run("a chosen service in a file that cannot be cut", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: "services: {db: {image: b}}\n"})
		req := protocol.SyncRequest{User: "t", Services: []string{"web"}}
		if pl := plan(t, f, "50-apps", req); !strings.Contains(pl.Refused, "cannot be cut out") {
			t.Errorf("plan: %+v", pl)
		}
		before := head(f)
		run, lock, err := f.api.startWith("50-apps", req, false)
		if err != nil {
			t.Fatal(err)
		}
		if run = f.api.finishWith(run, req, lock, f.api.fetch); run.Result != history.Failed || !strings.Contains(run.Err, "cannot be cut out") || head(f) != before {
			t.Errorf("the sync: %+v, the checkout at %s", run, head(f))
		}
	})

	t.Run("a chosen service put under a profile", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: "services:\n  web:\n    image: a\n    profiles:\n      - jobs\n  db:\n    image: b\n"})
		if pl := plan(t, f, "50-apps", protocol.SyncRequest{Services: []string{"web"}}); !strings.Contains(pl.Refused, "under a profile") {
			t.Errorf("plan: %+v", pl)
		}
		if pl := plan(t, f, "50-apps", protocol.SyncRequest{}); pl.Refused != "" {
			t.Errorf("a sync of all: %+v", pl)
		}
	})

	t.Run("a service gone and not chosen", func(t *testing.T) {
		f := setup(t)
		f.commit(f.upstream, map[string]string{file: "services:\n  web:\n    image: a2\n"})
		ps := service(plan(t, f, "50-apps", protocol.SyncRequest{Prune: &yes, Services: []string{"web"}}), "db")
		if !ps.Gone || ps.Skip {
			t.Errorf("db: %+v", ps)
		}
	})

	t.Run("a service gone from a file that could not be cut", func(t *testing.T) {
		f := newFollower(t)
		f.commit(f.upstream, map[string]string{file: "services: {web: {image: a}, db: {image: b}}\n"})
		f.git(f.clone, "pull", "-q")
		f.commit(f.upstream, map[string]string{file: "services:\n  db:\n    image: b\n"})
		f.api.fetch(ctx)
		r, _ := f.report()
		sg, err := f.api.agent.ServiceGit(ctx, r, "50-apps", "web")
		if err != nil || !sg.Gone || !strings.Contains(sg.Diff, "-services: {web: {image: a}, db: {image: b}}") {
			t.Errorf("what Git has for web: %+v, %v", sg, err)
		}
	})

	t.Run("a service that reads its files by itself", func(t *testing.T) {
		f := setup(t)
		f.binds["50-apps"] = []string{"shared"}
		f.labels["50-apps"] = `{"mizusaki.files":"ignore"}`
		f.commit(f.upstream, map[string]string{"h1/shared/x": "b\n"})
		f.api.fetch(ctx)
		r, pending := f.report()
		sg, err := f.api.agent.ServiceGit(ctx, r, "50-apps", "web")
		if err != nil || !sg.Ignored || !strings.Contains(sg.Diff, "+b") || strings.Contains(pending, "50-apps") {
			t.Errorf("what Git has for web: %+v, %v; pending %q", sg, err, pending)
		}
	})

	t.Run("prune of a service in another profile", func(t *testing.T) {
		f := setup(t)
		// web runs, but outside the default profiles.
		f.services["50-apps"], f.profiled["50-apps"] = []string{"db"}, []string{"web"}
		f.commit(f.upstream, map[string]string{file: "services:\n  db:\n    image: b\n"})
		pl := plan(t, f, "50-apps", protocol.SyncRequest{Prune: &yes})
		if !slices.Equal(pl.Removes, []string{"web-1"}) || pl.Unsure {
			t.Errorf("plan: %+v", pl)
		}
	})

	t.Run("prune of what was not shown", func(t *testing.T) {
		shown := protocol.SyncRequest{User: "t", Prune: &yes, Checked: true}
		// Before it starts: web is an orphan by then.
		f := setup(t)
		f.services["50-apps"] = []string{"db"}
		var no *refusal
		if _, _, err := f.api.startWith("50-apps", shown, false); !errors.As(err, &no) || !strings.Contains(no.msg, "prune would remove web-1") {
			t.Errorf("a sync not shown web-1: %v", err)
		}
		shown.Removes = []string{"web-1"}
		run, lock, err := f.api.startWith("50-apps", shown, false)
		if err != nil {
			t.Fatalf("a sync shown web-1: %v", err)
		}
		f.api.finishWith(run, shown, lock, f.api.fetch)
		// Once it started: the sync stops before it brings the stack up.
		f = setup(t)
		shown.Removes = nil
		run, lock, err = f.api.startWith("50-apps", shown, false)
		if err != nil {
			t.Fatal(err)
		}
		f.services["50-apps"] = []string{"db"}
		run = f.api.finishWith(run, shown, lock, f.api.fetch)
		if run.Result != history.Failed || !strings.Contains(run.Err, "prune would remove web-1") || slices.ContainsFunc(run.Steps, func(s history.Step) bool { return s.Name == history.StepUp && s.State != history.StepSkipped }) {
			t.Errorf("the sync: %+v", run)
		}
	})
}
