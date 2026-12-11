package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/run"
)

// Source is the agent's own copy of the repository. Fetching into it shows
// what Git has that the checkout does not, and leaves the checkout alone.
type Source struct {
	// Dir is the agent's data directory. The copy is in it, with a note of
	// the last fetch beside it.
	Dir string
	// URL and Branch are what is followed.
	URL, Branch string
	Run         run.Func
}

// Fetched is how the last fetch went.
type Fetched struct {
	// Tried is when it started, and At when one last worked; both are zero
	// before the first.
	Tried time.Time `json:"tried,omitzero"`
	At    time.Time `json:"at,omitzero"`
	// Err is why the last one failed.
	Err string `json:"error,omitempty"`
}

// Commit is one commit.
type Commit struct {
	ID      string    `json:"id"`
	Author  string    `json:"author"`
	Time    time.Time `json:"time"`
	Subject string    `json:"subject"`
}

// Pending is what changed at some paths between the checkout and Git.
type Pending struct {
	// Commits are the newest first.
	Commits []Commit `json:"commits,omitempty"`
	Files   []string `json:"files"`
	// Elsewhere is how many more changed at paths that are only counted: a
	// value from an .env file can pick them (R27). A diff is of the Files.
	Elsewhere int `json:"elsewhere,omitempty"`
}

func (s *Source) copyDir() string { return filepath.Join(s.Dir, "repo.git") }

// CopyDir is where the copy is, for a checkout to fetch from.
func (s *Source) CopyDir() string { return s.copyDir() }

// Show returns a file of a commit by its path from the top of the
// repository, and false when the commit has no such file.
func (s *Source) Show(ctx context.Context, commit, path string) ([]byte, bool, error) {
	return show(ctx, s.Run, s.copyDir(), commit, path)
}
func (s *Source) noteFile() string { return filepath.Join(s.Dir, "fetched.json") }
func (s *Source) ref() string      { return "refs/heads/" + s.Branch }

func (s *Source) git(ctx context.Context, args ...string) (string, error) {
	return command(ctx, s.Run, s.copyDir(), args...)
}

// Fetch brings the copy up to date and notes how it went.
func (s *Source) Fetch(ctx context.Context) error {
	note, err := s.Fetched()
	if err != nil {
		note = Fetched{}
	}
	note.Tried, note.Err = time.Now().UTC(), ""
	if err = s.fetch(ctx); err != nil {
		note.Err = err.Error()
	} else {
		note.At = note.Tried
	}
	return errors.Join(err, s.write(note))
}

func (s *Source) fetch(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(s.copyDir(), "HEAD")); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(s.copyDir(), 0o700); err != nil {
			return err
		}
		if _, err := s.git(ctx, "init", "--quiet", "--bare", "."); err != nil {
			return err
		}
	}
	_, err := s.git(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", s.URL, "+"+s.ref()+":"+s.ref())
	return err
}

// write replaces the note in one step, so a status read at the same time
// finds the old one or the new one.
func (s *Source) write(note Fetched) error {
	data, err := json.Marshal(note)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, ".fetched-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.noteFile())
}

// Fetched returns how the last fetch went, by this process or another.
func (s *Source) Fetched() (Fetched, error) {
	var note Fetched
	data, err := os.ReadFile(s.noteFile())
	if errors.Is(err, fs.ErrNotExist) {
		return note, nil
	}
	if err != nil {
		return note, err
	}
	if err := json.Unmarshal(data, &note); err != nil {
		return Fetched{}, fmt.Errorf("%s: %w", s.noteFile(), err)
	}
	return note, nil
}

// Tip is the commit the branch was at when it was last fetched.
func (s *Source) Tip(ctx context.Context) (string, error) {
	out, err := s.git(ctx, "rev-parse", "--verify", "--end-of-options", s.ref()+"^{commit}")
	return strings.TrimSpace(out), err
}

// Has reports whether the copy has a commit, on the branch or not.
func (s *Source) Has(ctx context.Context, commit string) bool {
	_, err := s.git(ctx, "cat-file", "-e", commit+"^{commit}")
	return err == nil
}

// Contains reports whether commit is in the history of tip.
func (s *Source) Contains(ctx context.Context, tip, commit string) bool {
	_, err := s.git(ctx, "merge-base", "--is-ancestor", commit, tip)
	return err == nil
}

// Count is how many commits tip has that from does not.
func (s *Source) Count(ctx context.Context, from, tip string) (int, error) {
	out, err := s.git(ctx, "rev-list", "--count", from+".."+tip)
	if err != nil {
		return 0, err
	}
	var n int
	_, err = fmt.Sscan(out, &n)
	return n, err
}

// Pending returns what changed at paths from one commit to another: the
// files by name, and how many there are at the paths only counted, which can
// be under the others. The paths are from the top of the repository.
func (s *Source) Pending(ctx context.Context, from, tip string, paths, counted []string) (Pending, error) {
	var p Pending
	changed := func(paths []string) ([]string, error) {
		out, err := s.git(ctx, slices.Concat([]string{"diff", "--name-only", "--no-renames", "-z", from, tip, "--"}, paths)...)
		return fields(out), err
	}
	files, err := changed(paths)
	if err != nil {
		return p, err
	}
	// A counted path inside a named one takes what is under it out of the
	// names.
	var inside []string
	for _, c := range counted {
		if slices.ContainsFunc(paths, func(n string) bool { return strings.HasPrefix(c, n+"/") }) {
			inside = append(inside, c)
		}
	}
	for _, f := range files {
		if !slices.ContainsFunc(inside, func(dir string) bool { return f == dir || strings.HasPrefix(f, dir+"/") }) {
			p.Files = append(p.Files, f)
		}
	}
	if len(counted) > 0 {
		// Without a path, git diff would look at the whole tree.
		others, err := changed(counted)
		if err != nil {
			return p, err
		}
		for _, f := range others {
			if !slices.Contains(p.Files, f) {
				p.Elsewhere++
			}
		}
	}
	if len(p.Files) == 0 && p.Elsewhere == 0 {
		return p, nil
	}
	out, err := s.git(ctx, slices.Concat([]string{"log", "-z", "--format=%H%x1f%an%x1f%cI%x1f%s", from + ".." + tip, "--"}, paths, counted)...)
	if err != nil {
		return p, err
	}
	for _, line := range fields(out) {
		f := strings.SplitN(line, "\x1f", 4)
		if len(f) != 4 {
			return p, fmt.Errorf("git log printed %q", line)
		}
		at, err := time.Parse(time.RFC3339, f[2])
		if err != nil {
			return p, err
		}
		p.Commits = append(p.Commits, Commit{ID: f[0], Author: f[1], Time: at, Subject: f[3]})
	}
	return p, nil
}

// Diff is the text of what changed at paths, such as the Files of a Pending.
// No path is no text, not the whole tree.
func (s *Source) Diff(ctx context.Context, from, tip string, paths []string) (string, error) {
	if len(paths) == 0 {
		return "", nil
	}
	return s.git(ctx, slices.Concat([]string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", from, tip, "--"}, paths)...)
}

// Files lists the files of a commit at or under path, from the top of the
// repository.
func (s *Source) Files(ctx context.Context, commit, path string) ([]string, error) {
	args := []string{"ls-tree", "-r", "-z", "--full-tree", "--name-only", commit}
	if path != "" {
		args = append(args, "--", path)
	}
	out, err := s.git(ctx, args...)
	return fields(out), err
}

func fields(s string) []string {
	return strings.FieldsFunc(s, func(c rune) bool { return c == 0 })
}
