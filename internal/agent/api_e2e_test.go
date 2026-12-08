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
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

const testToken = "0123456789abcdef0123456789abcdef"

// TestE2EGit follows changes from Git to the host through the API: they show
// before anyone pulls, at the stack they are for and no other.
func TestE2EGit(t *testing.T) {
	tooOld(t)
	h := newHost(t)
	const secret = "hunter2-in-env"
	h.write(".env", "TAG=1.37\nTOKEN="+secret+"\n")
	h.write("60-other/docker-compose.yml", "services:\n  a:\n    image: busybox:1.37\n    command: [\"sleep\", \"100000\"]\n    stop_grace_period: 0s\n    restart: always\n    volumes:\n      - ../shared:/shared:ro\n")
	h.write("shared/x", "1\n")
	h.sh("rm -rf /srv/repo.git /tmp/work /data && mkdir -p /srv /data")
	h.sh("git -C .. config user.name t && git -C .. config user.email t@example.com && git -C .. add -A && git -C .. commit -qm two")
	h.sh("git init -q --bare -b main /srv/repo.git && git -C .. remote add origin /srv/repo.git && git -C .. push -qu origin main")
	h.up()
	h.sh("docker compose -f ./60-other/docker-compose.yml up -d")

	var logs bytes.Buffer
	c := h.config()
	c.Repo, c.Branch, c.Data, c.Poll = "/srv/repo.git", "main", "/data", time.Hour
	a, err := New(c, h.lookup)
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return time.Now().Add(10 * time.Minute) }
	api, err := NewAPI(a, c, testToken, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	defer srv.Close()
	var said strings.Builder
	get := func(path string, out any) {
		t.Helper()
		api.at = time.Time{} // no report from before
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set(protocol.VersionHeader, protocol.Version)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		said.Write(body)
		if err := json.Unmarshal(body, out); err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %s %s", path, resp.Status, body)
		}
	}
	// check wants "stack: Sync" for every stack and returns the report.
	check := func(what string, want ...string) protocol.Report {
		t.Helper()
		var r protocol.Report
		get(protocol.PathStatus, &r)
		var got []string
		for _, st := range r.Stacks {
			line := st.Name + ": " + string(st.Sync)
			if st.Pending != nil {
				line += ", pending " + strings.Join(st.Pending.Files, " ")
			}
			got = append(got, line)
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") || r.Source == nil || r.Source.Err != "" || r.Source.Fetched.Err != "" {
			t.Errorf("%s: got %q, want %q; %+v", what, got, want, r.Source)
		}
		return r
	}
	// someone commits elsewhere and sends it to the repository.
	someone := func(script string) {
		t.Helper()
		h.sh("rm -rf /tmp/work && git clone -q /srv/repo.git /tmp/work && cd /tmp/work/h1 && " + script +
			" && git add -A && git -c user.name=t -c user.email=t@example.com commit -qm change && git push -q origin main")
	}
	ctx := context.Background()

	// The first report fetches by itself: the copy has no commit yet.
	check("nothing to pull", "50-apps: Synced", "60-other: Synced")

	someone("echo two > 50-apps/web/a.conf")
	check("before the next fetch", "50-apps: Synced", "60-other: Synced")
	before := h.sh("cd .. && find . -exec stat -c '%n %y %z %s %i' {} + | sort")
	api.fetch(ctx)
	r := check("a change to one stack", "50-apps: OutOfSync, pending h1/50-apps/web/a.conf", "60-other: Synced")
	if r.Source.Behind != 1 {
		t.Errorf("behind by %d", r.Source.Behind)
	}
	var d protocol.Diff
	get("/api/v1/stacks/50-apps/diff", &d)
	if !strings.Contains(d.Text, "\n-one\n+two\n") || d.From != r.Checkout.Commit || d.To != r.Source.Commit || d.Cut {
		t.Errorf("diff %+v", d)
	}
	d = protocol.Diff{}
	get("/api/v1/stacks/60-other/diff", &d)
	if d.Text != "" || d.From != d.To {
		t.Errorf("the diff of a stack with nothing to pull: %+v", d)
	}
	if after := h.sh("cd .. && find . -exec stat -c '%n %y %z %s %i' {} + | sort"); before != after {
		t.Error("following Git touched the checkout")
	}

	someone("echo 2 > shared/x")
	api.fetch(ctx)
	check("a file mounted from elsewhere", "50-apps: OutOfSync, pending h1/50-apps/web/a.conf", "60-other: OutOfSync, pending h1/shared/x")

	someone("mkdir 70-new ../h2 && echo 'services: {}' > 70-new/docker-compose.yml && mkdir ../h2/80-theirs && cp 70-new/docker-compose.yml ../h2/80-theirs/")
	api.fetch(ctx)
	r = check("a new stack, and one of another host", "50-apps: OutOfSync, pending h1/50-apps/web/a.conf", "60-other: OutOfSync, pending h1/shared/x",
		"70-new: OutOfSync, pending h1/70-new/docker-compose.yml")
	if st := r.Stacks[2]; !st.New || st.Health != status.Missing {
		t.Errorf("the new stack: %+v", st)
	}

	// Pulled, and not brought up: the containers started before the files.
	h.sh("git -C .. pull -q --ff-only")
	h.sh("rm -r 70-new")
	check("pulled", "50-apps: OutOfSync", "60-other: OutOfSync")
	h.sh("docker compose -f ./50-apps/docker-compose.yml restart web && docker compose -f ./60-other/docker-compose.yml restart")
	check("restarted", "50-apps: Synced", "60-other: Synced")

	// A commit the agent has not fetched yet, pulled by someone, is fetched for.
	someone("echo three > 50-apps/web/a.conf")
	h.sh("git -C .. checkout -q . && git -C .. pull -q --ff-only")
	if r := check("pulled before the agent fetched", "50-apps: OutOfSync", "60-other: Synced", "70-new: Synced"); r.Source.Commit != r.Checkout.Commit {
		t.Errorf("the checkout is at %s and Git at %s", r.Checkout.Commit, r.Source.Commit)
	}

	// One made on the host is not in Git, which is said and not fetched for
	// each time.
	h.sh("git -C .. commit -q --allow-empty -m local")
	for range 2 {
		r = protocol.Report{}
		get(protocol.PathStatus, &r)
		if r.Source.Err != "the checkout is at a commit that main does not have" || r.Source.Behind != 0 {
			t.Errorf("a commit of the host's own: %+v", r.Source)
		}
	}
	fetched := r.Source.Fetched.Tried
	if get(protocol.PathStatus, &r); !r.Source.Fetched.Tried.Equal(fetched) {
		t.Error("it fetched again for the same commit")
	}

	if err := os.Rename("/srv/repo.git", "/srv/away.git"); err != nil {
		t.Fatal(err)
	}
	api.fetch(ctx)
	if get(protocol.PathStatus, &r); r.Source.Fetched.Err == "" || len(r.Stacks) != 3 {
		t.Errorf("the repository is away: %+v", r.Source)
	}
	if strings.Contains(said.String()+logs.String(), secret) {
		t.Error("a value from .env got out")
	}
	if !strings.Contains(h.sh("docker compose -f ./50-apps/docker-compose.yml config"), secret) {
		t.Error("the stack does not use the secret, so the test shows nothing")
	}
}
