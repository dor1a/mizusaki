// Package git reads a checkout without writing to it.
package git

import (
	"context"
	"os"
	"path/filepath"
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
	Commit string
	// Branch and Upstream are "" on a detached HEAD, and Upstream also when
	// the branch follows none.
	Branch, Upstream string
	Behind           int
	// Fetched is when the checkout last fetched, zero when it never did.
	Fetched time.Time
	// Changed counts the tracked files with changes that are not committed.
	Changed int
}

func (r *Repo) git(ctx context.Context, args ...string) (string, error) {
	// The clone may belong to another user than the agent's. Without the
	// optional locks, git status leaves the index alone.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=/", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"}
	args = append([]string{"-c", "safe.directory=*", "-c", "core.fsmonitor=false", "--literal-pathspecs"}, args...)
	out, _, err := r.Run(ctx, r.Dir, env, "git", args...)
	return string(out), err
}

// Checkout reads the state of the whole checkout.
func (r *Repo) Checkout(ctx context.Context) (Checkout, error) {
	head, err := r.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return Checkout{}, err
	}
	c := Checkout{Commit: strings.TrimSpace(head)}
	changed, err := r.git(ctx, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return Checkout{}, err
	}
	c.Changed = strings.Count(changed, "\n")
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

// Tracked lists the files Git tracks at or under path, both relative to Dir.
func (r *Repo) Tracked(ctx context.Context, path string) ([]string, error) {
	out, err := r.git(ctx, "ls-files", "-z", "--", path)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(out, func(c rune) bool { return c == 0 }), nil
}
