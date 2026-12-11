//go:build e2e

package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

const stackFile = `services:
  web:
    image: busybox:${TAG}
    command: ["sleep", "100000"]
    stop_grace_period: 0s
    restart: unless-stopped
    env_file:
      - "./.env.web"
    environment:
      TOKEN: "${TOKEN}"
    volumes:
      - type: bind
        source: "./web"
        target: "/etc/web"
      - type: volume
        source: "data"
        target: "/data"
    depends_on:
      init:
        condition: service_completed_successfully
  checked:
    image: busybox:${TAG}
    command: ["sleep", "100000"]
    stop_grace_period: 0s
    restart: unless-stopped
    healthcheck:
      test: ["CMD", "test", "!", "-e", "/tmp/broken"]
      interval: 1s
      retries: 1
  watcher:
    image: busybox:${TAG}
    command: ["sleep", "100000"]
    stop_grace_period: 0s
    restart: unless-stopped
    labels:
      mizusaki.files: ignore
    volumes:
      - "./web:/etc/web:ro"
  init:
    image: busybox:${TAG}
    command: ["true"]
    restart: on-failure
  batch:
    image: busybox:${TAG}
    command: ["true"]
    profiles: ["batch"]
volumes:
  data: {}
`

// host is a Docker host with a clone at /docker/compose-stack and the symlink
// people bring stacks up from at /docker/compose.
type host struct {
	t     *testing.T
	clone string
	dir   string
	env   map[string]string
}

func newHost(t *testing.T) *host {
	h := &host{t: t, clone: "/docker/compose-stack/h1", dir: "/docker/compose", env: map[string]string{}}
	if err := os.RemoveAll("/docker"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(h.clone, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("compose-stack/h1", h.dir); err != nil {
		t.Fatal(err)
	}
	h.write("50-apps/docker-compose.yml", stackFile)
	h.write("50-apps/.env.web", "A=1\n")
	h.write("50-apps/web/a.conf", "one\n")
	h.write("50-apps/web/b.conf", "one\n")
	h.write(".env", "TAG=1.37\nTOKEN=abc\n")
	if err := os.Symlink("../.env", filepath.Join(h.clone, "50-apps/.env")); err != nil {
		t.Fatal(err)
	}
	h.write("../.gitignore", ".env\n*.log\n")
	h.sh("git init -q -b main .. && git -C .. add -A && git -C .. -c user.name=t -c user.email=t@example.com commit -qm one")
	t.Cleanup(func() { h.sh("docker ps -aq | xargs -r docker rm -fv; docker volume prune -af") })
	return h
}

func (h *host) write(name, text string) {
	h.t.Helper()
	path := filepath.Join(h.clone, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// replace edits the Compose file.
func (h *host) replace(old, new string) {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.clone, "50-apps/docker-compose.yml"))
	if err != nil {
		h.t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		h.t.Fatalf("the Compose file has no %q", old)
	}
	h.write("50-apps/docker-compose.yml", strings.Replace(string(data), old, new, 1))
}

// sh runs a command the way a person does: from the symlink, with the shell's
// environment.
func (h *host) sh(script string) string {
	h.t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = h.dir
	cmd.Env = append(os.Environ(), "PWD="+h.dir)
	for k, v := range h.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

func (h *host) up() { h.t.Helper(); h.sh("docker compose -f ./50-apps/docker-compose.yml up -d") }

func (h *host) lookup(name string) (string, bool) {
	if v, ok := h.env[name]; ok {
		return v, true
	}
	return os.LookupEnv(name)
}

// report reads the state as it will be `later` from now, so a test does not
// wait for containers to settle.
func (h *host) report(c Config, later time.Duration) protocol.Report {
	h.t.Helper()
	a, err := New(c, h.lookup)
	if err != nil {
		h.t.Fatal(err)
	}
	a.now = func() time.Time { return time.Now().Add(later) }
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := a.Status(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	return r
}

func (h *host) config() Config { return Config{Dir: h.dir, CloneDir: h.clone} }

var dryRun = regexp.MustCompile(`Container (?:50-apps-)?([a-z]+)(?:-1)?\s+(?:Recreate|Creating)\b`)

// wouldMake lists the services Compose says it would create or recreate. It
// asks `create`, which makes the same containers as `up`: a dry run of `up`
// in Compose 2.29 waits for ever for an init container to complete.
func (h *host) wouldMake() []string {
	h.t.Helper()
	var names []string
	for _, m := range dryRun.FindAllStringSubmatch(h.sh("docker compose -f ./50-apps/docker-compose.yml create --dry-run"), -1) {
		names = append(names, m[1])
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// check compares the stack with what is wanted: "service: Sync Health" for
// every service that is not Synced and Healthy. Unless files are what
// changed, the OutOfSync ones must be those Compose itself would make again.
func (h *host) check(what string, byFiles bool, want ...string) status.Stack {
	h.t.Helper()
	st := h.report(h.config(), 10*time.Minute).Stacks[0]
	if st.Err != "" {
		h.t.Fatalf("%s: %v", what, st.Err)
	}
	var got, outOfSync []string
	for _, s := range st.Services {
		if s.Sync != status.Synced || s.Health != status.Healthy {
			got = append(got, s.Name+": "+string(s.Sync)+" "+string(s.Health))
		}
		if s.Sync == status.OutOfSync {
			outOfSync = append(outOfSync, s.Name)
		}
	}
	if !slices.Equal(got, want) {
		h.t.Errorf("%s: got %q, want %q\n%+v", what, got, want, st.Services)
	}
	if !byFiles {
		// Compose makes a finished init container again whenever it is gone.
		would := slices.DeleteFunc(h.wouldMake(), func(s string) bool { return s == "init" })
		if !slices.Equal(outOfSync, would) {
			h.t.Errorf("%s: OutOfSync %q, but docker compose would make %q", what, outOfSync, would)
		}
	}
	return st
}

func (h *host) wait(what, script, want string) {
	h.t.Helper()
	var got string
	for range 60 {
		if got = strings.TrimSpace(h.sh(script)); got == want {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	h.t.Fatalf("%s: still %q", what, got)
}

const initDone = "init: Synced Completed"

// tooOld skips a test on a daemon whose Compose the agent refuses.
func tooOld(t *testing.T) {
	if os.Getenv("MIZUSAKI_E2E_OLD") != "" {
		t.Skip("the Compose here is too old")
	}
}

func TestE2EOldCompose(t *testing.T) {
	if os.Getenv("MIZUSAKI_E2E_OLD") == "" {
		t.Skip("the Compose here is new enough")
	}
	h := newHost(t)
	a, err := New(h.config(), h.lookup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "from 5.5 on") {
		t.Errorf("got %v", err)
	}
}

func TestE2EStatus(t *testing.T) {
	tooOld(t)
	h := newHost(t)
	missing := []string{"checked: OutOfSync Missing", initDone, "watcher: OutOfSync Missing", "web: OutOfSync Missing"}
	h.check("nothing up", false, missing...)
	h.up()
	healthy := "docker inspect -f '{{.State.Health.Status}}' 50-apps-checked-1"
	h.wait("health", healthy, "healthy")
	st := h.check("up", false, initDone)
	if st.Sync != status.Synced || st.Health != status.Healthy || len(st.Services) != 4 {
		t.Errorf("up: %s %s with %d services", st.Sync, st.Health, len(st.Services))
	}

	t.Run("reading changes nothing", func(t *testing.T) {
		// The whole clone, .git included.
		state := "docker ps -aq --no-trunc | sort | xargs docker inspect -f '{{.Id}} {{.State.StartedAt}} {{.RestartCount}}' && " +
			"find .. -exec stat -c '%n %y %z %s %i' {} + | sort && find .. -type f -exec sha256sum {} + | sort"
		// A touched file makes a plain git status rewrite the index.
		h.sh("touch 50-apps/docker-compose.yml")
		before := h.sh(state)
		if !strings.Contains(before, "../.git/index") {
			t.Fatalf("the index is not among the files compared:\n%s", before)
		}
		h.report(h.config(), 0)
		if after := h.sh(state); after != before {
			t.Errorf("before:\n%s\nafter:\n%s", before, after)
		}
	})

	t.Run("a container just started", func(t *testing.T) {
		for _, s := range h.report(h.config(), 0).Stacks[0].Services {
			if s.Name == "web" && s.Health != status.Progressing {
				t.Errorf("web: %s", s.Health)
			}
		}
	})

	t.Run("the path with the symlink resolved", func(t *testing.T) {
		st := h.report(Config{Dir: h.clone, CloneDir: h.clone}, 10*time.Minute).Stacks[0]
		for _, s := range st.Services {
			if s.Name == "web" && (s.Sync != status.OutOfSync || !strings.Contains(strings.Join(s.Why, " "), "brought up from /docker/compose/50-apps")) {
				t.Errorf("web: %s %q", s.Sync, s.Why)
			}
		}
	})

	h.sh("docker rm -v 50-apps-init-1")
	h.check("init removed", false, initDone)

	h.write("50-apps/.env.web", "A=2\n")
	h.check("env file", false, initDone, "web: OutOfSync Healthy")
	h.write("50-apps/.env.web", "A=1\n")
	h.check("env file back", false, initDone)

	h.write(".env", "TAG=1.37\nTOKEN=xyz\n")
	h.check("host .env", false, initDone, "web: OutOfSync Healthy")
	h.write(".env", "TAG=1.37\nTOKEN=abc\n")

	h.replace("retries: 1", "retries: 2")
	h.check("Compose file", false, "checked: OutOfSync Healthy", initDone)
	h.up()
	h.wait("health", healthy, "healthy")
	h.check("Compose file, up again", false, initDone)

	h.write("50-apps/web/app.log", "an app's own file\n")
	h.check("a file Git does not track", true, initDone)
	h.write("50-apps/web/b.conf", "two\n")
	st = h.check("mounted file", true, initDone, "web: OutOfSync Healthy")
	if why := strings.Join(st.Services[3].Why, " "); why != "a file it mounts changed since it started" {
		t.Errorf("mounted file: %q", why)
	}
	h.sh("docker restart 50-apps-web-1")
	h.check("mounted file, restarted", true, initDone)

	// A mounted link to a tracked file, and a mount of the whole directory
	// with the host's .env in it.
	h.replace("- \"./web:/etc/web:ro\"", "- \"./web:/etc/web:ro\"\n      - \"..:/all:ro\"")
	h.replace("      mizusaki.files: ignore\n", "      a: b\n")
	h.sh("ln -s ../shared.conf 50-apps/web/link.conf && echo one > 50-apps/shared.conf && git -C .. add -A")
	h.up()
	h.sh("docker restart 50-apps-web-1")
	h.write(".env", "TAG=1.37\nTOKEN=abc\nUNUSED=1\n")
	h.check("a value nothing uses in .env", true, initDone)
	h.write("50-apps/shared.conf", "two\n")
	h.check("behind a link", true, initDone, "watcher: OutOfSync Healthy", "web: OutOfSync Healthy")
	h.sh("docker restart 50-apps-web-1 50-apps-watcher-1")
	h.check("behind a link, restarted", true, initDone)
	h.replace("\n      - \"..:/all:ro\"", "")
	h.replace("      a: b\n", "      mizusaki.files: ignore\n")
	h.up()

	h.sh("docker rm -f 50-apps-web-1")
	h.check("container removed", false, initDone, "web: OutOfSync Missing")
	h.up()

	h.sh("docker stop 50-apps-web-1")
	h.check("stopped by hand", false, initDone, "web: Synced Degraded")
	h.sh("docker start 50-apps-web-1")

	h.sh("docker exec 50-apps-checked-1 touch /tmp/broken")
	h.wait("health", healthy, "unhealthy")
	h.check("health check fails", false, "checked: Synced Degraded", initDone)
	h.sh("docker exec 50-apps-checked-1 rm /tmp/broken")
	h.wait("health", healthy, "healthy")

	h.replace(`command: ["sleep", "100000"]`, `command: ["false"]`)
	h.sh("docker compose -f ./50-apps/docker-compose.yml up -d web")
	h.wait("restarts", "test $(docker inspect -f '{{.RestartCount}}' 50-apps-web-1) -ge 2 && echo yes || echo no", "yes")
	for _, s := range h.report(h.config(), 0).Stacks[0].Services {
		if s.Name == "web" && (s.Sync != status.Synced || s.Health != status.Degraded) {
			t.Errorf("restart loop: %s %s %q", s.Sync, s.Health, s.Why)
		}
	}
	h.replace(`command: ["false"]`, `command: ["sleep", "100000"]`)
	h.up()

	h.sh("docker compose -f ./50-apps/docker-compose.yml --profile batch up -d batch")
	if st := h.check("a service of another profile", false, initDone); len(st.Orphans) > 0 {
		t.Errorf("orphans %+v", st.Orphans)
	}
	h.replace("  batch:", "  other:")
	id := strings.TrimSpace(h.sh("docker ps --all --quiet --filter name=50-apps-batch-1"))
	if st := h.check("a service taken out", false, initDone); len(st.Orphans) != 1 || st.Orphans[0].ID != id || st.Orphans[0].Service != "batch" ||
		st.Orphans[0].Container.ID != id || st.Orphans[0].Container.State != "exited" {
		t.Errorf("orphans %+v, want the container %s", st.Orphans, id)
	}
}

// TestE2EShellVariable is a stack that reads a variable only a person's shell
// has, in the Compose file and in an env file.
func TestE2EShellVariable(t *testing.T) {
	tooOld(t)
	for _, where := range []string{"Compose file", "env file"} {
		t.Run(where, func(t *testing.T) {
			h := newHost(t)
			if where == "env file" {
				h.write("50-apps/.env.web", "A=${HOST}\n")
			} else {
				h.replace(`TOKEN: "${TOKEN}"`, `TOKEN: "${HOST}"`)
			}
			h.env["HOST"] = "h1"
			h.up()
			h.write("60-other/docker-compose.yml", "services:\n  a:\n    image: busybox:1.37\n    restart: \"no\"\n")
			h.write("70-broken/docker-compose.yml", "services: {a: {env_file: ./bad.env, image: x}}\n")
			h.write("70-broken/bad.env", "hunter2+x\n")
			c := h.config()
			stacks := h.report(c, 10*time.Minute).Stacks
			if len(stacks) != 3 || stacks[1].Sync != status.Synced {
				t.Errorf("the stack next to it: %+v", stacks)
			} else if err := stacks[2].Err; err == "" || strings.Contains(err, "hunter2") {
				t.Errorf("a stack Compose cannot read: %v", err)
			}
			st := stacks[0]
			if st.Sync != status.Unknown || !strings.Contains(st.Err, "no value for HOST") {
				t.Errorf("not passed: %s, %v", st.Sync, st.Err)
			}
			c.Pass = []string{"HOST"}
			if st := h.report(c, 10*time.Minute).Stacks[0]; st.Sync != status.Synced {
				t.Errorf("passed: %+v", st)
			}
		})
	}
}
