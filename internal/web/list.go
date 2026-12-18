package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/status"
)

// askLimit is how long the application list waits for each agent (R49). A
// test shortens it.
var askLimit = 5 * time.Second

// maxSearch is the longest search the list takes, in runes.
const maxSearch = 100

// The values the filters and legends go by, in the order they show in
// (R50, R51).
var (
	syncKeys   = []string{string(status.Synced), string(status.OutOfSync), string(status.Unknown)}
	healthKeys = []string{string(status.Healthy), string(status.Completed), string(status.Progressing), string(status.Degraded), string(status.Missing), unknown}
	autoKeys   = []string{autoOn, autoOff, autoPaused}
)

const (
	unknown    = "Unknown"
	autoOn     = "On"
	autoOff    = "Off"
	autoPaused = "Paused"
)

// listQuery is what the list is filtered by, as the page's address has it
// (R51). A value that is not one of the list's is left out.
type listQuery struct {
	Host, Sync, Health, Auto string
	Look                     bool
	Q                        string
	Tiles                    bool
}

func readQuery(v url.Values, hosts []string) listQuery {
	pick := func(key string, from []string) string {
		if x := v.Get(key); slices.Contains(from, x) {
			return x
		}
		return ""
	}
	q := strings.TrimSpace(v.Get("q"))
	if r := []rune(q); len(r) > maxSearch {
		q = string(r[:maxSearch])
	}
	return listQuery{
		Host: pick("host", hosts), Sync: pick("sync", syncKeys), Health: pick("health", healthKeys), Auto: pick("auto", autoKeys),
		Look: v.Get("look") == "1", Q: q, Tiles: v.Get("view") == "tiles",
	}
}

// Href is the home page's address for the query.
func (q listQuery) Href() string {
	v := url.Values{}
	for _, kv := range [][2]string{{"host", q.Host}, {"sync", q.Sync}, {"health", q.Health}, {"auto", q.Auto}, {"q", q.Q}} {
		if kv[1] != "" {
			v.Set(kv[0], kv[1])
		}
	}
	if q.Look {
		v.Set("look", "1")
	}
	if q.Tiles {
		v.Set("view", "tiles")
	}
	if len(v) == 0 {
		return "/"
	}
	return "/?" + v.Encode()
}

// Filtered tells whether anything but the choice of list or tiles narrows the
// list, and narrowed whether anything but the host does.
func (q listQuery) Filtered() bool { return q.Host != "" || q.narrowed() }

func (q listQuery) narrowed() bool {
	return q.Sync != "" || q.Health != "" || q.Auto != "" || q.Look || q.Q != ""
}

// toggle is the query with the filter key set to value, or cleared when it
// has that value already.
func (q listQuery) toggle(key, value string) listQuery {
	flip := func(cur string) string {
		if cur == value {
			return ""
		}
		return value
	}
	switch key {
	case "host":
		q.Host = flip(q.Host)
	case "sync":
		q.Sync = flip(q.Sync)
	case "health":
		q.Health = flip(q.Health)
	case "auto":
		q.Auto = flip(q.Auto)
	case "look":
		q.Look = !q.Look
	}
	return q
}

// listApp is one application of the list.
type listApp struct {
	Host string
	status.Stack
	// HealthKey and AutoKey are its values in the legends.
	HealthKey, AutoKey string
	// Look is set when it needs a look (R50), Syncing while a sync of it runs,
	// and CanSync when its page offers a sync: it is not manual (R32) and the
	// settings in Git can be read.
	Look, Syncing, CanSync bool
	Notes                  []string
	More                   int
	// Branch and Tip are the branch the host follows and the commit Git has
	// on it, "" when Git is not followed.
	Branch, Tip string
	// LastCommit is the commit its last sync went to, nil when not known.
	LastCommit *git.Commit
}

func newListApp(host string, st status.Stack, r protocol.Report) listApp {
	a := listApp{Host: host, Stack: st, HealthKey: string(st.Health), AutoKey: autoOff}
	if a.HealthKey == "" {
		a.HealthKey = unknown
	}
	if st.Auto && !st.OnHost() {
		a.AutoKey = autoOn
		if st.Paused != nil {
			a.AutoKey = autoPaused
		}
	}
	a.Look = st.Sync != status.Synced || (st.Health != status.Healthy && st.Health != status.Completed) ||
		(st.Last != nil && st.Last.Result == history.Failed)
	a.Syncing = r.Syncing != nil && r.Syncing.Stack == st.Name
	a.CanSync = !st.OnHost() && r.Settings == ""
	if src := r.Source; src != nil && src.Commit != "" {
		a.Branch, a.Tip = src.Branch, src.Commit
	}
	a.Notes = notes(st, true)
	if n := len(a.Notes); n > maxNotes {
		a.Notes, a.More = a.Notes[:maxNotes], n-maxNotes
	}
	if st.Last != nil {
		if c, ok := r.Commits[st.Last.To]; ok {
			a.LastCommit = &c
		}
	}
	return a
}

func (a listApp) key(filter string) string {
	switch filter {
	case "sync":
		return string(a.Sync)
	case "health":
		return a.HealthKey
	}
	return a.AutoKey
}

// matches tells whether the application passes the query's filters, all but
// skip.
func (a listApp) matches(q listQuery, skip string) bool {
	switch {
	case skip != "host" && q.Host != "" && a.Host != q.Host,
		skip != "sync" && q.Sync != "" && string(a.Sync) != q.Sync,
		skip != "health" && q.Health != "" && a.HealthKey != q.Health,
		skip != "auto" && q.Auto != "" && a.AutoKey != q.Auto,
		skip != "look" && q.Look && !a.Look:
		return false
	}
	return q.Q == "" || a.hit(strings.ToLower(q.Q))
}

// hit tells whether the name of the application or of one of its services
// has q, which is in lower case.
func (a listApp) hit(q string) bool {
	if strings.Contains(strings.ToLower(a.Name), q) {
		return true
	}
	return slices.ContainsFunc(a.Services, func(s status.Service) bool { return strings.Contains(strings.ToLower(s.Name), q) })
}

// hostPart is one host's part of the list.
type hostPart struct {
	Name   string
	Report protocol.Report
	Err    string
	// Asking is set while the first look has nothing from it yet.
	Asking bool
	// All are its applications, and Apps those the query leaves.
	All, Apps []listApp
	// Look is how many of its applications need a look, whatever the query.
	Look int
	// Show is set when the list has a part for it: it does not answer, some
	// of its applications show, or nothing but the host is picked.
	Show bool
}

// Bad tells whether the host itself has a problem, whatever its applications
// are like.
func (p hostPart) Bad() bool { return p.Err != "" || sourceIssue(p.Report.Source) != "" }

// SourceIssue is why the host may not show what Git has.
func (p hostPart) SourceIssue() string { return sourceIssue(p.Report.Source) }

// legend is a card of the summary (R50).
type legend struct {
	Title, Key string
	Values     []legendValue
	// Bar is its values that count, the most first, with their place on a
	// bar 100 wide.
	Bar []legendValue
}

type legendValue struct {
	Name string
	N    int
	On   bool
	Href string
	X, W float64
}

// tipView is the commit Git has, as the host that fetched last saw it.
type tipView struct {
	Branch, ID string
	Commit     *git.Commit
	At         time.Time
}

// listView is the list with its summary (R49 to R51).
type listView struct {
	Query listQuery
	// Hosts are those the host filter leaves, and Side every host, for the
	// sidebar.
	Hosts, Side []hostPart
	// Total is how many applications the hosts the host filter leaves have,
	// with Services, HostCount and Look their services, their hosts and how
	// many need a look (R50), and Shown how many the query leaves. Down is how
	// many of those hosts do not answer.
	Total, Services, HostCount, Look, Shown, Down int
	// Asking is set while one of those hosts has nothing to show yet.
	Asking   bool
	LookHref string
	// Next is what the page asks for as soon as it shows this, "" for nothing
	// before the next time it is due.
	Next    string
	Legends []legend
	Tip     *tipView
	Map     mapView
}

// ClearHref is the list without filters, as list or tiles as it is now.
func (v listView) ClearHref() string { return listQuery{Tiles: v.Query.Tiles}.Href() }

// Empty tells whether the filters other than the host leave no application,
// which is not known before every host told its own.
func (v listView) Empty() bool { return v.Shown == 0 && !v.Asking && v.Query.narrowed() }

// list draws the application list from what every agent answers (R49). A
// host that does not answer within askLimit shows as not answering.
func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	var names []string
	for _, a := range s.cfg.Agents {
		names = append(names, a.Name)
	}
	q := readQuery(r.URL.Query(), names)
	look := quick(r)
	v := buildList(s.ask(r.Context(), look > 0), q)
	if look > 0 {
		// What it showed is from before, so the page asks on.
		v.Next = "/list"
		if v.Asking && look < looks {
			v.Next = fmt.Sprintf("/list?quick=%d", look+1)
		}
	}
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Replace-Url", q.Href())
	}
	s.render(w, r, http.StatusOK, "list", v)
}

// side draws the sidebar's hosts with their dots and counts for every page but
// the application list, whose own answers bring them (R50). It asks for the
// last state each agent worked out, as a page that opens does (R49): an agent
// has it at once while it holds, and works one out only when it does not, so
// the pages that ask every 30 seconds add little work on the hosts. host is the
// host the page is about, marked as the current one.
func (s *Server) side(w http.ResponseWriter, r *http.Request) {
	var q listQuery
	for _, a := range s.cfg.Agents {
		if a.Name == r.URL.Query().Get("host") {
			q.Host = a.Name
		}
	}
	v := buildList(s.askBy(r.Context(), (*server.Agent).Last, askLimit, false), q)
	s.render(w, r, http.StatusOK, "side-hosts", v)
}

// quick tells the first looks of a page that opens, counted from 1, and is 0
// for every other request. A first look has something to show soon: it gets the
// last state of each host. Its answer then has the page ask for the state now,
// which can take seconds. They go one after the other, so what is older never
// comes last.
func quick(r *http.Request) int {
	if !r.URL.Query().Has("quick") {
		return 0
	}
	n, _ := strconv.Atoi(r.URL.Query().Get("quick"))
	return max(n, 1)
}

// quickLimit is how long a first look waits for a host, and looks how many
// there are at most while one of them has nothing to show yet.
var quickLimit = time.Second

const looks = 3

// ask asks every agent for its state at once. With quick it asks for the last
// one, and a host that has none in a moment is still asked.
func (s *Server) ask(ctx context.Context, quick bool) []hostPart {
	if quick {
		return s.askBy(ctx, (*server.Agent).Last, quickLimit, true)
	}
	return s.askBy(ctx, (*server.Agent).Status, askLimit, false)
}

// askBy asks every agent at once with state, waiting at most limit for each.
// With quick a host that has nothing in time is still asked, and else it does
// not answer.
func (s *Server) askBy(ctx context.Context, state func(*server.Agent, context.Context) (protocol.Report, error), limit time.Duration, quick bool) []hostPart {
	parts := make([]hostPart, len(s.cfg.Agents))
	var wg sync.WaitGroup
	for i, a := range s.cfg.Agents {
		wg.Go(func() {
			c, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			p := hostPart{Name: a.Name}
			report, err := state(a, c)
			switch {
			case err == nil:
				p.Report = report
			case ctx.Err() != nil:
				p.Err = err.Error()
			case quick && c.Err() != nil:
				p.Asking = true
			case errors.Is(c.Err(), context.DeadlineExceeded):
				p.Err = uif("the agent did not answer within %s", limit)
				s.cfg.Log.Warn("agent", "host", a.Name, "err", p.Err)
			default:
				p.Err = err.Error()
				s.cfg.Log.Warn("agent", "host", a.Name, "err", err)
			}
			parts[i] = p
		})
	}
	wg.Wait()
	return parts
}

func buildList(parts []hostPart, q listQuery) listView {
	v := listView{Query: q, LookHref: q.toggle("look", "").Href()}
	var apps []listApp
	for i := range parts {
		p := &parts[i]
		for _, st := range p.Report.Stacks {
			a := newListApp(p.Name, st, p.Report)
			p.All = append(p.All, a)
			if a.Look {
				p.Look++
			}
			if a.matches(q, "") {
				p.Apps = append(p.Apps, a)
				v.Shown++
			}
		}
		apps = append(apps, p.All...)
		if q.Host != "" && p.Name != q.Host {
			continue
		}
		if p.Err != "" {
			v.Down++
		}
		v.Asking = v.Asking || p.Asking
		p.Show = p.Err != "" || p.Asking || len(p.Apps) > 0 || !q.narrowed()
		v.Total += len(p.All)
		v.Look += p.Look
		if len(p.All) > 0 {
			v.HostCount++
		}
		for _, a := range p.All {
			v.Services += len(a.Services)
		}
		v.Hosts = append(v.Hosts, *p)
	}
	v.Side, v.Tip, v.Map = parts, newestTip(v.Hosts), buildMap(parts, q)
	for _, l := range []struct {
		title, key string
		keys       []string
		cur        string
	}{
		{ui("Sync status"), "sync", syncKeys, q.Sync},
		{ui("Health status"), "health", healthKeys, q.Health},
		{ui("Auto sync"), "auto", autoKeys, q.Auto},
	} {
		lg := legend{Title: l.title, Key: l.key}
		total := 0
		for _, k := range l.keys {
			n := 0
			for _, a := range apps {
				if a.key(l.key) == k && a.matches(q, l.key) {
					n++
				}
			}
			total += n
			lg.Values = append(lg.Values, legendValue{Name: k, N: n, On: l.cur == k, Href: q.toggle(l.key, k).Href()})
		}
		bar := slices.Clone(lg.Values)
		bar = slices.DeleteFunc(bar, func(x legendValue) bool { return x.N == 0 })
		slices.SortStableFunc(bar, func(a, b legendValue) int { return cmp.Compare(b.N, a.N) })
		x := 0.0
		for i := range bar {
			bar[i].X, bar[i].W = x, 100*float64(bar[i].N)/float64(total)
			x += bar[i].W
		}
		lg.Bar = bar
		v.Legends = append(v.Legends, lg)
	}
	return v
}

// tone is the color of a value of a legend.
func tone(v any) string {
	switch fmt.Sprint(v) {
	case string(status.Synced), string(status.Healthy), string(status.Completed), autoOn:
		return "good"
	case string(status.OutOfSync), string(status.Missing), autoPaused:
		return "warn"
	case string(status.Progressing):
		return "busy"
	case string(status.Degraded):
		return "bad"
	}
	return "none"
}
