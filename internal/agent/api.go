package agent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dor1a/mizusaki/internal/httpd"
	"github.com/dor1a/mizusaki/internal/protocol"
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

	fetching sync.Mutex
	failing  bool
}

// NewAPI returns the API of a. The server has to send token.
func NewAPI(a *Agent, c Config, token string, log *slog.Logger) (*API, error) {
	if len(token) < MinTokenLength {
		return nil, fmt.Errorf("MIZUSAKI_AGENT_TOKEN must be at least %d characters; `openssl rand -hex 32` makes one", MinTokenLength)
	}
	return &API{agent: a, token: token, poll: c.Poll, log: log, catchUpLimit: catchUpLimit}, nil
}

// Follow fetches from Git on schedule until ctx ends.
func (s *API) Follow(ctx context.Context) {
	if s.agent.source == nil {
		return
	}
	for {
		s.fetch(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.poll):
		}
	}
}

// fetch brings the agent's copy up to date.
func (s *API) fetch(ctx context.Context) {
	s.fetching.Lock()
	defer s.fetching.Unlock()
	s.fetchLocked(ctx)
}

func (s *API) fetchLocked(ctx context.Context) {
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
}

// report returns the state of the stacks, worked out now or a moment ago.
func (s *API) report() (protocol.Report, error) {
	s.reading.Lock()
	defer s.reading.Unlock()
	if !s.at.IsZero() && time.Since(s.at) < fresh {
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
	answer(w, http.StatusOK, r)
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
		d := protocol.Diff{From: r.Checkout.Commit, To: r.Checkout.Commit}
		if st.Pending != nil {
			d.From, d.To = r.Source.Base, r.Source.Commit
			text, err := s.agent.source.Diff(req.Context(), d.From, d.To, st.Pending.Paths)
			if err != nil {
				fail(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			d.Text, d.Cut = cut(text, maxDiff)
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
