package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
)

type command = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error)

// wrap puts f around every command of Compose.
func (f *follower) wrap(with func(run command) command) {
	f.api.agent.compose.Run = with(f.api.agent.compose.Run)
}

// slow makes Compose wait until the returned func is called.
func (f *follower) slow() (release func()) {
	gate := make(chan struct{})
	f.wrap(func(run command) command {
		return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			<-gate
			return run(ctx, dir, env, name, args...)
		}
	})
	return sync.OnceFunc(func() { close(gate) })
}

// ask asks for the current report and tells whether it waited for Compose.
func ask(f *follower, last bool, release func()) (r protocol.Report, waited bool) {
	got := make(chan protocol.Report, 1)
	go func() {
		r, _ := f.api.current(context.Background(), last)
		got <- r
	}()
	select {
	case r = <-got:
		return r, false
	case <-time.After(60 * time.Millisecond):
		release()
		return <-got, true
	}
}

// age makes the last report by older.
func (s *API) age(by time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last.at = s.last.at.Add(-by)
}

func TestCurrent(t *testing.T) {
	for name, c := range map[string]struct {
		last, waits bool
		set         func(*API)
	}{
		"a page opens":               {true, false, func(*API) {}},
		"a page goes on":             {false, true, func(*API) {}},
		"no report yet":              {true, true, func(s *API) { s.last = reading{} }},
		"a sync started or ended":    {true, true, func(s *API) { s.changes.Add(1) }},
		"the last report is too old": {true, true, func(s *API) { s.age(keep) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFollower(t)
			first, _ := f.report()
			release := f.slow()
			defer release()
			f.api.age(fresh)
			c.set(f.api)
			r, waited := ask(f, c.last, release)
			if waited != c.waits || r.Time.Equal(first.Time) == c.waits || len(r.Stacks) != len(first.Stacks) {
				t.Errorf("waited %v, %v after %v", waited, r.Time, first.Time)
			}
		})
	}
}

// A sync that ends while a report is worked out has it worked out again, so
// the state in it is not the one from before.
func TestReportOverTheEndOfASync(t *testing.T) {
	f := newFollower(t)
	var ended atomic.Bool
	f.wrap(func(run command) command {
		return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			out, stderr, err := run(ctx, dir, env, name, args...)
			if slices.Contains(args, "--hash") && !ended.Swap(true) {
				// Compose was read as it was; now the sync ends.
				f.api.mark(nil)
				return []byte("web other\n"), stderr, err
			}
			return out, stderr, err
		}
	})
	f.api.running.Store(&history.Run{Stack: "50-apps", Result: history.Running})
	r, err := f.api.current(context.Background(), false)
	if err != nil || r.Syncing != nil {
		t.Fatalf("syncing %v, %v", r.Syncing, err)
	}
	for _, st := range r.Stacks {
		if st.Sync != "Synced" {
			t.Errorf("%s is %s, as it was before the sync ended", st.Name, st.Sync)
		}
	}
}

// A report that a change cut into every time is none, for a page as for one
// who decides by it, and the next one is worked out anew.
func TestReportOverChangesWithoutEnd(t *testing.T) {
	f := newFollower(t)
	busy := true
	f.wrap(func(run command) command {
		return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			if busy {
				f.api.changes.Add(1)
			}
			return run(ctx, dir, env, name, args...)
		}
	})
	if r, err := f.api.report(); !errors.Is(err, errChanging) || len(r.Stacks) != 0 {
		t.Errorf("report: %d stacks, %v", len(r.Stacks), err)
	}
	if _, err := f.api.current(context.Background(), true); !errors.Is(err, errChanging) {
		t.Errorf("current: %v", err)
	}
	f.api.watch()
	if n := len(f.api.teller.kept); n != 0 {
		t.Errorf("%d messages tell of a state that only changed", n)
	}
	busy = false
	if r, err := f.api.current(context.Background(), true); err != nil || len(r.Stacks) != len(stacks) {
		t.Errorf("after the changes: %d stacks, %v", len(r.Stacks), err)
	}
}

// A sync that begins while the look for drift reads the state leaves it
// without a word: containers come and go in a sync.
func TestWatchOverTheStartOfASync(t *testing.T) {
	w := newWatcher(t)
	w.setLabel("50-apps", "other")
	w.polls(1)
	var began atomic.Bool
	w.wrap(func(run command) command {
		return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			if slices.Contains(args, "--hash") && !began.Swap(true) {
				w.api.mark(&history.Run{Stack: "50-apps", Result: history.Running})
			}
			return run(ctx, dir, env, name, args...)
		}
	})
	n := len(w.api.teller.kept)
	w.api.watch()
	if got := w.api.teller.kept[n:]; !began.Load() || len(got) != 0 {
		t.Errorf("began %v, told %+v", began.Load(), got)
	}
	w.api.mark(nil)
	w.api.watch()
	if len(w.api.teller.kept) == n {
		t.Error("nothing is told after the sync either")
	}
}

// Who decides by a report gets one that began after they asked, and leaves the
// last one to the pages that open meanwhile.
func TestReportNow(t *testing.T) {
	f := newFollower(t)
	f.report()
	begun, gate := make(chan struct{}, 100), make(chan struct{})
	f.wrap(func(run command) command {
		return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			if slices.Contains(args, "version") {
				begun <- struct{}{}
				<-gate
			}
			return run(ctx, dir, env, name, args...)
		}
	})
	f.api.age(fresh)
	first := make(chan error)
	go func() { _, err := f.api.report(); first <- err }()
	<-begun
	asked := time.Now()
	second := make(chan protocol.Report)
	go func() { r, _ := f.api.reportNow(); second <- r }()
	if r, waited := ask(f, true, func() {}); waited || len(r.Stacks) != len(stacks) {
		t.Errorf("a page that opens waited %v, %d stacks", waited, len(r.Stacks))
	}
	close(gate)
	if err := <-first; err != nil {
		t.Error(err)
	}
	if r := <-second; r.Time.Before(asked) || len(r.Stacks) != len(stacks) {
		t.Errorf("a report from %v for who asked at %v", r.Time, asked)
	}
	if n := len(begun); n != 1 {
		t.Errorf("%d more reports were worked out, want 1", n)
	}
}

// Who gives up does not wait for the report, which goes on for the others.
func TestGivingUpOnAReport(t *testing.T) {
	f := newFollower(t)
	release := f.slow()
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	left := make(chan error)
	for range 10 {
		go func() { _, err := f.api.current(ctx, true); left <- err }()
	}
	stays := make(chan int)
	go func() { r, _ := f.api.current(context.Background(), true); stays <- len(r.Stacks) }()
	cancel()
	for range 10 {
		select {
		case err := <-left:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("gave up with %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("still waits for the report")
		}
	}
	release()
	if n := <-stays; n != len(stacks) {
		t.Errorf("the one who stayed got %d stacks", n)
	}
}

// The stacks are read side by side: each waits here until the other is at it.
// They keep their order, and what is wrong with one stays with it.
func TestStacksAreReadSideBySide(t *testing.T) {
	f := newFollower(t)
	f.broken["10-edge"] = true
	var both sync.WaitGroup
	both.Add(len(stacks))
	var once [2]sync.Once
	f.wrap(func(run command) command {
		return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			for i, st := range stacks {
				if len(args) > 2 && strings.Contains(args[2], "/"+st+"/") {
					once[i].Do(func() {
						both.Done()
						met := make(chan struct{})
						go func() { both.Wait(); close(met) }()
						select {
						case <-met:
						case <-time.After(5 * time.Second):
							t.Errorf("%s was read alone", st)
						}
					})
				}
			}
			return run(ctx, dir, env, name, args...)
		}
	})
	r, _ := f.report()
	if len(r.Stacks) != 2 || r.Stacks[0].Name != stacks[0] || r.Stacks[1].Name != stacks[1] {
		t.Fatalf("stacks: %+v", r.Stacks)
	}
	if r.Stacks[0].Err == "" || r.Stacks[1].Err != "" || r.Stacks[1].Sync != "Synced" {
		t.Errorf("stacks: %+v", r.Stacks)
	}
}

// No stack is started on once the time for the report is up.
func TestStatusStopsWithItsContext(t *testing.T) {
	f := newFollower(t)
	ctx, cancel := context.WithCancel(context.Background())
	var configs atomic.Int32
	f.wrap(func(run command) command {
		return func(c context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			if slices.Contains(args, "version") {
				cancel()
			}
			if len(args) > 2 && strings.Contains(args[2], "/") {
				configs.Add(1)
			}
			return run(context.WithoutCancel(c), dir, env, name, args...)
		}
	})
	if _, err := f.api.agent.Status(ctx); err == nil || configs.Load() != 0 {
		t.Error(fmt.Sprint(err, ", stacks read: ", configs.Load()))
	}
}
