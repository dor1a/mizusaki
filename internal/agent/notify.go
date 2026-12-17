package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/notify"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// The agent tells Discord (M5) of automatic syncs that changed something or
// went wrong, of manual syncs that went wrong, and of stacks that drift from
// Git or go unhealthy. A message holds names, commits and reasons, never a
// value from an .env file (R27).

// The web UI's error, done and warn colors.
const (
	colorBad  = 0xC64343
	colorGood = 0x2F7A4F
	colorWarn = 0xB7791F
)

const (
	// watchSeen is how many looks in a row find a stack wrong before a
	// message says so: one look can catch it in the middle of a change.
	watchSeen = 2
	// maxQueue is how many messages can wait to be sent.
	maxQueue = 64
	// maxLines is how many commits or reasons a message lists.
	maxLines = 8
	// tellLimit ends the sending of one message, rate limits included.
	tellLimit = 10 * time.Minute
)

// What can be wrong with a stack, as a Watch keeps it.
const (
	kindDrifted   = "drifted"
	kindUnhealthy = "unhealthy"
	kindUnknown   = "unknown"
)

// teller keeps the messages the agent makes and sends them in order, one at
// a time, apart from the syncs that make them.
type teller struct {
	// post sends a message; nil when the host has no webhook, and its
	// messages are only kept.
	post  func(context.Context, notify.Embed) error
	queue chan queued
	// web is where the web UI shows this host's applications, "" for no link.
	web string

	mu sync.Mutex
	// stopped is set once nothing sends any more, so a message is logged
	// instead of left in the queue.
	stopped bool
	// kept are the last KeepMessages messages, the oldest first, and next
	// the ID of the one to come. They are kept with the history as well, so
	// the web UI shows them after a restart.
	kept []history.Message
	next int64
	// unread is set when the messages kept before could not be read, so
	// they are not written over.
	unread bool
}

// queued is a message waiting to be sent, and the ID it is kept by.
type queued struct {
	id int64
	e  notify.Embed
}

func newTeller(c Config) *teller {
	t := &teller{queue: make(chan queued, maxQueue), web: c.WebURL, next: 1}
	if c.Webhook != "" {
		d := &notify.Discord{URL: c.Webhook, Avatar: c.Avatar}
		t.post = d.Post
	}
	return t
}

// load reads the messages kept before the agent started. One still waiting
// then was never sent: the agent stopped before it could be. When the kept
// messages cannot be read, they are not written over either.
func (s *API) load() {
	t := s.teller
	list, err := s.agent.history.Messages()
	if err != nil {
		s.log.Error("history", "err", err)
		t.unread = true
		return
	}
	waited := false
	for i, m := range list {
		t.next = max(t.next, m.ID+1)
		if m.State == history.Waiting {
			list[i].State, list[i].Err = history.NotSent, stoppedBefore
			waited = true
		}
	}
	t.kept = list
	if waited {
		t.mu.Lock()
		s.saveMessages()
		t.mu.Unlock()
	}
}

// tones are the web UI's names of the colors.
var tones = map[int]string{colorBad: "bad", colorGood: "good", colorWarn: "warn"}

// tell keeps a message about stack, "" for the host, and queues it to be
// sent. One that does not fit is not sent and logged, and so is one after
// the sending stopped.
func (s *API) tell(stack string, e notify.Embed) {
	t := s.teller
	t.mu.Lock()
	defer t.mu.Unlock()
	m := history.Message{ID: t.next, At: s.agent.now().UTC(), Stack: stack, Title: e.Title, Text: e.Description, Tone: tones[e.Color], State: history.Waiting}
	if e.Footer != nil {
		m.Footer = e.Footer.Text
	}
	t.next++
	switch {
	case t.post == nil:
		m.State = history.Kept
	case t.stopped:
		m.State, m.Err = history.NotSent, s.notSent(e)
	default:
		select {
		case t.queue <- queued{id: m.ID, e: e}:
		default:
			m.State, m.Err = history.NotSent, "too many messages waited to be sent"
			s.log.Warn("a message to Discord was dropped: too many wait to be sent", "title", e.Title)
		}
	}
	t.kept = append(t.kept, m)
	if n := len(t.kept) - history.KeepMessages; n > 0 {
		t.kept = slices.Delete(t.kept, 0, n)
	}
	s.saveMessages()
}

// stoppedBefore is why a message the agent stopped before sending was not.
const stoppedBefore = "the agent stopped before it was sent"

// notSent logs a message the agent stopped before sending, and says why.
func (s *API) notSent(e notify.Embed) string {
	s.log.Error("message to Discord", "title", e.Title, "err", "not sent: the agent stopped")
	return stoppedBefore
}

// sent notes what became of a message. The teller's lock is held.
func (s *API) sent(id int64, state, why string) {
	for i := len(s.teller.kept) - 1; i >= 0; i-- {
		if s.teller.kept[i].ID == id {
			s.teller.kept[i].State, s.teller.kept[i].Err = state, why
			s.saveMessages()
			return
		}
	}
}

// saveMessages writes the messages kept. The teller's lock is held. When the
// history cannot be written, or the messages in it could not be read, they
// stay in memory.
func (s *API) saveMessages() {
	if s.teller.unread {
		return
	}
	if err := s.agent.history.SetMessages(s.teller.kept); err != nil {
		s.log.Error("history", "err", err)
	}
}

// send posts the queued messages until ctx ends. What is left then, and what
// comes after, is logged as not sent.
func (s *API) send(ctx context.Context) {
	t := s.teller
	for {
		select {
		case <-ctx.Done():
			t.mu.Lock()
			defer t.mu.Unlock()
			t.stopped = true
			for {
				select {
				case q := <-t.queue:
					s.sent(q.id, history.NotSent, s.notSent(q.e))
				default:
					return
				}
			}
		case q := <-t.queue:
			if ctx.Err() != nil {
				t.mu.Lock()
				s.sent(q.id, history.NotSent, s.notSent(q.e))
				t.mu.Unlock()
				continue
			}
			c, cancel := context.WithTimeout(ctx, tellLimit)
			err := t.post(c, q.e)
			cancel()
			state, why := history.Sent, ""
			switch {
			case err != nil && ctx.Err() != nil:
				state, why = history.NotSent, s.notSent(q.e)
			case err != nil:
				s.log.Error("message to Discord", "title", q.e.Title, "err", err)
				state, why = history.NotSent, err.Error()
			}
			t.mu.Lock()
			s.sent(q.id, state, why)
			t.mu.Unlock()
		}
	}
}

// messages answers the messages kept, the newest first.
func (s *API) messages(w http.ResponseWriter, _ *http.Request) {
	t := s.teller
	t.mu.Lock()
	list := slices.Clone(t.kept)
	t.mu.Unlock()
	slices.Reverse(list)
	answer(w, http.StatusOK, protocol.Messages{Discord: t.post != nil, List: list})
}

// link is the address of a stack's page in the web UI, "" without one.
func (s *API) link(stack string) string {
	if s.teller.web == "" {
		return ""
	}
	return s.teller.web + "/" + url.PathEscape(stack)
}

// hostName is what the messages call the host: its directory in the
// repository, or its name when its stacks are at the top.
func hostName(prefix string) string {
	if p := strings.Trim(prefix, "/"); p != "" {
		return p
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "this host"
}

// tellSync tells of a sync that ended, if it is worth a message. since is
// the commit the stack was last deployed at, "" when not known: a sync of
// another stack may have moved the checkout past the commits of this one.
func (s *API) tellSync(ctx context.Context, run history.Run, since string) {
	c, err := s.agent.repo.Checkout(ctx)
	if err != nil {
		s.log.Error("message to Discord", "err", err)
	}
	from := run.From
	if since != "" {
		from = since
	}
	var commits []git.Commit
	if s.agent.source != nil && from != "" && run.To != "" && from != run.To {
		// The commits are those that touched where the stack's status looks:
		// its directory and what it mounts from elsewhere. If that cannot be
		// read, the message goes without them.
		named, counted := s.agent.where(ctx, c.Prefix, c.Commit, run.Stack)
		if p, err := s.agent.source.Pending(ctx, from, run.To, named, counted); err == nil {
			commits = p.Commits
		}
	}
	if e, ok := syncMessage(run, hostName(c.Prefix), commits); ok {
		e.URL = s.link(run.Stack)
		s.tell(run.Stack, e)
	}
}

// syncMessage is what a sync that ended has for Discord: an automatic one
// that brought in a commit or recreated a container, and any that failed or
// left the stack still not as Git has it. A manual sync that worked is seen
// by who asked for it.
func syncMessage(run history.Run, host string, commits []git.Commit) (notify.Embed, bool) {
	name := host + "/" + run.Stack
	var e notify.Embed
	var lines []string
	switch {
	case run.Result == history.Failed:
		e.Title, e.Color = name+": the sync failed", colorBad
		lines = append(lines, escape(run.Err))
	case run.Result == history.Running:
		return notify.Embed{}, false
	case run.Unsettled:
		e.Title, e.Color = name+" is still not as Git has it after a sync", colorWarn
		lines = append(lines, "The sync ended. The application's page says what still differs.")
	case run.Auto && (run.From != run.To || len(run.Recreated) > 0):
		// A new commit is news even when no container had to change.
		e.Title, e.Color = name+" synced", colorGood
	default:
		return notify.Embed{}, false
	}
	if len(commits) > 0 {
		lines = append(lines, "")
		lines = append(lines, commitLines(commits)...)
	} else if run.Target != "" {
		lines = append(lines, "", fmt.Sprintf("For commit `%s`", short(run.Target)))
	}
	if len(run.Recreated) > 0 {
		lines = append(lines, "", "Recreated: "+escape(strings.Join(run.Recreated, ", ")))
	}
	e.Description = clip(strings.Join(lines, "\n"), 4000)
	by := "automatic sync"
	if !run.Auto {
		by = "sync asked for by " + run.User
	}
	e.Footer = &notify.Footer{Text: clip(by, 200)}
	at := run.Finished
	if at.IsZero() {
		at = run.Started
	}
	e.Timestamp = at.UTC().Format(time.RFC3339)
	e.Title = clip(e.Title, 250)
	return e, true
}

// watch looks at every stack and tells of one that was wrong for watchSeen
// looks in a row, and of one that is right again after a message said so.
// When no stack can be read at all, it does the same for the host. What it
// found is kept in memory and with the stack's history, so neither a restart
// nor a history that cannot be written makes it tell the same thing again.
func (s *API) watch() {
	if s.running.Load() != nil {
		// A sync changes what runs while it does.
		return
	}
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	r, err := s.reportNow()
	if errors.Is(err, errChanging) || s.running.Load() != nil {
		// A sync began and changed what runs while it was read.
		return
	}
	s.watchHost(err)
	if err != nil {
		return
	}
	host := hostName(r.Checkout.Prefix)
	for _, st := range r.Stacks {
		if !history.IsName(st.Name) {
			continue
		}
		was, err := s.watched(st.Name)
		if err != nil {
			s.log.Error("history", "err", err)
			continue
		}
		if asCheckout(st) {
			s.setFine(st.Name, r.Checkout.Commit)
		}
		if l := st.Last; l != nil && failed(*l) && st.Sync == status.Synced && (st.Health == status.Healthy || st.Health == status.Completed) {
			// Someone set it right after the sync: what goes wrong from
			// now on is not what the sync's message told of.
			s.setCleared(st.Name, l.ID)
		}
		kind, why, hold := wrong(st, s.held(st, r))
		if hold {
			continue
		}
		var came []git.Commit
		if kind == kindUnhealthy && st.Sync == status.OutOfSync {
			// A stack that waits for what another's sync brought in can be
			// down for that alone: a service it does not have yet.
			if came = s.came(st, r); len(came) > 0 {
				kind, why = kindDrifted, merge(reasons(st, kindDrifted), why)
			}
		}
		now, say := step(was, kind)
		switch say {
		case sayWrong:
			if kind == kindDrifted && came == nil {
				came = s.came(st, r)
			}
			e := wrongMessage(host, st.Name, kind, why, came, r.Time)
			e.URL = s.link(st.Name)
			s.tell(st.Name, e)
		case sayRight:
			e := rightMessage(host, st.Name, was.Told, r.Time)
			e.URL = s.link(st.Name)
			s.tell(st.Name, e)
		}
		s.setWatched(st.Name, was, now)
	}
}

// watched is what the last looks found wrong with a stack.
func (s *API) watched(stack string) (*history.Watch, error) {
	if w, ok := s.watches[stack]; ok {
		return w, nil
	}
	w, err := s.agent.history.Watched(stack)
	if err == nil {
		s.watches[stack] = w
	}
	return w, err
}

func (s *API) setWatched(stack string, was, now *history.Watch) {
	s.watches[stack] = now
	if !sameWatch(was, now) {
		if err := s.agent.history.SetWatched(stack, now); err != nil {
			s.log.Error("history", "err", err)
		}
	}
}

// watchHost tells when the state of the host's stacks cannot be read for
// watchSeen looks in a row, err being why, and when it can be again.
func (s *API) watchHost(err error) {
	if !s.hostLoaded {
		w, err := s.agent.history.HostWatched()
		if err != nil {
			s.log.Error("history", "err", err)
		}
		s.hostWatch, s.hostLoaded = w, true
	}
	kind := ""
	if err != nil {
		kind = kindUnknown
	}
	was := s.hostWatch
	now, say := step(was, kind)
	at := s.agent.now().UTC().Format(time.RFC3339)
	switch say {
	case sayWrong:
		s.tell("", notify.Embed{Title: clip(s.hostLabel()+": the state of its applications cannot be read", 250), Color: colorBad,
			Description: clip(escape(err.Error()), 4000), Timestamp: at})
	case sayRight:
		s.tell("", notify.Embed{Title: clip(s.hostLabel()+": the state of its applications can be read again", 250), Color: colorGood, Timestamp: at})
	}
	s.hostWatch = now
	if !sameWatch(was, now) {
		if err := s.agent.history.SetHostWatched(now); err != nil {
			s.log.Error("history", "err", err)
		}
	}
}

// hostLabel is hostName for a moment when no report is at hand.
func (s *API) hostLabel() string {
	ctx, cancel := context.WithTimeout(context.Background(), statusLimit)
	defer cancel()
	c, err := s.agent.repo.Checkout(ctx)
	if err != nil {
		return hostName("")
	}
	return hostName(c.Prefix)
}

// asCheckout reports whether a stack runs as the checkout has it, whatever
// Git has beyond the checkout.
func asCheckout(st status.Stack) bool {
	if st.New || st.Sync == status.Unknown {
		return false
	}
	for _, sv := range st.Services {
		if sv.Sync != status.Synced {
			return false
		}
	}
	return true
}

// fineAt is the commit of the checkout a stack last ran as it has it, ""
// when that is not known.
func (s *API) fineAt(stack string) string {
	if c, ok := s.fine[stack]; ok {
		return c
	}
	c, err := s.agent.history.Fine(stack)
	if err != nil {
		s.log.Error("history", "err", err)
		return ""
	}
	s.fine[stack] = c
	return c
}

// setFine notes it, in memory first: a history that cannot be written does
// not make it forget.
func (s *API) setFine(stack, commit string) {
	if s.fineAt(stack) == commit {
		return
	}
	s.fine[stack] = commit
	if err := s.agent.history.SetFine(stack, commit); err != nil {
		s.log.Error("history", "err", err)
	}
}

// came are the commits for a stack that reached the checkout since it last
// ran as the checkout had it, or was last synced, and that a sync of its own
// did not bring in: a sync of another stack moves the whole checkout.
func (s *API) came(st status.Stack, r protocol.Report) []git.Commit {
	base := s.fineAt(st.Name)
	if base == "" {
		if d, err := s.agent.history.Deployed(st.Name); err == nil && d != nil {
			base = d.Commit
		}
	}
	to := r.Checkout.Commit
	if s.agent.source == nil || base == "" || base == to {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), statusLimit)
	defer cancel()
	named, counted := s.agent.where(ctx, r.Checkout.Prefix, to, st.Name)
	p, err := s.agent.source.Pending(ctx, base, to, named, counted)
	if err != nil || len(p.Commits) == 0 {
		return nil
	}
	if l := st.Last; l != nil && l.Target != "" && l.Target != base {
		// A sync of its own that failed still brought its commits in.
		own, err := s.agent.source.Pending(ctx, l.Target, to, named, counted)
		if err != nil {
			return nil
		}
		return slices.DeleteFunc(p.Commits, func(c git.Commit) bool {
			return !slices.ContainsFunc(own.Commits, func(o git.Commit) bool { return o.ID == c.ID })
		})
	}
	return p.Commits
}

// clearedAt is the failed sync of a stack it was last right after, "" when
// none is known.
func (s *API) clearedAt(stack string) string {
	if id, ok := s.cleared[stack]; ok {
		return id
	}
	id, err := s.agent.history.Cleared(stack)
	if err != nil {
		s.log.Error("history", "err", err)
		return ""
	}
	s.cleared[stack] = id
	return id
}

// setCleared notes it, in memory first, as setFine does.
func (s *API) setCleared(stack, id string) {
	if s.clearedAt(stack) == id {
		return
	}
	s.cleared[stack] = id
	if err := s.agent.history.SetCleared(stack, id); err != nil {
		s.log.Error("history", "err", err)
	}
}

// failed reports whether a sync failed or left its stack not as Git has it.
func failed(l history.Run) bool {
	return l.Result == history.Failed || l.Unsettled
}

// held reports whether the last sync of a stack failed or left it not as Git
// has it, the stack has not been right since, and Git has had nothing for
// the stack since either: that sync's message told of it.
func (s *API) held(st status.Stack, r protocol.Report) bool {
	l := st.Last
	if l == nil || l.Target == "" || !failed(*l) || s.clearedAt(st.Name) == l.ID {
		return false
	}
	to := target(r)
	if l.Target == to {
		return true
	}
	if s.agent.source == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), statusLimit)
	defer cancel()
	named, counted := s.agent.where(ctx, r.Checkout.Prefix, r.Checkout.Commit, st.Name)
	p, err := s.agent.source.Pending(ctx, l.Target, to, named, counted)
	return err == nil && len(p.Files) == 0 && p.Elsewhere == 0
}

// merge is a and what b has that a does not.
func merge(a, b []string) []string {
	for _, s := range b {
		if !slices.Contains(a, s) {
			a = append(a, s)
		}
	}
	return a
}

// wrong says what is wrong with a stack for a message: kind is "" when
// nothing is. hold is set when what is wrong is not for a message of its
// own, so what the looks found before stands: commits in Git that the stack
// waits for, and held, a sync of it that failed or left it so, which its own
// message told of. A stack the agent syncs on its own is healed before this
// look; one it could not heal is told of.
func wrong(st status.Stack, held bool) (kind string, why []string, hold bool) {
	switch {
	case st.New:
		return "", nil, true
	case st.Sync == status.Unknown:
		kind, why = kindUnknown, []string{st.Err}
	case st.Health == status.Degraded || st.Health == status.Missing:
		kind, why = kindUnhealthy, reasons(st, kindUnhealthy)
	case st.Sync == status.OutOfSync && st.Pending != nil:
		return "", nil, true
	case st.Sync == status.OutOfSync:
		kind, why = kindDrifted, reasons(st, kindDrifted)
	default:
		return "", nil, false
	}
	if held {
		return "", nil, true
	}
	return kind, why, false
}

// reasons are what the web UI says of the services that are wrong in the
// way kind is, which holds no value from an .env file (R27).
func reasons(st status.Stack, kind string) []string {
	var list []string
	for _, sv := range st.Services {
		wrong := sv.Sync != status.Synced
		if kind == kindUnhealthy {
			wrong = sv.Health == status.Degraded || sv.Health == status.Missing
		}
		if wrong && len(sv.Why) > 0 {
			why := sv.Name + ": " + strings.Join(sv.Why, "; ")
			if sv.Protected {
				why += " (protected: bring it up on the host)"
			}
			list = append(list, why)
		}
	}
	if n := len(st.Orphans); kind == kindDrifted && n == 1 {
		list = append(list, "1 container of a service that is not in the files")
	} else if kind == kindDrifted && n > 1 {
		list = append(list, fmt.Sprintf("%d containers of services that are not in the files", n))
	}
	return list
}

type say int

const (
	sayNothing say = iota
	sayWrong
	sayRight
)

// step is what a look that found kind ("" for nothing wrong) makes of what
// the last looks found, and what to tell. Once a message said a stack was
// wrong, one says when it is right again, whatever was wrong in between.
func step(was *history.Watch, kind string) (*history.Watch, say) {
	if kind == "" {
		if was != nil && was.Told != "" {
			return nil, sayRight
		}
		return nil, sayNothing
	}
	now := history.Watch{Kind: kind, Seen: 1}
	if was != nil {
		now.Told = was.Told
		if was.Kind == kind {
			// It stops counting there, so a stack that stays wrong is not
			// written on every look.
			now.Seen = min(was.Seen+1, watchSeen)
		}
	}
	if now.Seen >= watchSeen && now.Told != kind {
		now.Told = kind
		return &now, sayWrong
	}
	return &now, sayNothing
}

func sameWatch(a, b *history.Watch) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func wrongMessage(host, stack, kind string, why []string, came []git.Commit, at time.Time) notify.Embed {
	name := host + "/" + stack
	e := notify.Embed{Timestamp: at.UTC().Format(time.RFC3339)}
	var lines []string
	switch kind {
	case kindUnknown:
		e.Title, e.Color = name+": its state cannot be read", colorBad
	case kindUnhealthy:
		e.Title, e.Color = name+" is unhealthy", colorBad
	case kindDrifted:
		if len(came) > 0 {
			e.Title, e.Color = name+" waits for a sync", colorWarn
			lines = append(lines, "These commits came in with a sync of another application:")
			lines = append(lines, commitLines(came)...)
			lines = append(lines, "")
		} else {
			e.Title, e.Color = name+" drifted from Git", colorWarn
		}
	}
	for i, w := range why {
		if i == maxLines {
			lines = append(lines, fmt.Sprintf("and %d more", len(why)-i))
			break
		}
		lines = append(lines, escape(w))
	}
	e.Title = clip(e.Title, 250)
	e.Description = clip(strings.Join(lines, "\n"), 4000)
	return e
}

// commitLines are commits as a message lists them, at most maxLines.
func commitLines(commits []git.Commit) []string {
	var lines []string
	for i, c := range commits {
		if i == maxLines {
			lines = append(lines, fmt.Sprintf("and %d more", len(commits)-i))
			break
		}
		lines = append(lines, fmt.Sprintf("`%s` %s (%s)", short(c.ID), escape(c.Subject), escape(c.Author)))
	}
	return lines
}

func rightMessage(host, stack, kind string, at time.Time) notify.Embed {
	name := host + "/" + stack
	e := notify.Embed{Color: colorGood, Timestamp: at.UTC().Format(time.RFC3339)}
	switch kind {
	case kindUnknown:
		e.Title = name + ": its state can be read again"
	case kindUnhealthy:
		e.Title = name + " is healthy again"
	default:
		e.Title = name + " is as Git has it again"
	}
	e.Title = clip(e.Title, 250)
	return e
}

// tellInterrupted tells of the syncs a restart cut short.
func (s *API) tellInterrupted(runs []history.Run) {
	host := "this host"
	if c, err := s.agent.repo.Checkout(context.Background()); err == nil {
		host = hostName(c.Prefix)
	}
	for _, run := range runs {
		if e, ok := syncMessage(run, host, nil); ok {
			e.URL = s.link(run.Stack)
			s.tell(run.Stack, e)
		}
	}
}

// markdown keeps a commit subject or a reason from being read as Discord's
// markdown.
var markdown = strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "`", "\\`", "~", `\~`, "|", `\|`, ">", `\>`, "#", `\#`, "[", `\[`, "]", `\]`)

func escape(s string) string { return markdown.Replace(s) }

func short(id string) string { return id[:min(len(id), 7)] }

// clip cuts s to at most n runes.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
