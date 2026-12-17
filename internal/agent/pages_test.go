package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/notify"
	"github.com/dor1a/mizusaki/internal/protocol"
)

// get calls the agent's API as the server does and returns the body.
func get(t *testing.T, api *API, path string, out any) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
		t.Fatal(err)
	}
	return rec.Body.String()
}

// A host without a webhook keeps its messages, and they outlast a restart.
func TestMessagesKept(t *testing.T) {
	f := newFollower(t)
	f.api.watch()
	f.gone["50-apps"] = true
	f.api.watch()
	f.api.watch()
	var got protocol.Messages
	get(t, f.api, protocol.PathMessages, &got)
	if got.Discord || len(got.List) != 1 {
		t.Fatalf("got %+v", got)
	}
	if m := got.List[0]; m.State != history.Kept || m.Stack != "50-apps" || m.Tone != "bad" || m.Title != "h1/50-apps is unhealthy" {
		t.Errorf("got %+v", m)
	}
	api, err := NewAPI(f.api.agent, Config{Poll: time.Hour}, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	delete(f.gone, "50-apps")
	api.watch()
	get(t, api, protocol.PathMessages, &got)
	if len(got.List) != 2 || got.List[0].Title != "h1/50-apps is healthy again" || got.List[0].ID <= got.List[1].ID {
		t.Errorf("after a restart: %+v", got.List)
	}
}

// What became of each message is kept: sent, failed and why, or left when
// the agent stopped.
func TestMessagesState(t *testing.T) {
	f := newFollower(t)
	listening(f, f.api)
	var fail atomic.Bool
	fail.Store(true)
	f.api.teller.post = func(context.Context, notify.Embed) error {
		if fail.Load() {
			return errors.New("Discord answered 500")
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.api.send(ctx)
		close(done)
	}()
	settled := func(id int64) {
		t.Helper()
		for range 250 {
			f.api.teller.mu.Lock()
			state := f.api.teller.kept[id-1].State
			f.api.teller.mu.Unlock()
			if state != history.Waiting {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("message %d still waits", id)
	}
	f.api.tell("50-apps", notify.Embed{Title: "one", Color: colorBad})
	settled(1)
	fail.Store(false)
	f.api.tell("", notify.Embed{Title: "two", Color: colorGood})
	settled(2)
	cancel()
	<-done
	f.api.tell("50-apps", notify.Embed{Title: "three", Color: colorWarn})
	var got protocol.Messages
	get(t, f.api, protocol.PathMessages, &got)
	want := []struct{ title, state, err string }{
		{"three", history.NotSent, "the agent stopped before it was sent"},
		{"two", history.Sent, ""},
		{"one", history.NotSent, "Discord answered 500"},
	}
	if !got.Discord || len(got.List) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, w := range want {
		if m := got.List[i]; m.Title != w.title || m.State != w.state || m.Err != w.err {
			t.Errorf("%d: %+v", i, m)
		}
	}
}

// The settings answer says how the agent is set up and what the settings in
// Git match on the host, and shows the webhook without its token (R43).
func TestSettingsAnswer(t *testing.T) {
	f := newFollower(t)
	f.api.agent.now = func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) }
	f.commit(f.upstream, map[string]string{".cd/mizusaki.json": `{"manual": ["*/10-*"], "auto": ["h1/50-apps", "h1/90-*"], "prune": ["h1/50-apps"],
		"windows": [{"from": "06:00", "to": "18:00", "zone": "UTC"}, {"from": "01:00", "to": "02:00", "zone": "Asia/Seoul"}]}`})
	f.api.fetch(context.Background())
	const token = "webhooktokenvalue0123456789"
	c := Config{Dir: "/docker/compose", Data: "/data", Repo: f.upstream, Branch: "main", Poll: time.Minute,
		Webhook: "https://discord.com/api/webhooks/1/" + token, WebURL: "https://cd.example.com/apps/h1"}
	api, err := NewAPI(f.api.agent, c, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var got protocol.Settings
	body := get(t, api, protocol.PathSettings, &got)
	if strings.Contains(body, token) || got.Webhook != "https://discord.com/api/webhooks/1/…" {
		t.Errorf("the webhook: %s", body)
	}
	if !got.Discord || got.Branch != "main" || got.Poll != "1m0s" || got.Dir != "/docker/compose" || got.WebURL != c.WebURL || got.File.Commit == "" || got.File.Err != "" {
		t.Errorf("got %+v", got)
	}
	f2 := got.File
	if len(f2.Manual) != 1 || f2.Manual[0].Pattern != "*/10-*" || strings.Join(f2.Manual[0].Stacks, ",") != "10-edge" ||
		len(f2.Auto) != 2 || strings.Join(f2.Auto[0].Stacks, ",") != "50-apps" || f2.Auto[1].Stacks != nil ||
		len(f2.Prune) != 1 || len(f2.Windows) != 2 || !f2.Windows[0].On || f2.Windows[1].On {
		t.Errorf("the file: %+v", f2)
	}
	f.commit(f.upstream, map[string]string{".cd/mizusaki.json": `{"auto": [`})
	f.api.fetch(context.Background())
	got = protocol.Settings{}
	get(t, api, protocol.PathSettings, &got)
	if got.File.Err == "" || got.File.Auto != nil {
		t.Errorf("a broken file: %+v", got.File)
	}
}

// A message still waiting when the agent was killed shows as not sent after
// a restart, with or without a webhook then.
func TestMessagesAfterUncleanStop(t *testing.T) {
	f := newFollower(t)
	c := Config{Poll: time.Hour, Webhook: "https://discord.com/api/webhooks/1/tokenvalue"}
	api, err := NewAPI(f.api.agent, c, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	api.tell("50-apps", notify.Embed{Title: "h1/50-apps synced", Color: colorGood})
	for _, webhook := range []string{c.Webhook, ""} {
		c.Webhook = webhook
		again, err := NewAPI(f.api.agent, c, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		var got protocol.Messages
		get(t, again, protocol.PathMessages, &got)
		if len(got.List) != 1 || got.List[0].State != history.NotSent || got.List[0].Err != stoppedBefore {
			t.Errorf("webhook %v: %+v", webhook != "", got.List)
		}
	}
}

// A message being posted when the agent stops is not sent because the agent
// stopped, not because a context was canceled.
func TestMessagesInFlightAtStop(t *testing.T) {
	asked := make(chan struct{}, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case asked <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	}))
	defer hook.Close()
	f := newFollower(t)
	c := Config{Poll: time.Hour, Webhook: hook.URL + "/api/webhooks/1/tokenvalue"}
	api, err := NewAPI(f.api.agent, c, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		api.send(ctx)
		close(done)
	}()
	api.tell("50-apps", notify.Embed{Title: "h1/50-apps synced", Color: colorGood})
	<-asked
	cancel()
	<-done
	var got protocol.Messages
	get(t, api, protocol.PathMessages, &got)
	if m := got.List[0]; m.State != history.NotSent || m.Err != stoppedBefore {
		t.Errorf("%q: %q", m.State, m.Err)
	}
}

// Messages kept before that cannot be read are not written over.
func TestMessagesUnread(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	f := newFollower(t)
	file := filepath.Join(f.api.agent.history.Dir, "messages.json")
	if err := os.WriteFile(file, []byte(`[{"id":7,"title":"old","state":"sent"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chmod(file, 0)
	t.Cleanup(func() { os.Chmod(file, 0o600) })
	api, err := NewAPI(f.api.agent, Config{Poll: time.Hour}, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	api.tell("50-apps", notify.Embed{Title: "new", Color: colorGood})
	var got protocol.Messages
	get(t, api, protocol.PathMessages, &got)
	os.Chmod(file, 0o600)
	data, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(data), `"old"`) || strings.Contains(string(data), `"new"`) {
		t.Errorf("the file: %s %v", data, err)
	}
	if len(got.List) != 1 || got.List[0].Title != "new" {
		t.Errorf("in memory: %+v", got.List)
	}
}

// The settings page lists under auto the stacks the host syncs on its own:
// not one manual wins over, and one only Git has as well.
func TestSettingsAsSync(t *testing.T) {
	f := newFollower(t)
	f.commit(f.upstream, map[string]string{
		".cd/mizusaki.json":            `{"manual": ["*/10-*"], "auto": ["h1/*"]}`,
		"h1/60-new/docker-compose.yml": "a\n",
	})
	f.api.fetch(context.Background())
	r, _ := f.report()
	var auto []string
	for _, st := range r.Stacks {
		if st.Auto {
			auto = append(auto, st.Name)
		}
	}
	var got protocol.Settings
	get(t, f.api, protocol.PathSettings, &got)
	if len(got.File.Auto) != 1 || len(got.File.Manual) != 1 {
		t.Fatalf("the file: %+v", got.File)
	}
	if shown := got.File.Auto[0].Stacks; !slices.Equal(shown, auto) || !slices.Contains(shown, "60-new") {
		t.Errorf("auto lists %v, the host syncs %v on its own", shown, auto)
	}
	if !slices.Equal(got.File.Manual[0].Stacks, []string{"10-edge"}) {
		t.Errorf("manual lists %v", got.File.Manual[0].Stacks)
	}
}
