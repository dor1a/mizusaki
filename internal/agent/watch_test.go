package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/notify"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/run"
	"github.com/dor1a/mizusaki/internal/status"
)

// watcher is a follower whose Compose gives each stack's service a hash
// that follows the stack's file ("a\n" gives h, anything else x), fails to
// read a file that holds "broken", and whose containers carry the hash in
// labels (h by default). Docker can be made to fail.
type watcher struct {
	*follower
	mu        sync.Mutex
	labels    map[string]string
	dockerErr bool
}

func newWatcher(t *testing.T) *watcher {
	w := &watcher{follower: newFollower(t), labels: map[string]string{}}
	w.api.agent.compose.Run = w.run
	w.api.agent.docker.Run = w.run
	listening(w.follower, w.api)
	return w
}

func (w *watcher) file(stack string) string {
	data, _ := os.ReadFile(filepath.Join(w.clone, "h1", stack, "docker-compose.yml"))
	return string(data)
}

func (w *watcher) hash(stack string) string {
	if w.file(stack) == "a\n" {
		return "h"
	}
	return "x"
}

func (w *watcher) setLabel(stack, hash string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.labels[stack] = hash
}

func (w *watcher) label(stack string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if l, ok := w.labels[stack]; ok {
		return l
	}
	return "h"
}

func (w *watcher) run(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
	if w.dockerErr && len(args) > 0 && (args[0] == "ps" || args[0] == "inspect") {
		return nil, "", &run.Error{What: "docker " + args[0], Stderr: "Cannot connect to the Docker daemon", Err: errors.New("exit status 1")}
	}
	if len(args) > 2 && args[0] == "compose" && slices.Contains(args, "config") {
		stack := strings.Split(args[2], "/")[1]
		if strings.Contains(w.file(stack), "broken") {
			return nil, "", &run.Error{What: "docker compose", Stderr: "yaml: line 1", Err: errors.New("exit status 15")}
		}
		if slices.Contains(args, "--hash") {
			return []byte("web " + w.hash(stack) + "\n"), "", nil
		}
	}
	out, stderr, err := w.follower.docker(ctx, dir, env, name, args...)
	if len(args) > 0 && args[0] == "inspect" {
		var list []map[string]any
		if json.Unmarshal(out, &list) == nil {
			for _, c := range list {
				id, _ := c["ID"].(string)
				c["Config"].(map[string]any)["Labels"].(map[string]any)["com.docker.compose.config-hash"] = w.label(id)
			}
			out, _ = json.Marshal(list)
		}
	}
	return out, stderr, err
}

// polls does what the agent does on schedule n times and returns the titles
// of what it told.
func (w *watcher) polls(n int) []string {
	var all []string
	for range n {
		w.api.fetch(context.Background())
		w.api.auto(context.Background())
		w.api.watch()
		for _, e := range told(w.api) {
			all = append(all, e.Title)
		}
	}
	return all
}

func (w *watcher) auto(stacks string) {
	w.commit(w.upstream, map[string]string{".cd/mizusaki.json": `{"auto": [` + stacks + `]}`})
	w.git(w.clone, "pull", "-q")
}

// A sync of a commit that failed is told of once: what it left is not told
// of again for that commit (Done when 2).
func TestWatchAfterAFailedSync(t *testing.T) {
	for _, how := range []string{"Compose cannot read it", "the containers went"} {
		t.Run(how, func(t *testing.T) {
			w := newWatcher(t)
			w.auto(`"h1/50-apps"`)
			w.polls(1)
			file := "broken\n"
			if how == "the containers went" {
				file = "b\n"
				w.api.agent.up = func(context.Context, string, ...string) error {
					w.gone["50-apps"] = true
					return errors.New("`docker compose up -d` exited with code 1")
				}
			}
			w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": file})
			if got := w.polls(4); !slices.Equal(got, []string{"h1/50-apps: the sync failed"}) {
				t.Errorf("got %q", got)
			}
		})
	}
}

// When no stack can be read, the host is told of, and again once it can be.
func TestWatchHost(t *testing.T) {
	w := newWatcher(t)
	w.polls(1)
	w.dockerErr = true
	if got := w.polls(4); !slices.Equal(got, []string{"h1: the state of its applications cannot be read"}) {
		t.Fatalf("Docker down: %q", got)
	}
	w.dockerErr = false
	if got := w.polls(2); !slices.Equal(got, []string{"h1: the state of its applications can be read again"}) {
		t.Errorf("Docker back: %q", got)
	}
}

// A stack the agent syncs on its own that it cannot heal is told of.
func TestWatchAutoNotHealed(t *testing.T) {
	for _, how := range []string{"its file edited on the host", "another file edited on the host", "a key the env file lacks"} {
		t.Run(how, func(t *testing.T) {
			w := newWatcher(t)
			if how == "a key the env file lacks" {
				w.commit(w.upstream, map[string]string{"h1/50-apps/.env.example": "NEEDED=\n"})
			}
			w.auto(`"h1/50-apps"`)
			w.polls(1)
			switch how {
			case "its file edited on the host":
				if err := os.WriteFile(filepath.Join(w.clone, "h1/50-apps/docker-compose.yml"), []byte("edited\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "another file edited on the host":
				if err := os.WriteFile(filepath.Join(w.clone, "h1/shared/x"), []byte("edited\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				w.setLabel("50-apps", "z")
			default:
				w.setLabel("50-apps", "z")
			}
			if got := w.polls(5); !slices.Equal(got, []string{"h1/50-apps drifted from Git"}) {
				t.Errorf("got %q", got)
			}
		})
	}
}

// A stack whose commits came in with the sync of another one waits for a
// sync of its own, and the message says so, not that the host changed it.
func TestWatchCommitsOfAnother(t *testing.T) {
	w := newWatcher(t)
	w.auto(`"h1/50-apps"`)
	w.api.agent.up = func(_ context.Context, stack string, _ ...string) error {
		w.setLabel(stack, w.hash(stack))
		return nil
	}
	w.polls(1)
	w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "b\n"})
	if got := w.polls(3); len(got) != 0 {
		t.Fatalf("10-edge waits in Git: %q", got)
	}
	w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	var got []notify.Embed
	for range 3 {
		w.api.fetch(context.Background())
		w.api.auto(context.Background())
		w.api.watch()
		got = append(got, told(w.api)...)
	}
	i := slices.IndexFunc(got, func(e notify.Embed) bool { return strings.HasPrefix(e.Title, "h1/10-edge") })
	if i < 0 || got[i].Title != "h1/10-edge waits for a sync" || !strings.Contains(got[i].Description, "change (t)") ||
		strings.Contains(got[i].Description, "on the host") {
		t.Errorf("got %+v", got)
	}
}

// A stack told of as drifted is not "as Git has it again" while it is not:
// after a sync of it that failed or left it so, or while Git has commits for
// it.
func TestWatchNotBackTooSoon(t *testing.T) {
	for _, how := range []string{"failed sync", "unsettled sync", "new commit"} {
		t.Run(how, func(t *testing.T) {
			w := newWatcher(t)
			w.setLabel("10-edge", "z")
			if got := w.polls(2); !slices.Equal(got, []string{"h1/10-edge drifted from Git"}) {
				t.Fatalf("drifted: %q", got)
			}
			var said []string
			switch how {
			case "failed sync", "unsettled sync":
				w.api.agent.up = func(context.Context, string, ...string) error {
					if how == "failed sync" {
						return errors.New("`docker compose up -d` exited with code 1")
					}
					return nil
				}
				run, lock, err := w.api.start("10-edge", "dor1", false)
				if err != nil {
					t.Fatal(err)
				}
				w.api.finish(run, lock, w.api.fetchNow)
				for _, e := range told(w.api) {
					said = append(said, e.Title)
				}
			case "new commit":
				w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "b\n"})
			}
			said = append(said, w.polls(2)...)
			if slices.Contains(said, "h1/10-edge is as Git has it again") || len(said) > 1 {
				t.Errorf("got %q", said)
			}
		})
	}
}

// What a look found stays in memory when the history cannot be written, so
// nothing is told twice.
func TestWatchHistoryNotWritten(t *testing.T) {
	w := newWatcher(t)
	w.polls(1)
	w.gone["50-apps"] = true
	full := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(full, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.api.agent.history.Dir = full
	got := w.polls(4)
	for _, title := range got {
		if n := strings.Count(strings.Join(got, "\n")+"\n", title+"\n"); n > 1 {
			t.Errorf("%q told %d times: %q", title, n, got)
		}
	}
	if len(got) == 0 {
		t.Error("nothing told")
	}
}

// A variable picks a directory in the stack's own: what changed there is
// counted, not named, and the rest of the stack is named.
func TestFollowValueInBindInStack(t *testing.T) {
	f := newFollower(t)
	f.commit(f.upstream, map[string]string{"h1/50-apps/deploy/secretvalue/x": "a\n", "h1/50-apps/other": "a\n"})
	f.git(f.clone, "pull", "-q")
	f.binds["50-apps"] = []string{"50-apps/deploy/secretvalue"}
	f.written["50-apps"] = []string{"50-apps/deploy/${TOKEN}"}
	literal := 0
	inner := f.api.agent.compose.Run
	f.api.agent.compose.Run = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
		if slices.Contains(args, "--no-interpolate") {
			literal++
		}
		return inner(ctx, dir, env, name, args...)
	}
	f.commit(f.upstream, map[string]string{"h1/50-apps/deploy/secretvalue/x": "b\n", "h1/50-apps/other": "b\n"})
	f.api.fetch(context.Background())
	r, pending := f.report()
	data, _ := json.Marshal(r)
	if bytes.Contains(data, []byte("secretvalue")) || pending != "50-apps: h1/50-apps/other" {
		t.Errorf("got %q: %s", pending, data)
	}
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })
	if r.Stacks[i].Pending.Elsewhere != 1 {
		t.Errorf("counted %+v", r.Stacks[i].Pending)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks/50-apps/diff", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	f.api.Handler().ServeHTTP(rec, req)
	if body := rec.Body.String(); strings.Contains(body, "secretvalue") || !strings.Contains(body, "h1/50-apps/other") {
		t.Errorf("the diff: %s", body)
	}
	// Compose reads the files as written once while they stay the same.
	f.report()
	if literal != 1 {
		t.Errorf("read as written %d times", literal)
	}
}

// What waits to be sent when the agent stops is logged as not sent.
func TestSendLogsWhatIsLeft(t *testing.T) {
	f := newFollower(t)
	var logs bytes.Buffer
	f.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	listening(f, f.api)
	sent := 0
	f.api.teller.post = func(context.Context, notify.Embed) error { sent++; return nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.api.tell("50-apps", notify.Embed{Title: "h1/50-apps synced"})
	f.api.send(ctx)
	if sent != 0 || !strings.Contains(logs.String(), "not sent: the agent stopped") || !strings.Contains(logs.String(), "h1/50-apps synced") {
		t.Errorf("sent %d, logged %q", sent, logs.String())
	}
}

// The commits of a sync include those to what the stack mounts from
// elsewhere.
func TestTellSyncCommitsElsewhere(t *testing.T) {
	f := newFollower(t)
	f.binds["50-apps"] = []string{"shared"}
	f.commit(f.upstream, map[string]string{".cd/mizusaki.json": `{"auto": ["h1/50-apps"]}`})
	f.git(f.clone, "pull", "-q")
	f.api.fetch(context.Background())
	f.api.auto(context.Background())
	listening(f, f.api)
	f.commit(f.upstream, map[string]string{"h1/shared/x": "b\n"})
	f.api.fetch(context.Background())
	f.api.auto(context.Background())
	got := told(f.api)
	if len(got) != 1 || !strings.Contains(got[0].Description, "change (t)") {
		t.Errorf("got %+v", got)
	}
}

func TestWrittenPaths(t *testing.T) {
	a := &Agent{dir: "/c/h1"}
	for path, want := range map[string]string{
		"/c/h1/50-apps":          "./",
		"/c/h1/50-apps/conf":     "./conf",
		"/c/h1/50-apps/..hidden": "./..hidden",
		"/c/h1/shared":           "../shared",
		"/c/h1":                  "..",
		"/etc/localtime":         "/etc/localtime",
		"${X}":                   "${X}",
		"/c/h1/50-apps/${SRC}":   "${SRC}",
		"/c/h1/50-apps/${D}/x":   "${D}/x",
		"/c/h1/50-apps/d/${X}":   "./d/${X}",
	} {
		if got := a.written("50-apps", path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

// embeds does what the agent does on schedule n times and returns what it
// told.
func (w *watcher) embeds(n int) []notify.Embed {
	var all []notify.Embed
	for range n {
		w.api.fetch(context.Background())
		w.api.auto(context.Background())
		w.api.watch()
		all = append(all, told(w.api)...)
	}
	return all
}

// healing makes a sync leave a stack's containers as its file has it.
func (w *watcher) healing() {
	w.api.agent.up = func(_ context.Context, stack string, _ ...string) error {
		w.setLabel(stack, w.hash(stack))
		return nil
	}
}

// restart starts the agent again on the same history.
func (w *watcher) restart(t *testing.T) {
	t.Helper()
	api, err := NewAPI(w.api.agent, Config{Poll: time.Hour}, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	w.api = api
	listening(w.follower, api)
}

// about is what was told of one stack.
func about(got []notify.Embed, stack string) []notify.Embed {
	return slices.DeleteFunc(slices.Clone(got), func(e notify.Embed) bool { return !strings.HasPrefix(e.Title, "h1/"+stack) })
}

// waitsFor checks that a stack was told of as waiting for one commit.
func waitsFor(t *testing.T, got []notify.Embed, stack string) {
	t.Helper()
	list := about(got, stack)
	if len(list) != 1 || list[0].Title != "h1/"+stack+" waits for a sync" || strings.Count(list[0].Description, "change (t)") != 1 {
		t.Errorf("got %+v", got)
	}
}

// What a stack waited for in Git and got with the sync of another one is
// named after a restart too, and when it waited from the first look.
func TestWatchCameAfterRestart(t *testing.T) {
	w := newWatcher(t)
	w.auto(`"h1/50-apps"`)
	w.healing()
	w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "b\n"})
	if got := w.polls(2); len(got) != 0 {
		t.Fatalf("10-edge waits in Git: %q", got)
	}
	w.restart(t)
	w.polls(1)
	w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	waitsFor(t, w.embeds(3), "10-edge")
}

// The same for a commit to what two stacks mount from elsewhere.
func TestWatchCameElsewhere(t *testing.T) {
	w := newWatcher(t)
	w.binds["10-edge"] = []string{"shared"}
	w.binds["50-apps"] = []string{"shared"}
	w.auto(`"h1/50-apps"`)
	w.healing()
	// The sync records what 10-edge mounts, which the change is found by.
	run, lock, err := w.api.start("10-edge", "dor1", false)
	if err != nil {
		t.Fatal(err)
	}
	w.api.finish(run, lock, w.api.fetchNow)
	told(w.api)
	w.polls(2)
	w.commit(w.upstream, map[string]string{"h1/shared/x": "b\n"})
	waitsFor(t, w.embeds(3), "10-edge")
}

// A sync that failed is told of once, also when commits for other stacks
// follow it; and what it brought in did not come with another sync.
func TestWatchFailedThenAnother(t *testing.T) {
	t.Run("Compose cannot read it", func(t *testing.T) {
		w := newWatcher(t)
		w.auto(`"h1/50-apps"`)
		w.polls(1)
		w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "broken\n"})
		if got := w.polls(4); !slices.Equal(got, []string{"h1/50-apps: the sync failed"}) {
			t.Fatalf("the broken commit: %q", got)
		}
		w.commit(w.upstream, map[string]string{"h1/10-edge/notes.txt": "b\n"})
		if got := w.polls(3); len(got) != 0 {
			t.Errorf("a commit to 10-edge: %q", got)
		}
		w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "a\n"})
		if got := w.polls(2); !slices.Equal(got, []string{"h1/50-apps synced"}) {
			t.Errorf("the fix: %q", got)
		}
	})
	t.Run("a manual sync failed", func(t *testing.T) {
		w := newWatcher(t)
		w.auto(`"h1/50-apps"`)
		w.polls(1)
		w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "b\n"})
		w.polls(1)
		w.api.agent.up = func(context.Context, string, ...string) error {
			return errors.New("`docker compose up -d` exited with code 1")
		}
		run, lock, err := w.api.start("10-edge", "dor1", false)
		if err != nil {
			t.Fatal(err)
		}
		w.api.finish(run, lock, w.api.fetchNow)
		var said []string
		for _, e := range told(w.api) {
			said = append(said, e.Title)
		}
		if said = append(said, w.polls(3)...); !slices.Equal(said, []string{"h1/10-edge: the sync failed"}) {
			t.Fatalf("the failed sync: %q", said)
		}
		w.healing()
		w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
		if got := w.polls(3); !slices.Equal(got, []string{"h1/50-apps synced"}) {
			t.Errorf("a commit to 50-apps: %q", got)
		}
		// A commit of its own that came with the sync of 50-apps is named,
		// not the one its failed sync brought in.
		w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "c\n", "h1/50-apps/docker-compose.yml": "c\n"})
		waitsFor(t, w.embeds(3), "10-edge")
	})
}

// A stack that is down only for a service that another's sync brought into
// the checkout waits for a sync.
func TestWatchNewServiceOfAnother(t *testing.T) {
	w := newWatcher(t)
	inner := w.api.agent.compose.Run
	run := func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
		if len(args) > 2 && args[0] == "compose" && slices.Contains(args, "config") {
			if stack := strings.Split(args[2], "/")[1]; stack == "10-edge" && w.file(stack) == "two\n" {
				if slices.Contains(args, "--hash") {
					return []byte("web h\napi h\n"), "", nil
				}
				return []byte(`{"name":"10-edge","services":{"web":{"restart":"always"},"api":{"restart":"always"}}}`), "", nil
			}
		}
		return inner(ctx, dir, env, name, args...)
	}
	w.api.agent.compose.Run = run
	w.api.agent.docker.Run = run
	w.auto(`"h1/50-apps"`)
	w.healing()
	w.polls(1)
	w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "two\n"})
	w.polls(2)
	w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	got := w.embeds(3)
	waitsFor(t, got, "10-edge")
	if list := about(got, "10-edge"); len(list) == 1 && !strings.Contains(list[0].Description, "api: 0 of 1 containers") {
		t.Errorf("why: %q", list[0].Description)
	}
}

// Of a stack whose files cannot be read, and of one only Git has, what a
// variable could pick in its directory is counted, not named.
func TestFollowValueNotRead(t *testing.T) {
	t.Run("unreadable", func(t *testing.T) {
		w := newWatcher(t)
		w.commit(w.upstream, map[string]string{"h1/50-apps/deploy/secretvalue/x": "a\n"})
		w.git(w.clone, "pull", "-q")
		w.binds["50-apps"] = []string{"50-apps/deploy/secretvalue"}
		w.written["50-apps"] = []string{"50-apps/deploy/${TOKEN}"}
		w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "broken\n"})
		w.git(w.clone, "pull", "-q")
		w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "a\n", "h1/50-apps/deploy/secretvalue/x": "b\n"})
		w.api.fetch(context.Background())
		r, pending := w.report()
		data, _ := json.Marshal(r)
		i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == "50-apps" })
		if bytes.Contains(data, []byte("secretvalue")) || pending != "50-apps: h1/50-apps/docker-compose.yml" || r.Stacks[i].Pending.Elsewhere != 1 {
			t.Errorf("got %q: %s", pending, data)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks/50-apps/diff", nil)
		req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
		req.Header.Set(protocol.VersionHeader, protocol.Version)
		w.api.Handler().ServeHTTP(rec, req)
		if body := rec.Body.String(); strings.Contains(body, "secretvalue") || !strings.Contains(body, "docker-compose.yml") {
			t.Errorf("the diff: %s", body)
		}
	})
	t.Run("new", func(t *testing.T) {
		f := newFollower(t)
		f.commit(f.upstream, map[string]string{"h1/60-new/docker-compose.yml": "a\n", "h1/60-new/deploy/secretvalue/x": "a\n"})
		f.api.fetch(context.Background())
		r, pending := f.report()
		data, _ := json.Marshal(r)
		if bytes.Contains(data, []byte("secretvalue")) || pending != "60-new: h1/60-new/docker-compose.yml" {
			t.Errorf("got %q: %s", pending, data)
		}
	})
}

// A mounted file that cannot be read is no reason to give its path.
func TestUnreadableHasNoPath(t *testing.T) {
	_, err := os.ReadFile("/nowhere/secretvalue/key.pem")
	if got := unreadable(err).Error(); strings.Contains(got, "secretvalue") || !strings.Contains(got, "no such file") {
		t.Errorf("got %q", got)
	}
	if os.Getuid() == 0 {
		t.Skip("file modes do not stop root")
	}
	w := newWatcher(t)
	w.commit(w.upstream, map[string]string{"h1/50-apps/deploy/secretvalue/key.pem": "a\n"})
	w.git(w.clone, "pull", "-q")
	w.binds["50-apps"] = []string{"50-apps/deploy/secretvalue"}
	w.written["50-apps"] = []string{"50-apps/deploy/${TOKEN}"}
	w.polls(1)
	path := filepath.Join(w.clone, "h1/50-apps/deploy/secretvalue/key.pem")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(path, 0o644)
	got := w.embeds(3)
	r, _ := w.report()
	data, _ := json.Marshal(r)
	text, _ := json.Marshal(got)
	if len(about(got, "50-apps")) != 1 || bytes.Contains(text, []byte("secretvalue")) || bytes.Contains(data, []byte("secretvalue")) {
		t.Errorf("told %s; status %s", text, data)
	}
}

// A message after the sending stopped is logged, and Follow ends only once
// the sending has.
func TestTellAfterStop(t *testing.T) {
	f := newFollower(t)
	var logs bytes.Buffer
	f.api.log = slog.New(slog.NewTextHandler(&logs, nil))
	listening(f, f.api)
	sent := 0
	f.api.teller.post = func(context.Context, notify.Embed) error { sent++; return nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.api.Follow(ctx)
	f.api.tell("50-apps", notify.Embed{Title: "h1/50-apps: the sync failed"})
	if sent != 0 || len(f.api.teller.queue) != 0 || !strings.Contains(logs.String(), "h1/50-apps: the sync failed") {
		t.Errorf("sent %d, waiting %d, logged %q", sent, len(f.api.teller.queue), logs.String())
	}
}

// A sync that failed holds back the messages about its stack only until the
// stack is right again: when someone sets it right by hand and it goes wrong
// later, that is told, whether or not another stack's sync came in between.
func TestWatchHeldUntilRight(t *testing.T) {
	for _, how := range []string{"same commit", "after a commit to another stack"} {
		t.Run(how, func(t *testing.T) {
			w := newWatcher(t)
			w.auto(`"h1/50-apps"`)
			w.polls(1)
			w.commit(w.upstream, map[string]string{"h1/10-edge/docker-compose.yml": "b\n"})
			w.polls(1)
			w.api.agent.up = func(context.Context, string, ...string) error {
				return errors.New("`docker compose up -d` exited with code 1")
			}
			r0, lock, err := w.api.start("10-edge", "dor1", false)
			if err != nil {
				t.Fatal(err)
			}
			w.api.finish(r0, lock, w.api.fetchNow)
			var said []string
			for _, e := range told(w.api) {
				said = append(said, e.Title)
			}
			if !slices.Equal(said, []string{"h1/10-edge: the sync failed"}) {
				t.Fatalf("the failed sync: %q", said)
			}
			if got := w.polls(2); len(got) != 0 {
				t.Fatalf("still broken after its own message: %q", got)
			}
			w.setLabel("10-edge", "x")
			w.healing()
			if got := w.polls(2); len(got) != 0 {
				t.Fatalf("set right by hand: %q", got)
			}
			if how == "after a commit to another stack" {
				w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
				if got := w.polls(1); !slices.Equal(got, []string{"h1/50-apps synced"}) {
					t.Fatalf("50-apps: %q", got)
				}
			}
			w.gone["10-edge"] = true
			if got := w.polls(3); !slices.Contains(got, "h1/10-edge is unhealthy") {
				t.Errorf("its container gone: told %q", got)
			}
		})
	}
}
