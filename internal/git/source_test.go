package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/run"
)

// work is a clone someone commits in, with the repository it sends to.
type work struct {
	t         *testing.T
	dir, bare string
}

func newWork(t *testing.T) *work {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	w := &work{t: t, dir: filepath.Join(t.TempDir(), "work"), bare: filepath.Join(t.TempDir(), "repo.git")}
	w.run(t.TempDir(), "init", "-q", "--bare", "-b", "main", w.bare)
	w.run(t.TempDir(), "init", "-q", "-b", "main", w.dir)
	return w
}

func (w *work) run(dir string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Ann", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=Ann", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %q: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes files, "" deleting one, and sends the commit to the
// repository.
func (w *work) commit(message string, files map[string]string) string {
	w.t.Helper()
	for name, text := range files {
		path := filepath.Join(w.dir, name)
		if text == "" {
			if err := os.Remove(path); err != nil {
				w.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			w.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			w.t.Fatal(err)
		}
	}
	w.run(w.dir, "add", "-A")
	w.run(w.dir, "commit", "-qm", message)
	w.run(w.dir, "push", "-qf", w.bare, "main")
	return w.run(w.dir, "rev-parse", "HEAD")
}

func TestSource(t *testing.T) {
	w := newWork(t)
	ctx := context.Background()
	s := &Source{Dir: t.TempDir(), URL: w.bare, Branch: "main", Run: run.Command}
	if note, err := s.Fetched(); err != nil || !note.At.IsZero() {
		t.Errorf("before the first fetch: %+v, %v", note, err)
	}
	fetch := func() Fetched {
		t.Helper()
		if err := s.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		note, err := s.Fetched()
		if err != nil || note.At.IsZero() || note.Err != "" {
			t.Fatalf("%+v, %v", note, err)
		}
		return note
	}

	first := w.commit("one", map[string]string{"h1/50-apps/docker-compose.yml": "a\n", "h1/10-edge/docker-compose.yml": "a\n", "h1/50-apps/old": "x\n"})
	fetch()
	w.commit("two\n\nwith a body", map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	w.commit("edge", map[string]string{"h1/10-edge/docker-compose.yml": "b\n", "h1/50-apps-more/x": "x\n"})
	last := w.commit("three", map[string]string{"h1/50-apps/old": "", "h1/50-apps/a b": "new\n"})
	if tip, err := s.Tip(ctx); err != nil || tip != first {
		t.Errorf("before the second fetch the tip is %q, %v", tip, err)
	}
	if s.Has(ctx, last) {
		t.Error("it has a commit it has not fetched")
	}
	good := fetch()
	if tip, err := s.Tip(ctx); err != nil || tip != last {
		t.Errorf("tip %q, %v", tip, err)
	}
	if n, err := s.Count(ctx, first, last); err != nil || n != 3 {
		t.Errorf("count %d, %v", n, err)
	}
	if !s.Contains(ctx, last, first) || s.Contains(ctx, first, last) {
		t.Error("Contains has it the wrong way round")
	}

	// Only this stack's changes, not those of one whose name starts the same.
	p, err := s.Pending(ctx, first, last, []string{"h1/50-apps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"h1/50-apps/a b", "h1/50-apps/docker-compose.yml", "h1/50-apps/old"}; !reflect.DeepEqual(p.Files, want) {
		t.Errorf("files %q", p.Files)
	}
	if len(p.Commits) != 2 || p.Commits[0].ID != last || p.Commits[1].Subject != "two" || p.Commits[1].Author != "Ann" || p.Commits[1].Time.IsZero() {
		t.Errorf("commits %+v", p.Commits)
	}
	if p, err := s.Pending(ctx, first, last, []string{"h1/20-none"}, nil); err != nil || len(p.Files)+len(p.Commits)+p.Elsewhere > 0 {
		t.Errorf("a path nothing changed at: %+v, %v", p, err)
	}
	// What changed only at a counted path is not named.
	if p, err := s.Pending(ctx, first, last, []string{"h1/20-none"}, []string{"h1/50-apps"}); err != nil || len(p.Files) > 0 || p.Elsewhere != 3 || len(p.Commits) != 2 {
		t.Errorf("counted: %+v, %v", p, err)
	}
	if p, err := s.Pending(ctx, first, last, []string{"h1/50-apps"}, []string{"h1"}); err != nil || len(p.Files) != 3 || p.Elsewhere != 2 {
		t.Errorf("counted around named: %+v, %v", p, err)
	}
	// A counted path inside a named one is left out of the names.
	if p, err := s.Pending(ctx, first, last, []string{"h1/50-apps"}, []string{"h1/50-apps/old"}); err != nil ||
		!reflect.DeepEqual(p.Files, []string{"h1/50-apps/a b", "h1/50-apps/docker-compose.yml"}) || p.Elsewhere != 1 {
		t.Errorf("counted inside named: %+v, %v", p, err)
	}
	if d, err := s.Diff(ctx, first, last, nil); err != nil || d != "" {
		t.Errorf("a diff of nothing: %q, %v", d, err)
	}
	if p, err := s.Pending(ctx, first, last, []string{"."}, nil); err != nil || len(p.Files) != 5 {
		t.Errorf("the whole repository: %+v, %v", p, err)
	}
	if d, err := s.Diff(ctx, first, last, []string{"h1/10-edge"}); err != nil || !strings.Contains(d, "\n-a\n+b\n") || strings.Contains(d, "50-apps") {
		t.Errorf("diff %q, %v", d, err)
	}
	if files, err := s.Files(ctx, last, "h1/50-apps"); err != nil || !reflect.DeepEqual(files, []string{"h1/50-apps/a b", "h1/50-apps/docker-compose.yml"}) {
		t.Errorf("files of a commit %q, %v", files, err)
	}
	// Each commit asked for once, a short ID and one the copy lacks left out.
	unknown := strings.Repeat("0", len(last))
	found := s.Commits(ctx, []string{last, first, last, first[:7], unknown, "", "--all"})
	if len(found) != 2 || found[last].Subject != "three" || found[last].Author != "Ann" || found[last].Time.IsZero() || found[first].Subject != "one" {
		t.Errorf("commits %+v", found)
	}
	// The message beyond its subject comes along.
	if two := w.run(w.dir, "rev-parse", last+"~2"); s.Commits(ctx, []string{two})[two].Body != "with a body" {
		t.Errorf("the body of a commit: %+v", s.Commits(ctx, []string{two}))
	}
	repo := &Repo{Dir: w.dir, Run: run.Command}
	if found := repo.Commits(ctx, []string{last}); found[last].Subject != "three" {
		t.Errorf("commits of the checkout %+v", found)
	}

	// A branch that was rewritten is followed all the same.
	w.run(w.dir, "reset", "-q", "--hard", first)
	other := w.commit("instead", map[string]string{"h1/50-apps/docker-compose.yml": "c\n"})
	fetch()
	if tip, _ := s.Tip(ctx); tip != other || s.Contains(ctx, other, last) {
		t.Errorf("after a rewrite the tip is %q", tip)
	}

	// A fetch that fails keeps what there was and says since when.
	s.URL = filepath.Join(t.TempDir(), "gone.git")
	if err := s.Fetch(ctx); err == nil {
		t.Error("a repository that is not there: no error")
	}
	note, err := s.Fetched()
	if err != nil || note.Err == "" || note.At.Before(good.At) || !note.Tried.After(note.At) {
		t.Errorf("%+v, %v", note, err)
	}
	if tip, _ := s.Tip(ctx); tip != other {
		t.Errorf("after a failed fetch the tip is %q", tip)
	}
}
