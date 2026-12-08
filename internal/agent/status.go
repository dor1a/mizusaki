// Package agent works out the state of the stacks on the host it runs on.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/buildinfo"
	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/protocol"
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
	// Repo is the URL of the repository to follow, "" to look at the checkout
	// only, and Branch the branch of it.
	Repo, Branch string
	// Data is where the agent keeps its own copy of the repository.
	Data string
	// Poll is how often the agent fetches into that copy.
	Poll time.Duration
}

const (
	defaultBranch = "main"
	defaultData   = "/data"
	defaultPoll   = 3 * time.Minute
	minPoll       = 10 * time.Second
)

var branchName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]*$`)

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
	return c, c.loadRepo(lookup)
}

func (c *Config) loadRepo(lookup func(string) (string, bool)) error {
	get := func(name, def string) string {
		if v, _ := lookup(name); v != "" {
			return v
		}
		return def
	}
	c.Repo = get("MIZUSAKI_AGENT_REPO", "")
	if strings.HasPrefix(c.Repo, "-") {
		return errors.New("MIZUSAKI_AGENT_REPO is not the URL of a repository")
	}
	if strings.Contains(c.Repo, "://") {
		// Git repeats the URL in its messages, which go to the web UI.
		u, err := url.Parse(c.Repo)
		if err != nil {
			return errors.New("MIZUSAKI_AGENT_REPO is not the URL of a repository")
		}
		if _, ok := u.User.Password(); ok || u.User != nil && strings.HasPrefix(u.Scheme, "http") || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("MIZUSAKI_AGENT_REPO must not hold a password or a token")
		}
	}
	c.Branch = get("MIZUSAKI_AGENT_BRANCH", defaultBranch)
	if !branchName.MatchString(c.Branch) || strings.Contains(c.Branch, "..") {
		return fmt.Errorf("MIZUSAKI_AGENT_BRANCH=%q is not the name of a branch", c.Branch)
	}
	c.Data = get("MIZUSAKI_AGENT_DATA", defaultData)
	if !filepath.IsAbs(c.Data) {
		return fmt.Errorf("MIZUSAKI_AGENT_DATA must be an absolute path, got %q", c.Data)
	}
	poll := get("MIZUSAKI_AGENT_POLL", defaultPoll.String())
	var err error
	if c.Poll, err = time.ParseDuration(poll); err != nil || c.Poll < minPoll {
		return fmt.Errorf("MIZUSAKI_AGENT_POLL=%q is not a time of at least %s, such as 3m", poll, minPoll)
	}
	return nil
}

// Agent reads the state. It changes nothing: not the containers, not the
// checkout.
type Agent struct {
	dir     string
	compose compose.Client
	docker  docker.Client
	repo    git.Repo
	source  *git.Source // nil when no repository is followed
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
	agent := &Agent{
		dir:     c.Dir,
		compose: compose.Client{Dir: c.Dir, Env: env, Run: run.Command},
		docker:  docker.Client{Env: env, Run: run.Command},
		repo:    git.Repo{Dir: c.CloneDir, Run: run.Command},
		now:     time.Now,
	}
	if c.Repo != "" {
		agent.source = &git.Source{Dir: c.Data, URL: c.Repo, Branch: c.Branch, Run: run.Command}
	}
	return agent, nil
}

// Status reads every stack. One that cannot be read is Unknown in the report
// and does not keep the others out of it.
func (a *Agent) Status(ctx context.Context) (protocol.Report, error) {
	r := protocol.Report{Agent: buildinfo.Version, Time: a.now().UTC(), Dir: a.dir}
	var err error
	if r.Compose, err = a.compose.Version(ctx); err != nil {
		return protocol.Report{}, err
	}
	if r.Checkout, err = a.repo.Checkout(ctx); err != nil {
		return protocol.Report{}, err
	}
	r.Source = a.follow(ctx, r.Checkout)
	names, err := a.compose.Stacks()
	if err != nil {
		return protocol.Report{}, err
	}
	containers, err := a.docker.Containers(ctx)
	if err != nil {
		return protocol.Report{}, err
	}
	for _, name := range names {
		p, err := a.compose.Project(ctx, name)
		var st status.Stack
		if err == nil {
			st, err = a.stack(ctx, name, r.Compose, p, containers)
		}
		if err != nil {
			st = status.Stack{Name: name, Sync: status.Unknown, Err: err.Error()}
		}
		if r.Source != nil && r.Source.Behind > 0 {
			pending, err := a.source.Pending(ctx, r.Source.Base, r.Source.Commit, a.paths(r.Checkout.Prefix, name, p))
			if err != nil {
				r.Source.Err = err.Error()
			}
			st.Behind(pending)
		}
		if ctx.Err() != nil {
			return protocol.Report{}, ctx.Err()
		}
		r.Stacks = append(r.Stacks, st)
	}
	if r.Source != nil && r.Source.Behind > 0 {
		added, err := a.added(ctx, r, names)
		if err != nil {
			r.Source.Err = err.Error()
		}
		r.Stacks = append(r.Stacks, added...)
		slices.SortStableFunc(r.Stacks, func(a, b status.Stack) int { return strings.Compare(a.Name, b.Name) })
	}
	return r, ctx.Err()
}

// maxOwn is how many commits of its own a host can have and still be compared
// with Git.
const maxOwn = 50

// follow says how the checkout stands to the branch in Git, as last fetched.
// Behind is 0 whenever the two cannot be compared.
func (a *Agent) follow(ctx context.Context, c git.Checkout) *protocol.Source {
	if a.source == nil {
		return nil
	}
	s := &protocol.Source{Branch: a.source.Branch}
	var err error
	if s.Fetched, err = a.source.Fetched(); err != nil {
		s.Err = err.Error()
		return s
	}
	if s.Fetched.At.IsZero() {
		s.Err = "not fetched yet"
		return s
	}
	if s.Commit, err = a.source.Tip(ctx); err != nil {
		s.Err = err.Error()
		return s
	}
	if s.Base = c.Commit; !a.source.Contains(ctx, s.Commit, c.Commit) {
		s.Err = fmt.Sprintf("the checkout is at a commit that %s does not have", s.Branch)
		history, err := a.repo.History(ctx, maxOwn)
		if err != nil {
			s.Err = err.Error()
		}
		i := slices.IndexFunc(history, func(commit string) bool { return a.source.Contains(ctx, s.Commit, commit) })
		if i < 0 {
			s.Base = ""
			return s
		}
		s.Base = history[i]
	}
	if s.Behind, err = a.source.Count(ctx, s.Base, s.Commit); err != nil {
		s.Err = err.Error()
	}
	return s
}

// paths are where a change in Git concerns a stack, from the top of the
// repository: its directory, and what its services mount from elsewhere in the
// host's, except for a service that reads its files again by itself. A mounted
// symlink counts with what it leads to.
func (a *Agent) paths(prefix, stack string, p compose.Project) []string {
	paths := []string{prefix + stack}
	add := func(rel string) {
		path := strings.TrimSuffix(prefix+rel, "/.")
		if rel != stack && !strings.HasPrefix(rel, stack+"/") && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	for _, s := range p.Services {
		if s.Labels[status.FilesLabel] == status.FilesIgnore {
			continue
		}
		for _, source := range s.Binds {
			rel, ok := a.inClone(source)
			if !ok {
				continue
			}
			add(rel)
			target, err := filepath.EvalSymlinks(filepath.Join(a.repo.Dir, rel))
			if err != nil {
				continue // it is not there yet
			}
			if rel, ok := a.inClone(target); ok {
				add(rel)
			}
		}
	}
	return paths
}

// added are the stacks Git has for this host and the checkout does not.
func (a *Agent) added(ctx context.Context, r protocol.Report, have []string) ([]status.Stack, error) {
	files, err := a.source.Files(ctx, r.Source.Commit, strings.TrimSuffix(r.Checkout.Prefix, "/"))
	if err != nil {
		return nil, err
	}
	var stacks []status.Stack
	for _, f := range files {
		name, file, _ := strings.Cut(strings.TrimPrefix(f, r.Checkout.Prefix), "/")
		if file != compose.File || !compose.IsStack(name) || slices.Contains(have, name) {
			continue
		}
		pending, err := a.source.Pending(ctx, r.Source.Base, r.Source.Commit, []string{r.Checkout.Prefix + name})
		if err != nil {
			return nil, err
		}
		if len(pending.Files) == 0 {
			// The checkout's commits have it, and someone deleted the files.
			continue
		}
		st := status.Stack{Name: name, Sync: status.OutOfSync, Health: status.Missing, New: true}
		st.Behind(pending)
		stacks = append(stacks, st)
	}
	return stacks, nil
}

func (a *Agent) stack(ctx context.Context, name, version string, p compose.Project, all []docker.Container) (status.Stack, error) {
	var err error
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
