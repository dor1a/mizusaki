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
	"sync"
	"time"

	"github.com/dor1a/mizusaki/internal/buildinfo"
	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/notify"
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
	// Webhook is the Discord webhook the agent tells of syncs and drift, ""
	// for none (M5). It holds a token: it is never logged or shown. Avatar
	// is the image the messages show.
	Webhook, Avatar string
	// WebURL is where the web UI shows this host's applications, such as
	// https://cd.example.com/apps/web1; a message links to the application
	// below it.
	WebURL string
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
	if err := c.loadNotify(lookup); err != nil {
		return Config{}, err
	}
	return c, c.loadRepo(lookup)
}

func (c *Config) loadNotify(lookup func(string) (string, bool)) error {
	c.Webhook, _ = lookup("MIZUSAKI_AGENT_DISCORD_WEBHOOK_URL")
	if c.Webhook != "" {
		if err := notify.CheckWebhook(c.Webhook); err != nil {
			return fmt.Errorf("MIZUSAKI_AGENT_DISCORD_WEBHOOK_URL is %w", err)
		}
	}
	web := func(name string) (string, error) {
		v, _ := lookup(name)
		if v == "" {
			return "", nil
		}
		u, err := url.Parse(v)
		if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.User != nil {
			return "", fmt.Errorf("%s is not the address of a web page, such as https://example.com/x", name)
		}
		return strings.TrimSuffix(v, "/"), nil
	}
	var err error
	if c.Avatar, err = web("MIZUSAKI_AGENT_DISCORD_AVATAR_URL"); err != nil {
		return err
	}
	c.WebURL, err = web("MIZUSAKI_AGENT_WEB_URL")
	return err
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
	// literals are kept answers of literal.
	literalMu sync.Mutex
	literals  map[string]literalSet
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
		dir:      c.Dir,
		compose:  compose.Client{Dir: c.Dir, Env: env, EnvFile: c.EnvFile, Run: run.Command},
		docker:   docker.Client{Env: env, Run: run.Command},
		repo:     git.Repo{Dir: c.CloneDir, Run: run.Command},
		history:  &history.Store{Dir: c.Data},
		now:      time.Now,
		literals: map[string]literalSet{},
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
	// Most of the time goes to Compose and Git, which run once or more for each
	// stack, so a few stacks are read side by side.
	type answer struct {
		stack           status.Stack
		pending, change error
	}
	answers := make([]answer, len(names))
	slots := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return
			}
			if ctx.Err() == nil {
				s := &answers[i]
				s.stack, s.pending, s.change = a.read(ctx, r, name, containers)
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return protocol.Report{}, ctx.Err()
	}
	for _, s := range answers {
		r.Stacks = append(r.Stacks, s.stack)
		if s.pending != nil {
			r.Source.Err = s.pending.Error()
		} else if s.change != nil && r.Source.Err == "" {
			r.Source.Err = s.change.Error()
		}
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
	r.Commits = a.commits(ctx, r)
	return r, ctx.Err()
}

// atOnce is how many stacks are read side by side.
const atOnce = 4

// read works out the state of one stack for the report r, which it only reads:
// others are at it too. The errors are what kept it from telling which commits
// wait in Git, and what those change.
func (a *Agent) read(ctx context.Context, r protocol.Report, name string, containers []docker.Container) (st status.Stack, pending, change error) {
	p, unreadable := a.compose.Project(ctx, name)
	err := unreadable
	if err == nil {
		st, err = a.stack(ctx, name, r.Compose, p, containers)
	}
	if err != nil {
		st = status.Stack{Name: name, Sync: status.Unknown, Err: err.Error()}
	}
	if r.Source == nil || r.Source.Behind <= 0 {
		return st, nil, nil
	}
	named, counted := unread(r.Checkout.Prefix, name)
	if unreadable == nil {
		named, counted = a.paths(ctx, r.Checkout.Prefix, r.Checkout.Commit, name, p)
	}
	waiting, pending := a.source.Pending(ctx, r.Source.Base, r.Source.Commit, named, counted)
	st.Behind(waiting)
	if unreadable == nil && st.Pending != nil {
		change = a.gitChanges(ctx, r, &st, &p)
	}
	return st, pending, change
}

// commits describes the commits a report names. The copy of Git has the
// branch's, and the checkout the host's own.
func (a *Agent) commits(ctx context.Context, r protocol.Report) map[string]git.Commit {
	ids := []string{r.Checkout.Commit}
	if r.Source != nil {
		ids = append(ids, r.Source.Commit)
	}
	for _, st := range r.Stacks {
		if st.Last != nil {
			ids = append(ids, st.Last.To)
		}
	}
	found := map[string]git.Commit{}
	if a.source != nil {
		found = a.source.Commits(ctx, ids)
	}
	var rest []string
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			rest = append(rest, id)
		}
	}
	maps.Copy(found, a.repo.Commits(ctx, rest))
	if len(found) == 0 {
		return nil
	}
	return found
}

// gitChanges notes on each service of st why Git would change it. Its
// error is the report's, as one of Pending is: the status still holds.
func (a *Agent) gitChanges(ctx context.Context, r protocol.Report, st *status.Stack, p *compose.Project) error {
	ch, err := a.changes(ctx, r, *st, p)
	if err != nil {
		return err
	}
	for i := range st.Services {
		st.Services[i].Git = ch.why[st.Services[i].Name]
		// The sync that brings the label in leaves the service alone (R58).
		st.Services[i].Protected = st.Services[i].Protected || ch.protected[st.Services[i].Name]
	}
	return nil
}

// one works out the state of one stack in the checkout as it is, for a sync.
func (a *Agent) one(ctx context.Context, name string) (status.Stack, compose.Project, error) {
	st, p, _, err := a.oneWith(ctx, name)
	return st, p, err
}

// oneWith is one with the containers it went by.
func (a *Agent) oneWith(ctx context.Context, name string) (status.Stack, compose.Project, []docker.Container, error) {
	version, err := a.compose.Version(ctx)
	if err != nil {
		return status.Stack{}, compose.Project{}, nil, err
	}
	p, err := a.compose.Project(ctx, name)
	if err != nil {
		return status.Stack{}, compose.Project{}, nil, err
	}
	containers, err := a.docker.Containers(ctx)
	if err != nil {
		return status.Stack{}, compose.Project{}, nil, err
	}
	st, err := a.stack(ctx, name, version, p, containers)
	return st, p, containers, err
}

// maxOwn is how many commits of its own a host can have and still be compared
// with Git.
const maxOwn = 50

// repoName is the last part of the path of a repository's URL, without .git,
// and "" when it cannot be told from the rest: a URL can hold a password.
func repoName(repo string) string {
	if strings.Contains(repo, "://") {
		u, err := url.Parse(repo)
		if err != nil {
			return ""
		}
		repo = u.Path
	} else if _, path, ok := strings.Cut(repo, "]:"); ok {
		repo = path
	} else if host, path, ok := strings.Cut(repo, ":"); ok && !strings.Contains(host, "/") {
		repo = path
	}
	repo = strings.TrimRight(repo, "/")
	return strings.TrimSuffix(repo[strings.LastIndex(repo, "/")+1:], ".git")
}

// follow says how the checkout stands to the branch in Git, as last fetched.
// Behind is 0 whenever the two cannot be compared.
func (a *Agent) follow(ctx context.Context, c git.Checkout) *protocol.Source {
	if a.source == nil {
		return nil
	}
	s := &protocol.Source{Repo: repoName(a.source.URL), Branch: a.source.Branch}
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
// symlink counts with what it leads to. What a mount from elsewhere has is
// named when its files give the source as it is. When a variable picks it,
// what changed there is only counted, and so is what changed in a directory
// of the stack's own that a variable picks (R27).
func (a *Agent) paths(ctx context.Context, prefix, commit, stack string, p compose.Project) (named, counted []string) {
	named = []string{prefix + stack}
	var literal map[string]bool
	read := false
	add := func(rel, source string) {
		path := strings.TrimSuffix(prefix+rel, "/.")
		if rel == stack || slices.Contains(named, path) || slices.Contains(counted, path) {
			return
		}
		if !read {
			// When the files cannot be read as written, every such mount
			// is counted.
			literal = a.literal(ctx, commit, stack)
			read = true
		}
		inStack := strings.HasPrefix(rel, stack+"/")
		switch {
		case literal[source] && inStack:
			// The stack's directory is named whole.
		case literal[source]:
			named = append(named, path)
		case inStack:
			// Pending leaves what is under it out of the names.
			counted = append(counted, path)
		default:
			counted = append(counted, path)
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
			add(rel, source)
			target, err := filepath.EvalSymlinks(filepath.Join(a.repo.Dir, rel))
			if err != nil {
				continue // it is not there yet
			}
			if rel, ok := a.inClone(target); ok {
				// Git has the link; what it leads to goes with the source.
				add(rel, source)
			}
		}
	}
	return named, counted
}

// unread are the paths of a stack whose files cannot be read, or that only
// Git has: nothing says what a variable picks in its directory, so all of it
// but its Compose file is only counted (R27).
func unread(prefix, stack string) (named, counted []string) {
	return []string{prefix + stack + "/" + compose.File}, []string{prefix + stack}
}

// where are the paths of a stack as the checkout has it now.
func (a *Agent) where(ctx context.Context, prefix, commit, stack string) (named, counted []string) {
	p, err := a.compose.Project(ctx, stack)
	if err != nil {
		return unread(prefix, stack)
	}
	return a.paths(ctx, prefix, commit, stack, p)
}

// literalSet is what the files of a stack say as written, and of what:
// which bind sources they give without a variable, and where the env_file
// entries of its services are, as Compose resolves them.
type literalSet struct {
	key string
	set map[string]bool
	env []string
}

// literal is what compose.Literal says of a stack. nil when it cannot be
// read.
func (a *Agent) literal(ctx context.Context, commit, stack string) map[string]bool {
	return a.asWritten(ctx, commit, stack).set
}

// asWritten reads the files of a stack as written. It is kept while the
// checkout's commit and the stack's Compose file stay the same, since each
// time runs Compose. It is empty when they cannot be read.
func (a *Agent) asWritten(ctx context.Context, commit, stack string) literalSet {
	data, err := os.ReadFile(filepath.Join(a.dir, stack, compose.File))
	if err != nil {
		return literalSet{}
	}
	sum := sha256.Sum256(data)
	key := commit + " " + hex.EncodeToString(sum[:])
	a.literalMu.Lock()
	kept, ok := a.literals[stack]
	a.literalMu.Unlock()
	if ok && kept.key == key {
		return kept
	}
	services, err := a.compose.Written(ctx, stack)
	if err != nil {
		return literalSet{}
	}
	got := literalSet{key: key, set: compose.LiteralOf(services)}
	for _, w := range services {
		for _, f := range w.EnvFiles {
			got.env = append(got.env, f.Path)
		}
	}
	a.literalMu.Lock()
	a.literals[stack] = got
	a.literalMu.Unlock()
	return got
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
		named, counted := unread(r.Checkout.Prefix, name)
		pending, err := a.source.Pending(ctx, r.Source.Base, r.Source.Commit, named, counted)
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
// since ct was made, by their path in the host's directory. When the last sync made ct,
// the files are compared with what it recorded of them (R31), which also
// finds one a pull deleted. Otherwise the time a file was written, which a
// pull sets only on the files it changes, stands in for that, and a file
// the record has that is gone counts as well: a container made by hand
// since can have read it.
func (a *Agent) changed(ctx context.Context, stack string, s compose.Service, ct docker.Container, deployed *history.Deployed) ([]string, error) {
	files, err := a.mounted(ctx, stack, s)
	if err != nil {
		return nil, err
	}
	var changed []string
	add := func(f string) { changed = append(changed, f) }
	rec, ok := deployed.Service(s.Name)
	if ok && rec.Has(ct.ID) {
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
	if ok {
		for _, f := range slices.Sorted(maps.Keys(rec.Files)) {
			if _, there := files[f]; !there {
				add(f)
			}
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
			return nil, errors.New(run.Quiet(err))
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
				return nil, unreadable(err)
			}
			var data []byte
			if info.Mode()&fs.ModeSymlink != 0 {
				link, err := os.Readlink(path)
				if err != nil {
					return nil, unreadable(err)
				}
				data = []byte("symlink:" + link)
				if target, err := filepath.EvalSymlinks(path); err == nil {
					sources = append(sources, target)
				}
			} else if info.Mode().IsRegular() {
				if data, err = os.ReadFile(path); err != nil {
					return nil, unreadable(err)
				}
			}
			sum := sha256.Sum256(data)
			files[f] = mountedFile{sum: hex.EncodeToString(sum[:]), written: info.ModTime()}
		}
	}
	return files, nil
}

// unreadable is why a mounted file cannot be read, without its path: a
// variable can pick where it is (R27).
func unreadable(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return fmt.Errorf("a file it mounts cannot be read: %w", err)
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
