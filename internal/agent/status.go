// Package agent works out the state of the stacks on the host it runs on.
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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
	"github.com/dor1a/mizusaki/internal/history"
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
	// EnvFile is the env file Compose takes the values of variables from for
	// every stack, "" for the .env in each stack's directory. It is a path
	// under Dir, as people write it.
	EnvFile string
	// Repo is the URL of the repository to follow, "" to look at the checkout
	// only, and Branch the branch of it.
	Repo, Branch string
	// Data is where the agent keeps its own copy of the repository and the
	// history of its syncs.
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
	if v, _ := lookup("MIZUSAKI_AGENT_ENV_FILE"); v != "" {
		if !filepath.IsAbs(v) {
			v = filepath.Join(c.Dir, v)
		}
		if rel, err := filepath.Rel(c.Dir, v); err != nil || !filepath.IsLocal(rel) {
			return Config{}, fmt.Errorf("MIZUSAKI_AGENT_ENV_FILE must be a file in MIZUSAKI_AGENT_DIR, got %q", v)
		}
		c.EnvFile = filepath.Clean(v)
	}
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

// Agent reads the state, and changes the containers and the checkout only
// in a sync (sync.go).
type Agent struct {
	dir     string
	compose compose.Client
	docker  docker.Client
	repo    git.Repo
	source  *git.Source // nil when no repository is followed
	history *history.Store
	now     func() time.Time
	// up runs `docker compose ... up -d` and its arguments on a stack, as a
	// person would (R1); a test can stand in.
	up func(ctx context.Context, stack string, args ...string) error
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
	if c.EnvFile != "" {
		if _, err := os.Stat(c.EnvFile); err != nil {
			return nil, fmt.Errorf("MIZUSAKI_AGENT_ENV_FILE: %w", err)
		}
	}
	agent := &Agent{
		dir:     c.Dir,
		compose: compose.Client{Dir: c.Dir, Env: env, EnvFile: c.EnvFile, Run: run.Command},
		docker:  docker.Client{Env: env, Run: run.Command},
		repo:    git.Repo{Dir: c.CloneDir, Run: run.Command},
		history: &history.Store{Dir: c.Data},
		now:     time.Now,
	}
	agent.up = agent.composeUp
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
	var commit string
	if r.Source != nil {
		commit = r.Source.Commit
	}
	settings, err := a.settings(ctx, commit)
	if err != nil {
		// Until it is fixed no stack can be synced: any could be manual.
		r.Settings = err.Error()
	}
	if w, on := settings.Window(r.Time); on {
		r.Window = w.String()
	}
	if err := a.checkEnv(ctx, commit, r.Checkout.Prefix, ""); err != nil {
		r.Env = err.Error()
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
	for i := range r.Stacks {
		st := &r.Stacks[i]
		st.Manual = settings.IsManual(r.Checkout.Prefix, st.Name)
		st.Auto = settings.IsAuto(r.Checkout.Prefix, st.Name)
		st.Prune = settings.IsPrune(r.Checkout.Prefix, st.Name)
		if !history.IsName(st.Name) {
			// Its state shows; a sync of it is refused with the reason.
			continue
		}
		if st.Last, err = a.history.Last(st.Name); err != nil && st.Err == "" {
			st.Err = "history: " + err.Error()
		}
		if st.Paused, err = a.history.Paused(st.Name); err != nil && st.Err == "" {
			st.Err = "history: " + err.Error()
		}
	}
	return r, ctx.Err()
}

// one works out the state of one stack in the checkout as it is, for a sync.
func (a *Agent) one(ctx context.Context, name string) (status.Stack, compose.Project, error) {
	version, err := a.compose.Version(ctx)
	if err != nil {
		return status.Stack{}, compose.Project{}, err
	}
	p, err := a.compose.Project(ctx, name)
	if err != nil {
		return status.Stack{}, compose.Project{}, err
	}
	containers, err := a.docker.Containers(ctx)
	if err != nil {
		return status.Stack{}, compose.Project{}, err
	}
	st, err := a.stack(ctx, name, version, p, containers)
	return st, p, err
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
	var deployed *history.Deployed
	var err error
	if history.IsName(name) {
		if deployed, err = a.history.Deployed(name); err != nil {
			return status.Stack{}, fmt.Errorf("history: %w", err)
		}
	}
	in := status.Input{Stack: name, Project: p, Dir: filepath.Join(a.dir, name), Version: version, Now: a.now(),
		Changed: func(s compose.Service, ct docker.Container) ([]string, error) {
			return a.changed(ctx, name, s, ct, deployed)
		}}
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

// changed lists the files Git tracks among those mounted into s that changed
// since ct was made, by their path in the stack. When the last sync made ct,
// the files are compared with what it recorded of them (R31), which also
// finds one a pull deleted. Otherwise the time a file was written, which a
// pull sets only on the files it changes, stands in for that.
func (a *Agent) changed(ctx context.Context, stack string, s compose.Service, ct docker.Container, deployed *history.Deployed) ([]string, error) {
	files, err := a.mounted(ctx, stack, s)
	if err != nil {
		return nil, err
	}
	var changed []string
	add := func(f string) { changed = append(changed, strings.TrimPrefix(f, stack+"/")) }
	if rec, ok := deployed.Service(s.Name); ok && rec.Has(ct.ID) {
		for _, f := range slices.Sorted(maps.Keys(files)) {
			if was, ok := rec.Files[f]; !ok || was != files[f].sum {
				add(f)
			}
		}
		for _, f := range slices.Sorted(maps.Keys(rec.Files)) {
			if _, ok := files[f]; !ok {
				add(f)
			}
		}
		return changed, nil
	}
	for _, f := range slices.Sorted(maps.Keys(files)) {
		if m := files[f]; m.sum == missing || m.written.After(ct.StartedAt) {
			add(f)
		}
	}
	return changed, nil
}

// missing stands for a file Git tracks that is not there: deleted by hand
// and still in the index.
const missing = "missing"

type mountedFile struct {
	sum     string
	written time.Time
}

// mounted lists the files Git tracks among those mounted into s, by their
// path in the host's directory, with a SHA-256 of what each holds now. A
// symlink counts as the path it holds, and what it leads to counts as well
// when Git tracks it.
func (a *Agent) mounted(ctx context.Context, stack string, s compose.Service) (map[string]mountedFile, error) {
	files := map[string]mountedFile{}
	seen := map[string]bool{
		// The host's .env, the link to it and the env file: their values are
		// in the hash.
		".env": true, stack + "/.env": true,
	}
	if rel, err := filepath.Rel(a.dir, a.compose.EnvFile); a.compose.EnvFile != "" && err == nil {
		seen[filepath.ToSlash(rel)] = true
	}
	sources := slices.Clone(s.Binds)
	for i := 0; i < len(sources); i++ {
		rel, ok := a.inClone(sources[i])
		if !ok {
			continue
		}
		// A source can go through a directory symlink Git tracks, under which
		// Git lists nothing; the files it leads to count.
		if real, err := filepath.EvalSymlinks(sources[i]); err == nil {
			if realRel, ok := a.inClone(real); ok && realRel != rel {
				sources = append(sources, real)
			}
		}
		tracked, err := a.repo.Tracked(ctx, rel)
		if err != nil {
			return nil, err
		}
		for _, f := range tracked {
			if seen[f] {
				continue
			}
			seen[f] = true
			path := filepath.Join(a.repo.Dir, f)
			info, err := os.Lstat(path)
			if errors.Is(err, fs.ErrNotExist) {
				files[f] = mountedFile{sum: missing}
				continue
			}
			if err != nil {
				return nil, err
			}
			var data []byte
			if info.Mode()&fs.ModeSymlink != 0 {
				link, err := os.Readlink(path)
				if err != nil {
					return nil, err
				}
				data = []byte("symlink:" + link)
				if target, err := filepath.EvalSymlinks(path); err == nil {
					sources = append(sources, target)
				}
			} else if info.Mode().IsRegular() {
				if data, err = os.ReadFile(path); err != nil {
					return nil, err
				}
			}
			sum := sha256.Sum256(data)
			files[f] = mountedFile{sum: hex.EncodeToString(sum[:]), written: info.ModTime()}
		}
	}
	return files, nil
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
