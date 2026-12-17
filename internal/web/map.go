package web

import (
	"fmt"
	"hash/fnv"
	"strconv"

	"github.com/dor1a/mizusaki/internal/status"
)

// mapView is the map on the home page: the repository, every host and its
// applications (R56). home.js draws the lines between them.
type mapView struct {
	// Key changes with everything the map shows but the age of the commit.
	// The page keeps the map it has while the key stays, so its lines do not
	// start over every time the list reads again.
	Key string
	// Repo is the repository's name, "" when no agent tells it.
	Repo  string
	Tip   *tipView
	Hosts []mapHost
}

// The states of a host, an application and a line on the map.
const (
	mapOK = "ok"
	// mapOut needs a look (R50), and a line has something Git changed.
	mapOut = "out"
	mapBad = "bad"
	// mapStart is synced and not healthy yet.
	mapStart = "start"
	mapSync  = "sync"
	// mapDown does not answer, and a line leads to a host that cannot read
	// Git or does not answer.
	mapDown = "down"
	mapNone = "none"
)

type mapHost struct {
	Name string
	// State is the host's and Link that of the line from Git to it.
	State, Link string
	// Href picks the host, or leaves it when it is picked already.
	Href string
	// Syncing is the stack a sync runs for, and Look how many applications
	// need a look.
	Syncing string
	Look    int
	// Dim is set when the list has no part for the host.
	Dim  bool
	Apps []mapApp
}

type mapApp struct {
	Host, Name, State, Sync, Health string
	Services                        int
	Dim                             bool
}

// buildMap takes the parts as the list shows them. The map has every host
// whatever the filters are, so it stays the way from one host to the next.
// What the filters leave out is dimmed.
func buildMap(parts []hostPart, q listQuery) mapView {
	m := mapView{Tip: newestTip(parts)}
	for _, p := range parts {
		if src := p.Report.Source; m.Repo == "" && src != nil {
			m.Repo = src.Repo
		}
		h := mapHost{Name: p.Name, State: mapOK, Link: mapOK, Href: q.toggle("host", p.Name).Href(), Look: p.Look, Dim: !p.Show}
		seen := map[string]bool{}
		for _, a := range p.All {
			x := mapApp{Host: p.Name, Name: a.Name, State: appState(a), Sync: string(a.Sync), Health: a.HealthKey, Services: len(a.Services), Dim: !a.matches(q, "")}
			if a.Syncing {
				x.Sync = "Syncing"
			}
			seen[x.State] = true
			if a.Sync == status.OutOfSync {
				h.Link = mapOut
			}
			h.Apps = append(h.Apps, x)
		}
		if p.Report.Syncing != nil {
			h.Syncing, seen[mapSync] = p.Report.Syncing.Stack, true
		}
		for _, s := range []string{mapStart, mapOut, mapSync, mapBad} {
			if seen[s] {
				h.State = s
			}
		}
		switch {
		case p.Err != "":
			h.State, h.Link = mapDown, mapDown
		case p.Asking:
			h.State, h.Link = mapNone, mapNone
		case p.SourceIssue() != "":
			h.State, h.Link = mapBad, mapDown
		case h.Syncing != "":
			h.Link = mapSync
		case p.Report.Source == nil:
			h.Link = mapNone
		}
		m.Hosts = append(m.Hosts, h)
	}
	m.Key = m.key()
	return m
}

func appState(a listApp) string {
	switch {
	case a.Syncing:
		return mapSync
	case a.Health == status.Degraded:
		return mapBad
	case a.Sync == status.Synced && a.Health == status.Progressing:
		return mapStart
	case a.Look:
		return mapOut
	}
	return mapOK
}

func (m mapView) key() string {
	h := fnv.New64a()
	branch, id := "", ""
	if m.Tip != nil {
		branch, id = m.Tip.Branch, m.Tip.ID
	}
	fmt.Fprintf(h, "%q %q %q %+v", m.Repo, branch, id, m.Hosts)
	return strconv.FormatUint(h.Sum64(), 36)
}

// newestTip is the commit Git has, as the host that fetched last saw it, nil
// when none of parts follows Git.
func newestTip(parts []hostPart) *tipView {
	var tip *tipView
	for _, p := range parts {
		src := p.Report.Source
		if src == nil || src.Commit == "" || (tip != nil && !src.Fetched.At.After(tip.At)) {
			continue
		}
		tip = &tipView{Branch: src.Branch, ID: src.Commit, At: src.Fetched.At}
		if c, ok := p.Report.Commits[src.Commit]; ok {
			tip.Commit = &c
		}
	}
	return tip
}
