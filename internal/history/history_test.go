package history

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if runs, err := s.Runs("50-apps"); err != nil || runs != nil {
		t.Fatalf("an empty store: %v, %v", runs, err)
	}
	if last, err := s.Last("50-apps"); err != nil || last != nil {
		t.Fatalf("no last: %v, %v", last, err)
	}
	start := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	for i := range Keep + 5 {
		if err := s.Put(Run{ID: fmt.Sprint(i), Stack: "50-apps", User: "u", Started: start.Add(time.Duration(i) * time.Minute), Result: Running}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := s.Runs("50-apps")
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != Keep || runs[0].ID != fmt.Sprint(Keep+4) || runs[Keep-1].ID != "5" {
		t.Fatalf("kept %d, newest %s, oldest %s", len(runs), runs[0].ID, runs[len(runs)-1].ID)
	}

	// Put replaces the run with the same ID where it is.
	runs[3].Result = Succeeded
	if err := s.Put(runs[3]); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Runs("50-apps"); len(got) != Keep || got[3].Result != Succeeded || got[3].ID != runs[3].ID {
		t.Fatalf("replaced: %+v", got[3])
	}

	// Another store on the same directory, as after a restart, marks the
	// ones still running as failed and leaves the others.
	again := &Store{Dir: s.Dir}
	ended, err := again.Interrupted(start.Add(time.Hour))
	if err != nil || len(ended) != Keep-1 || ended[0].Stack != "50-apps" || ended[0].Result != Failed {
		t.Fatalf("ended %+v, %v", ended, err)
	}
	got, _ := again.Runs("50-apps")
	if got[0].Result != Failed || got[0].Err == "" || got[0].Finished.IsZero() || got[3].Result != Succeeded {
		t.Fatalf("after a restart: %+v / %+v", got[0], got[3])
	}

	d := Deployed{Commit: "c", Services: map[string]Service{"web": {Containers: []string{"a1"}, Files: map[string]string{"50-apps/web/a.conf": "s"}}}}
	if err := again.SetDeployed("50-apps", d); err != nil {
		t.Fatal(err)
	}
	have, err := s.Deployed("50-apps")
	if err != nil || have == nil || have.Commit != "c" {
		t.Fatalf("deployed: %+v, %v", have, err)
	}
	if rec, ok := have.Service("web"); !ok || !rec.Has("a1") || rec.Has("b2") {
		t.Fatalf("service record: %+v, %v", rec, ok)
	}
	var none *Deployed
	if _, ok := none.Service("web"); ok {
		t.Fatal("a nil record has a service")
	}
	if runs, _ := s.Runs("50-apps"); len(runs) != Keep {
		t.Fatal("SetDeployed lost the runs")
	}
}

func TestStoreNames(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	for _, name := range []string{"../x", "50-apps/../../x", "apps", "", "5-apps", "50-a/b", "50-apps+qa", "50-"} {
		if err := s.Put(Run{ID: "1", Stack: name}); err == nil || IsName(name) {
			t.Errorf("%q was taken as a stack", name)
		}
	}
	if !IsName("99-wiki.md") || !IsName("50-apps_2") {
		t.Error("a name kept a history for was refused")
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "x.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Dir, "stacks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "stacks", "50-apps.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Runs("50-apps"); err == nil {
		t.Error("a broken file read as none")
	}
	if _, err := s.Interrupted(time.Now()); err == nil {
		t.Error("a broken file went unnoticed")
	}
}

func TestPaused(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if p, err := s.Paused("50-apps"); err != nil || p != nil {
		t.Fatalf("a new stack: %v, %v", p, err)
	}
	at := time.Date(2026, 12, 10, 1, 2, 3, 0, time.UTC)
	if err := s.SetPaused("50-apps", &Pause{User: "dor1", At: at}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(Run{ID: "1", Stack: "50-apps", Result: Succeeded}); err != nil {
		t.Fatal(err)
	}
	// A store opened again, as after a restart, has it.
	again := &Store{Dir: s.Dir}
	p, err := again.Paused("50-apps")
	if err != nil || p == nil || p.User != "dor1" || !p.At.Equal(at) {
		t.Fatalf("after a restart: %+v, %v", p, err)
	}
	if err := again.SetPaused("50-apps", nil); err != nil {
		t.Fatal(err)
	}
	if p, err := s.Paused("50-apps"); err != nil || p != nil {
		t.Errorf("started again: %+v, %v", p, err)
	}
	if runs, _ := s.Runs("50-apps"); len(runs) != 1 {
		t.Errorf("the runs went: %v", runs)
	}
	if err := s.SetPaused("../x", &Pause{}); err == nil {
		t.Error("a name outside the rule was taken")
	}
}

func TestWatched(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if w, err := s.Watched("50-apps"); err != nil || w != nil {
		t.Fatalf("a new stack: %v, %v", w, err)
	}
	if err := s.Put(Run{ID: "1", Stack: "50-apps", Result: Succeeded}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetWatched("50-apps", &Watch{Kind: "drifted", Seen: 2, Told: "drifted"}); err != nil {
		t.Fatal(err)
	}
	again := &Store{Dir: s.Dir}
	if w, err := again.Watched("50-apps"); err != nil || w == nil || *w != (Watch{Kind: "drifted", Seen: 2, Told: "drifted"}) {
		t.Fatalf("after a restart: %+v, %v", w, err)
	}
	if err := again.SetWatched("50-apps", nil); err != nil {
		t.Fatal(err)
	}
	if w, _ := s.Watched("50-apps"); w != nil {
		t.Errorf("cleared: %+v", w)
	}
	if runs, _ := s.Runs("50-apps"); len(runs) != 1 {
		t.Errorf("the runs went: %v", runs)
	}
}

func TestMessages(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if list, err := s.Messages(); err != nil || list != nil {
		t.Fatalf("none yet: %v %v", list, err)
	}
	var list []Message
	for i := range KeepMessages + 5 {
		list = append(list, Message{ID: int64(i + 1), Title: "m", State: Sent})
	}
	if err := s.SetMessages(list); err != nil {
		t.Fatal(err)
	}
	got, err := s.Messages()
	if err != nil || len(got) != KeepMessages || got[0].ID != 6 || got[len(got)-1].ID != KeepMessages+5 {
		t.Errorf("kept %d from %d: %v", len(got), got[0].ID, err)
	}
}

func TestCleared(t *testing.T) {
	s := &Store{Dir: t.TempDir()}
	if id, err := s.Cleared("50-apps"); err != nil || id != "" {
		t.Fatalf("a new stack: %q, %v", id, err)
	}
	if err := s.SetFine("50-apps", "abc"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCleared("50-apps", "r1"); err != nil {
		t.Fatal(err)
	}
	again := &Store{Dir: s.Dir}
	if id, err := again.Cleared("50-apps"); err != nil || id != "r1" {
		t.Errorf("after a restart: %q, %v", id, err)
	}
	if c, _ := again.Fine("50-apps"); c != "abc" {
		t.Errorf("fine went: %q", c)
	}
}

// TestStop has a sync that stopped between two steps get a Failed step of
// its own, and one that stopped in a step have that step Failed.
func TestStop(t *testing.T) {
	now := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	between := Run{Steps: []Step{{Name: StepLock, State: StepDone}}}
	between.Stop(now, "the checkout cannot be read")
	if len(between.Steps) != 2 || between.Steps[1].Name != StepStopped || between.Steps[1].State != StepFailed || between.Steps[1].Err != "the checkout cannot be read" {
		t.Errorf("between steps: %+v", between.Steps)
	}
	in := Run{Steps: []Step{{Name: StepLock, State: StepDone}, {Name: StepFetch, State: StepRunning}}}
	in.Stop(now, "fetching from Git")
	if len(in.Steps) != 2 || in.Steps[1].State != StepFailed || !in.Steps[1].Finished.Equal(now) {
		t.Errorf("in a step: %+v", in.Steps)
	}
	failed := Run{Steps: []Step{{Name: StepFetch, State: StepFailed, Err: "x"}}}
	failed.Stop(now, "x")
	if len(failed.Steps) != 1 {
		t.Errorf("a step failed already: %+v", failed.Steps)
	}
}
