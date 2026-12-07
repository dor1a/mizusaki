// Package agent works out the state of the stacks on the host it runs on.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/run"
	"github.com/dor1a/mizusaki/internal/status"
)

// Config is where the host's stacks are.
type Config struct {
	// Dir holds the stacks, as people write it when they bring one up.
	Dir string
	// CloneDir is the same directory by its path in the clone. The two differ
	// when Dir is a symlink, which a container that mounts it cannot see.
	CloneDir string
	// Pass names the variables of the agent's environment that Compose gets.
	Pass []string
}

// LoadConfig reads the settings through lookup, which is os.LookupEnv outside
// tests.
func LoadConfig(lookup func(string) (string, bool)) (Config, error) {
	dir := func(name string) (string, error) {
		v, _ := lookup(name)
		if v != "" && !filepath.IsAbs(v) {
			return "", fmt.Errorf("%s must be an absolute path, got %q", name, v)
		}
		if v != "" {
			v = filepath.Clean(v)
		}
		return v, nil
	}
	var c Config
	var err error
	if c.Dir, err = dir("MIZUSAKI_AGENT_DIR"); err != nil {
		return Config{}, err
	}
	if c.Dir == "" {
		return Config{}, errors.New("MIZUSAKI_AGENT_DIR is required: the directory with this host's stacks, as you write it when you bring one up")
	}
	if c.CloneDir, err = dir("MIZUSAKI_AGENT_CLONE_DIR"); err != nil {
		return Config{}, err
	}
	if c.CloneDir == "" {
		if c.CloneDir, err = filepath.EvalSymlinks(c.Dir); err != nil {
			return Config{}, fmt.Errorf("MIZUSAKI_AGENT_DIR: %w", err)
		}
	}
	pass, _ := lookup("MIZUSAKI_AGENT_COMPOSE_ENV")
	c.Pass = strings.FieldsFunc(pass, func(r rune) bool { return r == ',' || r == ' ' })
	return c, nil
}

// Report is the state of a host's stacks at one time.
type Report struct {
	Dir      string
	Compose  string
	Checkout git.Checkout
	Stacks   []status.Stack
}

// Agent reads the state. It changes nothing: not the containers, not the
// checkout.
type Agent struct {
	dir     string
	compose compose.Client
	docker  docker.Client
	repo    git.Repo
	now     func() time.Time
}

// New returns an agent for the stacks in c.
func New(c Config, lookup func(string) (string, bool)) (*Agent, error) {
	env := compose.Env(c.Pass, lookup)
	a, err := os.Stat(c.Dir)
	if err != nil {
		return nil, fmt.Errorf("MIZUSAKI_AGENT_DIR: %w", err)
	}
	b, err := os.Stat(c.CloneDir)
	if err != nil {
		return nil, fmt.Errorf("MIZUSAKI_AGENT_CLONE_DIR: %w", err)
	}
	if !os.SameFile(a, b) {
		return nil, fmt.Errorf("MIZUSAKI_AGENT_CLONE_DIR (%s) is not the same directory as MIZUSAKI_AGENT_DIR (%s)", c.CloneDir, c.Dir)
	}
	return &Agent{
		dir:     c.Dir,
		compose: compose.Client{Dir: c.Dir, Env: env, Run: run.Command},
		docker:  docker.Client{Env: env, Run: run.Command},
		repo:    git.Repo{Dir: c.CloneDir, Run: run.Command},
		now:     time.Now,
	}, nil
}

// Status reads every stack. One that cannot be read is Unknown in the report
// and does not keep the others out of it.
func (a *Agent) Status(ctx context.Context) (Report, error) {
	r := Report{Dir: a.dir}
	var err error
	if r.Compose, err = a.compose.Version(ctx); err != nil {
		return Report{}, err
	}
	if r.Checkout, err = a.repo.Checkout(ctx); err != nil {
		return Report{}, err
	}
	names, err := a.compose.Stacks()
	if err != nil {
		return Report{}, err
	}
	containers, err := a.docker.Containers(ctx)
	if err != nil {
		return Report{}, err
	}
	for _, name := range names {
		st, err := a.stack(ctx, name, r.Compose, containers)
		if ctx.Err() != nil {
			return Report{}, ctx.Err()
		}
		if err != nil {
			st = status.Stack{Name: name, Sync: status.Unknown, Err: err}
		}
		r.Stacks = append(r.Stacks, st)
	}
	return r, nil
}

func (a *Agent) stack(ctx context.Context, name, version string, all []docker.Container) (status.Stack, error) {
	p, err := a.compose.Project(ctx, name)
	if err != nil {
		return status.Stack{}, err
	}
	in := status.Input{Stack: name, Project: p, Dir: filepath.Join(a.dir, name), Version: version, Now: a.now(),
		Changed: func(s compose.Service, since time.Time) ([]string, error) { return a.changed(ctx, name, s, since) }}
	services := map[string]bool{}
	for _, s := range p.Services {
		services[s.Name] = true
	}
	for _, ct := range all {
		if ct.Project != p.Name {
			continue
		}
		in.Containers = append(in.Containers, ct)
		if !services[ct.Service] && in.Known == nil {
			if in.Known, err = a.compose.AllServices(ctx, name); err != nil {
				return status.Stack{}, err
			}
		}
	}
	return status.Compare(in)
}

// changed lists the files Git tracks among those mounted into s that were
// written after since, by their path in the stack. Nothing records yet what
// the files held when the container started, so the time they were written,
// which a pull sets only on files it changes, stands in for it. A file a pull
// deleted is not seen.
func (a *Agent) changed(ctx context.Context, stack string, s compose.Service, since time.Time) ([]string, error) {
	var changed []string
	seen := map[string]bool{
		// The host's .env and the link to it: their values are in the hash.
		".env": true, stack + "/.env": true,
	}
	sources := slices.Clone(s.Binds)
	for i := 0; i < len(sources); i++ {
		rel, ok := a.inClone(sources[i])
		if !ok {
			continue
		}
		files, err := a.repo.Tracked(ctx, rel)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if seen[f] {
				continue
			}
			seen[f] = true
			path := filepath.Join(a.repo.Dir, f)
			info, err := os.Lstat(path)
			if err == nil && info.Mode()&fs.ModeSymlink != 0 {
				// What it leads to counts as well, if Git tracks it.
				if target, err := filepath.EvalSymlinks(path); err == nil {
					sources = append(sources, target)
				}
			}
			if errors.Is(err, fs.ErrNotExist) {
				// Deleted by hand and still in the index.
				changed = append(changed, strings.TrimPrefix(f, stack+"/"))
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.ModTime().After(since) {
				changed = append(changed, strings.TrimPrefix(f, stack+"/"))
			}
		}
	}
	return changed, nil
}

// inClone returns a mount's source relative to the host's directory, when it
// is in there.
func (a *Agent) inClone(source string) (string, bool) {
	for _, dir := range []string{a.dir, a.repo.Dir} {
		if rel, err := filepath.Rel(dir, source); err == nil && filepath.IsLocal(rel) {
			return rel, true
		}
	}
	return "", false
}
