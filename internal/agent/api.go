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
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

const (
	// MinTokenLength keeps a guessable token out.
	MinTokenLength = 32
	// fresh is how long a report is given out again. Every page that is open
	// asks, and each report runs Compose for every stack.
	fresh = 5 * time.Second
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

	// reading is held while a report is worked out, so requests that come in
	// meanwhile share it.
	reading sync.Mutex
	last    protocol.Report
	lastErr error
	at      time.Time
	// caughtUp is the last commit catchUp fetched for.
	caughtUp string
	// catchUpLimit is how long a report waits for a fetch.
	catchUpLimit time.Duration
	// stale makes the next report a new one: a sync started or ended.
	stale atomic.Bool

	fetching sync.Mutex
	failing  bool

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
		watches: map[string]*history.Watch{}, fine: map[string]string{}, cleared: map[string]string{}}
	s.setup = protocol.Settings{Agent: buildinfo.Version, Dir: c.Dir, EnvFile: c.EnvFile, Data: c.Data, Discord: c.Webhook != "", WebURL: c.WebURL}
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
		s.watch()
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.poll):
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

// report returns the state of the stacks, worked out now or a moment ago.
func (s *API) report() (protocol.Report, error) {
	s.reading.Lock()
	defer s.reading.Unlock()
	if !s.stale.Swap(false) && !s.at.IsZero() && time.Since(s.at) < fresh {
		return s.last, s.lastErr
	}
	// Not the context of the request: others wait for the same report.
	read := func() {
		ctx, cancel := context.WithTimeout(context.Background(), statusLimit)
		defer cancel()
		s.last, s.lastErr = s.agent.Status(ctx)
	}
	read()
	if s.lastErr == nil && s.catchUp() {
		read()
	}
	if s.lastErr != nil {
		s.log.Error("status failed", "err", s.lastErr)
	}
	s.at = time.Now()
	return s.last, s.lastErr
}

// catchUp fetches when the checkout is at a commit the agent's copy does not
// have: someone pulled one that is newer than the last fetch. It does so once
// for each commit, since one made on the host may never get to Git. The fetch
// goes on when the report has waited long enough.
func (s *API) catchUp() bool {
	src, commit := s.agent.source, s.last.Checkout.Commit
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

func (s *API) status(w http.ResponseWriter, _ *http.Request) {
	r, err := s.report()
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	r.Syncing = s.running.Load()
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
	s.stale.Store(true)
	r, err := s.report()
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
	s.running.Store(&run)
	s.stale.Store(true)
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
	if err := s.agent.history.Put(run); err != nil {
		s.log.Error("history", "err", err)
	}
	s.running.Store(nil)
	s.stale.Store(true)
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
	removes, err := s.agent.removes(ctx, st, proj, ch)
	if err != nil {
		return err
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
		if !slices.ContainsFunc(r.Stacks[i].Services, func(s status.Service) bool { return s.Name == name }) {
			return fmt.Errorf("%s has no service %s", stack, name)
		}
	}
	return nil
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
