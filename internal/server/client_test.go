package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/protocol"
)

func TestNewAgent(t *testing.T) {
	for _, bad := range []string{"", "h:7788", "ftp://h", "http://", "http://user:pw@h:7788", "http://h:7788/path", "http://h:7788?x=1"} {
		if _, err := NewAgent("h", bad, "t"); err == nil {
			t.Errorf("%q is taken", bad)
		}
	}
	if a, err := NewAgent("h", "http://h:7788/", "t"); err != nil || a.url != "http://h:7788" {
		t.Errorf("got %+v, %v", a, err)
	}
}

func TestStatus(t *testing.T) {
	for _, c := range []struct {
		name    string
		version string
		code    int
		body    string
		err     string
	}{
		{"an answer", protocol.Version, 200, `{"dir":"/docker/compose","stacks":[{"name":"50-apps","sync":"Synced"}]}`, ""},
		{"the token is refused", "", 401, `{"error":"x"}`, "the agent refused the token"},
		{"another protocol", "0", 412, `{"error":"x"}`, "the agent speaks protocol 0"},
		{"the protocol before commits in syncs", "6", 200, `{}`, "the agent speaks protocol 6 and this server 7; run the same release of both"},
		{"something else", "", 200, "<html>", "is not a mizusaki agent"},
		{"it says why not", protocol.Version, 503, `{"error":"docker compose is 2.20.1"}`, "docker compose is 2.20.1"},
		{"it does not say why", protocol.Version, 500, "oops", "500 Internal Server Error"},
		{"not JSON", protocol.Version, 200, "oops", "cannot be read"},
		{"a redirect", protocol.Version, 302, "", "302 Found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != protocol.PathStatus || r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get(protocol.VersionHeader) != protocol.Version {
					t.Errorf("asked %s with %v", r.URL, r.Header)
				}
				if c.version != "" {
					w.Header().Set(protocol.VersionHeader, c.version)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(c.code)
				w.Write([]byte(c.body))
			}))
			defer srv.Close()
			a, err := NewAgent("h", srv.URL, "tok")
			if err != nil {
				t.Fatal(err)
			}
			r, err := a.Status(context.Background())
			if c.err == "" {
				if err != nil || len(r.Stacks) != 1 || r.Stacks[0].Name != "50-apps" {
					t.Errorf("got %+v, %v", r, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.err) || strings.Contains(err.Error(), "tok ") {
				t.Errorf("got %v, want %q", err, c.err)
			}
		})
	}
}

func TestDiff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		if r.URL.EscapedPath() != "/api/v1/stacks/50-a%2Fb/diff" {
			w.WriteHeader(404)
		}
		w.Write([]byte(`{"from":"a","to":"b","text":"x"}`))
	}))
	a, err := NewAgent("h", srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if d, err := a.Diff(context.Background(), "50-a/b"); err != nil || d.Text != "x" {
		t.Errorf("got %+v, %v", d, err)
	}
	if _, err := a.Diff(context.Background(), "nope"); !errors.Is(err, ErrNoStack) {
		t.Errorf("a stack that is not there: %v", err)
	}
	srv.Close()
	if _, err := a.Diff(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "the agent cannot be reached") {
		t.Errorf("an agent that is down: %v", err)
	}
}

func TestFetch(t *testing.T) {
	var asked protocol.FetchRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		if r.Method != http.MethodPost || r.URL.Path != protocol.PathFetch {
			w.WriteHeader(404)
			return
		}
		json.NewDecoder(r.Body).Decode(&asked)
		w.WriteHeader(http.StatusAccepted)
		w.Write([]byte(`{"woken":true}`))
	}))
	defer srv.Close()
	a, err := NewAgent("h", srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if ans, err := a.Fetch(context.Background(), "refs/heads/main"); err != nil || !ans.Woken || asked.Ref != "refs/heads/main" {
		t.Errorf("got %+v, %v; asked %+v", ans, err, asked)
	}

	// An agent of an earlier release answers 404, which is not a stack.
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		http.NotFound(w, r)
	}))
	defer old.Close()
	b, _ := NewAgent("h", old.URL, "tok")
	if _, err := b.Fetch(context.Background(), "refs/heads/main"); err == nil || errors.Is(err, ErrNoStack) || !strings.Contains(err.Error(), "same release") {
		t.Errorf("an earlier agent: %v", err)
	}
}
