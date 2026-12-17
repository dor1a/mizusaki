package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// plan works out what a sync of stack would do, as req asks, without
// changing anything (R47). It fetches first, as a sync does, and goes by the
// files: Compose is not run, so the services it names are what the files
// say.
func (s *API) plan(ctx context.Context, stack string, req protocol.SyncRequest) (protocol.Plan, error) {
	a := s.agent
	var fetchErr error
	if a.source != nil {
		fetchErr = s.fetchNow(ctx)
	}
	r, err := s.reportNow()
	if err != nil {
		return protocol.Plan{}, err
	}
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == stack })
	if i < 0 {
		return protocol.Plan{}, errNoStack
	}
	st := r.Stacks[i]
	pl := protocol.Plan{From: r.Checkout.Commit, To: target(r), Force: req.Force}
	switch running := s.running.Load(); {
	case fetchErr != nil:
		pl.Refused = "fetching from Git: " + quiet(fetchErr)
	case running != nil:
		pl.Refused = "a sync of " + running.Stack + " is running on this host; try again when it ends"
	}
	if pl.Refused == "" {
		if err := a.check(ctx, r, stack); err != nil {
			pl.Refused = err.Error()
		} else if err := chosenIn(r, stack, req.Services); err != nil {
			pl.Refused = err.Error()
		} else if err := a.locked(); err != nil {
			pl.Refused = err.Error()
		} else if st.Pending != nil && a.source != nil {
			if err := a.gitRefuses(ctx, r.Checkout.Prefix, stack, r.Source.Base, r.Source.Commit, req.Services); err != nil {
				pl.Refused = err.Error()
			}
		}
	}
	settings, err := a.settings(ctx, target(r))
	if err == nil {
		pl.Prune = settings.IsPrune(r.Checkout.Prefix, stack)
	} else if pl.Refused == "" {
		pl.Refused = "the settings in Git cannot be read, so no stack is synced until they are fixed: " + err.Error()
	}
	if req.Prune != nil {
		pl.Prune = *req.Prune
	}
	if st.Pending != nil {
		pl.Commits = st.Pending.Commits
	}
	if r.Source != nil {
		pl.Behind = r.Source.Behind
	}
	if pl.Diff, err = s.stackDiff(ctx, r, st); err != nil {
		return protocol.Plan{}, err
	}
	var proj *compose.Project
	if _, p, err := a.one(ctx, stack); err == nil {
		proj = &p
	}
	ch, err := a.changes(ctx, r, st, proj)
	if err != nil {
		return protocol.Plan{}, err
	}
	chosen := func(name string) bool { return len(req.Services) == 0 || slices.Contains(req.Services, name) }
	names := map[string]bool{}
	for _, sv := range st.Services {
		names[sv.Name] = true
		// What the checkout alone has the label on is as Git has it after
		// the sync, when Git's file tells.
		ch.protected[sv.Name] = ch.protected[sv.Name] || sv.Held || sv.Protected && !ch.read
	}
	for name := range ch.why {
		names[name] = true
	}
	// A service Git has again takes its container back, protected as it is.
	for _, o := range st.Orphans {
		ch.protected[o.Service] = ch.protected[o.Service] || o.Protected
	}
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for n := range names {
			if !yield(n) {
				return
			}
		}
	}) {
		ps := protocol.PlanService{Name: name, Gone: slices.Contains(ch.gone, name), New: slices.Contains(ch.added, name), Why: ch.why[name],
			Protected: ch.protected[name]}
		if j := slices.IndexFunc(st.Services, func(sv status.Service) bool { return sv.Name == name }); j >= 0 && st.Services[j].Sync != status.Synced {
			ps.Why = append(ps.Why, "out of sync now")
			ps.Why = append(ps.Why, st.Services[j].Why...)
		}
		switch {
		case ps.Gone:
			// Its containers go with prune whatever is chosen, and stay
			// without it.
		case ps.Protected:
			// No sync touches it (R58).
		case !chosen(name):
			ps.Skip = true
		case req.Force:
			ps.Recreate = true
			ps.Why = append(ps.Why, "Force")
		default:
			ps.Recreate = len(ps.Why) > 0
		}
		pl.Services = append(pl.Services, ps)
	}
	if pl.Refused == "" {
		left := 0
		for _, ps := range pl.Services {
			switch {
			case ps.Gone:
			case !ps.Protected:
				left++
			case slices.Contains(req.Services, ps.Name):
				pl.Refused = errProtected(ps.Name).Error()
			}
		}
		if left == 0 && len(pl.Services) > 0 && pl.Refused == "" {
			pl.Refused = errAllProtected(stack).Error()
		}
	}
	if pl.Prune {
		pl.Unsure = ch.unsure
		var guarded []string
		if pl.Removes, guarded, err = a.removes(ctx, st, proj, ch); err != nil {
			return protocol.Plan{}, err
		}
		switch {
		case len(guarded) == 0:
		case req.Prune == nil:
			// The setting waits for a person, and the services are synced.
			pl.Prune, pl.Unsure, pl.Removes = false, false, nil
		case pl.Refused == "":
			pl.Refused = errGuarded(guarded).Error()
		}
	}
	return pl, nil
}

// removes are the containers a sync with prune would remove, as the web UI
// names them: the orphans of now, but those of a service Git has again, and
// those of the services Git no longer has, in every profile. proj is the
// stack's project, nil when its files cannot be read. guarded are those of
// them that are protected, for which the sync is refused (R58).
func (a *Agent) removes(ctx context.Context, st status.Stack, proj *compose.Project, ch gitChange) (out, guarded []string, err error) {
	seen := map[string]bool{}
	add := func(service string, number int, id string, protected bool) {
		if id = short12(id); !seen[id] {
			seen[id] = true
			out = append(out, ctrLabel(service, number, id))
			if protected {
				guarded = append(guarded, ctrLabel(service, number, id))
			}
		}
	}
	for _, o := range st.Orphans {
		// A service Git has again takes its container back.
		if !slices.Contains(ch.added, o.Service) {
			add(o.Service, o.Container.Number, o.ID, o.Protected)
		}
	}
	if len(ch.gone) == 0 {
		return out, guarded, nil
	}
	if proj == nil {
		// Those of the default profiles are known all the same.
		for _, sv := range st.Services {
			if slices.Contains(ch.gone, sv.Name) {
				for _, c := range sv.Containers {
					add(sv.Name, c.Number, c.ID, sv.Protected)
				}
			}
		}
		return out, guarded, nil
	}
	// The status leaves out the containers of a service outside the default
	// profiles; prune takes them too once Git no longer has it.
	all, err := a.docker.Containers(ctx)
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(all, func(x, y docker.Container) int {
		return cmp.Or(cmp.Compare(x.Service, y.Service), cmp.Compare(x.Number, y.Number), cmp.Compare(x.ID, y.ID))
	})
	for _, ct := range all {
		if ct.Project == proj.Name && slices.Contains(ch.gone, ct.Service) {
			add(ct.Service, ct.Number, ct.ID, status.Guarded(ct))
		}
	}
	return out, guarded, nil
}

// errGuarded is a sync with prune that would remove protected containers:
// Compose removes every orphan of a project or none.
func errGuarded(containers []string) error {
	return fmt.Errorf("prune would remove %s, protected by its label %s; nothing was removed, so sync without prune, or remove it on the host first",
		strings.Join(containers, ", "), status.ProtectedLabel)
}

// unshown are the containers of removes that shown does not have, for a
// sync that req asks for when it was shown what prune removes.
func unshown(req protocol.SyncRequest, removes []string) []string {
	if !req.Checked {
		return nil
	}
	var out []string
	for _, c := range removes {
		if !slices.Contains(req.Removes, c) {
			out = append(out, c)
		}
	}
	return out
}

// errUnshown is a sync with prune that would remove containers it was not
// shown to.
func errUnshown(more []string) error {
	what := more[0]
	if len(more) > 1 {
		what = fmt.Sprintf("%d containers, %s among them", len(more), more[0])
	}
	return fmt.Errorf("prune would remove %s, which the sync was not shown; nothing was removed, so look at it again", what)
}

// ctrLabel names a container by its service and number, as the web UI does:
// a container_name can hold a value from an env file.
func ctrLabel(service string, number int, id string) string {
	if number > 0 {
		return service + "-" + strconv.Itoa(number)
	}
	return service + " " + short12(id)
}

// stackDiff is the text of what Git has for st and the checkout does not.
func (s *API) stackDiff(ctx context.Context, r protocol.Report, st status.Stack) (protocol.Diff, error) {
	d := protocol.Diff{From: r.Checkout.Commit, To: r.Checkout.Commit}
	if st.Pending == nil {
		return d, nil
	}
	d.From, d.To = r.Source.Base, r.Source.Commit
	files, envs := s.agent.withoutEnv(ctx, r.Checkout, d.To, st.Name, st.Pending.Files)
	text, err := s.agent.source.Diff(ctx, d.From, d.To, files)
	if err != nil {
		return protocol.Diff{}, err
	}
	d.Text, d.Cut = cut(text, maxDiff)
	d.Elsewhere, d.EnvFiles = st.Pending.Elsewhere, envs
	return d, nil
}

// withoutEnv leaves out of files, from the top of the repository, those
// that hold the values of variables, and says how many it left: what the
// stack's services read with env_file, in the checkout or in the commit to,
// the host's env file, and a file named as env files are (.env, .env.* and *.env, but .env.example, which names
// the keys). Git can track one, by a slip; what it changes in it is no
// diff's to show (R27).
func (a *Agent) withoutEnv(ctx context.Context, c git.Checkout, to, stack string, files []string) ([]string, int) {
	if len(files) == 0 {
		return files, 0
	}
	named := map[string]bool{}
	add := func(abs string) {
		if rel, err := filepath.Rel(a.dir, abs); err == nil && filepath.IsLocal(rel) {
			named[path.Clean(c.Prefix+filepath.ToSlash(rel))] = true
		}
	}
	if a.compose.EnvFile != "" {
		add(a.compose.EnvFile)
	}
	for _, f := range a.asWritten(ctx, c.Commit, stack).env {
		add(f)
	}
	inGit := func(string) bool { return false }
	if data, ok, err := a.source.Show(ctx, to, c.Prefix+stack+"/"+compose.File); err != nil {
		// Which files are env files is not known, so none is shown.
		return nil, len(files)
	} else if ok {
		is, sure := a.envFiles(string(data), c.Prefix, stack)
		if inGit = is; !sure {
			// Nor is it known here, so only the Compose file is shown.
			inGit = func(f string) bool { return f != c.Prefix+stack+"/"+compose.File }
		}
	}
	var out []string
	left := 0
	for _, f := range files {
		base := path.Base(f)
		if named[f] || inGit(f) || base == ".env" || strings.HasSuffix(base, ".env") || strings.HasPrefix(base, ".env.") && base != ".env.example" {
			left++
			continue
		}
		out = append(out, f)
	}
	return out, left
}

// gitChange is what Git would do to the services of a stack, as the files
// say: it reads the Compose file of the checkout's base and of the commit in
// Git, and no value of a variable.
type gitChange struct {
	// why are the reasons Git changes each service, by its name.
	why map[string][]string
	// gone are the services Git no longer has, and added those only Git has,
	// in the order of their names.
	gone, added []string
	// noFile is set when Git no longer has the stack's Compose file, and
	// unsure when the services cannot be cut out of one of the two files, or
	// the checkout's cannot be read: then gone and added are not known.
	noFile, unsure bool
	// protected are the services Git has the label of R58 on, by name, as
	// far as their blocks tell.
	protected map[string]bool
	// read is set when the blocks of Git's Compose file were, as the stack
	// has commits to bring in.
	read bool
	// hidden is how many files each service mounts change at paths a
	// variable picks (R27).
	hidden map[string]int
}

// changes works out what Git would do to the services of st. proj is the
// stack's project when it is already read, nil to read it here.
func (a *Agent) changes(ctx context.Context, r protocol.Report, st status.Stack, proj *compose.Project) (gitChange, error) {
	out := gitChange{why: map[string][]string{}, protected: map[string]bool{}, hidden: map[string]int{}}
	if st.Pending == nil || a.source == nil {
		return out, nil
	}
	file := r.Checkout.Prefix + st.Name + "/" + compose.File
	before, had, err := a.blocksAt(ctx, r.Source.Base, file)
	if err != nil {
		return gitChange{}, err
	}
	after, has, err := a.blocksAt(ctx, r.Source.Commit, file)
	if err != nil {
		return gitChange{}, err
	}
	out.read = after != nil
	for name, b := range after {
		if b.protected() {
			out.protected[name] = true
		}
	}
	switch {
	case !has:
		out.noFile = true
		for _, sv := range st.Services {
			out.gone = append(out.gone, sv.Name)
			out.why[sv.Name] = append(out.why[sv.Name], "gone from Git, with "+compose.File)
		}
	case !had && after != nil:
		for name := range after {
			out.added = append(out.added, name)
			out.why[name] = append(out.why[name], "new in Git")
		}
	case before == nil || after == nil:
		// A file whose services cannot be cut out changes them all when it
		// changes.
		out.unsure = true
		if slices.Contains(st.Pending.Files, file) {
			for _, sv := range st.Services {
				out.why[sv.Name] = append(out.why[sv.Name], compose.File+" changes")
			}
		}
	default:
		for name, b := range before {
			if n, ok := after[name]; !ok {
				out.gone = append(out.gone, name)
				out.why[name] = append(out.why[name], "gone from Git")
			} else if n.text != b.text {
				out.why[name] = append(out.why[name], "its block in "+compose.File+" changes")
			}
		}
		for name := range after {
			if _, ok := before[name]; !ok {
				out.added = append(out.added, name)
				out.why[name] = append(out.why[name], "new in Git")
			}
		}
	}
	slices.Sort(out.gone)
	slices.Sort(out.added)
	if st.New || out.noFile || len(st.Pending.Files) == 0 && st.Pending.Elsewhere == 0 {
		return out, nil
	}
	// The files a service mounts, as Compose works them out.
	if proj == nil {
		_, p, err := a.one(ctx, st.Name)
		if err != nil {
			// The checkout's files cannot be read: what its services mount,
			// and which of them Git no longer has, is not known. A sync can
			// still bring files that can be read.
			out.unsure = true
			return out, nil
		}
		proj = &p
	}
	for _, svc := range proj.Services {
		// A service labelled to read its files again by itself is not made
		// again for them, as a sync does not.
		if svc.Labels[status.FilesLabel] == status.FilesIgnore {
			continue
		}
		named, hidden, err := a.mountChanges(ctx, r, st, a.bindDirs(r.Checkout.Prefix, svc), "")
		if err != nil {
			return gitChange{}, err
		}
		for _, f := range named {
			out.why[svc.Name] = append(out.why[svc.Name], "mounts "+f+", which changes")
		}
		if hidden > 0 {
			out.hidden[svc.Name] = hidden
			what := "a file that changes"
			if hidden > 1 {
				what = strconv.Itoa(hidden) + " files that change"
			}
			out.why[svc.Name] = append(out.why[svc.Name], "mounts "+what+", at a path a variable picks")
		}
	}
	return out, nil
}

// mountChanges are the files under dirs, but except, that Git changes for
// st: those Pending names, and how many more change at paths a variable
// picks, which Pending only counts.
func (a *Agent) mountChanges(ctx context.Context, r protocol.Report, st status.Stack, dirs []string, except string) ([]string, int, error) {
	var named []string
	for _, f := range st.Pending.Files {
		if f != except && slices.ContainsFunc(dirs, func(dir string) bool { return under(f, dir) }) {
			named = append(named, f)
		}
	}
	if st.Pending.Elsewhere == 0 || len(dirs) == 0 {
		return named, 0, nil
	}
	changed, err := a.source.Changed(ctx, r.Source.Base, r.Source.Commit, dirs)
	if err != nil {
		return nil, 0, err
	}
	hidden := 0
	for _, f := range changed {
		if f != except && !slices.Contains(st.Pending.Files, f) {
			hidden++
		}
	}
	return named, hidden, nil
}

// under is whether the file f is dir or in it, both from the top of the
// repository, where "." is the top itself.
func under(f, dir string) bool {
	return dir == "." || f == dir || strings.HasPrefix(f, dir+"/")
}

// gitRefuses says why a sync of stack to the commit tip in Git, from the
// commit base, is refused before the checkout is written: Git no longer has
// the stack, or a service chosen, or protects it or all there are (R58), or
// puts one under a profile, which a sync of it alone does not run. A sync of some services is refused as well when
// they cannot be cut out of Git's Compose file: which it has is not known.
func (a *Agent) gitRefuses(ctx context.Context, prefix, stack, base, tip string, services []string) error {
	file := prefix + stack + "/" + compose.File
	after, has, err := a.blocksAt(ctx, tip, file)
	if err != nil {
		return err
	}
	if !has {
		return fmt.Errorf("Git has no %s any more", prefix+stack)
	}
	if len(services) == 0 {
		if len(after) > 0 && !slices.ContainsFunc(slices.Collect(maps.Values(after)), func(b block) bool { return !b.protected() }) {
			return errAllProtected(stack)
		}
		return nil
	}
	if after == nil {
		// Unchanged, it has the services the checkout has.
		changed, err := a.source.Changed(ctx, base, tip, []string{file})
		if err != nil || len(changed) == 0 {
			return err
		}
		return fmt.Errorf("the services cannot be cut out of %s in Git, so which it has is not known; sync all of them", compose.File)
	}
	before, _, err := a.blocksAt(ctx, base, file)
	if err != nil {
		return err
	}
	for _, name := range services {
		b, ok := after[name]
		switch {
		case !ok:
			return fmt.Errorf("Git has no service %s in %s any more", name, stack)
		case b.protected():
			return errProtected(name)
		case b.sets("profiles") && !before[name].sets("profiles"):
			return fmt.Errorf("Git puts service %s in %s under a profile, so a sync of it alone does not run it; sync all of them", name, stack)
		}
	}
	return nil
}

// bindDirs are the paths from the top of the repository of the binds of svc
// that are in the host's directory, "." for the top itself. prefix is the
// host's directory from the top.
func (a *Agent) bindDirs(prefix string, svc compose.Service) []string {
	var dirs []string
	for _, m := range svc.Mounts {
		if m.Type != "bind" {
			continue
		}
		for _, dir := range a.sourceDirs(prefix, m.Source) {
			if !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	return dirs
}

// sourceDirs are the paths from the top of the repository of a bind's
// source, and of what it leads to, that are in the host's directory.
func (a *Agent) sourceDirs(prefix, source string) []string {
	var dirs []string
	add := func(source string) {
		rel, err := filepath.Rel(a.dir, source)
		if err != nil || !filepath.IsLocal(rel) {
			return
		}
		if dir := path.Clean(prefix + filepath.ToSlash(rel)); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	add(source)
	if real, err := filepath.EvalSymlinks(source); err == nil {
		add(real)
	}
	return dirs
}

// ignoredMounts are the files under the binds of svc, a service that reads
// its files again by itself, that Git changes, but except: by name where
// the files give the source as it is, and only counted where a variable
// picks it (R27). Pending leaves them out, as a sync does not make the
// service again for them.
func (a *Agent) ignoredMounts(ctx context.Context, r protocol.Report, stack string, svc compose.Service, except string) ([]string, int, error) {
	literal := a.literal(ctx, r.Checkout.Commit, stack)
	var named []string
	hidden := 0
	seen := map[string]bool{except: true}
	for _, source := range svc.Binds {
		dirs := a.sourceDirs(r.Checkout.Prefix, source)
		if len(dirs) == 0 {
			continue
		}
		changed, err := a.source.Changed(ctx, r.Source.Base, r.Source.Commit, dirs)
		if err != nil {
			return nil, 0, err
		}
		for _, f := range changed {
			if seen[f] {
				continue
			}
			seen[f] = true
			if literal[source] {
				named = append(named, f)
			} else {
				hidden++
			}
		}
	}
	return named, hidden, nil
}

// blocksAt are the blocks of the services in a Compose file of a commit.
// there is false when the commit has no such file, and the blocks are nil
// when they cannot be cut out of it.
func (a *Agent) blocksAt(ctx context.Context, commit, file string) (blocks map[string]block, there bool, err error) {
	data, ok, err := a.source.Show(ctx, commit, file)
	if err != nil || !ok {
		return nil, false, err
	}
	blocks, ok = serviceBlocks(string(data))
	if !ok {
		return nil, true, nil
	}
	return blocks, true, nil
}

// errNoGitService is a service neither the checkout nor Git has.
var errNoGitService = errors.New("no such service in this application, in the checkout or in Git")

// ServiceGit is what Git has for one service of stack (R48): its block of
// the Compose file, as written, and what Git changes in it and in the files
// it mounts, against the checkout. r is a report of a moment ago.
func (a *Agent) ServiceGit(ctx context.Context, r protocol.Report, stack, name string) (protocol.ServiceGit, error) {
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == stack })
	if i < 0 {
		return protocol.ServiceGit{}, errNoStack
	}
	st := r.Stacks[i]
	file := r.Checkout.Prefix + stack + "/" + compose.File
	out := protocol.ServiceGit{File: stack + "/" + compose.File, Commit: target(r)}
	var text string
	there := true
	if a.source != nil && r.Source.Commit != "" {
		data, ok, err := a.source.Show(ctx, r.Source.Commit, file)
		if err != nil {
			return protocol.ServiceGit{}, err
		}
		text, there = string(data), ok
	} else {
		// Git is not followed: the checkout is what there is.
		data, err := os.ReadFile(filepath.Join(a.dir, stack, compose.File))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return protocol.ServiceGit{}, err
		}
		text, out.Commit, there = string(data), r.Checkout.Commit, err == nil
	}
	blocks, ok := serviceBlocks(text)
	var newRange, oldRange [2]int
	newBlock := blocks[name]
	switch b, has := blocks[name]; {
	case !there:
		// Git no longer has the stack's Compose file.
		out.Gone = true
	case !ok:
		out.Desired, out.Whole = text, true
	case has:
		out.Desired, newRange = b.text, [2]int{b.start, b.end}
	default:
		out.Gone = true
	}
	inCheckout := slices.ContainsFunc(st.Services, func(sv status.Service) bool { return sv.Name == name })
	if a.source == nil || r.Source == nil || r.Source.Base == "" || r.Source.Commit == "" || r.Source.Base == r.Source.Commit {
		// Git changes nothing against the checkout.
		if out.Gone && !inCheckout {
			return protocol.ServiceGit{}, errNoGitService
		}
		return out, nil
	}
	out.From = r.Source.Base
	var parts []string
	if st.Pending != nil && slices.Contains(st.Pending.Files, file) {
		old, _, err := a.blocksAt(ctx, r.Source.Base, file)
		if err != nil {
			return protocol.ServiceGit{}, err
		}
		oldBlock, had := old[name]
		if had {
			oldRange = [2]int{oldBlock.start, oldBlock.end}
		} else if out.Gone && old != nil {
			// Neither file has it.
			return protocol.ServiceGit{}, errNoGitService
		}
		var d string
		done := false
		if ok && old != nil {
			// Both files are cut into services: the service's block alone,
			// though Git puts the change of the one next to it in the same
			// hunk.
			d, done = blockDiff(file, oldBlock, newBlock)
		}
		if done {
			if d != "" {
				parts = append(parts, d)
			}
		} else {
			text, err := a.source.Diff(ctx, out.From, out.Commit, []string{file})
			if err != nil {
				return protocol.ServiceGit{}, err
			}
			if !ok || old == nil {
				// One of the two cannot be cut into services: all of it.
				parts = append(parts, text)
			} else if t := touching(text, oldRange, newRange); t != "" {
				parts = append(parts, t)
			}
		}
	} else if out.Gone && !inCheckout {
		return protocol.ServiceGit{}, errNoGitService
	}
	if !st.New {
		_, proj, err := a.one(ctx, stack)
		if err != nil {
			return protocol.ServiceGit{}, err
		}
		if j := slices.IndexFunc(proj.Services, func(s compose.Service) bool { return s.Name == name }); j >= 0 {
			svc := proj.Services[j]
			var files []string
			hidden := 0
			switch {
			case svc.Labels[status.FilesLabel] == status.FilesIgnore:
				out.Ignored = true
				files, hidden, err = a.ignoredMounts(ctx, r, stack, svc, file)
			case st.Pending != nil:
				files, hidden, err = a.mountChanges(ctx, r, st, a.bindDirs(r.Checkout.Prefix, svc), file)
			}
			if err != nil {
				return protocol.ServiceGit{}, err
			}
			files, out.EnvFiles = a.withoutEnv(ctx, r.Checkout, out.Commit, stack, files)
			out.Hidden = hidden
			text, err := a.source.Diff(ctx, out.From, out.Commit, files)
			if err != nil {
				return protocol.ServiceGit{}, err
			}
			if text != "" {
				parts = append(parts, text)
			}
		}
	}
	out.Diff, out.Cut = cut(strings.Join(parts, ""), maxDiff)
	return out, nil
}

// serviceGit answers what Git has for one service.
func (s *API) serviceGit(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), statusLimit)
	defer cancel()
	r, err := s.report()
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	g, err := s.agent.ServiceGit(ctx, r, req.PathValue("stack"), req.PathValue("service"))
	switch {
	case errors.Is(err, errNoStack), errors.Is(err, errNoGitService):
		fail(w, http.StatusNotFound, err.Error())
	case err != nil:
		fail(w, http.StatusServiceUnavailable, err.Error())
	default:
		answer(w, http.StatusOK, g)
	}
}

// block is the lines of one service in a Compose file, first and last from
// 1, and their text.
type block struct {
	start, end int
	text       string
}

var (
	servicesKey = regexp.MustCompile(`^services:\s*(#.*)?$`)
	serviceKey  = regexp.MustCompile(`^([A-Za-z0-9._-]+|"[^"]+"|'[^']+'):\s*(&[^\s#]+\s*)?(#.*)?$`)
	// scalarStart is a line whose value is a block scalar, | or > with its
	// indicators, on its own or after a key or a dash.
	scalarStart = regexp.MustCompile(`^(-\s+)?([^#\s][^#]*?:\s+)?[|>][-+1-9]{0,2}(\s+#.*)?\s*$`)
)

// indentOf is how many spaces a line starts with.
func indentOf(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }

// sets says whether the block sets key for its service, as a key of its
// own.
func (b block) sets(key string) bool {
	lines := strings.Split(strings.TrimSuffix(b.text, "\n"), "\n")
	child := -1
	for _, l := range lines[min(1, len(lines)):] {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		n := indentOf(l)
		if child < 0 {
			child = n
		}
		if n == child && (strings.HasPrefix(t, key+":") || strings.HasPrefix(t, `"`+key+`":`) || strings.HasPrefix(t, "'"+key+"':")) {
			return true
		}
	}
	return false
}

// protects is the label of R58 in a service's labels, as a map or a list.
var protects = regexp.MustCompile(`(?:^|[\s,{\[])["']?` + regexp.QuoteMeta(status.ProtectedLabel) + `["']?\s*[:=]\s*["']?true["']?\s*(?:$|[,}\]#])`)

// protected says whether the block has the label of R58 among its labels. A
// sync goes by what Compose makes of the file, which can have it from an
// anchor or an extends as well.
func (b block) protected() bool {
	lines := strings.Split(b.text, "\n")
	for i, l := range lines {
		// The first line is the service's own.
		if i == 0 || indentOf(l) != b.child() {
			continue
		}
		if value, ok := valueOf(strings.TrimSpace(l), "labels"); ok {
			return slices.ContainsFunc(append([]string{value}, belongs(lines, i)...), func(l string) bool { return protects.MatchString(uncommented(l)) })
		}
	}
	return false
}

// uncommented is a line without its comment, which starts with a # at its
// start or after a space, outside quotes.
func uncommented(l string) string {
	quote := rune(0)
	for i, r := range l {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case (r == '"' || r == '\'') && (i == 0 || strings.ContainsRune(" \t[{,:", rune(l[i-1]))):
			quote = r
		case r == '#' && (i == 0 || l[i-1] == ' ' || l[i-1] == '\t'):
			return l[:i]
		}
	}
	return l
}

// child is how far the keys of the block's service are indented.
func (b block) child() int {
	for i, l := range strings.Split(b.text, "\n") {
		if t := strings.TrimSpace(l); i > 0 && t != "" && !strings.HasPrefix(t, "#") {
			return indentOf(l)
		}
	}
	return -1
}

// valueOf is what follows key on the line t, which starts with it.
func valueOf(t, key string) (string, bool) {
	for _, k := range []string{key, `"` + key + `"`, "'" + key + "'"} {
		if rest, ok := strings.CutPrefix(t, k); ok {
			if value, ok := strings.CutPrefix(strings.TrimLeft(rest, " "), ":"); ok {
				return strings.TrimSpace(value), true
			}
		}
	}
	return "", false
}

// belongs are the lines that belong to the key on line i: those indented more,
// and the items of a list as far in as the key.
func belongs(lines []string, i int) []string {
	n := indentOf(lines[i])
	// A key after a dash is as far in as it is written.
	if t := lines[i][n:]; strings.HasPrefix(t, "- ") {
		n += 2
	}
	j := i + 1
	for ; j < len(lines); j++ {
		t := strings.TrimSpace(lines[j])
		// A comment can be as far in as it likes.
		if t != "" && t[0] != '#' && indentOf(lines[j]) <= n && !(indentOf(lines[j]) == n && strings.HasPrefix(t, "-")) {
			break
		}
	}
	return lines[i+1 : j]
}

// envFiles tells the env files of a stack among the files of the repository,
// by their paths from its top, going by the env_file entries of its Compose
// file text. An entry can be anywhere in it, such as under an anchor, and
// one that a variable is part of can be any file of that shape. sure is false
// when an entry is written in a way this does not read: any file can be an
// env file then.
func (a *Agent) envFiles(text, prefix, stack string) (is func(string) bool, sure bool) {
	// What a variable stands for is not known here, and its braces are not
	// those of a map.
	const any = "\x00"
	lines := strings.Split(variable.ReplaceAllString(text, any), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(uncommented(l), " \t\r")
	}
	var entries []string
	for i, l := range lines {
		if !envFileWord.MatchString(l) {
			continue
		}
		m := envFileKey.FindStringSubmatch(l)
		if m == nil || len(envFileWord.FindAllString(l, -1)) > 1 {
			return nil, false
		}
		value, at := m[2], []int{i}
		if name, ok := strings.CutPrefix(value, "*"); ok {
			// The anchor has the entries.
			at = nil
			def := regexp.MustCompile(`(?:^|\s)&` + regexp.QuoteMeta(name) + `(?:\s+(.*))?$`)
			for j, l := range lines {
				if d := def.FindStringSubmatch(l); d != nil {
					at, value = append(at, j), d[1]
				}
			}
			if len(at) != 1 {
				return nil, false
			}
		} else if strings.HasPrefix(value, "&") {
			value = strings.TrimSpace(value[len(strings.Fields(value)[0]):])
		}
		var got []string
		ok := false
		if strings.ContainsAny(m[1], "{,") {
			// In an inline map, which has to go on after the value.
			var rest string
			got, rest, ok = envValue(value, true)
			ok = ok && rest != ""
		} else {
			got, ok = envEntries(value, belongs(lines, at[0]))
		}
		if !ok {
			return nil, false
		}
		entries = append(entries, got...)
	}
	var shapes []*regexp.Regexp
	for _, e := range entries {
		if e == "" {
			continue
		}
		if strings.HasPrefix(e, "~/") {
			// Whose home it is is not known here.
			return nil, false
		}
		if filepath.IsAbs(e) {
			rel, err := filepath.Rel(a.dir, e)
			if err != nil {
				continue
			}
			e = "../" + filepath.ToSlash(rel)
		}
		parts := strings.Split(path.Clean(prefix+stack+"/"+e), any)
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		shapes = append(shapes, regexp.MustCompile("^"+strings.Join(parts, ".*")+"$"))
	}
	return func(f string) bool {
		return slices.ContainsFunc(shapes, func(re *regexp.Regexp) bool { return re.MatchString(f) })
	}, true
}

// envEntries are the paths of an env_file key with value after it and the
// lines under it, without comments. ok is false when they are written in a
// way it does not know.
func envEntries(value string, under []string) (paths []string, ok bool) {
	under = slices.DeleteFunc(slices.Clone(under), func(l string) bool { return strings.TrimSpace(l) == "" })
	if value != "" {
		paths, rest, ok := envValue(value, false)
		return paths, ok && rest == "" && len(under) == 0
	}
	// item is set in an item that is a map, which goes on over lines.
	item := false
	for _, l := range under {
		t := strings.TrimSpace(l)
		if t[0] == '-' {
			if len(t) < 2 || t[1] != ' ' && t[1] != '\t' {
				return nil, false
			}
			t, item = strings.TrimSpace(t[1:]), false
			if t[0] == '{' {
				path, rest, ok := envMap(t)
				if !ok || rest != "" {
					return nil, false
				}
				paths = append(paths, path)
				continue
			}
			item = envItemKey.MatchString(t)
			if !item {
				path, rest, ok := envScalar(t, false)
				if !ok || rest != "" {
					return nil, false
				}
				paths = append(paths, path)
				continue
			}
		}
		m := envItemKey.FindStringSubmatch(t)
		if !item || m == nil {
			return nil, false
		}
		v, rest, ok := envScalar(m[2], false)
		if !ok || rest != "" {
			return nil, false
		}
		if m[1] == "path" {
			paths = append(paths, v)
		}
	}
	return paths, true
}

// envValue reads an entry, or an inline list of them, and what follows it.
func envValue(s string, inline bool) (paths []string, rest string, ok bool) {
	if !strings.HasPrefix(s, "[") {
		path, rest, ok := envScalar(s, inline)
		return []string{path}, rest, ok
	}
	for s = strings.TrimSpace(s[1:]); s != "" && s[0] != ']'; {
		read := envMap
		if s[0] != '{' {
			read = func(s string) (string, string, bool) { return envScalar(s, true) }
		}
		path, rest, ok := read(s)
		if !ok {
			return nil, "", false
		}
		paths = append(paths, path)
		if next, more := strings.CutPrefix(rest, ","); more {
			s = strings.TrimSpace(next)
		} else if s = rest; !strings.HasPrefix(s, "]") {
			return nil, "", false
		}
	}
	if s == "" {
		// It goes on over the next lines.
		return nil, "", false
	}
	return paths, strings.TrimSpace(s[1:]), true
}

// envMap reads an inline map with the path of an env file, as envValue does.
func envMap(s string) (path, rest string, ok bool) {
	for s = strings.TrimSpace(s[1:]); s != "" && s[0] != '}'; {
		m := envItemKey.FindStringSubmatch(s)
		if m == nil {
			return "", "", false
		}
		v, rest, ok := envScalar(m[2], true)
		if !ok {
			return "", "", false
		}
		if m[1] == "path" {
			path = v
		}
		if next, more := strings.CutPrefix(rest, ","); more {
			s = strings.TrimSpace(next)
		} else if s = rest; !strings.HasPrefix(s, "}") {
			return "", "", false
		}
	}
	if s == "" || path == "" {
		return "", "", false
	}
	return path, strings.TrimSpace(s[1:]), true
}

// envScalar reads a plain or quoted text, without escapes, as envValue does.
func envScalar(s string, inline bool) (v, rest string, ok bool) {
	if s == "" || strings.ContainsRune("&*!|>%@`?[]{},", rune(s[0])) || strings.HasPrefix(s, "- ") {
		return "", "", false
	}
	if q := s[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(s[1:], q) + 1
		if end == 0 || q == '"' && strings.Contains(s[:end], `\`) || strings.HasPrefix(s[end+1:], "'") {
			return "", "", false
		}
		return s[1:end], strings.TrimSpace(s[end+1:]), true
	}
	end := len(s)
	if i := strings.IndexAny(s, "[]{},"); i >= 0 {
		if !inline {
			return "", "", false
		}
		end = i
	}
	v = strings.TrimSpace(s[:end])
	if strings.Contains(v, ": ") || strings.Contains(v, ":\t") || strings.HasSuffix(v, ":") {
		return "", "", false
	}
	return v, s[end:], true
}

var (
	// variable is a variable in a value as written.
	variable = regexp.MustCompile(`\$\{[^}\n]*\}|\$[A-Za-z_][A-Za-z0-9_]*`)
	// envFileWord is env_file where it can be a key, and envFileKey a line
	// with that key, what is before it and its value.
	envFileWord = regexp.MustCompile(`(?:^|[\s{,?])["']?env_file["']?\s*(?::|$)`)
	envFileKey  = regexp.MustCompile(`^(|.*[\s{,])["']?env_file["']?\s*:(?:\s+(.*))?$`)
	// envItemKey is a key of an env_file item, with what follows it.
	envItemKey = regexp.MustCompile(`^["']?(path|required|format)["']?\s*:\s+(.*)$`)
)

// serviceBlocks cuts the blocks of the services out of a Compose file as it
// is written, by the indentation of its lines. ok is false when it cannot:
// the services are not a top-level block, or a line under them is indented
// less than a service. A comment just above a service goes with the one
// before; a line of a block scalar is no comment, though it start with #.
func serviceBlocks(text string) (map[string]block, bool) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	indent := indentOf
	blank := func(l string) bool { t := strings.TrimSpace(l); return t == "" || strings.HasPrefix(t, "#") }
	top := slices.IndexFunc(lines, func(l string) bool { return servicesKey.MatchString(l) })
	if top < 0 {
		return nil, false
	}
	blocks := map[string]block{}
	level, name, start, last := -1, "", 0, 0
	// scalar is the indentation of the line a block scalar runs under, -1
	// when none does.
	scalar := -1
	flush := func() {
		if name != "" {
			blocks[name] = block{start: start + 1, end: last + 1, text: strings.Join(lines[start:last+1], "\n") + "\n"}
		}
	}
	for i := top + 1; i < len(lines); i++ {
		l := lines[i]
		if scalar >= 0 {
			if strings.TrimSpace(l) == "" {
				continue
			}
			if indent(l) > scalar {
				last = i
				continue
			}
			scalar = -1
		}
		if blank(l) {
			continue
		}
		n := indent(l)
		if strings.HasPrefix(l[n:], "\t") {
			// YAML does not indent with tabs.
			return nil, false
		}
		if n == 0 {
			break
		}
		if level < 0 {
			level = n
		}
		switch {
		case n < level:
			return nil, false
		case n == level:
			m := serviceKey.FindStringSubmatch(l[n:])
			if m == nil {
				return nil, false
			}
			flush()
			name, start = strings.Trim(m[1], `"'`), i
		}
		last = i
		if scalarStart.MatchString(l[n:]) {
			scalar = n
		}
	}
	flush()
	return blocks, true
}

// blockDiff is the unified diff of one service's block in the Compose file
// file, from its old block to its new one, numbered as the lines of the
// files are, with three lines around each change. A block that is not there
// has no lines. It is "" when the two are the same; done is false when they
// are too long to compare this way.
func blockDiff(file string, old, new block) (diff string, done bool) {
	split := func(text string) []string {
		if text == "" {
			return nil
		}
		return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	a, b := split(old.text), split(new.text)
	if len(a) > 2000 || len(b) > 2000 {
		return "", false
	}
	if slices.Equal(a, b) {
		return "", true
	}
	// lcs[i][j] is the longest common run of lines of a[i:] and b[j:].
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type line struct {
		kind byte
		text string
		o, n int // the lines of a and b before it
	}
	var lines []line
	for i, j := 0, 0; i < len(a) || j < len(b); {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			lines = append(lines, line{' ', a[i], i, j})
			i, j = i+1, j+1
		case i < len(a) && (j == len(b) || lcs[i+1][j] >= lcs[i][j+1]):
			lines = append(lines, line{'-', a[i], i, j})
			i++
		default:
			lines = append(lines, line{'+', b[j], i, j})
			j++
		}
	}
	head := func(first, count int) string {
		if count == 0 {
			// Lines that are only added or only removed sit after the line
			// before them, 0 for a block that is not there.
			first = max(first-1, 0)
		}
		if count == 1 {
			return strconv.Itoa(first)
		}
		return strconv.Itoa(first) + "," + strconv.Itoa(count)
	}
	var out strings.Builder
	out.WriteString("diff --git a/" + file + " b/" + file + "\n--- a/" + file + "\n+++ b/" + file + "\n")
	const around = 3
	for k := 0; k < len(lines); {
		if lines[k].kind == ' ' {
			k++
			continue
		}
		// A hunk runs from three lines before a change to three after the
		// last change that is within six of the one before.
		from, to := max(k-around, 0), k
		for m := k; m < len(lines) && m <= to+2*around; m++ {
			if lines[m].kind != ' ' {
				to = m
			}
		}
		to = min(to+around, len(lines)-1)
		var oldN, newN int
		for _, l := range lines[from : to+1] {
			if l.kind != '+' {
				oldN++
			}
			if l.kind != '-' {
				newN++
			}
		}
		out.WriteString("@@ -" + head(old.start+lines[from].o, oldN) + " +" + head(new.start+lines[from].n, newN) + " @@\n")
		for _, l := range lines[from : to+1] {
			out.WriteString(string(l.kind) + l.text + "\n")
		}
		k = to + 1
	}
	return out.String(), true
}

var hunkHead = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// touching keeps the hunks of the unified diff of one file that change a
// line of old in the old file or of new in the new one, with the file's
// header. Lines a hunk only shows around what it changes do not count. A
// range of zeros touches nothing. It is "" when no hunk does.
func touching(diff string, old, new [2]int) string {
	in := func(n int, r [2]int) bool { return r[0] != 0 && n >= r[0] && n <= r[1] }
	var head, out strings.Builder
	var hunk []string
	o, n := 0, 0
	hit, kept, inHunks := false, false, false
	flush := func() {
		if hit {
			out.WriteString(strings.Join(hunk, ""))
			kept = true
		}
		hunk, hit = nil, false
	}
	for _, l := range strings.SplitAfter(diff, "\n") {
		if l == "" {
			continue
		}
		if m := hunkHead.FindStringSubmatch(l); m != nil {
			flush()
			inHunks = true
			o, _ = strconv.Atoi(m[1])
			n, _ = strconv.Atoi(m[3])
			hunk = append(hunk, l)
			continue
		}
		if !inHunks {
			head.WriteString(l)
			continue
		}
		hunk = append(hunk, l)
		switch {
		case strings.HasPrefix(l, "-"):
			hit = hit || in(o, old)
			o++
		case strings.HasPrefix(l, "+"):
			hit = hit || in(n, new)
			n++
		case strings.HasPrefix(l, "\\"):
			// "\ No newline at end of file"
		default:
			o++
			n++
		}
	}
	flush()
	if !kept {
		return ""
	}
	return head.String() + out.String()
}
