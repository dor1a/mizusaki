package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWebhookURLs(t *testing.T) {
	good := "https://discord.com/api/webhooks/123456/secret-token"
	if err := CheckWebhook(good); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{"", "discord.com/api/webhooks/1/t", "https://discord.com/api/webhooks/123456", "ftp://x/api/webhooks/1/t",
		"https://discord.com/api/webhooks/123456/secret-token/slack", "https://discord.com/api/webhooks/123456/secret-token/secret-token", "https://discord.com/api/webhooks/123456//"} {
		if err := CheckWebhook(bad); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	for _, u := range []string{good, good + "/", good + "/slack", good + "?thread_id=1"} {
		if got := Redact(u); got != "https://discord.com/api/webhooks/123456/…" {
			t.Errorf("Redact(%q) = %s", u, got)
		}
		if got := (&Discord{URL: u}).scrub("POST " + u + ": secret-token is unknown"); strings.Contains(got, "secret") {
			t.Errorf("scrub with %q = %s", u, got)
		}
	}
}

// fakeDiscord plays a webhook: it answers with the statuses given, in turn,
// then 204, and keeps what it got.
type fakeDiscord struct {
	mu       sync.Mutex
	statuses []int
	bodies   []payload
	queries  []string
}

func (f *fakeDiscord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var p payload
	json.Unmarshal(b, &p)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies = append(f.bodies, p)
	f.queries = append(f.queries, r.URL.RawQuery)
	status := http.StatusNoContent
	if len(f.statuses) > 0 {
		status, f.statuses = f.statuses[0], f.statuses[1:]
	}
	switch status {
	case http.StatusTooManyRequests:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, `{"message": "You are being rate limited.", "retry_after": 0.25, "global": false}`)
	case http.StatusBadRequest:
		w.WriteHeader(status)
		io.WriteString(w, `{"message": "Invalid Form Body", "code": 50035}`)
	default:
		w.WriteHeader(status)
	}
}

func newDiscord(t *testing.T, f *fakeDiscord) (*Discord, *[]time.Duration) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	var waits []time.Duration
	d := &Discord{URL: srv.URL + "/api/webhooks/1/secret-token", Avatar: "https://example.com/logo.png",
		sleep: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }}
	return d, &waits
}

func TestPost(t *testing.T) {
	f := &fakeDiscord{statuses: []int{http.StatusTooManyRequests, http.StatusInternalServerError}}
	d, waits := newDiscord(t, f)
	e := Embed{Title: "h1/50-apps synced", URL: "https://cd.example.com/apps/h1/50-apps", Description: "x", Color: 1, Footer: &Footer{Text: "automatic sync"}}
	if err := d.Post(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if len(f.bodies) != 3 || len(*waits) != 2 || (*waits)[0] != 250*time.Millisecond || (*waits)[1] != serverWait {
		t.Fatalf("%d posts, waits %v", len(f.bodies), *waits)
	}
	p := f.bodies[2]
	if p.Username != "mizusaki" || p.AvatarURL != "https://example.com/logo.png" || p.AllowedMentions.Parse == nil || len(p.Embeds) != 1 || f.queries[2] != "wait=true" {
		t.Fatalf("payload %+v, query %q", p, f.queries[2])
	}
	if got := p.Embeds[0]; got.Title != e.Title || got.URL != e.URL || got.Footer == nil || got.Footer.Text != "automatic sync" {
		t.Errorf("embed %+v", got)
	}
}

func TestPostErrorsHideTheToken(t *testing.T) {
	f := &fakeDiscord{statuses: []int{http.StatusBadRequest}}
	d, _ := newDiscord(t, f)
	err := d.Post(context.Background(), Embed{Title: "a"})
	if err == nil || !strings.Contains(err.Error(), "Invalid Form Body") || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("400: %v", err)
	}

	f = &fakeDiscord{statuses: []int{500, 500, 500, 500}}
	d, _ = newDiscord(t, f)
	if err := d.Post(context.Background(), Embed{Title: "a"}); err == nil || !strings.Contains(err.Error(), "gave up after 4 tries") {
		t.Errorf("500s: %v", err)
	}

	// A server that is not Discord and echoes the request.
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message": "no such path `+r.URL.String()+`"}`)
	}))
	defer echo.Close()
	err = (&Discord{URL: echo.URL + "/api/webhooks/1/secret-token"}).Post(context.Background(), Embed{Title: "a"})
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("echoing 404: %v", err)
	}

	// A redirect is not followed, so no other server gets the URL.
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Referer()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer redirect.Close()
	err = (&Discord{URL: redirect.URL + "/api/webhooks/1/secret-token"}).Post(context.Background(), Embed{Title: "a"})
	if err == nil || !strings.Contains(err.Error(), "302") || leaked != "" {
		t.Errorf("redirect: %v, the other server got %q", err, leaked)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	gone := srv.URL + "/api/webhooks/1/secret-token"
	srv.Close()
	err = (&Discord{URL: gone}).Post(context.Background(), Embed{Title: "a"})
	if err == nil || strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "webhooks") {
		t.Errorf("unreachable: %v", err)
	}
}

func TestALongRateLimitIsRefused(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"retry_after": 600}`)
	}))
	defer srv.Close()
	d := &Discord{URL: srv.URL + "/api/webhooks/1/t", sleep: func(context.Context, time.Duration) error { return nil }}
	if err := d.Post(context.Background(), Embed{Title: "a"}); err == nil || !strings.Contains(err.Error(), "10m0s") || hits != 1 {
		t.Fatalf("600s: err %v, hits %d", err, hits)
	}
}

// After the last try there is nothing to wait for.
func TestNoWaitAfterTheLastTry(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		f := &fakeDiscord{statuses: []int{status, status, status, status}}
		d, waits := newDiscord(t, f)
		if err := d.Post(context.Background(), Embed{Title: "a"}); err == nil || len(f.bodies) != maxTries || len(*waits) != maxTries-1 {
			t.Errorf("%d: %d posts, waits %v, %v", status, len(f.bodies), *waits, err)
		}
	}
}

// A token written with an escape in the URL is hidden as written too.
func TestEscapedTokenHidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"message": "bad `+r.URL.EscapedPath()+` and `+r.URL.Path+`"}`)
	}))
	defer srv.Close()
	err := (&Discord{URL: srv.URL + "/api/webhooks/1/tok%2Den"}).Post(context.Background(), Embed{Title: "a"})
	if err == nil || strings.Contains(err.Error(), "tok%2Den") || strings.Contains(err.Error(), "tok-en") {
		t.Errorf("got %v", err)
	}
}
