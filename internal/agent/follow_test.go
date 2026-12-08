package agent

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/run"
)

// follower is a host with a real checkout and a Docker that says each stack
// runs one container just as its files want it.
type follower struct {
	t               *testing.T
	upstream, clone string
	binds           map[string][]string // of each stack, under the host's directory
	api             *API
}

func newFollower(t *testing.T) *follower {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	f := &follower{t: t, upstream: filepath.Join(t.TempDir(), "upstream"), clone: filepath.Join(t.TempDir(), "clone"), binds: map[string][]string{}}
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
	case args[0] == "ps":
		out = strings.Join(stacks, "\n")
	case args[0] == "inspect":
		var list []string
		for _, st := range stacks {
			list = append(list, fmt.Sprintf(`{"ID":%q,"Name":"/x","State":{"Status":"running","StartedAt":%q,"Health":{"Status":"healthy"}},"Config":{"Labels":{"com.docker.compose.project":%q,
				"com.docker.compose.service":"web","com.docker.compose.config-hash":"h","com.docker.compose.project.working_dir":%q,"com.docker.compose.version":"5.7.1"}}}`,
				st, time.Now().Add(time.Hour).Format(time.RFC3339), st, filepath.Join(f.clone, "h1", st)))
		}
		out = "[" + strings.Join(list, ",") + "]"
	case slices.Contains(args, "--hash"):
		out = "web h\n"
	default:
		name := strings.Split(args[2], "/")[1]
		var binds []string
		for _, b := range f.binds[name] {
			binds = append(binds, fmt.Sprintf(`{"type":"bind","source":%q}`, filepath.Join(dir, b)))
		}
		out = fmt.Sprintf(`{"name":%q,"services":{"web":{"restart":"always","volumes":[%s]}}}`, name, strings.Join(binds, ","))
	}
	return []byte(out), "", nil
}

// report asks for a new report and returns it with "stack: files" for each
// stack that Git has changes for.
func (f *follower) report() (protocol.Report, string) {
	f.t.Helper()
	f.api.at = time.Time{}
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
	if _, pending := f.report(); pending != "50-apps: h1/shared/x" {
		t.Errorf("what a mounted link leads to changed: %q", pending)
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
