package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/auth"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/status"
)

// syncForm is what the Sync panel sends (R45).
type syncForm struct {
	// Panel is set when it comes from the panel, which every sync the web UI
	// asks for does.
	Panel  bool
	Prune  bool
	Force  bool
	DryRun bool
	// Services are the services chosen, and Shown those the panel showed.
	Services []string
	Shown    []string
	// Commit is the commit in Git the panel showed, or the dry run or the
	// question to confirm went by.
	Commit string
	// Confirm is what was typed to confirm prune, and Forced is set once
	// force was confirmed. Removes are the containers the question to
	// confirm prune named, and Unsure is set when it said prune can remove
	// more.
	Confirm string
	Forced  bool
	Removes []string
	Unsure  bool
	// Msg is why the panel shows again.
	Msg string
}

// readSyncForm reads the form of the Sync panel. A form that cannot be read
// whole is an error: what it leaves out could be what keeps it a dry run.
func readSyncForm(r *http.Request) (syncForm, error) {
	if err := r.ParseForm(); err != nil {
		return syncForm{}, err
	}
	f := syncForm{Panel: r.PostFormValue("panel") == "1", Prune: r.PostFormValue("prune") == "1",
		Force: r.PostFormValue("force") == "1", DryRun: r.PostFormValue("dry_run") == "1",
		Commit:  strings.TrimSpace(r.PostFormValue("commit")),
		Confirm: strings.TrimSpace(r.PostFormValue("confirm")), Forced: r.PostFormValue("forced") == "1",
		Services: names(r.PostForm["services"]), Shown: names(r.PostForm["shown"]),
		Removes: names(r.PostForm["removes"]), Unsure: r.PostFormValue("unsure") == "1"}
	return f, nil
}

// confirmed tells whether the question to confirm prune was answered for
// plan: for its commit, with every container it removes named, and with it
// said that it can remove more when it can. A form that did not come from
// the question has none of that.
func (f syncForm) confirmed(plan protocol.Plan) bool {
	if f.Confirm != "prune" || f.Commit == "" || f.Commit != plan.To || plan.Unsure && !f.Unsure {
		return false
	}
	for _, c := range plan.Removes {
		if !slices.Contains(f.Removes, c) {
			return false
		}
	}
	return true
}

// names are the names of a form's fields, once each.
func names(values []string) []string {
	var out []string
	for _, name := range values {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// request is the sync the form asks for. With every service the panel
// showed chosen it is a sync of all, which brings in the services only Git
// has as well. What the panel showed decides, not the status of now: a
// service it did not show was not chosen.
func (f syncForm) request(user string) protocol.SyncRequest {
	prune := f.Prune
	req := protocol.SyncRequest{User: user, Prune: &prune, Force: f.Force, Commit: f.Commit}
	all := len(f.Services) == len(f.Shown)
	for _, name := range f.Services {
		all = all && slices.Contains(f.Shown, name)
	}
	if !all {
		req.Services = slices.Clone(f.Services)
	}
	return req
}

// Want is the commit the Sync panel shows, which the sync it asks for is
// for.
func (v nodeView) Want() string {
	if src := v.Report.Source; src != nil && src.Commit != "" {
		return src.Commit
	}
	return v.Report.Checkout.Commit
}

// Chosen tells the panel whether a service's box is ticked.
func (v nodeView) Chosen(service string) bool {
	return len(v.Form.Services) == 0 || slices.Contains(v.Form.Services, service)
}

// Some is set when the form leaves out services that a sync can touch.
func (v nodeView) Some() bool {
	for _, s := range v.Stack.Services {
		if !s.Protected && !v.Chosen(s.Name) {
			return true
		}
	}
	return false
}

// opStep is a step of a sync as Sync status shows it (R46).
type opStep struct {
	Label string
	State history.StepState
	Took  string
	Err   string
}

// opResult is what a sync did to a service, with its health now.
type opResult struct {
	Service string
	Did     string
	Health  status.Health
}

// stepLabels are the names the page gives the steps of a sync.
var stepLabels = map[string]string{
	history.StepLock:        ui("Take the host's lock"),
	history.StepFetch:       ui("Fetch from Git"),
	history.StepSettings:    ui("Read .cd/mizusaki.json"),
	history.StepCheckout:    ui("Check the checkout"),
	history.StepFastForward: ui("Fast-forward the checkout"),
	history.StepEnv:         ui("Check the env keys and the files"),
	history.StepUp:          "docker compose up -d",
	history.StepMounts:      ui("Recreate the services whose mounted files changed"),
	history.StepRecord:      ui("Note what runs"),
	history.StepStopped:     ui("Stopped before the next step"),
}

var actionLabels = map[history.Action]string{
	history.Recreated: ui("recreated"),
	history.Left:      ui("left as it was"),
	history.Removed:   ui("removed by prune"),
	history.NotChosen: ui("not chosen"),
	history.Protected: ui("left alone: protected"),
}

// operation fills in Sync status from the run r, now.
func (s *Server) operation(v *nodeView, r history.Run) {
	v.Run = &r
	v.Running = r.Result == history.Running
	end := r.Finished
	if end.IsZero() {
		end = time.Now()
	}
	v.Duration = end.Sub(r.Started).Round(time.Second).String()
	for _, st := range r.Steps {
		step := opStep{Label: stepLabels[st.Name], State: st.State, Err: st.Err}
		if step.Label == "" {
			step.Label = st.Name
		}
		if !st.Started.IsZero() {
			finished := st.Finished
			if finished.IsZero() {
				finished = time.Now()
			}
			step.Took = finished.Sub(st.Started).Round(100 * time.Millisecond).String()
		}
		v.Steps = append(v.Steps, step)
	}
	for _, d := range r.Done {
		res := opResult{Service: d.Service, Did: actionLabels[d.Action]}
		if i := slices.IndexFunc(v.Stack.Services, func(sv status.Service) bool { return sv.Name == d.Service }); i >= 0 {
			res.Health = v.Stack.Services[i].Health
		}
		v.Results = append(v.Results, res)
	}
}

// stackOf finds an application in a report, and fills in the commit Git has.
func stackOf(v *nodeView, report protocol.Report) bool {
	i := slices.IndexFunc(report.Stacks, func(st status.Stack) bool { return st.Name == v.App })
	if i < 0 {
		return false
	}
	v.Stack, v.Report = report.Stacks[i], report
	tip := report.Checkout.Commit
	if src := report.Source; src != nil && src.Commit != "" {
		tip = src.Commit
	}
	if c, ok := report.Commits[tip]; ok {
		v.Tip = &c
	}
	return true
}

// appSync asks the host's agent to sync the application, as the Sync panel
// says: it takes its options (R45), runs a dry run (R47), asks to confirm
// prune and force, and opens Sync status once the sync started (R46).
func (s *Server) appSync(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	user := "anonymous"
	if u := auth.UserFrom(r.Context()); u != nil {
		user = u.Name
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	f, err := readSyncForm(r)
	if err != nil {
		code := http.StatusBadRequest
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			code = http.StatusRequestEntityTooLarge
		}
		http.Error(w, "The form cannot be read: nothing was synced.", code)
		return
	}
	if !f.Panel {
		http.Error(w, "A sync is asked from the Sync panel: nothing was synced.", http.StatusBadRequest)
		return
	}
	app := r.PathValue("app")
	v := nodeView{Host: a.Name, App: app, Key: "sync", Kind: "sync", Name: app, Form: f}
	report, err := a.Status(r.Context())
	switch {
	case err != nil:
		v.Err = err.Error()
	case !stackOf(&v, report):
		v.Err = server.ErrNoStack.Error()
	}
	if v.Err != "" {
		s.render(w, r, http.StatusOK, "node", v)
		return
	}
	if len(f.Services) == 0 && (len(f.Shown) > 0 || len(v.Stack.Services) > 0) {
		v.Form.Msg = ui("Choose at least one service.")
		s.render(w, r, http.StatusOK, "node", v)
		return
	}
	req := f.request(user)
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	if f.DryRun {
		plan, err := a.Plan(ctx, app, req)
		if err != nil {
			v.Form.Msg = uif("The dry run did not run: %s", err)
			s.render(w, r, http.StatusOK, "node", v)
			return
		}
		// Synchronize from the dry run is a sync of what it showed.
		v.Kind, v.Plan, v.PlanDiff = "plan", &plan, parseDiff(plan.Diff.Text)
		v.Form.Commit = plan.To
		s.render(w, r, http.StatusOK, "node", v)
		return
	}
	if f.Prune || f.Force {
		// What prune removes is worked out again each time, so what was
		// confirmed is what the sync goes by, and a form that skipped the
		// question gets it.
		var plan protocol.Plan
		if f.Prune {
			if plan, err = a.Plan(ctx, app, req); err != nil {
				v.Form.Msg = uif("What prune removes could not be worked out: %s", err)
				s.render(w, r, http.StatusOK, "node", v)
				return
			}
			// What is confirmed is what Git has now, and it says so when the
			// panel showed another.
			if f.Commit != "" && plan.To != f.Commit {
				v.Moved = f.Commit
			}
			v.Form.Commit = plan.To
			if plan.Refused != "" {
				// There is nothing to confirm.
				v.Form.Msg = uif("Refused: %s", plan.Refused)
				s.render(w, r, http.StatusOK, "node", v)
				return
			}
		} else if f.Commit == "" {
			v.Form.Commit = v.Want()
		}
		pruneOK := !f.Prune || len(plan.Removes) == 0 && !plan.Unsure || f.confirmed(plan)
		forceOK := !f.Force || f.Forced && f.Commit != ""
		if !pruneOK || !forceOK {
			v.Kind, v.Plan = "confirm", &plan
			if f.Confirm != "" && f.Confirm != "prune" {
				v.Form.Msg = ui("Type prune to remove them.")
			}
			s.render(w, r, http.StatusOK, "node", v)
			return
		}
		if f.Prune {
			if req.Commit == "" {
				req.Commit = plan.To
			}
			// The agent refuses to remove a container prune was not shown
			// to, unless it was shown that prune can remove more.
			if !plan.Unsure {
				req.Checked, req.Removes = true, slices.Clone(plan.Removes)
			}
		}
	}
	run, err := a.Sync(ctx, app, req)
	if err != nil {
		v.Form.Msg = uif("The sync did not start: %s", err)
		if errors.Is(err, context.DeadlineExceeded) {
			v.Form.Msg = ui("The agent did not answer in time; Sync status says whether the sync started.")
		}
		s.render(w, r, http.StatusOK, "node", v)
		return
	}
	s.cfg.Log.Info("sync asked", "host", a.Name, "app", run.Stack, "user", user,
		"prune", f.Prune, "force", f.Force, "services", strings.Join(req.Services, ","))
	// Sync status opens once the answer is in the panel: an answer that came
	// too late for it is dropped, and opens nothing.
	w.Header().Set("HX-Trigger", "synced")
	w.Header().Set("HX-Trigger-After-Swap", `{"mizusaki-open": "op"}`)
	v.Kind, v.Key = "op", "op"
	s.operation(&v, run)
	s.render(w, r, http.StatusOK, "node", v)
}
