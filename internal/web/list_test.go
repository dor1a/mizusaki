package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/status"
)

// A host that does not answer in time shows as not answering, and holds up
// the others for no longer than that (R49).
func TestListSlowHost(t *testing.T) {
	old := askLimit
	askLimit = 200 * time.Millisecond
	t.Cleanup(func() { askLimit = old })
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		json.NewEncoder(w).Encode(protocol.Report{Compose: "5.7.1", Stacks: []status.Stack{{Name: "10-edge", Sync: status.Synced, Health: status.Healthy}}})
	}))
	t.Cleanup(fast.Close)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	var agents []*server.Agent
	for _, h := range []struct{ name, url string }{{"fast", fast.URL}, {"slow", slow.URL}} {
		a, err := server.NewAgent(h.name, h.url, "tok")
		if err != nil {
			t.Fatal(err)
		}
		agents = append(agents, a)
	}
	s, err := New(Config{Agents: agents, Version: "v1", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	w := get(s.Handler(), "/list")
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("the list took %s", took)
	}
	body := w.Body.String()
	for _, want := range []string{"<h2>slow</h2>", "not answering", "the agent did not answer within 200ms", "1 host not answering",
		`<a href="/apps/fast/10-edge">10-edge</a>`, `<span class="hn">slow</span><span class="count" title="The agent does not answer">!</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in\n%s", want, body)
		}
	}
}

// The summary counts the applications of the hosts picked, a host picked
// alone shows even with nothing on it, and a search that finds nothing says
// so while a host does not answer (R50, R51).
func TestListFindings(t *testing.T) {
	h := pages(t, nil)
	for _, c := range []struct {
		path      string
		edit      func(*protocol.Report)
		want, not []string
	}{
		{"/list?sync=Synced", nil, []string{`<div class="big">4</div>`, "5 services on 1 host", "1 shown", `Needs a look <span class="badge bad">3</span>`}, nil},
		{"/list?q=zzz", nil, []string{"No application matches these filters", "<h2>down</h2>", `<div class="big">4</div>`}, nil},
		{"/list?host=up", func(r *protocol.Report) { r.Stacks, r.Settings = nil, "the file is not JSON" },
			[]string{"<h2>up</h2>", "No applications on this host.", `<a href="/" data-clear>Show all applications</a>`, "until the settings in Git are fixed: the file is not JSON"}, []string{"No application matches"}},
		{"/list", func(r *protocol.Report) { r.Stacks = nil }, []string{"No applications on this host."}, []string{"Show all applications"}},
	} {
		edit = c.edit
		body := get(h, c.path).Body.String()
		for _, s := range c.want {
			if !strings.Contains(body, s) {
				t.Errorf("%s: no %q in\n%s", c.path, s, body)
			}
		}
		for _, s := range c.not {
			if strings.Contains(body, s) {
				t.Errorf("%s: %q in\n%s", c.path, s, body)
			}
		}
	}
	edit = nil
}

func TestReadQuery(t *testing.T) {
	long := strings.Repeat("가", maxSearch+5)
	q := readQuery(url.Values{"q": {"  " + long + " "}, "host": {"a"}, "look": {"yes"}, "view": {"Tiles"}}, []string{"a"})
	if n := len([]rune(q.Q)); n != maxSearch || q.Host != "a" || q.Look || q.Tiles {
		t.Errorf("%d runes, %+v", n, q)
	}
	for _, c := range []struct {
		q    listQuery
		want string
	}{
		{listQuery{}, "/"},
		{listQuery{Tiles: true}, "/?view=tiles"},
		{listQuery{Sync: "OutOfSync", Q: "a&b=c"}, "/?q=a%26b%3Dc&sync=OutOfSync"},
	} {
		if got := c.q.Href(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.q, got, c.want)
		}
		if back := readQuery(mustQuery(t, c.want), []string{"a"}); back != c.q {
			t.Errorf("%q reads back as %+v", c.want, back)
		}
	}
	if got := (listQuery{Sync: "Synced"}).toggle("sync", "Synced"); got != (listQuery{}) {
		t.Errorf("toggle off: %+v", got)
	}
}

func mustQuery(t *testing.T, href string) url.Values {
	u, err := url.Parse(href)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}
