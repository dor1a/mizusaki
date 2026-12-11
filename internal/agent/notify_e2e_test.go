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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
)

// syncBuffer is a log that the agent writes and the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestE2ENotify checks M5 on a real Docker: what an agent tells Discord
// (R42) and a service's page (R35), each case of the Done when a machine can
// check.
func TestE2ENotify(t *testing.T) {
	tooOld(t)
	h := newHost(t)
	const secret = "hunter2-in-env"
	h.write(".env", "TAG=1.37\nTOKEN="+secret+"\n")
	h.write("60-other/docker-compose.yml", "services:\n  a:\n    image: busybox:1.37\n    command: [\"sleep\", \"100000\"]\n    stop_grace_period: 0s\n")
	h.sh("rm -rf /srv/repo.git /tmp/work /data && mkdir -p /srv /data")
	h.sh("git -C .. config user.name t && git -C .. config user.email t@example.com && git -C .. add -A && git -C .. commit -qm two")
	h.sh("git init -q --bare -b main /srv/repo.git && git -C .. remote add origin /srv/repo.git && git -C .. push -qu origin main")
	h.up()
	h.sh("docker compose -f ./60-other/docker-compose.yml up -d")
	h.sh("rm -f 50-apps/.env")

	// A webhook that keeps what it gets, and fails while down is set.
	var mu sync.Mutex
	var titles []string
	var bodies strings.Builder
	down := false
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if down {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		bodies.Write(data)
		var p struct {
			Embeds []struct{ Title, Description string }
		}
		json.Unmarshal(data, &p)
		for _, e := range p.Embeds {
			titles = append(titles, e.Title+"\n"+e.Description)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()

	var logs syncBuffer
	c := h.config()
	c.Repo, c.Branch, c.Data, c.Poll = "/srv/repo.git", "main", "/data", time.Hour
	c.EnvFile = filepath.Join(c.Dir, ".env")
	c.Webhook, c.WebURL = hook.URL+"/api/webhooks/1/token", "https://cd.example.com/apps/h1"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	newAPI := func() *API {
		a, err := New(c, h.lookup)
		if err != nil {
			t.Fatal(err)
		}
		api, err := NewAPI(a, c, testToken, slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		go api.send(ctx)
		return api
	}
	api := newAPI()
	inGit := func(script string) {
		t.Helper()
		h.sh("rm -rf /tmp/work && git clone -q /srv/repo.git /tmp/work && cd /tmp/work/h1 && " + script +
			" && git add -A && git -c user.name=t -c user.email=t@example.com commit -qm change && git push -q origin main")
	}
	// poll is what the agent does on schedule.
	poll := func() {
		t.Helper()
		api.fetch(ctx)
		api.auto(ctx)
		api.watch()
	}
	// told waits for want messages more than were seen, and a moment longer
	// for any beyond them, and returns the new ones.
	seen := 0
	told := func(want int) []string {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			mu.Lock()
			n := len(titles)
			mu.Unlock()
			if n-seen >= want || time.Now().After(deadline) {
				break
			}
		}
		time.Sleep(time.Second)
		mu.Lock()
		defer mu.Unlock()
		list := slices.Clone(titles[seen:])
		seen = len(titles)
		return list
	}
	inGit(`mkdir -p ../.cd && echo '{"auto": ["h1/50-apps"]}' > ../.cd/mizusaki.json`)
	poll()
	poll()
	if got := told(0); len(got) != 0 {
		t.Fatalf("all is well: %q", got)
	}

	// 1. A commit to an auto application brings one message.
	inGit("sed -i 's/retries: 1/retries: 2/' 50-apps/docker-compose.yml")
	poll()
	if got := told(1); len(got) != 1 || !strings.HasPrefix(got[0], "h1/50-apps synced\n") || !strings.Contains(got[0], "change (t)") ||
		!strings.Contains(got[0], "Recreated: checked") {
		t.Fatalf("a commit: %q", got)
	}

	// 2. A sync that failed brings one message, and nothing more for the
	// commit.
	inGit("sed -i 's/image: busybox:${TAG}/image: busybox:no-such-tag/' 50-apps/docker-compose.yml")
	poll()
	if got := told(1); len(got) != 1 || !strings.HasPrefix(got[0], "h1/50-apps: the sync failed\n") {
		t.Fatalf("a broken image: %q", got)
	}
	poll()
	poll()
	if got := told(0); len(got) != 0 {
		t.Fatalf("after the failure: %q", got)
	}
	inGit("sed -i 's/image: busybox:no-such-tag/image: busybox:${TAG}/' 50-apps/docker-compose.yml")
	poll()
	if got := told(1); len(got) != 1 || !strings.HasPrefix(got[0], "h1/50-apps synced\n") {
		t.Fatalf("fixed: %q", got)
	}

	// 3 and 4. A container removed by hand from an application that is not
	// auto is told of at the second look, a restart says nothing, and its
	// return is told of.
	h.sh("docker rm -f $(docker ps -q --filter label=com.docker.compose.project=60-other)")
	poll()
	if got := told(0); len(got) != 0 {
		t.Fatalf("one look: %q", got)
	}
	poll()
	if got := told(1); len(got) != 1 || !strings.HasPrefix(got[0], "h1/60-other is unhealthy\n") {
		t.Fatalf("two looks: %q", got)
	}
	api = newAPI()
	poll()
	if got := told(0); len(got) != 0 {
		t.Fatalf("after a restart: %q", got)
	}
	h.sh("docker compose --env-file .env -f ./60-other/docker-compose.yml up -d")
	poll()
	if got := told(1); len(got) != 1 || got[0] != "h1/60-other is healthy again\n" {
		t.Fatalf("back: %q", got)
	}

	// 6. When Discord does not answer, the sync goes on and the agent logs
	// what it could not send.
	mu.Lock()
	down = true
	mu.Unlock()
	inGit("sed -i 's/retries: 2/retries: 3/' 50-apps/docker-compose.yml")
	poll()
	if last, err := api.agent.history.Last("50-apps"); err != nil || last == nil || last.Result != history.Succeeded {
		t.Errorf("the sync while Discord is down: %+v, %v", last, err)
	}
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(logs.String(), "message to Discord"); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("nothing logged: %s", logs.String())
		}
	}
	mu.Lock()
	down = false
	mu.Unlock()
	// The Notifications page shows what became of each message.
	var kept []history.Message
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		api.teller.mu.Lock()
		kept = slices.Clone(api.teller.kept)
		api.teller.mu.Unlock()
		if n := len(kept); n > 0 && kept[n-1].State == history.NotSent {
			break
		}
	}
	if n := len(kept); n == 0 || kept[n-1].State != history.NotSent || kept[n-1].Err == "" || kept[0].State != history.Sent {
		t.Errorf("kept: %+v", kept)
	}

	// 7. A service's page has what R35 lists.
	h.sh("docker restart $(docker ps -q --filter label=com.docker.compose.project=50-apps --filter label=com.docker.compose.service=web)")
	sv, err := api.agent.Service(ctx, "50-apps", "web")
	if err != nil {
		t.Fatal(err)
	}
	if sv.Image != "busybox:${TAG}" || !slices.Contains(sv.Variables, "TOKEN") || !slices.Contains(sv.Environment, "TOKEN") ||
		len(sv.EnvFiles) != 2 || sv.EnvFiles[0].Path != "../.env" || sv.EnvFiles[1].Path != "./.env.web" {
		t.Errorf("as written: %+v", sv)
	}
	if len(sv.Mounts) != 2 || sv.Mounts[0].Source != "./web" || sv.Mounts[0].Tracked != 2 || sv.Mounts[0].Changed != 0 || sv.Mounts[1].Type != "volume" {
		t.Errorf("mounts: %+v", sv.Mounts)
	}
	if len(sv.Containers) != 1 || sv.Containers[0].State != "running" || !strings.HasPrefix(sv.Containers[0].Digest, "sha256:") ||
		!slices.ContainsFunc(sv.Containers[0].Events, func(e protocol.Event) bool { return e.Action == "restart" }) {
		t.Errorf("containers: %+v", sv.Containers)
	}
	checked, err := api.agent.Service(ctx, "50-apps", "checked")
	if err != nil || len(checked.Containers) != 1 || len(checked.Containers[0].Checks) == 0 {
		t.Errorf("health checks: %+v, %v", checked, err)
	}

	// 5. No value from the env file got out.
	page, _ := json.Marshal([]any{sv, checked, kept})
	mu.Lock()
	all := bodies.String()
	mu.Unlock()
	if strings.Contains(all+logs.String()+string(page), secret) {
		t.Errorf("the value got out")
	}
}
