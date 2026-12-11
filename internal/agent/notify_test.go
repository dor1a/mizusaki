package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/notify"
	"github.com/dor1a/mizusaki/internal/status"
)

func TestStep(t *testing.T) {
	w := func(kind string, seen int, told string) *history.Watch {
		return &history.Watch{Kind: kind, Seen: seen, Told: told}
	}
	for _, c := range []struct {
		name string
		was  *history.Watch
		kind string
		want *history.Watch
		say  say
	}{
		{"nothing, still", nil, "", nil, sayNothing},
		{"first look", nil, kindDrifted, w(kindDrifted, 1, ""), sayNothing},
		{"second look", w(kindDrifted, 1, ""), kindDrifted, w(kindDrifted, 2, kindDrifted), sayWrong},
		{"told, still", w(kindDrifted, 2, kindDrifted), kindDrifted, w(kindDrifted, 2, kindDrifted), sayNothing},
		{"right before it was told", w(kindDrifted, 1, ""), "", nil, sayNothing},
		{"right after it was told", w(kindDrifted, 2, kindDrifted), "", nil, sayRight},
		{"wrong another way", w(kindDrifted, 2, kindDrifted), kindUnhealthy, w(kindUnhealthy, 1, kindDrifted), sayNothing},
		{"the other way, told", w(kindUnhealthy, 1, kindDrifted), kindUnhealthy, w(kindUnhealthy, 2, kindUnhealthy), sayWrong},
		{"right after another way, untold", w(kindUnhealthy, 1, kindDrifted), "", nil, sayRight},
		{"back to what was told", w(kindUnhealthy, 1, kindDrifted), kindDrifted, w(kindDrifted, 1, kindDrifted), sayNothing},
	} {
		got, say := step(c.was, c.kind)
		if !sameWatch(got, c.want) || say != c.say {
			t.Errorf("%s: %+v, %d", c.name, got, say)
		}
	}
}

func TestSyncMessage(t *testing.T) {
	at := time.Date(2026, 12, 11, 1, 2, 3, 0, time.UTC)
	auto := history.Run{Stack: "50-apps", User: AutoUser, Auto: true, From: "a", To: "b", Target: "b", Result: history.Succeeded, Finished: at}
	commits := []git.Commit{{ID: "0123456789", Author: "Ann", Subject: "feat: *bold* @everyone"}}
	with := func(f func(*history.Run)) history.Run {
		run := auto
		f(&run)
		return run
	}
	for _, c := range []struct {
		name  string
		run   history.Run
		title string
		color int
		has   []string
	}{
		{"automatic, a new commit", with(func(r *history.Run) { r.Recreated = []string{"web"} }), "h1/50-apps synced", colorGood,
			[]string{"`0123456` feat: \\*bold\\* @everyone (Ann)", "Recreated: web", "automatic sync"}},
		{"automatic, healed", with(func(r *history.Run) { r.From = "b"; r.Recreated = []string{"web"} }), "h1/50-apps synced", colorGood, []string{"Recreated: web"}},
		{"automatic, a new commit, nothing recreated", with(func(r *history.Run) { r.Result = history.Unchanged }), "h1/50-apps synced", colorGood, []string{"`0123456`"}},
		{"automatic, nothing to do", with(func(r *history.Run) { r.From, r.Result = "b", history.Unchanged }), "", 0, nil},
		{"manual, worked", with(func(r *history.Run) { r.Auto, r.User = false, "dor1" }), "", 0, nil},
		{"manual, failed", with(func(r *history.Run) {
			r.Auto, r.User, r.Result, r.Err = false, "dor1", history.Failed, "Git has no h1/50-apps any more"
		}),
			"h1/50-apps: the sync failed", colorBad, []string{"Git has no h1/50-apps any more", "sync asked for by dor1"}},
		{"automatic, unsettled", with(func(r *history.Run) { r.Unsettled = true }), "h1/50-apps is still not as Git has it after a sync", colorWarn, nil},
		{"running", with(func(r *history.Run) { r.Result = history.Running }), "", 0, nil},
	} {
		e, ok := syncMessage(c.run, "h1", commits)
		if ok != (c.title != "") || e.Title != c.title || e.Color != c.color {
			t.Errorf("%s: %v, %+v", c.name, ok, e)
			continue
		}
		text := e.Description
		if e.Footer != nil {
			text += "\n" + e.Footer.Text
		}
		for _, want := range c.has {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q in %q", c.name, want, text)
			}
		}
		if ok && e.Timestamp != "2026-12-11T01:02:03Z" {
			t.Errorf("%s: at %s", c.name, e.Timestamp)
		}
	}
	many := make([]git.Commit, 12)
	if e, _ := syncMessage(auto, "h1", many); !strings.Contains(e.Description, "and 4 more") {
		t.Errorf("a long list: %q", e.Description)
	}
}

func TestWrong(t *testing.T) {
	const tip = "b"
	broken := []status.Service{{Name: "web", Sync: status.OutOfSync, Health: status.Degraded, Why: []string{"exited with code 1"}},
		{Name: "worker", Sync: status.Synced, Health: status.Progressing, Why: []string{"up for 3s"}}}
	failed := &history.Run{Target: tip, Result: history.Failed}
	for _, c := range []struct {
		name string
		st   status.Stack
		kind string
		hold bool
	}{
		{"fine", status.Stack{Sync: status.Synced, Health: status.Healthy}, "", false},
		{"starting", status.Stack{Sync: status.Synced, Health: status.Progressing}, "", false},
		{"new in Git", status.Stack{Sync: status.OutOfSync, Health: status.Missing, New: true}, "", true},
		{"Git has more", status.Stack{Sync: status.OutOfSync, Health: status.Healthy, Pending: &git.Pending{Files: []string{"x"}}}, "", true},
		{"Git has more, and down", status.Stack{Sync: status.OutOfSync, Health: status.Degraded, Services: broken, Pending: &git.Pending{Files: []string{"x"}}}, kindUnhealthy, false},
		{"changed on the host", status.Stack{Name: "50-apps", Sync: status.OutOfSync, Health: status.Healthy, Services: broken}, kindDrifted, false},
		{"changed, auto and not healed", status.Stack{Name: "50-apps", Sync: status.OutOfSync, Health: status.Healthy, Auto: true}, kindDrifted, false},
		{"a sync of this commit failed", status.Stack{Name: "50-apps", Sync: status.OutOfSync, Health: status.Healthy, Last: failed}, "", true},
		{"a sync of this commit failed, and down", status.Stack{Name: "50-apps", Sync: status.Synced, Health: status.Missing, Last: failed}, "", true},
		{"a sync of this commit failed, unreadable", status.Stack{Name: "50-apps", Sync: status.Unknown, Last: failed}, "", true},
		{"a sync of this commit failed, fixed by hand", status.Stack{Name: "50-apps", Sync: status.Synced, Health: status.Healthy, Last: failed}, "", false},
		{"a sync of an older commit failed", status.Stack{Name: "50-apps", Sync: status.OutOfSync, Health: status.Healthy,
			Last: &history.Run{Target: "a", Result: history.Failed}}, kindDrifted, false},
		{"a sync of this commit left it so", status.Stack{Name: "50-apps", Sync: status.OutOfSync, Health: status.Healthy,
			Last: &history.Run{Target: tip, Result: history.Succeeded, Unsettled: true}}, "", true},
		{"down", status.Stack{Sync: status.Synced, Health: status.Degraded, Services: broken}, kindUnhealthy, false},
		{"gone", status.Stack{Sync: status.OutOfSync, Health: status.Missing}, kindUnhealthy, false},
		{"unreadable", status.Stack{Sync: status.Unknown, Err: "no value for TOKEN"}, kindUnknown, false},
	} {
		// held as it is when Git has had nothing since a sync of tip;
		// TestWatchFailedThenAnother has the rest.
		l := c.st.Last
		held := l != nil && l.Target == tip && (l.Result == history.Failed || l.Unsettled)
		kind, why, hold := wrong(c.st, held)
		if kind != c.kind || hold != c.hold {
			t.Errorf("%s: %q, hold %v", c.name, kind, hold)
		}
		if kind != "" && c.st.Services != nil {
			if len(why) != 1 || why[0] != "web: exited with code 1" {
				t.Errorf("%s: why %q", c.name, why)
			}
		}
	}
}

// told takes the messages waiting to be sent.
func told(api *API) []notify.Embed {
	var list []notify.Embed
	for {
		select {
		case q := <-api.teller.queue:
			list = append(list, q.e)
		default:
			return list
		}
	}
}

func listening(f *follower, api *API) {
	api.teller = &teller{queue: make(chan queued, maxQueue), web: "https://cd.example.com/apps/h1", next: 1,
		post: func(context.Context, notify.Embed) error { return nil }}
}

// TestWatchTells has a container go and come back, with a restart between.
func TestWatchTells(t *testing.T) {
	f := newFollower(t)
	listening(f, f.api)
	f.api.watch()
	if got := told(f.api); len(got) != 0 {
		t.Fatalf("all is well: %+v", got)
	}
	f.gone["50-apps"] = true
	f.api.watch()
	if got := told(f.api); len(got) != 0 {
		t.Fatalf("one look: %+v", got)
	}
	f.api.watch()
	got := told(f.api)
	if len(got) != 1 || got[0].Title != "h1/50-apps is unhealthy" || got[0].URL != "https://cd.example.com/apps/h1/50-apps" ||
		!strings.Contains(got[0].Description, "web:") {
		t.Fatalf("two looks: %+v", got)
	}
	f.api.watch()
	if got := told(f.api); len(got) != 0 {
		t.Fatalf("told once: %+v", got)
	}

	// A restart neither repeats it nor forgets it.
	again, err := NewAPI(f.api.agent, Config{Poll: time.Hour}, strings.Repeat("t", 32), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	listening(f, again)
	again.watch()
	if got := told(again); len(got) != 0 {
		t.Fatalf("after a restart: %+v", got)
	}
	delete(f.gone, "50-apps")
	again.watch()
	if got := told(again); len(got) != 1 || got[0].Title != "h1/50-apps is healthy again" || got[0].Color != colorGood {
		t.Fatalf("back: %+v", got)
	}
}

// TestTellSync has the agent sync a commit on its own and say so.
func TestTellSync(t *testing.T) {
	f := newFollower(t)
	f.commit(f.upstream, map[string]string{".cd/mizusaki.json": `{"auto": ["h1/50-apps"]}`})
	f.api.fetch(context.Background())
	f.api.auto(context.Background())
	listening(f, f.api)
	f.commit(f.upstream, map[string]string{"h1/50-apps/docker-compose.yml": "b\n"})
	f.api.fetch(context.Background())
	f.api.auto(context.Background())
	got := told(f.api)
	if len(got) != 1 || got[0].Title != "h1/50-apps synced" || !strings.Contains(got[0].Description, "change (t)") || got[0].Footer.Text != "automatic sync" {
		t.Fatalf("got %+v", got)
	}
}
