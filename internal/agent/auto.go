package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// AutoUser is who the history says asked for an automatic sync (R36).
const AutoUser = "mizusaki"

// auto syncs the stacks the host syncs on its own that need it (R36, R37),
// one at a time in the order of their names, which start with their tiers
// (R3). It is called right after a fetch, so the syncs do not fetch again.
func (s *API) auto(ctx context.Context) {
	tried := map[string]bool{}
	for ctx.Err() == nil {
		stack, why := s.next(tried)
		s.note(why)
		if stack == "" {
			return
		}
		tried[stack] = true
		run, lock, err := s.start(stack, AutoUser, true)
		if err != nil {
			s.note("an automatic sync of " + stack + " did not start: " + err.Error())
			var r *refusal
			if !errors.As(err, &r) || r.busy {
				// A manual sync runs; the next fetch tries again.
				return
			}
			continue
		}
		s.finish(run, lock, func(context.Context) error { return nil })
	}
}

// next is the first stack to sync on its own, or why none is.
func (s *API) next(tried map[string]bool) (string, string) {
	r, err := s.reportNow()
	if err != nil {
		return "", "no automatic sync while the state cannot be read: " + err.Error()
	}
	if why := autoWhy(r); why != "" {
		return "", why
	}
	for _, st := range r.Stacks {
		if tried[st.Name] || !wanted(st, target(r)) {
			continue
		}
		return st.Name, ""
	}
	return "", ""
}

// autoWhy is why no automatic sync starts on the host now, "" when they can.
func autoWhy(r protocol.Report) string {
	switch {
	case r.Settings != "":
		return "no automatic sync while the settings cannot be read: " + r.Settings
	case r.Window != "":
		return "no automatic sync in the sync window " + r.Window
	case r.Env != "":
		return "no automatic sync: " + r.Env
	}
	return ""
}

// wanted reports whether the stack is synced on its own now, its sync aimed
// at the commit target.
func wanted(st status.Stack, target string) bool {
	if !st.Auto || st.OnHost() || st.Paused != nil || !history.IsName(st.Name) {
		return false
	}
	switch {
	case st.Sync == status.OutOfSync && (st.Pending != nil || st.Drifted()):
		// What differs in a protected service alone waits for a person (R58).
	case st.Sync != status.Unknown && st.Prune && st.Prunable():
	case st.Sync == status.Unknown && st.Pending != nil:
		// The files on the host cannot be read, and Git has new ones: a commit
		// that fixes what an earlier one broke.
	default:
		return false
	}
	if last := st.Last; last != nil && last.Target == target {
		switch {
		case last.Result == history.Failed, last.Unsettled:
			// Not again for the same commit; a new one or a manual sync can.
			return false
		case last.Result == history.Running:
			return false
		}
	}
	return true
}

// note logs why automatic syncs do not run when that changes.
func (s *API) note(why string) {
	s.autoMu.Lock()
	defer s.autoMu.Unlock()
	if why == s.noted {
		return
	}
	if why == "" {
		s.log.Info("automatic syncs can run again")
	} else {
		s.log.Info(why)
	}
	s.noted = why
}

// pause pauses the automatic sync of a stack (R40) or starts it again.
func (s *API) pause(w http.ResponseWriter, req *http.Request) {
	stack := req.PathValue("stack")
	var body protocol.PauseRequest
	if err := json.NewDecoder(io.LimitReader(req.Body, 4<<10)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "the request is not a pause request")
		return
	}
	body.User = strings.TrimSpace(body.User)
	if body.User == "" || len(body.User) > maxUser {
		fail(w, http.StatusBadRequest, "a pause needs the name of who asks for it")
		return
	}
	if !history.IsName(stack) {
		fail(w, http.StatusNotFound, stack+": "+history.NameRule)
		return
	}
	r, err := s.report()
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	found := false
	for _, st := range r.Stacks {
		found = found || st.Name == stack
	}
	if !found {
		fail(w, http.StatusNotFound, errNoStack.Error())
		return
	}
	var p *history.Pause
	if body.Paused {
		p = &history.Pause{User: body.User, At: s.agent.now().UTC()}
	}
	s.pausing.Lock()
	err = s.agent.history.SetPaused(stack, p)
	s.pausing.Unlock()
	if err != nil {
		s.log.Error("history", "err", err)
		fail(w, http.StatusInternalServerError, "the pause cannot be written")
		return
	}
	s.changes.Add(1)
	s.log.Info("automatic sync", "stack", stack, "paused", body.Paused, "user", body.User)
	answer(w, http.StatusOK, p)
}
