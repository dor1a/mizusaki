package web

import (
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

func mapParts() []hostPart {
	at := time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)
	src := func(d time.Duration, commit, fetchErr string) *protocol.Source {
		return &protocol.Source{Repo: "deploy", Branch: "main", Commit: commit, Fetched: git.Fetched{At: at.Add(d), Err: fetchErr}}
	}
	st := func(name string, sync status.Sync, health status.Health) status.Stack {
		return status.Stack{Name: name, Sync: sync, Health: health, Services: []status.Service{{Name: "s"}}}
	}
	fine := []status.Stack{st("10-edge", status.Synced, status.Healthy), st("20-job", status.Synced, status.Completed)}
	return []hostPart{
		{Name: "fine", Report: protocol.Report{Source: src(0, "old", ""), Stacks: fine}},
		{Name: "behind", Report: protocol.Report{Source: src(time.Minute, "new", ""), Stacks: []status.Stack{st("a", status.OutOfSync, status.Healthy), st("b", status.Synced, status.Progressing)}}},
		{Name: "broken", Report: protocol.Report{Source: src(0, "old", ""), Stacks: []status.Stack{st("a", status.Synced, status.Degraded), st("b", status.OutOfSync, status.Missing)}}},
		{Name: "starting", Report: protocol.Report{Source: src(0, "old", ""), Stacks: []status.Stack{st("a", status.Synced, status.Progressing)}}},
		{Name: "busy", Report: protocol.Report{Source: src(0, "old", ""), Stacks: []status.Stack{st("a", status.OutOfSync, status.Degraded), st("b", status.Synced, status.Degraded)}, Syncing: &history.Run{Stack: "a"}}},
		{Name: "syncing", Report: protocol.Report{Source: src(0, "old", ""), Stacks: []status.Stack{st("a", status.OutOfSync, status.Healthy), st("b", status.OutOfSync, status.Healthy)}, Syncing: &history.Run{Stack: "a"}}},
		{Name: "own", Report: protocol.Report{Stacks: []status.Stack{st("a", status.OutOfSync, status.Healthy)}, Syncing: &history.Run{Stack: "a"}}},
		{Name: "deaf", Report: protocol.Report{Source: src(0, "old", "no route"), Stacks: fine}},
		{Name: "alone", Report: protocol.Report{Stacks: fine}},
		{Name: "asked", Asking: true},
		{Name: "gone", Err: "refused"},
	}
}

// The color of a host is that of its worst application, and the line to it
// says how Git stands to it (R56).
func TestMapStates(t *testing.T) {
	v := buildList(mapParts(), listQuery{})
	want := map[string][3]string{
		"fine": {mapOK, mapOK, "ok ok"}, "behind": {mapOut, mapOut, "out start"}, "broken": {mapBad, mapOut, "bad out"},
		"starting": {mapStart, mapOK, "start"}, "busy": {mapBad, mapSync, "sync bad"}, "syncing": {mapSync, mapSync, "sync out"}, "own": {mapSync, mapSync, "sync"}, "deaf": {mapBad, mapDown, "ok ok"},
		"alone": {mapOK, mapNone, "ok ok"}, "asked": {mapNone, mapNone, ""}, "gone": {mapDown, mapDown, ""},
	}
	if len(v.Map.Hosts) != len(want) {
		t.Fatalf("%d hosts", len(v.Map.Hosts))
	}
	for _, h := range v.Map.Hosts {
		var apps []string
		for _, a := range h.Apps {
			apps = append(apps, a.State)
		}
		if got := [3]string{h.State, h.Link, strings.Join(apps, " ")}; got != want[h.Name] {
			t.Errorf("%s: %v, want %v", h.Name, got, want[h.Name])
		}
	}
	if v.Map.Repo != "deploy" || v.Map.Tip == nil || v.Map.Tip.ID != "new" {
		t.Errorf("Git: %q, %+v", v.Map.Repo, v.Map.Tip)
	}
}

// The filters dim what they leave out and take nothing off the map, and a
// click on the host picked leaves it.
func TestMapFilters(t *testing.T) {
	m := buildList(mapParts(), listQuery{Host: "behind", Sync: "OutOfSync"}).Map
	for _, h := range m.Hosts {
		picked := h.Name == "behind"
		if h.Dim == picked || (h.Href == "/?sync=OutOfSync") != picked {
			t.Errorf("%s: dim %v, %s", h.Name, h.Dim, h.Href)
		}
		for _, a := range h.Apps {
			if a.Dim == (picked && a.Name == "a") {
				t.Errorf("%s/%s: dim %v", h.Name, a.Name, a.Dim)
			}
		}
	}
	if m.Tip == nil || m.Tip.ID != "new" {
		t.Errorf("the commit of every host: %+v", m.Tip)
	}
	// A host none of whose applications match is left out of the list, and one
	// that does not answer is not.
	for _, h := range buildList(mapParts(), listQuery{Q: "20-job"}).Map.Hosts {
		if want := !slices.Contains([]string{"fine", "deaf", "alone", "asked", "gone"}, h.Name); h.Dim != want {
			t.Errorf("a search, %s: dim %v", h.Name, h.Dim)
		}
	}
}

// The key stays while only times change, and changes with what shows.
func TestMapKey(t *testing.T) {
	key := func(edit func([]hostPart), q listQuery) string {
		parts := mapParts()
		if edit != nil {
			edit(parts)
		}
		return buildList(parts, q).Map.Key
	}
	first := key(nil, listQuery{})
	if got := key(func(p []hostPart) {
		p[1].Report.Time = time.Now()
		p[1].Report.Source.Fetched.At = p[1].Report.Source.Fetched.At.Add(time.Hour)
	}, listQuery{}); got != first {
		t.Error("the key changes with the time")
	}
	for name, got := range map[string]string{
		"health":  key(func(p []hostPart) { p[0].Report.Stacks[0].Health = status.Degraded }, listQuery{}),
		"commit":  key(func(p []hostPart) { p[1].Report.Source.Commit = "newer" }, listQuery{}),
		"syncing": key(func(p []hostPart) { p[4].Report.Syncing.Stack = "b" }, listQuery{}),
		"filter":  key(nil, listQuery{Q: "edge"}),
	} {
		if got == first {
			t.Errorf("the key stays with another %s", name)
		}
	}
}

// What an agent tells is escaped on the map too.
func TestMapEscapes(t *testing.T) {
	s, err := New(Config{Version: "v1", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	p := hostPart{Name: `h"><b>`, Report: protocol.Report{Source: &protocol.Source{Repo: "<i>r", Branch: "<i>b", Commit: "<i>c"},
		Stacks: []status.Stack{{Name: "<i>a", Sync: "<i>s", Health: "<i>x"}}, Syncing: &history.Run{Stack: "<i>y"}}}
	w := httptest.NewRecorder()
	s.render(w, httptest.NewRequest("GET", "/list", nil), 200, "list", buildList([]hostPart{p}, listQuery{}))
	body := w.Body.String()
	if strings.Contains(body, "<i>") || strings.Contains(body, `h"><b>`) || !strings.Contains(body, "map-app m-") {
		t.Errorf("%s", body)
	}
}
