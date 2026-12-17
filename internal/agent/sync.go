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
	"time"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/git"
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

// errAllProtected is a sync of a stack with nothing for it to bring up, as
// every service is protected (R58).
func errAllProtected(stack string) error {
	return fmt.Errorf("every service of %s is protected (%s): bring it up on the host", stack, status.ProtectedLabel)
}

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
		return fmt.Errorf("%s is manual (%s): bring it up on the host", stack, SettingsFile)
	}
	if r.Stacks[i].OnHost() {
		return errAllProtected(stack)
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
		if src.Behind > 0 {
			if err := a.untracked(ctx, src.Base, src.Commit); err != nil {
				return err
			}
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

// untracked says when the checkout has what Git does not track where the
// commits from one commit to tip add files: bringing it up to Git would stop
// there. It names the paths in Git only.
func (a *Agent) untracked(ctx context.Context, from, tip string) error {
	added, err := a.source.Added(ctx, from, tip)
	if err != nil {
		return err
	}
	in, err := a.repo.Untracked(ctx, added)
	if err != nil {
		return err
	}
	switch len(in) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("the checkout has something Git does not track at %s, where the commits in Git add a file; move it away first", in[0])
	default:
		return fmt.Errorf("the checkout has something Git does not track at %d paths where the commits in Git add files, %s among them; move it away first", len(in), in[0])
	}
}

// locked says when the host's sync lock is taken, by a sync or by a command
// one left running. It looks without taking the lock.
func (a *Agent) locked() error {
	f, err := os.Open(filepath.Join(a.history.Dir, "sync.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errLocked
		}
		return err
	}
	return nil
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

// asBrought checks, just before a sync goes by the files of the checkout,
// that they are those of commit: a person can work in it meanwhile, and what
// would come up, and be recorded, is not what Git has then.
func (a *Agent) asBrought(ctx context.Context, commit string) error {
	now, err := a.repo.Checkout(ctx)
	switch {
	case err != nil:
		return err
	case now.Commit != commit:
		return fmt.Errorf("the checkout moved to %s during the sync, which is for %s", short12(now.Commit), short12(commit))
	case now.Changed == 1:
		return errors.New("1 tracked file in the checkout changed during the sync; commit it or undo it first")
	case now.Changed > 1:
		return fmt.Errorf("%d tracked files in the checkout changed during the sync; commit them or undo them first", now.Changed)
	}
	return nil
}

// deploy runs a sync that check let through, as req asks (R45), and fills in
// how it went. publish, when set, is handed a copy of the sync each time a
// step begins or ends (R46). What failed commands wrote to stderr stays out
// of the history (R30).
func (a *Agent) deploy(ctx context.Context, run *history.Run, req protocol.SyncRequest, fetch func(context.Context) error, publish func(history.Run)) {
	p := &progress{run: run, now: a.now, publish: publish}
	result, err := a.sync(ctx, run, req, fetch, p)
	// The result is noted with the end, once every step ended: until then
	// the sync is Running.
	run.Finished, run.Result = a.now().UTC(), result
	if err != nil {
		run.Result, run.Err = history.Failed, quiet(err)
	}
	if ctx.Err() != nil && err != nil {
		run.Err = "the sync did not finish in time: " + run.Err
	}
	if err != nil {
		run.Stop(run.Finished, run.Err)
	}
}

// quiet is the message of err without what commands wrote to stderr.
func quiet(err error) string { return run.Quiet(err) }

// progress keeps the steps of a sync as it takes them (R46).
type progress struct {
	run     *history.Run
	now     func() time.Time
	publish func(history.Run)
}

func (p *progress) show() {
	if p.publish != nil {
		p.publish(p.run.Clone())
	}
}

// begin starts the step name.
func (p *progress) begin(name string) {
	p.run.Steps = append(p.run.Steps, history.Step{Name: name, State: history.StepRunning, Started: p.now().UTC()})
	p.show()
}

// end ends the step that runs, as Failed when err is set, and returns err.
func (p *progress) end(err error) error {
	if n := len(p.run.Steps); n > 0 && p.run.Steps[n-1].State == history.StepRunning {
		s := &p.run.Steps[n-1]
		s.Finished = p.now().UTC()
		s.State = history.StepDone
		if err != nil {
			s.State, s.Err = history.StepFailed, quiet(err)
		}
	}
	p.show()
	return err
}

// skip notes steps the sync had no need of.
func (p *progress) skip(names ...string) {
	for _, name := range names {
		p.run.Steps = append(p.run.Steps, history.Step{Name: name, State: history.StepSkipped})
	}
	p.show()
}

// noteCommit notes on run the author, time and subject of its Target, from the
// copy of Git or else the checkout (R52). It leaves what it noted before for
// the same commit, and notes nothing for a commit neither has.
func (a *Agent) noteCommit(ctx context.Context, run *history.Run) {
	if run.Target == "" || run.Commit != nil && run.Commit.ID == run.Target {
		return
	}
	run.Commit = nil
	var found map[string]git.Commit
	if a.source != nil {
		found = a.source.Commits(ctx, []string{run.Target})
	}
	c, ok := found[run.Target]
	if !ok {
		c, ok = a.repo.Commits(ctx, []string{run.Target})[run.Target]
	}
	if ok {
		run.Commit = &history.Commit{ID: run.Target, Author: c.Author, Time: c.Time, Subject: c.Subject}
	}
}

func (a *Agent) sync(ctx context.Context, run *history.Run, req protocol.SyncRequest, fetch func(context.Context) error, p *progress) (history.Result, error) {
	c, err := a.repo.Checkout(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the checkout before the first step: %w", err)
	}
	run.From, run.To = c.Commit, c.Commit
	run.Options.Force, run.Options.Services = req.Force, slices.Clone(req.Services)
	// kept is what is noted of the services left alone, from before the
	// checkout is brought up to Git.
	var kept map[string]history.Service
	noted := false
	// Prune goes by the stack's setting (R39) unless the sync asks (R45).
	pruneBy := func(setting bool) bool {
		if req.Prune != nil {
			return *req.Prune
		}
		return setting
	}
	if a.source == nil {
		run.Target = c.Commit
		a.noteCommit(ctx, run)
		if err := asked(req, c.Commit); err != nil {
			return "", err
		}
		p.skip(history.StepFetch)
		p.begin(history.StepSettings)
		settings, err := a.settings(ctx, "")
		if err != nil {
			return "", p.end(fmt.Errorf("the settings cannot be read, so no stack is synced until they are fixed: %w", err))
		}
		run.Options.Prune = pruneBy(settings.IsPrune(c.Prefix, run.Stack))
		p.end(nil)
		p.skip(history.StepCheckout, history.StepFastForward)
	} else {
		p.begin(history.StepFetch)
		if err := fetch(ctx); err != nil {
			return "", p.end(fmt.Errorf("fetching from Git: %w", err))
		}
		tip, err := a.source.Tip(ctx)
		if err != nil {
			return "", p.end(err)
		}
		if err := asked(req, tip); err != nil {
			// It counts against the commit asked for: the one in Git now
			// was not tried, and syncs on its own as any new one does (R37).
			run.Target = req.Commit
			a.noteCommit(ctx, run)
			return "", p.end(err)
		}
		run.Target = tip
		a.noteCommit(ctx, run)
		p.end(nil)
		// check went by the settings fetched before; the commits just fetched
		// can make the stack manual only (R32) or break them.
		p.begin(history.StepSettings)
		settings, err := a.settings(ctx, tip)
		if err != nil {
			return "", p.end(fmt.Errorf("the settings in Git cannot be read, so no stack is synced until they are fixed: %w", err))
		}
		if settings.IsManual(c.Prefix, run.Stack) {
			return "", p.end(fmt.Errorf("%s is manual (%s): bring it up on the host", run.Stack, SettingsFile))
		}
		if run.Auto && !settings.IsAuto(c.Prefix, run.Stack) {
			return "", p.end(fmt.Errorf("%s is no longer synced on its own (%s)", run.Stack, SettingsFile))
		}
		run.Options.Prune = pruneBy(settings.IsPrune(c.Prefix, run.Stack))
		p.end(nil)
		// The commit the sync is for is noted before anything is written, so a
		// sync cut short counts against it (R37).
		if err := a.history.Put(*run); err != nil {
			return "", err
		}
		p.begin(history.StepCheckout)
		if tip != c.Commit {
			if !a.source.Contains(ctx, tip, c.Commit) {
				return "", p.end(fmt.Errorf("the checkout has commits that %s in Git does not have", a.source.Branch))
			}
			// Nothing is written when Git no longer has the stack, or a
			// service chosen.
			if err := a.gitRefuses(ctx, c.Prefix, run.Stack, c.Commit, tip, req.Services); err != nil {
				return "", p.end(err)
			}
			if kept, err = a.unrecorded(ctx, run.Stack, c.Prefix, tip, req.Services); err != nil {
				return "", p.end(err)
			}
			noted = true
			if err := a.repo.Bring(ctx, a.source.CopyDir(), a.source.Branch, tip); err != nil {
				return "", p.end(fmt.Errorf("bringing the checkout up to Git: %w", err))
			}
		}
		// A person can work in the checkout while the agent fetches, so what
		// check found has to hold just before the checkout is written.
		if err := a.unchanged(ctx, a.source.Branch, c.Commit); err != nil {
			return "", p.end(err)
		}
		p.end(nil)
		if tip != c.Commit {
			p.begin(history.StepFastForward)
			if err := a.repo.FastForward(ctx, a.source.Branch, tip, a.source.URL); err != nil {
				return "", p.end(fmt.Errorf("bringing the checkout up to Git: %w; `git pull` in %s on the host says why", err, a.dir))
			}
			run.To = tip
			p.end(nil)
		} else {
			p.skip(history.StepFastForward)
		}
	}
	prune := run.Options.Prune
	p.begin(history.StepEnv)
	stacks, err := a.compose.Stacks()
	if err != nil {
		return "", p.end(err)
	}
	if !slices.Contains(stacks, run.Stack) {
		return "", p.end(fmt.Errorf("Git has no %s any more", c.Prefix+run.Stack))
	}
	// The commits brought in can list more keys in the example (R41).
	if err := a.checkEnv(ctx, "", c.Prefix, run.Stack); err != nil {
		return "", p.end(err)
	}
	if !noted && len(req.Services) == 0 {
		// No commit was brought in, so what the protected ones mount is as it
		// was.
		if kept, err = a.unrecorded(ctx, run.Stack, "", "", nil); err != nil {
			return "", p.end(err)
		}
	}
	// What is protected and what prune would remove go by one look at the
	// containers, the last before the stack is brought up.
	st, proj, cts, err := a.oneWith(ctx, run.Stack)
	if err != nil {
		return "", p.end(err)
	}
	before := idsOf(cts, proj.Name)
	// A chosen service can be gone from the files the checkout just got,
	// when Git's file could not be cut into services before.
	for _, name := range req.Services {
		if !slices.ContainsFunc(proj.Services, func(s compose.Service) bool { return s.Name == name }) {
			return "", p.end(fmt.Errorf("Git has no service %s in %s any more", name, run.Stack))
		}
	}
	// The commits brought in can protect a service, so what the sync brings
	// up is settled here, on the files it goes by: all services but the
	// protected ones, or those chosen.
	only := slices.Clone(req.Services)
	var protected []string
	for _, s := range st.Services {
		switch {
		case !s.Protected:
		case slices.Contains(only, s.Name):
			return "", p.end(errProtected(s.Name))
		default:
			protected = append(protected, s.Name)
		}
	}
	if len(only) == 0 && len(protected) > 0 {
		for _, s := range proj.Services {
			if !slices.Contains(protected, s.Name) {
				only = append(only, s.Name)
			}
		}
		if len(only) == 0 {
			return "", p.end(errAllProtected(run.Stack))
		}
	}
	// Prune removes the orphans of the files the checkout has now, and no
	// more than it was shown.
	if prune {
		var removes, keeps []string
		for _, o := range st.Orphans {
			label := ctrLabel(o.Service, o.Container.Number, o.ID)
			removes = append(removes, label)
			if o.Protected {
				keeps = append(keeps, label)
			}
		}
		switch more := unshown(req, removes); {
		case len(keeps) > 0 && req.Prune != nil:
			return "", p.end(errGuarded(keeps))
		case len(keeps) > 0:
			// Compose removes every orphan or none, so what the setting asks
			// for waits for a person. The services are synced all the same.
			prune, run.Options.Prune = false, false
		case len(more) > 0:
			return "", p.end(errUnshown(more))
		}
	}
	// After the files were read, so they are the ones it found.
	if err := a.asBrought(ctx, run.To); err != nil {
		return "", p.end(err)
	}
	p.end(nil)
	chosen := func(name string) bool { return len(only) == 0 || slices.Contains(only, name) }
	// With prune on (R39), containers of services gone from Git are reason
	// enough to bring the stack up, and Force is reason enough alone.
	needed := req.Force || prune && len(st.Orphans) > 0
	for _, s := range st.Services {
		needed = needed || chosen(s.Name) && s.Sync != status.Synced
	}
	if !needed {
		run.Done = doneOf(proj.Services, before, before, chosen, protected)
		p.skip(history.StepUp, history.StepMounts)
		p.begin(history.StepRecord)
		if err := p.end(a.record(ctx, run, proj, before, only, kept)); err != nil {
			return "", err
		}
		return history.Unchanged, nil
	}
	project := proj.Name
	var upArgs []string
	if prune {
		upArgs = append(upArgs, "--remove-orphans")
	}
	if req.Force {
		upArgs = append(upArgs, "--force-recreate")
	}
	if len(only) > 0 {
		// Compose would bring up what they depend on as well, recreating
		// what changed (R45).
		upArgs = append(append(upArgs, "--no-deps"), only...)
	}
	p.begin(history.StepUp)
	err = p.end(a.up(ctx, run.Stack, upArgs...))
	if err == nil {
		// Compose does not see what changed in a mounted file, so the services
		// that are OutOfSync for that alone are made again. Force made them
		// all again already.
		if req.Force {
			p.skip(history.StepMounts)
		} else if now, again, oneErr := a.one(ctx, run.Stack); oneErr != nil {
			p.begin(history.StepMounts)
			err = p.end(oneErr)
		} else {
			st, proj = now, again
			var mounts []string
			for _, s := range st.Services {
				// One can have become protected while the stack came up.
				if s.Mounts && chosen(s.Name) && !s.Protected {
					mounts = append(mounts, s.Name)
				}
			}
			if len(mounts) > 0 {
				p.begin(history.StepMounts)
				if err = a.asBrought(ctx, run.To); err == nil {
					err = a.up(ctx, run.Stack, slices.Concat([]string{"--force-recreate", "--no-deps"}, mounts)...)
				}
				p.end(err)
			} else {
				p.skip(history.StepMounts)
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
		run.Done = doneOf(proj.Services, before, after, chosen, protected)
		p.show()
	}
	if err != nil {
		return "", err
	}
	if idErr != nil {
		return "", idErr
	}
	p.begin(history.StepRecord)
	if err := a.record(ctx, run, proj, after, only, kept); err != nil {
		return "", p.end(err)
	}
	// What is running now has to be what Git has, or syncing again on its own
	// would only do the same (R37). A sync of some services does not count:
	// it left the others as they were on purpose, and the automatic sync goes
	// on with them, judged as a sync of all. Neither does what differs in a
	// protected service, which waits for a person.
	final, _, err := a.one(ctx, run.Stack)
	if err != nil {
		return "", p.end(err)
	}
	if len(req.Services) == 0 {
		run.Unsettled = prune && final.Prunable() || final.Sync == status.Unknown || final.Drifted()
	}
	p.end(nil)
	return history.Succeeded, nil
}

// asked says why a sync asked for the commit req.Commit cannot be one of
// tip, which Git has now: what was looked at is not what would be synced.
func asked(req protocol.SyncRequest, tip string) error {
	if req.Commit == "" || req.Commit == tip {
		return nil
	}
	return fmt.Errorf("Git has %s now, not %s that the sync was asked for; nothing was changed, so look at it again", short12(tip), short12(req.Commit))
}

// unrecorded notes the files mounted into the services a sync leaves alone,
// before the checkout is brought up to the commit tip in Git, "" when it is
// not: those not in chosen, or the protected ones of a sync of all (R58).
// It notes each that has nothing noted of the containers that run. The
// record then tells when the commits brought in change what they mount,
// which the times of the files cannot when one is removed. A file that
// changed since its containers were made is noted as changed, so it stays
// OutOfSync for it. nil when nothing is left alone, as in a sync of all
// that finds the label neither on the host nor in Git.
func (a *Agent) unrecorded(ctx context.Context, stack, prefix, tip string, chosen []string) (map[string]history.Service, error) {
	proj, err := a.compose.Project(ctx, stack)
	if err != nil {
		// Nothing can be noted; the steps after say why the files cannot be
		// read.
		return nil, nil
	}
	// A commit brought in can protect a service.
	label := len(chosen) > 0 || slices.ContainsFunc(proj.Services, func(s compose.Service) bool { return s.Labels[status.ProtectedLabel] != "" })
	if !label && tip != "" {
		data, _, err := a.source.Show(ctx, tip, prefix+stack+"/"+compose.File)
		if err != nil {
			return nil, err
		}
		label = strings.Contains(string(data), status.ProtectedLabel)
	}
	all, err := a.docker.Containers(ctx)
	if err != nil {
		// Without them a label on a container would go unseen. Docker that
		// does not answer twice stops the steps after as well.
		if all, err = a.docker.Containers(ctx); err != nil {
			return nil, err
		}
	}
	running := map[string][]docker.Container{}
	for _, ct := range all {
		if ct.Project == proj.Name {
			running[ct.Service] = append(running[ct.Service], ct)
			label = label || status.Guarded(ct)
		}
	}
	if !label {
		return nil, nil
	}
	d, err := a.history.Deployed(stack)
	if err != nil {
		return nil, err
	}
	out := map[string]history.Service{}
	for _, svc := range proj.Services {
		if slices.Contains(chosen, svc.Name) {
			continue
		}
		cts := running[svc.Name]
		if rec, ok := d.Service(svc.Name); ok && !slices.ContainsFunc(cts, func(ct docker.Container) bool { return !rec.Has(ct.ID) }) {
			continue
		}
		files, err := a.mounted(ctx, stack, svc)
		if err != nil {
			return nil, err
		}
		rec := history.Service{Files: map[string]string{}}
		for f, m := range files {
			if m.sum != missing {
				rec.Files[f] = m.sum
			}
		}
		for _, ct := range cts {
			list, err := a.changed(ctx, stack, svc, ct, d)
			if err != nil {
				return nil, err
			}
			// One that is gone counts too, and no file holds this.
			for _, f := range list {
				rec.Files[f] = changedFile
			}
		}
		out[svc.Name] = rec
	}
	return out, nil
}

// changedFile is what is noted of a file that changed after the containers
// of a service were made, when nothing was noted of it before: no file
// holds it, so the service stays OutOfSync for it.
const changedFile = "changed"

// doneOf is what a sync did to each service: those of the files in the
// order of their names, then those gone from them whose containers went.
func doneOf(services []compose.Service, before, after map[string][]string, chosen func(string) bool, protected []string) []history.Done {
	var out []history.Done
	names := map[string]bool{}
	for _, s := range slices.SortedFunc(slices.Values(services), func(x, y compose.Service) int { return strings.Compare(x.Name, y.Name) }) {
		names[s.Name] = true
		action := history.Left
		switch {
		case slices.Contains(protected, s.Name):
			action = history.Protected
		case !chosen(s.Name):
			action = history.NotChosen
		case !slices.Equal(before[s.Name], after[s.Name]):
			action = history.Recreated
		}
		out = append(out, history.Done{Service: s.Name, Action: action})
	}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if !names[name] && len(after[name]) == 0 {
			out = append(out, history.Done{Service: name, Action: history.Removed})
		}
	}
	return out
}

// containerIDs are the IDs of a project's containers by their service, each
// list in order.
func (a *Agent) containerIDs(ctx context.Context, project string) (map[string][]string, error) {
	all, err := a.docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	return idsOf(all, project), nil
}

// idsOf is containerIDs from a list of containers.
func idsOf(all []docker.Container, project string) map[string][]string {
	ids := map[string][]string{}
	for _, ct := range all {
		if ct.Project == project {
			ids[ct.Service] = append(ids[ct.Service], ct.ID)
		}
	}
	for _, list := range ids {
		slices.Sort(list)
	}
	return ids
}

// record notes what the sync left running (R31): the containers of each
// service and what the files mounted into it hold. A sync of only some
// services keeps what was noted of the others, since they still run on it,
// and of one whose containers had nothing noted what kept has from before.
func (a *Agent) record(ctx context.Context, run *history.Run, p compose.Project, ids map[string][]string, only []string, kept map[string]history.Service) error {
	d := history.Deployed{Commit: run.To, At: a.now().UTC(), Services: map[string]history.Service{}}
	var before *history.Deployed
	if len(only) > 0 {
		var err error
		if before, err = a.history.Deployed(run.Stack); err != nil {
			return err
		}
	}
	for _, s := range p.Services {
		if len(only) > 0 && !slices.Contains(only, s.Name) {
			if rec, ok := kept[s.Name]; ok {
				rec.Containers = ids[s.Name]
				d.Services[s.Name] = rec
			} else if rec, ok := before.Service(s.Name); ok {
				d.Services[s.Name] = rec
			}
			continue
		}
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
