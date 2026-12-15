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
		f := setup(t)
		f.commit(f.upstream, map[string]string{"h1/50-apps/new.conf": "git\n", "h1/50-apps/ignored.conf": "git\n"})
		for _, name := range []string{"new.conf", "ignored.conf"} {
			if err := os.WriteFile(filepath.Join(f.clone, "h1/50-apps", name), []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// One Git ignores is written over, and refuses nothing.
		if err := os.WriteFile(filepath.Join(f.clone, ".git/info/exclude"), []byte("ignored.conf\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pl := plan(t, f, "50-apps", protocol.SyncRequest{})
		if !strings.Contains(pl.Refused, "the checkout has h1/50-apps/new.conf, which Git does not track") {
			t.Errorf("plan: %+v", pl)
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
}
