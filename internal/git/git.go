// Package git reads a checkout, and moves it forward for a sync.
package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/run"
)

// Repo is a directory in a checkout.
type Repo struct {
	Dir string
	Run run.Func
}

// Checkout is what is checked out, and how it stands to its upstream as of
// the last fetch.
type Checkout struct {
	Commit string `json:"commit"`
	// Prefix is the path of Dir in the repository, with a slash at the end,
	// and "" at its top.
	Prefix string `json:"prefix"`
	// Branch and Upstream are "" on a detached HEAD, and Upstream also when
	// the branch follows none.
	Branch   string `json:"branch,omitempty"`
	Upstream string `json:"upstream,omitempty"`
	Behind   int    `json:"behind,omitempty"`
	// Fetched is when the checkout last fetched, zero when it never did.
	Fetched time.Time `json:"fetched,omitzero"`
	// Changed counts the tracked files with changes that are not committed.
	Changed int `json:"changed,omitempty"`
}

func (r *Repo) git(ctx context.Context, args ...string) (string, error) {
	return command(ctx, r.Run, r.Dir, args...)
}

// Commits returns the author, time and subject of each of ids that the
// checkout has, by ID. One it does not have is left out.
func (r *Repo) Commits(ctx context.Context, ids []string) map[string]Commit {
	return commits(ctx, r.git, ids)
}

func command(ctx context.Context, run run.Func, dir string, args ...string) (string, error) {
	// The clone may belong to another user than the agent's. Without the
	// optional locks, git status leaves the index alone. Nothing is there to
	// answer a prompt, and the checkout's hooks are a person's, not for the
	// agent to run.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=/", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1", "LC_ALL=C",
		"GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*", "GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=core.hooksPath", "GIT_CONFIG_VALUE_2=/dev/null"}
	out, _, err := run(ctx, dir, env, "git", args...)
	return string(out), err
}

// Checkout reads the state of the whole checkout.
func (r *Repo) Checkout(ctx context.Context) (Checkout, error) {
	head, err := r.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return Checkout{}, err
	}
	c := Checkout{Commit: strings.TrimSpace(head)}
	prefix, err := r.git(ctx, "rev-parse", "--show-prefix")
	if err != nil {
		return Checkout{}, err
	}
	c.Prefix = strings.TrimSuffix(prefix, "\n")
	// A submodule set to ignore = all would hide the edits in it.
	changed, err := r.git(ctx, "status", "--porcelain", "--untracked-files=no", "--ignore-submodules=none")
	if err != nil {
		return Checkout{}, err
	}
	c.Changed = strings.Count(changed, "\n")
	n, err := r.hidden(ctx)
	if err != nil {
		return Checkout{}, err
	}
	c.Changed += n
	// These fail on a detached HEAD or a branch with no upstream, which is a
	// state of the checkout like any other.
	if branch, err := r.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		c.Branch = strings.TrimSpace(branch)
	}
	if up, err := r.git(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); err == nil {
		c.Upstream = strings.TrimSpace(up)
		n, err := r.git(ctx, "rev-list", "--count", "HEAD..@{upstream}")
		if err != nil {
			return Checkout{}, err
		}
		if c.Behind, err = strconv.Atoi(strings.TrimSpace(n)); err != nil {
			return Checkout{}, err
		}
	}
	path, err := r.git(ctx, "rev-parse", "--git-path", "FETCH_HEAD")
	if err != nil {
		return Checkout{}, err
	}
	path = strings.TrimSpace(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(r.Dir, path)
	}
	if info, err := os.Stat(path); err == nil {
		c.Fetched = info.ModTime()
	}
	return c, nil
}

// Top is the absolute path of the top of the work tree.
func (r *Repo) Top(ctx context.Context) (string, error) {
	out, err := r.git(ctx, "rev-parse", "--show-toplevel")
	return strings.TrimSpace(out), err
}

// hidden counts the files git status does not look at, those marked
// assume-unchanged or skip-worktree, that differ from the index: they can
// hold a person's edits. A skip-worktree file that is not there is one a
// sparse checkout leaves out. Like status, it goes over the whole work tree.
func (r *Repo) hidden(ctx context.Context) (int, error) {
	top, err := r.Top(ctx)
	if err != nil {
		return 0, err
	}
	out, err := command(ctx, r.Run, top, "ls-files", "-s", "-v", "-z")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, entry := range fields(out) {
		// <tag> <mode> <object> <stage>\t<path>
		head, path, ok := strings.Cut(entry, "\t")
		f := strings.Fields(head)
		if !ok || len(f) != 4 {
			return 0, fmt.Errorf("git ls-files gave %q", entry)
		}
		tag, mode, object := f[0], f[1], f[2]
		assumed := tag != strings.ToUpper(tag)
		if !assumed && tag != "S" {
			continue
		}
		info, err := os.Lstat(filepath.Join(top, path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if assumed {
				n++
			}
			continue
		case err != nil:
			return 0, err
		}
		var now string
		if mode == "120000" {
			link, err := os.Readlink(filepath.Join(top, path))
			if err != nil {
				return 0, err
			}
			blob, err := command(ctx, r.Run, top, "cat-file", "blob", object)
			if err != nil {
				return 0, err
			}
			if blob != link {
				n++
			}
			continue
		}
		if !info.Mode().IsRegular() {
			n++
			continue
		}
		if now, err = command(ctx, r.Run, top, "hash-object", "--", path); err != nil {
			return 0, err
		}
		if strings.TrimSpace(now) != object {
			n++
		}
	}
	return n, nil
}

// History lists the commit that is checked out and up to n-1 before it, the
// newest first.
func (r *Repo) History(ctx context.Context, n int) ([]string, error) {
	out, err := r.git(ctx, "rev-list", "--max-count="+strconv.Itoa(n), "HEAD")
	return strings.Fields(out), err
}

// Tracked lists the files Git tracks at or under path, both relative to Dir.
func (r *Repo) Tracked(ctx context.Context, path string) ([]string, error) {
	out, err := r.git(ctx, "ls-files", "-z", "--", path)
	if err != nil {
		return nil, err
	}
	return fields(out), nil
}

// Untracked are the paths, of those a commit adds as files (from the top of
// the repository), where the checkout has something Git does not track in
// the way: a file there, a directory there with files in it, or a file
// where the path has a directory. Bringing the checkout up to the commit
// stops there (FastForward), for a file Git ignores as well. Each is named
// by the path in Git, never by what the checkout has under it: a value from
// an env file can name that (R27).
func (r *Repo) Untracked(ctx context.Context, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	// The paths are literal (GIT_LITERAL_PATHSPECS), so they are read from
	// the top.
	top, err := r.Top(ctx)
	if err != nil {
		return nil, err
	}
	added := map[string]bool{}
	for _, p := range paths {
		added[p] = true
	}
	// The directories the paths are in that the checkout has as something
	// else.
	notDir, looked := map[string]bool{}, map[string]bool{}
	specs := slices.Clone(paths)
	for _, p := range paths {
		for d := filepath.ToSlash(filepath.Dir(p)); d != "." && d != "/" && !looked[d]; d = filepath.ToSlash(filepath.Dir(d)) {
			looked[d] = true
			if info, err := os.Lstat(filepath.Join(top, filepath.FromSlash(d))); err == nil && !info.IsDir() {
				notDir[d] = true
				specs = append(specs, d)
			}
		}
	}
	in := map[string]bool{}
	for chunk := range slices.Chunk(specs, 200) {
		text, err := command(ctx, r.Run, top, slices.Concat([]string{"ls-files", "--others", "-z", "--"}, chunk)...)
		if err != nil {
			return nil, err
		}
		for _, f := range fields(text) {
			if added[f] || notDir[f] {
				in[f] = true
				continue
			}
			// A file under a path Git adds as a file: the path is named.
			for d := filepath.ToSlash(filepath.Dir(f)); d != "." && d != "/"; d = filepath.ToSlash(filepath.Dir(d)) {
				if added[d] {
					in[d] = true
					break
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(in)), nil
}

// GitDir is the absolute path of the checkout's .git directory.
func (r *Repo) GitDir(ctx context.Context) (string, error) {
	out, err := r.git(ctx, "rev-parse", "--absolute-git-dir")
	return strings.TrimSpace(out), err
}

// Show returns a file of a commit by its path from the top of the
// repository, and false when the commit has no such file.
func (r *Repo) Show(ctx context.Context, commit, path string) ([]byte, bool, error) {
	return show(ctx, r.Run, r.Dir, commit, path)
}

func show(ctx context.Context, run run.Func, dir, commit, path string) ([]byte, bool, error) {
	out, err := command(ctx, run, dir, "ls-tree", "-z", "--full-tree", "--name-only", commit, "--", path)
	if err != nil {
		return nil, false, err
	}
	if !slices.Contains(fields(out), path) {
		return nil, false, nil
	}
	out, err = command(ctx, run, dir, "cat-file", "blob", commit+":"+path)
	return []byte(out), err == nil, err
}

// Bring fetches commit, the tip of branch, into the checkout from the
// repository at from: the agent's own copy, so the checkout's remote and the
// key it needs stay a person's. It moves no branch and changes no file.
func (r *Repo) Bring(ctx context.Context, from, branch, commit string) error {
	if _, err := r.git(ctx, "fetch", "--quiet", "--no-tags", from, "refs/heads/"+branch); err != nil {
		return err
	}
	got, err := r.git(ctx, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(got) != commit {
		return fmt.Errorf("%s moved on to %s while the sync started", branch, strings.TrimSpace(got))
	}
	return nil
}

// FastForward brings the branch that is checked out forward to commit, which
// Bring fetched. The checkout's remote-tracking branch for it moves too, when
// that remote is url and it is a fast-forward, so the checkout looks as it
// would after a pull.
func (r *Repo) FastForward(ctx context.Context, branch, commit, url string) error {
	// Git would overwrite an ignored file, such as the host's .env, with one a
	// commit adds by the same name; this way the merge stops instead.
	if _, err := r.git(ctx, "merge", "--ff-only", "--no-overwrite-ignore", "--quiet", commit); err != nil {
		return err
	}
	up, err := r.git(ctx, "rev-parse", "--symbolic-full-name", "@{upstream}")
	ref := strings.TrimSpace(up)
	remote, ok := strings.CutPrefix(strings.TrimSuffix(ref, "/"+branch), "refs/remotes/")
	if err != nil || !ok || !strings.HasSuffix(ref, "/"+branch) {
		return nil
	}
	// The upstream can be another repository than the one followed.
	if got, err := r.git(ctx, "remote", "get-url", remote); err != nil || strings.TrimSpace(got) != url {
		return nil
	}
	old, err := r.git(ctx, "rev-parse", "--verify", ref)
	if old = strings.TrimSpace(old); err == nil && old != commit {
		if _, err := r.git(ctx, "merge-base", "--is-ancestor", old, commit); err == nil {
			// The old value makes it fail if a fetch moved it meanwhile,
			// which leaves it as that fetch did.
			r.git(ctx, "update-ref", ref, commit, old)
		}
	}
	return nil
}
