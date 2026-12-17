package web

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/status"
)

// treeNode is one node of an application's resource tree. The page's script
// lays the nodes out by Key and Parent, the application's being "app".
type treeNode struct {
	Key, Parent string
	// Kind is app, svc, ctr, file or dir.
	Kind, Name string
	Health     status.Health
	// Sync is a status.Sync, Syncing, or "" for a node that has none.
	Sync   string
	Tags   []nodeTag
	Title  string
	Orphan bool
}

type nodeTag struct{ Text, Class string }

// tree is the application, its services, their containers and the files from
// Git they mount, and the containers of no service. A container goes by its
// service and number, and a file by its path as written: a container_name or
// a path a variable picks can hold a value from .env (R27).
func (s *Server) tree(v appView, mounts protocol.Mounts) []treeNode {
	st := v.Stack
	root := treeNode{Key: "app", Kind: "app", Name: st.Name, Health: st.Health, Sync: string(st.Sync), Title: st.Err}
	if v.Syncing {
		root.Sync = "Syncing"
	}
	switch {
	case st.OnHost():
		root.Tags = append(root.Tags, nodeTag{Text: ui("manual")})
	case st.Paused != nil:
		root.Tags = append(root.Tags, nodeTag{Text: ui("paused"), Class: "warn"})
	case st.Auto:
		root.Tags = append(root.Tags, nodeTag{Text: ui("auto")})
	}
	nodes := []treeNode{root}
	for _, sv := range st.Services {
		key := "svc/" + sv.Name
		n := treeNode{Key: key, Parent: "app", Kind: "svc", Name: sv.Name, Health: sv.Health, Sync: string(sv.Sync), Title: strings.Join(sv.Why, "; ")}
		if sv.Protected {
			n.Tags = append(n.Tags, nodeTag{Text: ui("protected")})
		}
		if sv.Mounts {
			n.Tags = append(n.Tags, nodeTag{Text: ui("files changed"), Class: "warn"})
		}
		nodes = append(nodes, n)
		for _, c := range sv.Containers {
			nodes = append(nodes, treeNode{Key: "ctr/" + sv.Name + "/" + c.ID, Parent: key, Kind: "ctr", Name: ctrName(sv.Name, c.Number, c.ID),
				Health: c.Health, Sync: string(c.Sync), Tags: s.ctrTags(c)})
		}
		for _, m := range mounts[sv.Name] {
			// Files whose changes do not count say nothing here. The panel of
			// the service still lists their mount.
			if m.Type != "bind" || m.Tracked <= 0 || m.Ignored {
				continue
			}
			f := treeNode{Key: "file/" + sv.Name + "/" + m.Target, Parent: key, Kind: "file", Name: strings.TrimPrefix(m.Source, "./"), Title: m.Source + " → " + m.Target}
			if m.Dir {
				f.Kind = "dir"
				f.Tags = append(f.Tags, nodeTag{Text: many(m.Tracked, "file")})
			}
			switch {
			case m.Changed > 0:
				f.Sync = string(status.OutOfSync)
				f.Tags = append(f.Tags, nodeTag{Text: ui("changed"), Class: "warn"})
				if m.Dir {
					f.Tags[len(f.Tags)-1].Text = uif("%d changed", m.Changed)
				}
			case m.Changed == 0:
				f.Sync = string(status.Synced)
			}
			nodes = append(nodes, f)
		}
	}
	for _, o := range st.Orphans {
		c := o.Container
		n := treeNode{Key: "orphan/" + o.ID, Parent: "app", Kind: "ctr", Orphan: true, Name: ctrName(o.Service, c.Number, o.ID), Health: c.Health,
			Tags: []nodeTag{{Text: ui("not in Git"), Class: "warn"}}, Title: uif("A container of %s, a service the files no longer have", o.Service)}
		if o.Protected {
			n.Tags = append(n.Tags, nodeTag{Text: ui("protected")})
		}
		n.Tags = append(n.Tags, s.ctrTags(c)...)
		nodes = append(nodes, n)
	}
	return nodes
}

// ctrName is a container by its service and the number Compose gave it, or
// by its short ID without one.
func ctrName(service string, number int, id string) string {
	if number > 0 {
		return fmt.Sprintf("%s-%d", service, number)
	}
	return id
}

func (s *Server) ctrTags(c status.Container) []nodeTag {
	var tags []nodeTag
	switch {
	case c.State == "" || c.State == "running":
	case c.Health == status.Completed:
		// It was meant to end, and did.
		tags = append(tags, nodeTag{Text: ui("completed")})
	default:
		tags = append(tags, nodeTag{Text: c.State, Class: "bad"})
	}
	if !c.Started.IsZero() {
		tags = append(tags, nodeTag{Text: s.age(c.Started)})
	}
	if c.Restarts > 0 {
		tags = append(tags, nodeTag{Text: many(c.Restarts, "restart"), Class: "bad"})
	}
	return tags
}

// age is how long ago t was, short: 30s, 12m, 5h, 4d.
func (s *Server) age(t time.Time) string {
	d := max(s.now().Sub(t), 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}

// firstLine is the start of a commit's subject, cut where it gets long.
func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if r := []rune(s); len(r) > 72 {
		return string(r[:71]) + "…"
	}
	return s
}

// nodeView is the panel of one node of the tree.
type nodeView struct {
	Host, App, Key string
	// Kind is app, svc, ctr, file or orphan.
	Kind, Name string
	Err        string
	Stack      status.Stack
	Report     protocol.Report
	Notes      []string
	Service    protocol.Service
	Container  *protocol.Container
	Mount      *protocol.Mount
	Orphan     *status.Orphan
	Events     []nodeEvent
	// DockerErr is why Docker's details of a container of no service are
	// not there.
	DockerErr string

	// Tip is the commit Git has, for the Sync panel.
	Tip *git.Commit
	// Form is the Sync panel's (R45), Plan what a dry run found or what to
	// confirm (R47), and PlanDiff its diff.
	Form     syncForm
	Plan     *protocol.Plan
	PlanDiff []diffFile
	// Moved is the commit the panel showed, when Git has another by the
	// question to confirm.
	Moved string
	// Run is the sync Sync status shows (R46), Running set while it runs and
	// Busy the application of a sync of another the host runs.
	Run      *history.Run
	Running  bool
	Busy     string
	Duration string
	Steps    []opStep
	Results  []opResult
	// History is the syncs History lists, the newest first (R52), and
	// Picked the one Sync status shows when the key names it.
	History []historyEntry
	Picked  string
	// SvcStatus is a service's status, and Git, GitDiff and GitErr what Git
	// has for it (R48).
	SvcStatus *status.Service
	Live      []liveRow
	Git       *protocol.ServiceGit
	GitDiff   []diffFile
	GitErr    string
}

// liveRow is one container of a service as Live shows it (R48): whether its
// config hash is the one the files give, and what runs.
type liveRow struct {
	Name    string
	Sync    status.Sync
	State   string
	Image   string
	Digest  string
	Started time.Time
}

// nodeEvent is an event of a container, with the container it is of.
type nodeEvent struct {
	protocol.Event
	Container string
}

// Tabs are the panel's tabs, Summary first.
func (v nodeView) Tabs() []string {
	if v.Kind == "svc" || v.Kind == "ctr" || v.Kind == "orphan" && v.Container != nil {
		return []string{ui("Summary"), ui("Events")}
	}
	return []string{ui("Summary")}
}

// appNode is the panel of one node of an application's tree, by its key.
func (s *Server) appNode(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := nodeView{Host: a.Name, App: r.PathValue("app"), Key: r.URL.Query().Get("key")}
	kind, rest, _ := strings.Cut(v.Key, "/")
	v.Kind = kind
	switch kind {
	case "app", "orphan":
		report, err := a.Status(r.Context())
		if err != nil {
			v.Err = err.Error()
			break
		}
		i := slices.IndexFunc(report.Stacks, func(st status.Stack) bool { return st.Name == v.App })
		if i < 0 {
			v.Err = server.ErrNoStack.Error()
			break
		}
		v.Stack, v.Report = report.Stacks[i], report
		v.Name = v.App
		if kind == "app" {
			v.Notes = notes(v.Stack, true)
			break
		}
		j := slices.IndexFunc(v.Stack.Orphans, func(o status.Orphan) bool { return o.ID == rest })
		if j < 0 {
			v.Err = ui("That container is gone.")
			break
		}
		v.Orphan = &v.Stack.Orphans[j]
		v.Name = ctrName(v.Orphan.Service, v.Orphan.Container.Number, v.Orphan.ID)
		c, err := a.Container(r.Context(), v.App, v.Orphan.ID)
		if err != nil {
			v.DockerErr = err.Error()
			break
		}
		v.Container = &c
		for _, e := range c.Events {
			v.Events = append(v.Events, nodeEvent{Event: e})
		}
	case "svc", "ctr", "file":
		name, more, _ := strings.Cut(rest, "/")
		sv, err := a.Service(r.Context(), v.App, name)
		switch {
		case errors.Is(err, server.ErrNoStack):
			v.Err = ui("There is no such application or service on this host.")
		case err != nil:
			v.Err = err.Error()
		}
		if err != nil {
			break
		}
		v.Service, v.Name = sv, sv.Name
		switch kind {
		case "svc":
			for _, c := range sv.Containers {
				for _, e := range c.Events {
					v.Events = append(v.Events, nodeEvent{Event: e, Container: shortID(c.ID)})
				}
			}
			slices.SortStableFunc(v.Events, func(x, y nodeEvent) int { return cmp.Compare(y.Time.UnixNano(), x.Time.UnixNano()) })
			// Live, Diff and Desired (R48), and whether it can be synced.
			if report, err := a.Status(r.Context()); err == nil && stackOf(&v, report) {
				if i := slices.IndexFunc(v.Stack.Services, func(s status.Service) bool { return s.Name == sv.Name }); i >= 0 {
					v.SvcStatus = &v.Stack.Services[i]
				}
			}
			for _, c := range sv.Containers {
				row := liveRow{Name: ctrName(sv.Name, c.Number, shortID(c.ID)), State: c.State, Image: c.Image, Digest: c.Digest, Started: c.StartedAt}
				if v.SvcStatus != nil {
					if i := slices.IndexFunc(v.SvcStatus.Containers, func(sc status.Container) bool { return sc.ID == shortID(c.ID) }); i >= 0 {
						row.Sync = v.SvcStatus.Containers[i].Sync
					}
				}
				v.Live = append(v.Live, row)
			}
			if g, err := a.ServiceGit(r.Context(), v.App, sv.Name); err != nil {
				v.GitErr = err.Error()
			} else {
				v.Git, v.GitDiff = &g, parseDiff(g.Diff)
			}
		case "ctr":
			i := slices.IndexFunc(sv.Containers, func(c protocol.Container) bool { return more != "" && strings.HasPrefix(c.ID, more) })
			if i < 0 {
				v.Err = ui("That container is gone. The tree shows the ones there are now.")
				break
			}
			v.Container = &sv.Containers[i]
			v.Name = ctrName(sv.Name, v.Container.Number, shortID(v.Container.ID))
			for _, e := range v.Container.Events {
				v.Events = append(v.Events, nodeEvent{Event: e})
			}
		case "file":
			i := slices.IndexFunc(sv.Mounts, func(m protocol.Mount) bool { return m.Target == more })
			if i < 0 {
				v.Err = ui("That mount is gone.")
				break
			}
			v.Mount = &sv.Mounts[i]
			v.Name = strings.TrimPrefix(v.Mount.Source, "./")
		}
	case "sync", "op", "history":
		// The Sync panel (R45), for one service when the key names it, Sync
		// status (R46), of one sync when the key names it, and History (R52).
		report, err := a.Status(r.Context())
		if err != nil {
			v.Err = err.Error()
			break
		}
		if !stackOf(&v, report) {
			v.Err = server.ErrNoStack.Error()
			break
		}
		v.Name = v.App
		if kind == "sync" {
			// Prune is not offered as on while a protected container keeps it
			// off (R58).
			v.Form = syncForm{Panel: true, Prune: v.Stack.Prune && (len(v.Stack.Orphans) == 0 || v.Stack.Prunable())}
			if rest != "" {
				v.Form.Services = []string{rest}
			}
			break
		}
		if kind == "history" || rest != "" {
			// An agent that has no history for the stack answers as for no
			// stack: it was never synced.
			runs, err := a.History(r.Context(), v.App)
			if err != nil && !errors.Is(err, server.ErrNoStack) {
				v.Err = err.Error()
				break
			}
			if kind == "history" {
				v.History = historyEntries(runs, report.Checkout.Prefix+v.App, s.now())
				break
			}
			// A run the agent no longer keeps, or one recorded before it
			// kept steps, still opens: the panel says what it lacks.
			// The one that runs now has its steps so far in the report.
			if rs := report.Syncing; rs != nil && rs.ID == rest && rs.Stack == v.App {
				v.Picked = rest
				s.operation(&v, *rs)
				break
			}
			i := slices.IndexFunc(runs, func(run history.Run) bool { return run.ID == rest })
			if i < 0 {
				v.Err = ui("The agent no longer keeps that sync: it keeps the last 20 of a stack.")
				break
			}
			v.Picked = rest
			s.operation(&v, runs[i])
			break
		}
		if rs := report.Syncing; rs != nil && rs.Stack != v.App {
			v.Busy = rs.Stack
		}
		switch {
		case report.Syncing != nil && report.Syncing.Stack == v.App:
			s.operation(&v, *report.Syncing)
		case v.Stack.Last != nil:
			s.operation(&v, *v.Stack.Last)
		}
	default:
		v.Err = ui("Nothing in the tree goes by that name.")
	}
	s.render(w, r, http.StatusOK, "node", v)
}
