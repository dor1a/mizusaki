package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/dor1a/mizusaki/internal/protocol"
)

// serverView is the server's part of the settings page: its agents and how
// people sign in, without a token, the client secret or the session key.
type serverView struct {
	Agents []agentRow
	// Issuer is "" when the pages have no sign-in.
	PublicURL, Issuer, Group string
	// Webhook is whether the GitHub webhook is on (R60), not its secret.
	Webhook bool
}

type agentRow struct{ Name, URL string }

// settings shows how mizusaki is set up, read only (R43). The settings change
// with a commit in Git, and the rest in each process's env.
func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "settings", requestLang(r).T(ui("Settings")))
	p.Shown = p.Hosts
	v := &serverView{Webhook: s.cfg.GitHub != nil}
	for _, a := range s.cfg.Agents {
		v.Agents = append(v.Agents, agentRow{Name: a.Name, URL: a.URL()})
	}
	if s.cfg.Auth != nil {
		v.PublicURL, v.Issuer, v.Group = s.cfg.Auth.Shown()
	}
	p.Server = v
	s.render(w, r, http.StatusOK, "settings", p)
}

// settingsView is one host's part of the settings page.
type settingsView struct {
	Name     string
	Settings protocol.Settings
	Err      string
	// Short is the commit of its settings file as the page shortens it.
	Short string
}

// partsView is what the settings page asks for once it shows: the
// repository's part, and every host's part to put in its place.
type partsView struct {
	Repo  repoView
	Hosts []settingsView
}

// repoView is the repository's part of the settings page (R43): the settings
// file as the agents read it, once for each commit they read it at, with
// the applications of every host each pattern applies to.
type repoView struct {
	Files []repoFile
	// Problems are the hosts that did not answer or could not read the
	// file. Why can differ from host to host at one commit (its checkout
	// cannot be read, it has not fetched yet), so they are not in Files.
	Problems []repoProblem
}

type repoFile struct {
	Path, Commit, Short string
	// Hosts are the hosts that read it there, in the order they are shown.
	Hosts string
	Rows  []repoRow
}

// repoRow is a pattern and the applications it applies to as host/stack,
// or a sync window and whether it is on.
type repoRow struct {
	Kind, Pattern string
	Apps          []string
	Window, On    bool
	// OnAt are the hosts the window is on at, when it is on at only some:
	// each host works it out by its own clock, which a zone of Local makes
	// differ.
	OnAt string
}

// repoProblem is why some hosts are not in the tables: the same reason at
// the same commit is shown once.
type repoProblem struct{ Hosts, Commit, Short, Err string }

// Split tells whether a table needs the hosts that read it named: not every
// host read the file there, since others read it at another commit, could
// not read it or did not answer.
func (v repoView) Split() bool { return len(v.Files) > 1 || len(v.Problems) > 0 }

// settingsParts asks every agent at once for its settings, as the
// application list does (R49), and shows the repository's part and every
// host's part from those answers: the settings file once rather than under
// every host, and no part showing a commit fetched after another part was
// asked.
func (s *Server) settingsParts(w http.ResponseWriter, r *http.Request) {
	sets := make([]protocol.Settings, len(s.cfg.Agents))
	errs := make([]string, len(s.cfg.Agents))
	var wg sync.WaitGroup
	for i, a := range s.cfg.Agents {
		wg.Go(func() {
			c, cancel := context.WithTimeout(r.Context(), askLimit)
			defer cancel()
			set, err := a.Settings(c)
			switch {
			case err == nil:
				sets[i] = set
			case errors.Is(c.Err(), context.DeadlineExceeded):
				errs[i] = uif("the agent did not answer within %s", askLimit)
				s.cfg.Log.Warn("agent", "host", a.Name, "err", errs[i])
			default:
				errs[i] = err.Error()
				if r.Context().Err() == nil {
					s.cfg.Log.Warn("agent", "host", a.Name, "err", err)
				}
			}
		})
	}
	wg.Wait()
	names := make([]string, len(s.cfg.Agents))
	for i, a := range s.cfg.Agents {
		names[i] = a.Name
	}
	v := partsView{Repo: buildRepo(names, sets, errs)}
	short := shortener(sets)
	for i, name := range names {
		v.Hosts = append(v.Hosts, settingsView{Name: name, Settings: sets[i], Err: errs[i], Short: short(sets[i].File.Commit)})
	}
	s.render(w, r, http.StatusOK, "settings-parts", v)
}

// shortener shortens the commits of the settings files to 7 characters, or
// to as many as tell apart two of them that begin alike.
func shortener(sets []protocol.Settings) func(string) string {
	var commits []string
	for _, set := range sets {
		if c := set.File.Commit; c != "" && !slices.Contains(commits, c) {
			commits = append(commits, c)
		}
	}
	n := 7
	for ; ; n++ {
		seen := map[string]bool{}
		alike := false
		for _, c := range commits {
			p := c[:min(n, len(c))]
			alike = alike || seen[p]
			seen[p] = true
		}
		if !alike {
			break
		}
	}
	return func(c string) string { return c[:min(n, len(c))] }
}

// buildRepo puts the answers of the agents together: one file for each path
// and commit they read, in the order of the first host that read it, with
// the applications of all of those hosts on each row. A host that reads its
// work tree (it follows no repository, so there is no commit) has a file of
// its own, since nothing tells that two work trees hold the same file.
func buildRepo(names []string, sets []protocol.Settings, errs []string) repoView {
	var v repoView
	short := shortener(sets)
	type group struct {
		file  protocol.SettingsFile
		hosts []int
	}
	var groups, problems []*group
	byKey, byErr := map[[2]string]*group{}, map[[2]string]*group{}
	for i, name := range names {
		f := sets[i].File
		if errs[i] != "" {
			f = protocol.SettingsFile{Err: errs[i]}
		}
		if f.Err != "" {
			key := [2]string{f.Commit, f.Err}
			g := byErr[key]
			if g == nil {
				g = &group{file: f}
				byErr[key] = g
				problems = append(problems, g)
			}
			g.hosts = append(g.hosts, i)
			continue
		}
		key := [2]string{f.Path, f.Commit}
		if f.Commit == "" {
			key[1] = "\x00" + name
		}
		g := byKey[key]
		if g == nil {
			g = &group{file: f}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.hosts = append(g.hosts, i)
	}
	hostsOf := func(list []int) string {
		hosts := make([]string, len(list))
		for k, i := range list {
			hosts[k] = names[i]
		}
		return strings.Join(hosts, ", ")
	}
	for _, g := range problems {
		v.Problems = append(v.Problems, repoProblem{Hosts: hostsOf(g.hosts), Commit: g.file.Commit, Short: short(g.file.Commit), Err: g.file.Err})
	}
	for _, g := range groups {
		f := repoFile{Path: g.file.Path, Commit: g.file.Commit, Short: short(g.file.Commit), Hosts: hostsOf(g.hosts)}
		for _, kind := range []struct {
			name string
			of   func(protocol.SettingsFile) []protocol.Pattern
		}{
			{ui("manual"), func(f protocol.SettingsFile) []protocol.Pattern { return f.Manual }},
			{ui("auto"), func(f protocol.SettingsFile) []protocol.Pattern { return f.Auto }},
			{ui("prune"), func(f protocol.SettingsFile) []protocol.Pattern { return f.Prune }},
		} {
			for _, p := range kind.of(g.file) {
				row := repoRow{Kind: kind.name, Pattern: p.Pattern}
				for _, i := range g.hosts {
					for _, q := range kind.of(sets[i].File) {
						if q.Pattern != p.Pattern {
							continue
						}
						for _, stack := range q.Stacks {
							row.Apps = append(row.Apps, names[i]+"/"+stack)
						}
						break
					}
				}
				f.Rows = append(f.Rows, row)
			}
		}
		for k, win := range g.file.Windows {
			row := repoRow{Kind: ui("sync window"), Pattern: win.From + "-" + win.To + " " + win.Zone, Window: true}
			// Each host works out whether it is on by its own clock.
			var on []int
			for _, i := range g.hosts {
				if ws := sets[i].File.Windows; k < len(ws) && ws[k].On {
					on = append(on, i)
				}
			}
			row.On = len(on) > 0
			if row.On && len(on) < len(g.hosts) {
				row.OnAt = hostsOf(on)
			}
			f.Rows = append(f.Rows, row)
		}
		v.Files = append(v.Files, f)
	}
	return v
}
