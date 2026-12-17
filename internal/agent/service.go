package agent

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// errNoService is a service a stack does not have.
var errNoService = errors.New("no such service in this application")

const (
	// eventsSince is how far back the events of a container go.
	eventsSince = 24 * time.Hour
	// maxEvents is how many events of a container are sent, the newest.
	maxEvents = 20
)

// Service is what one service is wired to, as written in Git, and what
// Docker says of its containers (R35). It reads the files without putting in
// the values of variables, and sends no log and nothing a health check
// printed (R27).
func (a *Agent) Service(ctx context.Context, stack, name string) (protocol.Service, error) {
	stacks, err := a.compose.Stacks()
	if err != nil {
		return protocol.Service{}, err
	}
	if !slices.Contains(stacks, stack) {
		return protocol.Service{}, errNoStack
	}
	services, err := a.compose.Written(ctx, stack)
	if err != nil {
		return protocol.Service{}, err
	}
	w, ok := services[name]
	if !ok {
		return protocol.Service{}, errNoService
	}
	out := protocol.Service{Stack: stack, Name: name, Image: w.Image, Variables: w.Variables, Environment: w.Environment,
		Ports: w.Ports, Networks: w.Networks, Containers: []protocol.Container{}}

	host, optional := a.compose.EnvFile, false
	if host == "" {
		// Compose reads the stack's own .env when it is there.
		host, optional = filepath.Join(a.dir, stack, ".env"), true
	}
	out.EnvFiles = append(out.EnvFiles, a.envFile(stack, host, true, optional))
	for _, f := range w.EnvFiles {
		out.EnvFiles = append(out.EnvFiles, a.envFile(stack, f.Path, false, !f.Required))
	}

	// What Compose works out, values and all, says which mounts are binds
	// and what Git tracks in them. Only counts come out of it.
	var svc *compose.Service
	p, err := a.compose.Project(ctx, stack)
	if err != nil {
		out.Err = err.Error()
	} else if i := slices.IndexFunc(p.Services, func(s compose.Service) bool { return s.Name == name }); i >= 0 {
		svc = &p.Services[i]
	}
	all, err := a.docker.Containers(ctx)
	if err != nil {
		return protocol.Service{}, err
	}
	mine := a.mine(stack, name, svc, p, all)
	out.Mounts = a.mountsOf(ctx, stack, w, svc, mine)

	digests := map[string]string{}
	for _, ct := range mine {
		c, err := a.describe(ctx, ct, digests)
		if err != nil {
			out.Err = err.Error()
			continue
		}
		out.Containers = append(out.Containers, c)
	}
	return out, ctx.Err()
}

// errNoContainer is a container a stack does not have.
var errNoContainer = errors.New("no such container in this application")

// Container is what Docker says of one container of a stack, by its short
// ID: a container of one of its services, or of a service gone from its
// files (R35).
func (a *Agent) Container(ctx context.Context, stack, id string) (protocol.Container, error) {
	stacks, err := a.compose.Stacks()
	if err != nil {
		return protocol.Container{}, err
	}
	if !slices.Contains(stacks, stack) {
		return protocol.Container{}, errNoStack
	}
	p, perr := a.compose.Project(ctx, stack)
	all, err := a.docker.Containers(ctx)
	if err != nil {
		return protocol.Container{}, err
	}
	for _, ct := range all {
		if short12(ct.ID) != id {
			continue
		}
		if perr == nil && ct.Project == p.Name || ct.WorkingDir == filepath.Join(a.dir, stack) {
			c, err := a.describe(ctx, ct, map[string]string{})
			if err != nil {
				return protocol.Container{}, err
			}
			return c, ctx.Err()
		}
	}
	return protocol.Container{}, errNoContainer
}

// describe is what Docker says of one container, without its logs or what
// its health checks printed. Its error names the container by its short ID
// only: what Docker printed can name it, and a value can.
func (a *Agent) describe(ctx context.Context, ct docker.Container, digests map[string]string) (protocol.Container, error) {
	d, err := a.docker.Detail(ctx, ct.ID)
	if err != nil {
		return protocol.Container{}, errors.New("docker inspect failed for container " + short12(ct.ID))
	}
	c := protocol.Container{ID: d.ID, Number: ct.Number, State: d.State, ExitCode: d.ExitCode, OOMKilled: d.OOMKilled, Restarts: d.Restarts,
		StartedAt: d.StartedAt, FinishedAt: d.FinishedAt, Health: d.Health, Image: d.Image}
	for _, ch := range d.Checks {
		c.Checks = append(c.Checks, protocol.Check{Start: ch.Start, End: ch.End, ExitCode: ch.ExitCode})
	}
	if digest, ok := digests[d.Image]; ok {
		c.Digest = digest
	} else if digest, err := a.docker.Digest(ctx, d.Image); err == nil {
		c.Digest, digests[d.Image] = digest, digest
	}
	now := a.now()
	if events, err := a.docker.Events(ctx, d.ID, now.Add(-eventsSince), now); err == nil {
		for i := len(events) - 1; i >= 0 && len(c.Events) < maxEvents; i-- {
			e := events[i]
			c.Events = append(c.Events, protocol.Event{Time: e.Time, Action: e.Action, ExitCode: e.ExitCode})
		}
	}
	return c, nil
}

// Mounts are the mounts of each service of a stack, as Service has them.
func (a *Agent) Mounts(ctx context.Context, stack string) (protocol.Mounts, error) {
	stacks, err := a.compose.Stacks()
	if err != nil {
		return nil, err
	}
	if !slices.Contains(stacks, stack) {
		return nil, errNoStack
	}
	services, err := a.compose.Written(ctx, stack)
	if err != nil {
		return nil, err
	}
	// Without the project the mounts are still as written, only not counted.
	p, perr := a.compose.Project(ctx, stack)
	all, err := a.docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	out := protocol.Mounts{}
	for name, w := range services {
		var svc *compose.Service
		if i := slices.IndexFunc(p.Services, func(s compose.Service) bool { return s.Name == name }); perr == nil && i >= 0 {
			svc = &p.Services[i]
		}
		out[name] = a.mountsOf(ctx, stack, w, svc, a.mine(stack, name, svc, p, all))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return out, nil
}

// mine are the containers of one service, the newest first. Without what
// Compose works out, they go by the directory they were brought up from.
func (a *Agent) mine(stack, name string, svc *compose.Service, p compose.Project, all []docker.Container) []docker.Container {
	var mine []docker.Container
	for _, ct := range all {
		if ct.Service != name {
			continue
		}
		if svc != nil && ct.Project == p.Name || svc == nil && ct.WorkingDir == filepath.Join(a.dir, stack) {
			mine = append(mine, ct)
		}
	}
	slices.SortFunc(mine, func(x, y docker.Container) int { return y.StartedAt.Compare(x.StartedAt) })
	return mine
}

// mountsOf are a service's mounts as written. What Compose works out, values
// and all, says which are binds and what Git tracks in them; only counts come
// out of it.
func (a *Agent) mountsOf(ctx context.Context, stack string, w compose.Written, svc *compose.Service, mine []docker.Container) []protocol.Mount {
	var files map[string]mountedFile
	var changed []string
	known := false
	if svc != nil {
		var err error
		if files, err = a.mounted(ctx, stack, *svc); err == nil {
			known = true
		}
		// A file counts as changed when it changed for any running container:
		// that one still runs on what was there before.
		var deployed *history.Deployed
		if known && history.IsName(stack) {
			deployed, _ = a.history.Deployed(stack)
		}
		for _, ct := range mine {
			if !known || ct.State != "running" {
				continue
			}
			files, err := a.changed(ctx, stack, *svc, ct, deployed)
			if err != nil {
				changed = nil
				break
			}
			if changed == nil {
				changed = []string{}
			}
			for _, f := range files {
				if !slices.Contains(changed, f) {
					changed = append(changed, f)
				}
			}
		}
	}
	ignored := svc != nil && svc.Labels[status.FilesLabel] == status.FilesIgnore
	var out []protocol.Mount
	for n, v := range w.Volumes {
		m := protocol.Mount{Type: v.Type, Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly, Tracked: -1, Changed: -1, Ignored: ignored}
		if v.Type == "bind" {
			m.Source = a.written(stack, v.Source)
		}
		// Compose gives the mounts in the order they are written, with and
		// without the values of variables. Should the two lists differ, as
		// when two mounts land on one target, the mount whose source and
		// target agree with it is the same.
		i := -1
		if svc != nil {
			if ok, _ := agrees(v, svc.Mounts, n); ok && len(svc.Mounts) == len(w.Volumes) {
				i = n
			} else {
				i = slices.IndexFunc(svc.Mounts, func(r compose.Mount) bool {
					ok, known := agree(v, r)
					return ok && known
				})
			}
		}
		if i >= 0 {
			r := svc.Mounts[i]
			m.Type = r.Type
			if r.Type == "bind" && known {
				m.Tracked, m.Changed = a.countIn(r.Source, files, changed)
			}
			if r.Type == "bind" {
				if fi, err := os.Stat(r.Source); err == nil {
					m.Dir = fi.IsDir()
				}
			}
		}
		out = append(out, m)
	}
	return out
}

// agree tells whether a mount as written and one as Compose works it out can
// be the same: what the written one has without a variable must match. known
// is set when anything could be compared at all.
func agree(v compose.Volume, r compose.Mount) (ok, known bool) {
	if v.Type == "bind" && r.Type == "bind" && !strings.Contains(v.Source, "$") {
		if filepath.Clean(v.Source) != filepath.Clean(r.Source) {
			return false, true
		}
		known = true
	}
	if !strings.Contains(v.Target, "$") {
		if v.Target != r.Target {
			return false, true
		}
		known = true
	}
	return true, known
}

// agrees is agree for the mount at index i, false when there is none.
func agrees(v compose.Volume, mounts []compose.Mount, i int) (bool, bool) {
	if i >= len(mounts) {
		return false, false
	}
	return agree(v, mounts[i])
}

// envFile is an env file by the path it is written with, and whether it is
// there. One whose path a variable picks is not looked for.
func (a *Agent) envFile(stack, path string, host, optional bool) protocol.EnvFile {
	f := protocol.EnvFile{Path: a.written(stack, path), Host: host, Optional: optional}
	if !strings.Contains(path, "$") {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			f.Missing = true
		}
	}
	return f
}

// written is a path Compose made absolute as the files would have it: from
// the stack's directory when it is in the host's, absolute otherwise.
func (a *Agent) written(stack, path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	if rel, err := filepath.Rel(a.dir, path); err != nil || !filepath.IsLocal(rel) {
		return path
	}
	rel, err := filepath.Rel(filepath.Join(a.dir, stack), path)
	if err != nil {
		return path
	}
	switch rel = filepath.ToSlash(rel); {
	case rel == ".":
		return "./"
	case rel == ".." || strings.HasPrefix(rel, "../"):
		return rel
	case strings.HasPrefix(rel, "$"):
		// Compose puts a source that is all a variable under the stack's
		// directory, and the variable can hold any path.
		return rel
	}
	return "./" + rel
}

// countIn returns how many of files are in the bind source, and how many of
// changed; changed is nil when that is not known.
func (a *Agent) countIn(source string, files map[string]mountedFile, changed []string) (int, int) {
	var under []string
	if rel, ok := a.inClone(source); ok {
		under = append(under, rel)
	}
	if real, err := filepath.EvalSymlinks(source); err == nil {
		if rel, ok := a.inClone(real); ok && !slices.Contains(under, rel) {
			under = append(under, rel)
		}
	}
	in := func(f string) bool {
		return slices.ContainsFunc(under, func(dir string) bool { return dir == "." || f == dir || strings.HasPrefix(f, dir+"/") })
	}
	if len(under) == 0 {
		return -1, -1
	}
	tracked := 0
	for f := range files {
		if in(f) {
			tracked++
		}
	}
	if changed == nil {
		return tracked, -1
	}
	n := 0
	for _, f := range changed {
		if in(f) {
			n++
		}
	}
	return tracked, n
}

func short12(id string) string { return id[:min(len(id), 12)] }

// service answers what one service is wired to and what Docker says of it.
func (s *API) service(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), statusLimit)
	defer cancel()
	sv, err := s.agent.Service(ctx, req.PathValue("stack"), req.PathValue("service"))
	switch {
	case errors.Is(err, errNoStack), errors.Is(err, errNoService):
		fail(w, http.StatusNotFound, err.Error())
	case err != nil:
		fail(w, http.StatusServiceUnavailable, err.Error())
	default:
		answer(w, http.StatusOK, sv)
	}
}

// mounts answers the mounts of each service of a stack.
func (s *API) mounts(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), statusLimit)
	defer cancel()
	m, err := s.agent.Mounts(ctx, req.PathValue("stack"))
	switch {
	case errors.Is(err, errNoStack):
		fail(w, http.StatusNotFound, err.Error())
	case err != nil:
		fail(w, http.StatusServiceUnavailable, err.Error())
	default:
		answer(w, http.StatusOK, m)
	}
}

// containerAnswer answers what Docker says of one container of a stack.
func (s *API) containerAnswer(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), statusLimit)
	defer cancel()
	c, err := s.agent.Container(ctx, req.PathValue("stack"), req.PathValue("container"))
	switch {
	case errors.Is(err, errNoStack), errors.Is(err, errNoContainer):
		fail(w, http.StatusNotFound, err.Error())
	case err != nil:
		fail(w, http.StatusServiceUnavailable, err.Error())
	default:
		answer(w, http.StatusOK, c)
	}
}
