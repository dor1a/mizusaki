package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/run"
	"github.com/dor1a/mizusaki/internal/status"
)

// errNoStack is a sync of a stack the host does not have.
var errNoStack = errors.New("no such stack on this host")

// errLocked is a sync while the host's lock file is taken: by a sync that an
// agent which has since stopped started, or by another agent.
var errLocked = errors.New("a sync started by another agent, or by this one before it restarted, is still running on this host; try again when it ends")

// lockKey carries the host's lock file to the commands a sync runs.
type lockKey struct{}

// lock takes the host's sync lock in the data directory (R9). The commands a
// sync runs are passed the file and keep it open, so the lock stays taken
// while one of them still runs after the agent that started it is gone. The
// caller closes the file when the sync ends.
func (a *Agent) lock() (*os.File, error) {
	if err := os.MkdirAll(a.history.Dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(a.history.Dir, "sync.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	return f, nil
}

// withLock passes f, the host's lock file, to the commands a sync runs.
func withLock(ctx context.Context, f *os.File) context.Context {
	return context.WithValue(ctx, lockKey{}, f)
}

// check says why a stack cannot be synced now (R29), going by the report r
// read just before. It changes nothing.
func (a *Agent) check(ctx context.Context, r protocol.Report, stack string) error {
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == stack })
	if i < 0 {
		return errNoStack
	}
	if !history.IsName(stack) {
		return fmt.Errorf("%s cannot be synced: %s", stack, history.NameRule)
	}
	if r.Settings != "" {
		return fmt.Errorf("the settings in Git cannot be read, so no stack is synced until they are fixed: %s", r.Settings)
	}
	if r.Stacks[i].Manual {
		return fmt.Errorf("%s is synced by hand only (%s)", stack, SettingsFile)
	}
	if n := r.Checkout.Changed; n == 1 {
		return errors.New("the checkout has 1 tracked file changed and not committed; commit it or undo it first")
	} else if n > 1 {
		return fmt.Errorf("the checkout has %d tracked files changed and not committed; commit them or undo them first", n)
	}
	if src := r.Source; src != nil {
		switch {
		case src.Fetched.At.IsZero():
			return errors.New("the agent has not fetched from Git yet")
		case r.Checkout.Branch == "":
			return fmt.Errorf("the checkout is not on a branch; check out %s first", src.Branch)
		case r.Checkout.Branch != src.Branch:
			return fmt.Errorf("the checkout is on %s, not on %s, the branch the agent follows", r.Checkout.Branch, src.Branch)
		case src.Base != r.Checkout.Commit:
			return fmt.Errorf("the checkout has commits that %s in Git does not have; push or drop them first", src.Branch)
		}
	}
	var commit string
	if r.Source != nil {
		commit = r.Source.Commit
	}
	if err := a.checkEnv(ctx, commit, r.Checkout.Prefix, stack); err != nil {
		return err
	}
	return a.owned(ctx)
}

// owned checks that the agent runs as the user who owns the checkout (R33),
// so what a sync writes into it keeps that owner. The Git directory, the top
// of the work tree and the host's directory are all looked at, since one can
// belong to someone else than the others (a linked worktree has its Git
// directory in another).
func (a *Agent) owned(ctx context.Context) error {
	gitDir, err := a.repo.GitDir(ctx)
	if err != nil {
		return err
	}
	top, err := a.repo.Top(ctx)
	if err != nil {
		return err
	}
	for _, dir := range []string{gitDir, top, a.dir} {
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if ok && int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%s belongs to user %d and the agent runs as user %d; run the agent as the checkout's owner", dir, st.Uid, os.Getuid())
		}
	}
	return nil
}

// unchanged checks, just before a sync writes the checkout, that it is still
// on branch at commit, with no tracked file changed and the same owner.
func (a *Agent) unchanged(ctx context.Context, branch, commit string) error {
	now, err := a.repo.Checkout(ctx)
	if err != nil {
		return err
	}
	switch {
	case now.Branch != branch:
		return fmt.Errorf("the checkout left %s while the sync started", branch)
	case now.Commit != commit:
		return errors.New("the checkout moved to another commit while the sync started")
	case now.Changed > 0:
		return errors.New("tracked files in the checkout changed while the sync started")
	}
	return a.owned(ctx)
}

// deploy runs a sync that check let through and fills in how it went. What
// failed commands wrote to stderr stays out of the history (R30).
func (a *Agent) deploy(ctx context.Context, run *history.Run, fetch func(context.Context) error) {
	err := a.sync(ctx, run, fetch)
	run.Finished = a.now().UTC()
	if err != nil {
		run.Result, run.Err = history.Failed, quiet(err)
	}
	if ctx.Err() != nil && err != nil {
		run.Err = "the sync did not finish in time: " + run.Err
	}
}

// quiet is the message of err without what commands wrote to stderr.
func quiet(err error) string { return run.Quiet(err) }

func (a *Agent) sync(ctx context.Context, run *history.Run, fetch func(context.Context) error) error {
	c, err := a.repo.Checkout(ctx)
	if err != nil {
		return err
	}
	run.From, run.To = c.Commit, c.Commit
	var prune bool
	if a.source == nil {
		run.Target = c.Commit
		settings, err := a.settings(ctx, "")
		if err != nil {
			return fmt.Errorf("the settings cannot be read, so no stack is synced until they are fixed: %w", err)
		}
		prune = settings.IsPrune(c.Prefix, run.Stack)
	} else {
		if err := fetch(ctx); err != nil {
			return fmt.Errorf("fetching from Git: %w", err)
		}
		tip, err := a.source.Tip(ctx)
		if err != nil {
			return err
		}
		run.Target = tip
		// check went by the settings fetched before; the commits just fetched
		// can make the stack manual only (R32) or break them.
		settings, err := a.settings(ctx, tip)
		if err != nil {
			return fmt.Errorf("the settings in Git cannot be read, so no stack is synced until they are fixed: %w", err)
		}
		if settings.IsManual(c.Prefix, run.Stack) {
			return fmt.Errorf("%s is synced by hand only (%s)", run.Stack, SettingsFile)
		}
		if run.Auto && !settings.IsAuto(c.Prefix, run.Stack) {
			return fmt.Errorf("%s is no longer synced on its own (%s)", run.Stack, SettingsFile)
		}
		prune = settings.IsPrune(c.Prefix, run.Stack)
		// The commit the sync is for is noted before anything is written, so a
		// sync cut short counts against it (R37).
		if err := a.history.Put(*run); err != nil {
			return err
		}
		if tip != c.Commit {
			if !a.source.Contains(ctx, tip, c.Commit) {
				return fmt.Errorf("the checkout has commits that %s in Git does not have", a.source.Branch)
			}
			if err := a.repo.Bring(ctx, a.source.CopyDir(), a.source.Branch, tip); err != nil {
				return fmt.Errorf("bringing the checkout up to Git: %w", err)
			}
		}
		// A person can work in the checkout while the agent fetches, so what
		// check found has to hold just before the checkout is written.
		if err := a.unchanged(ctx, a.source.Branch, c.Commit); err != nil {
			return err
		}
		if tip != c.Commit {
			if err := a.repo.FastForward(ctx, a.source.Branch, tip, a.source.URL); err != nil {
				return fmt.Errorf("bringing the checkout up to Git: %w; `git pull` in %s on the host says why", err, a.dir)
			}
			run.To = tip
		}
	}
	stacks, err := a.compose.Stacks()
	if err != nil {
		return err
	}
	if !slices.Contains(stacks, run.Stack) {
		return fmt.Errorf("Git has no %s/%s any more", strings.TrimSuffix(c.Prefix, "/"), run.Stack)
	}
	// The commits brought in can list more keys in the example (R41).
	if err := a.checkEnv(ctx, "", c.Prefix, run.Stack); err != nil {
		return err
	}
	st, p, err := a.one(ctx, run.Stack)
	if err != nil {
		return err
	}
	before, err := a.containerIDs(ctx, p.Name)
	if err != nil {
		return err
	}
	// With prune on (R39), containers of services gone from Git are reason
	// enough to bring the stack up.
	if st.Sync == status.Synced && !(prune && len(st.Orphans) > 0) {
		run.Result = history.Unchanged
		return a.record(ctx, run, p, before)
	}
	project := p.Name
	var upArgs []string
	if prune {
		upArgs = []string{"--remove-orphans"}
	}
	err = a.up(ctx, run.Stack, upArgs...)
	if err == nil {
		// Compose does not see what changed in a mounted file, so the services
		// that are OutOfSync for that alone are made again.
		if st, p, err = a.one(ctx, run.Stack); err == nil {
			var mounts []string
			for _, s := range st.Services {
				if s.Mounts {
					mounts = append(mounts, s.Name)
				}
			}
			if len(mounts) > 0 {
				err = a.up(ctx, run.Stack, slices.Concat([]string{"--force-recreate", "--no-deps"}, mounts)...)
			}
		}
	}
	// A sync that fails part of the way has made some containers again too,
	// and the history says which.
	after, idErr := a.containerIDs(ctx, project)
	if idErr == nil {
		for _, name := range slices.Sorted(maps.Keys(after)) {
			if !slices.Equal(before[name], after[name]) {
				run.Recreated = append(run.Recreated, name)
			}
		}
	}
	if err != nil {
		return err
	}
	if idErr != nil {
		return idErr
	}
	run.Result = history.Succeeded
	if err := a.record(ctx, run, p, after); err != nil {
		return err
	}
	// What is running now has to be what Git has, or syncing again on its own
	// would only do the same (R37).
	final, _, err := a.one(ctx, run.Stack)
	if err != nil {
		return err
	}
	run.Unsettled = final.Sync != status.Synced || (prune && len(final.Orphans) > 0)
	return nil
}

// containerIDs are the IDs of a project's containers by their service, each
// list in order.
func (a *Agent) containerIDs(ctx context.Context, project string) (map[string][]string, error) {
	all, err := a.docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	ids := map[string][]string{}
	for _, ct := range all {
		if ct.Project == project {
			ids[ct.Service] = append(ids[ct.Service], ct.ID)
		}
	}
	for _, list := range ids {
		slices.Sort(list)
	}
	return ids, nil
}

// record notes what the sync left running (R31): the containers of each
// service and what the files mounted into it hold.
func (a *Agent) record(ctx context.Context, run *history.Run, p compose.Project, ids map[string][]string) error {
	d := history.Deployed{Commit: run.To, At: a.now().UTC(), Services: map[string]history.Service{}}
	for _, s := range p.Services {
		files, err := a.mounted(ctx, run.Stack, s)
		if err != nil {
			return err
		}
		rec := history.Service{Containers: ids[s.Name], Files: map[string]string{}}
		for f, m := range files {
			if m.sum != missing {
				rec.Files[f] = m.sum
			}
		}
		d.Services[s.Name] = rec
	}
	return a.history.SetDeployed(run.Stack, d)
}

// composeUp runs `docker compose -f ./<stack>/docker-compose.yml up -d` and
// args from the host's directory, with the environment and the env file the
// state is read with, so it does what a person's run does (R1). What it
// prints is not kept: it can hold values from .env files (R30).
func (a *Agent) composeUp(ctx context.Context, stack string, args ...string) error {
	var files []*os.File
	if f, ok := ctx.Value(lockKey{}).(*os.File); ok {
		files = []*os.File{f}
	}
	argv := a.compose.Args(stack, slices.Concat([]string{"up", "-d"}, args)...)
	_, _, err := run.CommandFiles(ctx, a.dir, a.compose.Env, files, "docker", argv...)
	if err == nil {
		return nil
	}
	what := "`docker " + strings.Join(argv, " ") + "`"
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%s did not finish", what)
	case errors.As(err, &exit):
		return fmt.Errorf("%s exited with code %d; run it in %s on the host to see why", what, exit.ExitCode(), a.dir)
	}
	return fmt.Errorf("%s could not run", what)
}
