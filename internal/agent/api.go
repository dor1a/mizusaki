package agent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dor1a/mizusaki/internal/buildinfo"
	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/httpd"
	"github.com/dor1a/mizusaki/internal/notify"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

const (
	// MinTokenLength keeps a guessable token out.
	MinTokenLength = 32
	// fresh is how long a report is given out again. Every page that is open
	// asks, and each report runs Compose for every stack.
	fresh = 5 * time.Second
	// keep is how old a report may be for a page to start with it.
	keep = 10 * time.Minute
	// These end work that hangs: a report, a fetch, and a fetch a report
	// waits for.
	statusLimit  = 30 * time.Second
	fetchLimit   = 2 * time.Minute
	catchUpLimit = 10 * time.Second
	// maxDiff is how much of a diff is sent.
	maxDiff = 512 << 10
	// syncLimit ends a sync that hangs.
	syncLimit = 15 * time.Minute
	// maxUser is the longest name a sync is asked for by.
	maxUser = 200
)

// API answers the server (R20) and follows Git.
type API struct {
	agent *Agent
	token string
	poll  time.Duration
	log   *slog.Logger

	// mu is held for a moment only, while last, flight, or running with
	// changes is read or set. last is the last report, and flight the one
	// being worked out, which every request that comes in meanwhile shares.
	mu     sync.Mutex
	last   reading
	flight *flight
	// caughtUp is the last commit catchUp fetched for. Only a flight uses it.
	caughtUp string
	// catchUpLimit is how long a report waits for a fetch.
	catchUpLimit time.Duration
	// changes counts what makes the last report no longer do: a sync that
	// starts or ends, and a pause.
	changes atomic.Uint64

	fetching sync.Mutex
	failing  bool
	// wake cuts Follow's wait short (R60). It holds one: pushes heard while
	// one is waiting are the same fetch.
	wake chan struct{}

	// syncing is held while a sync runs, so one runs at a time (R9, R29).
	syncing sync.Mutex
	running atomic.Pointer[history.Run]
	// syncLimit is how long a sync may take.
	syncLimit time.Duration

	// pausing is held while a pause is written and while a sync is checked
	// and noted, so neither slips past the other.
	pausing sync.Mutex
	// noted is why automatic syncs did not run, as last logged.
	autoMu sync.Mutex
	noted  string

	// teller keeps the messages and sends them to Discord when the host has
	// a webhook (M5).
	teller *teller
	// setup is how the agent is set up, for the settings page (R43).
	setup protocol.Settings
	// watchMu is held while watch looks. watches are what it last found
	// wrong with each stack, fine the commit of the checkout each last ran
	// as it has it, and cleared the failed sync of each it was right after,
	// all read from the history once; hostWatch is the same as watches for
	// the host as a whole.
	watchMu    sync.Mutex
	watches    map[string]*history.Watch
	fine       map[string]string
	cleared    map[string]string
	hostWatch  *history.Watch
	hostLoaded bool
}

// NewAPI returns the API of a. The server has to send token.
func NewAPI(a *Agent, c Config, token string, log *slog.Logger) (*API, error) {
	if len(token) < MinTokenLength {
		return nil, fmt.Errorf("MIZUSAKI_AGENT_TOKEN must be at least %d characters; `openssl rand -hex 32` makes one", MinTokenLength)
	}
	s := &API{agent: a, token: token, poll: c.Poll, log: log, catchUpLimit: catchUpLimit, syncLimit: syncLimit, teller: newTeller(c),
		watches: map[string]*history.Watch{}, fine: map[string]string{}, cleared: map[string]string{}, wake: make(chan struct{}, 1)}
	s.setup = protocol.Settings{Agent: buildinfo.Version, Dir: c.Dir, EnvFile: c.EnvFile, Data: c.Data, Discord: c.Webhook != "", WebURL: c.WebURL}
	if c.Webhook != "" {
		s.setup.Webhook = notify.Redact(c.Webhook)
	}
	if c.Repo != "" {
		s.setup.Branch = c.Branch
	}
	if c.Poll > 0 {
		s.setup.Poll = c.Poll.String()
	}
	// A sync that was running when the agent last stopped did not end.
	if a != nil {
		s.load()
		ended, err := a.history.Interrupted(a.now())
		if err != nil {
			log.Error("history", "err", err)
		}
		s.tellInterrupted(ended)
	}
	return s, nil
}

// Follow fetches from Git on schedule until ctx ends, and after each fetch
// syncs the stacks the host syncs on its own (R36). Then it looks for stacks
// that drifted, and sends what there is to tell Discord (M5).
func (s *API) Follow(ctx context.Context) {
	if s.teller.post != nil {
		sent := make(chan struct{})
		go func() {
			defer close(sent)
			s.send(ctx)
		}()
		// What was left to send is logged before the agent stops.
		defer func() { <-sent }()
	}
	// due is when the next fetch on schedule is. A wake for a push (R60)
	// fetches in between and leaves it where it is: what is wrong is told
	// after looks a poll apart (R42), and the looks come on schedule only,
	// neither sooner nor later for a push.
	due := time.Now()
	for {
		if s.agent.source != nil {
			// What Git has now is not known after a failed fetch: a commit
			// that makes a stack manual only may be waiting there.
			if s.fetch(ctx) == nil {
				s.auto(ctx)
			} else {
				s.note("no automatic sync after a fetch that failed")
			}
		}
		if now := time.Now(); !now.Before(due) {
			due = now.Add(s.poll)
			s.watch()
		}
		wait := time.NewTimer(time.Until(due))
		select {
		case <-ctx.Done():
			wait.Stop()
			return
		case <-wait.C:
		case <-s.wake:
			wait.Stop()
		}
	}
}

// fetch brings the agent's copy up to date.
func (s *API) fetch(ctx context.Context) error {
	s.fetching.Lock()
	defer s.fetching.Unlock()
	return s.fetchLocked(ctx)
}

func (s *API) fetchLocked(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, fetchLimit)
	defer cancel()
	err := s.agent.source.Fetch(limited)
	switch {
	case ctx.Err() != nil:
	case err != nil:
		s.log.Error("fetch failed", "err", err)
	case s.failing:
		s.log.Info("fetch works again")
	}
	s.failing = err != nil
	return err
}

// fetchNow fetches for a sync, after any fetch that runs.
func (s *API) fetchNow(ctx context.Context) error {
	s.fetching.Lock()
	defer s.fetching.Unlock()
	return s.fetchLocked(ctx)
}

// errChanging means no report could be worked out between two changes.
var errChanging = errors.New("the state of this host kept changing while it was read; try again in a moment")

// report returns the state of the stacks, worked out now or a moment ago. No
// sync started or ended while it was.
func (s *API) report() (protocol.Report, error) {
	g, err := s.read(context.Background(), time.Time{})
	return g.report, err
}

// reportNow is report for one who decides by it: a file can have changed a
// moment ago, so it is worked out from now on.
func (s *API) reportNow() (protocol.Report, error) {
	g, err := s.read(context.Background(), time.Now())
	return g.report, err
}

// reading is a report or why there is none, when working it out began and
// ended, and the changes there had been when it began.
type reading struct {
	report    protocol.Report
	err       error
	began, at time.Time
	changes   uint64
}

// holds tells whether g is younger than limit and from after the last change.
func (g reading) holds(changes uint64, limit time.Duration) bool {
	return g.changes == changes && !g.at.IsZero() && time.Since(g.at) < limit
}

// flight is a report being worked out. got is set once done is closed.
type flight struct {
	done chan struct{}
	got  reading
}

// read is the last report if it is fresh, and else the one being worked out,
// which goes on when ctx ends. One that began before since does not do.
func (s *API) read(ctx context.Context, since time.Time) (reading, error) {
	for {
		s.mu.Lock()
		if g := s.last; g.holds(s.changes.Load(), fresh) && !g.began.Before(since) {
			s.mu.Unlock()
			return g, g.err
		}
		f := s.flight
		if f == nil {
			f = &flight{done: make(chan struct{})}
			s.flight = f
			go s.fly(f)
		}
		s.mu.Unlock()
		select {
		case <-f.done:
			if !f.got.began.Before(since) {
				return f.got, f.got.err
			}
		case <-ctx.Done():
			return reading{}, ctx.Err()
		}
	}
}

// fly works out a report. A sync that starts or ends meanwhile leaves one
// that is half from before it, so it is worked out again.
func (s *API) fly(f *flight) {
	defer close(f.done)
	for try := 1; ; try++ {
		began, changes := time.Now(), s.changes.Load()
		report, err := s.work()
		s.mu.Lock()
		// Who notes a change and then asks either is seen here or finds no
		// flight any more.
		settled := changes == s.changes.Load()
		if !settled && try < 3 {
			s.mu.Unlock()
			continue
		}
		if !settled {
			report, err = protocol.Report{}, errChanging
		}
		if err != nil {
			s.log.Error("status failed", "err", err)
		}
		f.got = reading{report, err, began, time.Now(), changes}
		s.last, s.flight = f.got, nil
		s.mu.Unlock()
		return
	}
}

// mark notes the sync that runs, nil for none, and that every report from
// before no longer does.
func (s *API) mark(run *history.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running.Store(run)
	s.changes.Add(1)
}

// work works out a report.
func (s *API) work() (protocol.Report, error) {
	// Not the context of the request: others wait for the same report.
	status := func() (protocol.Report, error) {
		ctx, cancel := context.WithTimeout(context.Background(), statusLimit)
		defer cancel()
		return s.agent.Status(ctx)
	}
	r, err := status()
	if err == nil && s.catchUp(r.Checkout.Commit) {
		r, err = status()
	}
	return r, err
}

// current is the report a page gets, with the sync that runs now. With last,
// it is the last one if that still holds: a page shows it while it waits for
// a new one, which takes seconds on a host with many stacks.
func (s *API) current(ctx context.Context, last bool) (protocol.Report, error) {
	for range 3 {
		s.mu.Lock()
		g := s.last
		s.mu.Unlock()
		if !last || g.err != nil || !g.holds(s.changes.Load(), keep) {
			var err error
			if g, err = s.read(ctx, time.Time{}); err != nil {
				return protocol.Report{}, err
			}
		}
		// When a sync started or ended since, the two do not fit together.
		s.mu.Lock()
		fits := g.changes == s.changes.Load()
		g.report.Syncing = s.running.Load()
		s.mu.Unlock()
		if fits {
			return g.report, nil
		}
	}
	return protocol.Report{}, errChanging
}

// catchUp fetches when the checkout is at a commit the agent's copy does not
// have: someone pulled one that is newer than the last fetch. It does so once
// for each commit, since one made on the host may never get to Git. The fetch
// goes on when the report has waited long enough.
func (s *API) catchUp(commit string) bool {
	src := s.agent.source
	if src == nil || commit == s.caughtUp {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.catchUpLimit)
	defer cancel()
	if src.Has(ctx, commit) {
		return false
	}
	s.caughtUp = commit
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.fetching.Lock()
		defer s.fetching.Unlock()
		// The fetch on schedule may have been at it.
		if !src.Has(context.Background(), commit) {
			s.fetchLocked(context.Background())
		}
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// Handler serves /healthz to everyone and the rest to the server.
func (s *API) Handler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET "+protocol.PathStatus, s.status)
	api.HandleFunc("GET "+protocol.PathDiff, s.diff)
	api.HandleFunc("POST "+protocol.PathSync, s.sync)
	api.HandleFunc("GET "+protocol.PathHistory, s.history)
	api.HandleFunc("POST "+protocol.PathPause, s.pause)
	api.HandleFunc("GET "+protocol.PathService, s.service)
	api.HandleFunc("GET "+protocol.PathServiceGit, s.serviceGit)
	api.HandleFunc("GET "+protocol.PathMounts, s.mounts)
	api.HandleFunc("GET "+protocol.PathContainer, s.containerAnswer)
	api.HandleFunc("GET "+protocol.PathMessages, s.messages)
	api.HandleFunc("GET "+protocol.PathSettings, s.settingsAnswer)
	api.HandleFunc("POST "+protocol.PathFetch, s.fetchSoon)
	mux := http.NewServeMux()
	httpd.Health(mux)
	mux.Handle("/", s.guard(api))
	return mux
}

// guard lets a request through that carries the token and speaks the same
// protocol.
func (s *API) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
			s.log.Warn("request without the token refused", "from", r.RemoteAddr, "path", r.URL.Path)
			fail(w, http.StatusUnauthorized, "the token is not this agent's")
			return
		}
		w.Header().Set(protocol.VersionHeader, protocol.Version)
		if v := r.Header.Get(protocol.VersionHeader); v != protocol.Version {
			fail(w, http.StatusPreconditionFailed, fmt.Sprintf("the server speaks protocol %q and this agent %q", v, protocol.Version))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// fetchSoon wakes Follow, so a push the server heard of (R60) is fetched,
// and the automatic stacks synced, now rather than at the next poll. It
// answers before the fetch, which runs in Follow as every fetch on schedule
// does. A push to a branch the agent does not follow is let go.
func (s *API) fetchSoon(w http.ResponseWriter, req *http.Request) {
	var body protocol.FetchRequest
	if err := json.NewDecoder(io.LimitReader(req.Body, 4<<10)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "the request is not a fetch request")
		return
	}
	switch {
	case s.agent == nil || s.agent.source == nil:
		answer(w, http.StatusOK, protocol.FetchAnswer{Reason: protocol.ReasonNoRepository})
		return
	case body.Ref != "" && body.Ref != "refs/heads/"+s.agent.source.Branch:
		answer(w, http.StatusOK, protocol.FetchAnswer{Reason: protocol.ReasonOtherBranch})
		return
	}
	answer(w, http.StatusAccepted, protocol.FetchAnswer{Woken: true})
	// The answer goes out before Follow starts to fetch.
	http.NewResponseController(w).Flush()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *API) status(w http.ResponseWriter, req *http.Request) {
	r, err := s.current(req.Context(), req.URL.Query().Has("last"))
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	answer(w, http.StatusOK, r)
}

// refusal is why a sync was not started, with the HTTP status that says so.
// busy is set when another sync holds the host.
type refusal struct {
	code int
	msg  string
	busy bool
}

func (r *refusal) Error() string { return r.msg }

// start takes the locks a sync holds (R9), checks the stack against a report
// of now (R29) and notes the sync as Running. The caller runs it with finish.
// An automatic sync is checked again against that report as well (R36-R40):
// a pause, a window or a sync of the same commit may have come in since it
// was picked.
func (s *API) start(stack, user string, auto bool) (history.Run, *os.File, error) {
	return s.startWith(stack, protocol.SyncRequest{User: user}, auto)
}

// startWith is start for a sync that req asks for (R45): its services have
// to be the stack's.
func (s *API) startWith(stack string, req protocol.SyncRequest, auto bool) (history.Run, *os.File, error) {
	user, locked := req.User, s.agent.now().UTC()
	if !s.syncing.TryLock() {
		what := "a sync"
		if r := s.running.Load(); r != nil {
			what = "a sync of " + r.Stack
		}
		return history.Run{}, nil, &refusal{http.StatusConflict, what + " is running on this host; try again when it ends", true}
	}
	started := false
	defer func() {
		if !started {
			s.syncing.Unlock()
		}
	}()
	lock, err := s.agent.lock()
	if errors.Is(err, errLocked) {
		return history.Run{}, nil, &refusal{http.StatusConflict, err.Error(), true}
	} else if err != nil {
		s.log.Error("sync lock", "err", err)
		return history.Run{}, nil, &refusal{http.StatusInternalServerError, "the host's sync lock cannot be taken", false}
	}
	defer func() {
		if !started {
			lock.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), statusLimit)
	defer cancel()
	// A pause is written under the same lock, so it lands before this check
	// or after the sync is noted as Running.
	s.pausing.Lock()
	defer s.pausing.Unlock()
	// A report of now, not of a moment ago: the checkout may have changed.
	r, err := s.reportNow()
	if err != nil {
		return history.Run{}, nil, &refusal{http.StatusServiceUnavailable, err.Error(), false}
	}
	if err := s.agent.check(ctx, r, stack); err != nil {
		code := http.StatusConflict
		if errors.Is(err, errNoStack) {
			code = http.StatusNotFound
		}
		return history.Run{}, nil, &refusal{code, err.Error(), false}
	}
	if err := chosenIn(r, stack, req.Services); err != nil {
		return history.Run{}, nil, &refusal{http.StatusConflict, err.Error(), false}
	}
	// Git can have moved since the one who asks looked, if the agent fetched
	// on its own; the sync looks again once it fetched.
	if err := asked(req, target(r)); err != nil {
		return history.Run{}, nil, &refusal{http.StatusConflict, err.Error(), false}
	}
	// What prune would remove can have grown since it was shown. The sync
	// looks again before it brings the stack up.
	if err := s.shownPrune(ctx, r, stack, req); err != nil {
		return history.Run{}, nil, &refusal{http.StatusConflict, err.Error(), false}
	}
	if auto {
		if why := autoWhy(r); why != "" {
			return history.Run{}, nil, &refusal{http.StatusConflict, why, false}
		}
		// The report was read a moment ago; a window may have begun since.
		if settings, err := s.agent.settings(ctx, target(r)); err == nil {
			if w, on := settings.Window(s.agent.now()); on {
				return history.Run{}, nil, &refusal{http.StatusConflict, "no automatic sync in the sync window " + w.String(), false}
			}
		}
		i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == stack })
		if i < 0 || !wanted(r.Stacks[i], target(r)) {
			return history.Run{}, nil, &refusal{http.StatusConflict, stack + " needs no automatic sync any more", false}
		}
	}
	now := s.agent.now().UTC()
	run := history.Run{ID: newID(now), Stack: stack, User: user, Auto: auto, From: r.Checkout.Commit,
		Target: target(r), Started: now, Result: history.Running,
		Options: history.Options{Force: req.Force, Services: slices.Clone(req.Services)},
		Steps:   []history.Step{{Name: history.StepLock, State: history.StepDone, Started: locked, Finished: now}}}
	if req.Prune != nil {
		run.Options.Prune = *req.Prune
	}
	// The report describes the commit it names; the sync notes it again if
	// a fetch moves its target.
	if c, ok := r.Commits[run.Target]; ok {
		run.Commit = &history.Commit{ID: run.Target, Author: c.Author, Time: c.Time, Subject: c.Subject}
	}
	if err := s.agent.history.Put(run); err != nil {
		s.log.Error("history", "err", err)
		return history.Run{}, nil, &refusal{http.StatusInternalServerError, "the history of syncs cannot be written", false}
	}
	s.mark(&run)
	started = true
	s.log.Info("sync started", "stack", stack, "user", user)
	return run, lock, nil
}

// finish runs a sync that start let through, notes how it went and lets the
// next one start.
func (s *API) finish(run history.Run, lock *os.File, fetch func(context.Context) error) history.Run {
	return s.finishWith(run, protocol.SyncRequest{User: run.User}, lock, fetch)
}

// finishWith is finish for a sync that req asks for. The status shows each
// step as it begins and ends (R46).
func (s *API) finishWith(run history.Run, req protocol.SyncRequest, lock *os.File, fetch func(context.Context) error) history.Run {
	defer s.syncing.Unlock()
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), s.syncLimit)
	defer cancel()
	var since string
	if d, err := s.agent.history.Deployed(run.Stack); err == nil && d != nil {
		since = d.Commit
	}
	s.agent.deploy(withLock(ctx, lock), &run, req, fetch, func(now history.Run) { s.running.Store(&now) })
	// Once before the history says so as well: a report read until here must
	// not take the result from it.
	s.changes.Add(1)
	if err := s.agent.history.Put(run); err != nil {
		s.log.Error("history", "err", err)
	}
	s.mark(nil)
	s.log.Info("sync ended", "stack", run.Stack, "user", run.User, "result", run.Result, "err", run.Err, "recreated", run.Recreated)
	told, cancel := context.WithTimeout(context.Background(), statusLimit)
	defer cancel()
	s.tellSync(told, run, since)
	return run
}

// target is the commit a sync started from the report r is for.
func target(r protocol.Report) string {
	if r.Source != nil && r.Source.Commit != "" {
		return r.Source.Commit
	}
	return r.Checkout.Commit
}

// sync starts a sync of one stack (R29) and answers before it ends. A dry
// run is answered with what a sync would do (R47).
// shownPrune says when a sync that req asks for, shown what prune removes,
// would remove more, going by the report r of now.
func (s *API) shownPrune(ctx context.Context, r protocol.Report, stack string, req protocol.SyncRequest) error {
	if !req.Checked {
		return nil
	}
	prune := req.Prune != nil && *req.Prune
	if req.Prune == nil {
		settings, err := s.agent.settings(ctx, target(r))
		if err != nil {
			return err
		}
		prune = settings.IsPrune(r.Checkout.Prefix, stack)
	}
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == stack })
	if !prune || i < 0 {
		return nil
	}
	st := r.Stacks[i]
	var proj *compose.Project
	if _, p, err := s.agent.one(ctx, stack); err == nil {
		proj = &p
	}
	ch, err := s.agent.changes(ctx, r, st, proj)
	if err != nil {
		return err
	}
	if ch.unsure {
		return errors.New("which containers prune removes is not known now; look at it again")
	}
	removes, guarded, err := s.agent.removes(ctx, st, proj, ch)
	if err != nil {
		return err
	}
	if len(guarded) > 0 {
		if req.Prune == nil {
			// The sync leaves prune out, as the setting waits for a person.
			return nil
		}
		return errGuarded(guarded)
	}
	if more := unshown(req, removes); len(more) > 0 {
		return errUnshown(more)
	}
	return nil
}

func (s *API) sync(w http.ResponseWriter, req *http.Request) {
	stack := req.PathValue("stack")
	var body protocol.SyncRequest
	if err := json.NewDecoder(io.LimitReader(req.Body, 64<<10)).Decode(&body); err != nil {
		fail(w, http.StatusBadRequest, "the request is not a sync request")
		return
	}
	body.User = strings.TrimSpace(body.User)
	if body.User == "" || len(body.User) > maxUser {
		fail(w, http.StatusBadRequest, "a sync needs the name of who asks for it")
		return
	}
	if len(body.Services) > maxServices {
		fail(w, http.StatusBadRequest, fmt.Sprintf("a sync takes up to %d services", maxServices))
		return
	}
	if len(body.Removes) > maxRemoves || slices.ContainsFunc(body.Removes, func(c string) bool { return len(c) > 2*maxUser }) {
		fail(w, http.StatusBadRequest, fmt.Sprintf("a sync is shown up to %d containers to remove", maxRemoves))
		return
	}
	for _, name := range body.Services {
		if !serviceName.MatchString(name) {
			fail(w, http.StatusBadRequest, "a service is named with letters, digits, '.', '_' and '-'")
			return
		}
	}
	slices.Sort(body.Services)
	body.Services = slices.Compact(body.Services)
	if body.DryRun {
		ctx, cancel := context.WithTimeout(req.Context(), statusLimit+fetchLimit)
		defer cancel()
		plan, err := s.plan(ctx, stack, body)
		switch {
		case errors.Is(err, errNoStack):
			fail(w, http.StatusNotFound, err.Error())
		case err != nil:
			fail(w, http.StatusServiceUnavailable, err.Error())
		default:
			answer(w, http.StatusOK, plan)
		}
		return
	}
	run, lock, err := s.startWith(stack, body, false)
	if err != nil {
		var r *refusal
		if errors.As(err, &r) {
			fail(w, r.code, r.msg)
		} else {
			fail(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	go s.finishWith(run, body, lock, s.fetchNow)
	answer(w, http.StatusAccepted, run)
}

// serviceName is the shape of a Compose service's name.
var serviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// maxServices is the most services a sync is asked for by name, and
// maxRemoves the most containers it is shown prune removes.
const (
	maxServices = 200
	maxRemoves  = 1000
)

// chosenIn says why the services a sync is asked for are not the stack's,
// going by the report r.
func chosenIn(r protocol.Report, stack string, services []string) error {
	i := slices.IndexFunc(r.Stacks, func(st status.Stack) bool { return st.Name == stack })
	if i < 0 {
		return errNoStack
	}
	for _, name := range services {
		j := slices.IndexFunc(r.Stacks[i].Services, func(s status.Service) bool { return s.Name == name })
		if j < 0 {
			return fmt.Errorf("%s has no service %s", stack, name)
		}
		if r.Stacks[i].Services[j].Protected {
			return errProtected(name)
		}
	}
	return nil
}

// errProtected is a sync asked for a protected service (R58).
func errProtected(service string) error {
	return fmt.Errorf("%s is protected (%s): bring it up on the host", service, status.ProtectedLabel)
}

// history answers the syncs of a stack, the newest first.
func (s *API) history(w http.ResponseWriter, req *http.Request) {
	runs, err := s.agent.history.Runs(req.PathValue("stack"))
	if err != nil {
		fail(w, http.StatusNotFound, err.Error())
		return
	}
	if runs == nil {
		runs = []history.Run{}
	}
	answer(w, http.StatusOK, runs)
}

// newID names a sync by when it started, and a random part for two in the
// same second.
func newID(now time.Time) string {
	b := make([]byte, 4)
	rand.Read(b)
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

func (s *API) diff(w http.ResponseWriter, req *http.Request) {
	r, err := s.report()
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	for _, st := range r.Stacks {
		if st.Name != req.PathValue("stack") {
			continue
		}
		d, err := s.stackDiff(req.Context(), r, st)
		if err != nil {
			fail(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		answer(w, http.StatusOK, d)
		return
	}
	fail(w, http.StatusNotFound, "no such stack on this host")
}

// cut returns the whole lines of text that fit in limit.
func cut(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	return text[:strings.LastIndexByte(text[:limit], '\n')+1], true
}

func answer(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, msg string) { answer(w, code, protocol.Error{Error: msg}) }
