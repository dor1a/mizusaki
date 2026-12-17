package agent

import (
	"testing"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/status"
)

func TestWanted(t *testing.T) {
	const tip = "b"
	base := status.Stack{Name: "50-apps", Sync: status.OutOfSync, Auto: true,
		Services: []status.Service{{Name: "agent", Sync: status.Synced, Protected: true}, {Name: "web", Sync: status.OutOfSync}}}
	protected := []status.Service{{Name: "agent", Sync: status.OutOfSync, Protected: true}, {Name: "web", Sync: status.Synced}}
	with := func(f func(*status.Stack)) status.Stack {
		st := base
		f(&st)
		return st
	}
	last := func(target string, result history.Result, user string) func(*status.Stack) {
		return func(st *status.Stack) { st.Last = &history.Run{Target: target, Result: result, User: user} }
	}
	for _, c := range []struct {
		name string
		st   status.Stack
		want bool
	}{
		{"out of sync", base, true},
		{"not auto", with(func(st *status.Stack) { st.Auto = false }), false},
		{"manual only", with(func(st *status.Stack) { st.Manual = true }), false},
		{"protected whole", with(func(st *status.Stack) { st.Services = st.Services[:1] }), false},
		// What differs in a protected service waits for a person (R58), and
		// what Git has for the others does not.
		{"a protected service alone differs", with(func(st *status.Stack) { st.Services = protected }), false},
		{"a protected service differs, and Git has something new", with(func(st *status.Stack) {
			st.Services, st.Pending = protected, &git.Pending{Files: []string{"h1/50-apps/docker-compose.yml"}}
		}), true},
		{"a protected service differs, with orphans and prune", with(func(st *status.Stack) {
			st.Services, st.Prune, st.Orphans = protected, true, []status.Orphan{{}}
		}), true},
		{"paused", with(func(st *status.Stack) { st.Paused = &history.Pause{User: "dor1"} }), false},
		{"synced", with(func(st *status.Stack) { st.Sync = status.Synced }), false},
		{"unknown", with(func(st *status.Stack) { st.Sync = status.Unknown }), false},
		// The files a failed sync left cannot be read, and Git has a fix.
		{"unknown with something new in Git", with(func(st *status.Stack) {
			st.Sync, st.Pending = status.Unknown, &git.Pending{Files: []string{"h1/50-apps/docker-compose.yml"}}
		}), true},
		{"synced with orphans and prune", with(func(st *status.Stack) {
			st.Sync, st.Prune, st.Orphans = status.Synced, true, []status.Orphan{{}}
		}), true},
		{"synced with orphans, no prune", with(func(st *status.Stack) {
			st.Sync, st.Orphans = status.Synced, []status.Orphan{{}}
		}), false},
		{"a name outside the rule", with(func(st *status.Stack) { st.Name = "apps" }), false},
		{"failed for this commit", with(last(tip, history.Failed, AutoUser)), false},
		{"failed by hand for this commit", with(last(tip, history.Failed, "dor1")), false},
		{"failed for an older commit", with(last("a", history.Failed, AutoUser)), true},
		{"left unsettled at this commit", with(func(st *status.Stack) {
			st.Last = &history.Run{Target: tip, Result: history.Succeeded, User: AutoUser, Unsettled: true}
		}), false},
		{"left unsettled at an older commit", with(func(st *status.Stack) {
			st.Last = &history.Run{Target: "a", Result: history.Succeeded, User: AutoUser, Unsettled: true}
		}), true},
		{"healed before at this commit", with(last(tip, history.Succeeded, AutoUser)), true},
		// A container removed by hand after that is healed (R37).
		{"found nothing to do at this commit", with(last(tip, history.Unchanged, AutoUser)), true},
		{"found nothing to do by hand", with(last(tip, history.Unchanged, "dor1")), true},
	} {
		if got := wanted(c.st, tip); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
