package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
)

func askFetch(t *testing.T, api *API, body string) (int, protocol.FetchAnswer) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, protocol.PathFetch, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	w := httptest.NewRecorder()
	api.Handler().ServeHTTP(w, req)
	var ans protocol.FetchAnswer
	if w.Code/100 == 2 {
		if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
			t.Fatalf("answer %q: %v", w.Body, err)
		}
	}
	return w.Code, ans
}

// A fetch request for the branch followed, or for any, wakes Follow once
// however many come before it wakes; one for another branch does not (R60).
func TestFetchRequest(t *testing.T) {
	f := newFollower(t)
	for _, body := range []string{`{"ref":"refs/heads/main"}`, `{}`, `{"ref":"refs/heads/main"}`} {
		if code, ans := askFetch(t, f.api, body); code != http.StatusAccepted || !ans.Woken {
			t.Errorf("%s: %d %+v", body, code, ans)
		}
	}
	if n := len(f.api.wake); n != 1 {
		t.Errorf("%d wakes waiting", n)
	}
	<-f.api.wake
	for _, body := range []string{`{"ref":"refs/heads/dev"}`, `{"ref":"refs/heads/main2"}`, `{"ref":"refs/tags/main"}`, `{"ref":"main"}`} {
		if code, ans := askFetch(t, f.api, body); code != http.StatusOK || ans.Woken || ans.Reason == "" {
			t.Errorf("%s: %d %+v", body, code, ans)
		}
	}
	if code, _ := askFetch(t, f.api, `not json`); code != http.StatusBadRequest {
		t.Errorf("a request that is not JSON: %d", code)
	}
	if n := len(f.api.wake); n != 0 {
		t.Errorf("%d wakes waiting", n)
	}

	// An agent that follows no repository has nothing to fetch.
	api, err := NewAPI(nil, Config{}, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if code, ans := askFetch(t, api, `{"ref":"refs/heads/main"}`); code != http.StatusOK || ans.Woken {
		t.Errorf("without a repository: %d %+v", code, ans)
	}
}

// A fetch request cuts Follow's wait short: the commit is fetched at once,
// not at the next poll an hour on.
func TestFetchWakesFollow(t *testing.T) {
	w := newWatcher(t)
	w.api.poll = time.Hour
	src := w.api.agent.source
	start := w.git(w.upstream, "rev-parse", "HEAD")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.api.Follow(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	has := func(commit string) bool {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if src.Has(context.Background(), commit) {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	if !has(start) {
		t.Fatal("the first fetch did not come")
	}
	pushed := w.commit(w.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	if code, ans := askFetch(t, w.api, `{"ref":"refs/heads/main"}`); code != http.StatusAccepted || !ans.Woken {
		t.Fatalf("%d %+v", code, ans)
	}
	if !has(pushed) {
		t.Error("the commit pushed was not fetched")
	}
}

// A wake for a push brings the next look at the host neither sooner nor
// later: looks stay a poll apart (R42), so what is wrong is told on schedule.
func TestWakeKeepsLooks(t *testing.T) {
	w := newWatcher(t)
	// Every look finds the host unreadable, and counts it.
	w.dockerErr = true
	w.api.poll = time.Second
	seen := func() int {
		w.api.watchMu.Lock()
		defer w.api.watchMu.Unlock()
		if w.api.hostWatch == nil {
			return 0
		}
		return w.api.hostWatch.Seen
	}
	until := func(n int, limit time.Duration) bool {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			if seen() >= n {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.api.Follow(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	if !until(1, 10*time.Second) {
		t.Fatal("no first look")
	}
	first := time.Now()
	time.Sleep(400 * time.Millisecond)
	if code, ans := askFetch(t, w.api, `{"ref":"refs/heads/main"}`); code != http.StatusAccepted || !ans.Woken {
		t.Fatalf("%d %+v", code, ans)
	}
	time.Sleep(200 * time.Millisecond)
	if n := seen(); n != 1 {
		t.Errorf("the wake made a look: %d looks", n)
	}
	if !until(2, 3*time.Second) {
		t.Fatal("no second look")
	}
	if took := time.Since(first); took > w.api.poll+500*time.Millisecond {
		t.Errorf("the second look came %s after the first, with a poll of %s", took, w.api.poll)
	}
}
