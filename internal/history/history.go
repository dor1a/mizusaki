// Package history keeps, on the agent, the syncs of each stack and what the
// last one deployed (R22, R30, R31). Each stack has one JSON file in the
// agent's data directory, replaced in one step on every change.
package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Keep is how many syncs of a stack are kept.
const Keep = 20

// Result is how a sync went.
type Result string

const (
	Running   Result = "Running"
	Succeeded Result = "Succeeded"
	// Unchanged is a sync that found the stack Synced and left it alone.
	Unchanged Result = "Unchanged"
	Failed    Result = "Failed"
)

// Run is one sync of one stack.
type Run struct {
	ID    string `json:"id"`
	Stack string `json:"stack"`
	// User is who asked for it, as the server names them.
	User string `json:"user"`
	// Auto is set for a sync the agent started on its own (R36).
	Auto bool `json:"auto,omitempty"`
	// From and To are the commits of the checkout before and after.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Target is the commit in Git the sync was for: the tip of the branch
	// followed, or the checkout's commit when none is. An automatic sync is
	// not started again for the commit one failed for (R37).
	Target string `json:"target,omitempty"`
	// Commit is Target as Git described it when the sync noted it (R52).
	// Syncs from before protocol 7 have none.
	Commit   *Commit   `json:"commit,omitempty"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished,omitzero"`
	Result   Result    `json:"result"`
	// Err is why it failed. It never holds what a command printed (R30).
	Err string `json:"error,omitempty"`
	// Unsettled is set when the stack was still not as Git has it after the
	// sync ended. An automatic sync is not started again for its commit (R37).
	Unsettled bool `json:"unsettled,omitempty"`
	// Recreated are the services whose containers it replaced.
	Recreated []string `json:"recreated,omitempty"`
	// Options are what it was asked with (R45).
	Options Options `json:"options,omitzero"`
	// Steps are what it did so far, in order (R46).
	Steps []Step `json:"steps,omitempty"`
	// Done is what it did to each service, once it brought the stack up.
	Done []Done `json:"done,omitempty"`
}

// Commit is who made a commit, when, and the first line of its message.
type Commit struct {
	ID      string    `json:"id"`
	Author  string    `json:"author"`
	Time    time.Time `json:"time"`
	Subject string    `json:"subject"`
}

// Options are what a sync was asked with (R45).
type Options struct {
	// Prune is whether it removed the containers of services gone from Git:
	// as asked, or as the stack's setting has it (R39).
	Prune bool `json:"prune,omitempty"`
	// Force recreates the services it syncs even when they are Synced.
	Force bool `json:"force,omitempty"`
	// Services are the services it was asked to sync, all when empty.
	Services []string `json:"services,omitempty"`
}

// StepState is how a step of a sync went.
type StepState string

const (
	StepRunning StepState = "Running"
	StepDone    StepState = "Done"
	StepFailed  StepState = "Failed"
	// StepSkipped is a step the sync had no need of.
	StepSkipped StepState = "Skipped"
)

// The steps of a sync, in the order it takes them (R46).
const (
	StepLock        = "lock"
	StepFetch       = "fetch"
	StepSettings    = "settings"
	StepCheckout    = "checkout"
	StepFastForward = "fast-forward"
	StepEnv         = "env"
	StepUp          = "up"
	StepMounts      = "mounts"
	StepRecord      = "record"
	// StepStopped is where a sync that stopped between two steps stopped.
	StepStopped = "stopped"
)

// Step is one step of a sync. Its error never holds what a command printed
// (R30).
type Step struct {
	Name     string    `json:"name"`
	State    StepState `json:"state"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	Err      string    `json:"error,omitempty"`
}

// Action is what a sync did to one service.
type Action string

const (
	Recreated Action = "Recreated"
	// Left is a service whose containers it left as they were.
	Left Action = "Left"
	// Removed is a service gone from Git whose containers prune removed.
	Removed Action = "Removed"
	// NotChosen is a service left out of a sync of some services.
	NotChosen Action = "NotChosen"
	// Protected is a service left out as it is protected (R58).
	Protected Action = "Protected"
)

// Done is what a sync did to one service.
type Done struct {
	Service string `json:"service"`
	Action  Action `json:"action"`
}

// Clone is a copy of r that shares nothing with it.
func (r Run) Clone() Run {
	r.Recreated = slices.Clone(r.Recreated)
	r.Options.Services = slices.Clone(r.Options.Services)
	r.Steps = slices.Clone(r.Steps)
	r.Done = slices.Clone(r.Done)
	if r.Commit != nil {
		c := *r.Commit
		r.Commit = &c
	}
	return r
}

// Stop ends the step that runs as Failed with why, at now. A sync that
// stopped between two steps gets a Failed step of its own, so the history
// says where it stopped.
func (r *Run) Stop(now time.Time, why string) {
	stopped := false
	for i := range r.Steps {
		if r.Steps[i].State == StepRunning {
			r.Steps[i].State, r.Steps[i].Finished, r.Steps[i].Err = StepFailed, now, why
			stopped = true
		}
	}
	if !stopped && !slices.ContainsFunc(r.Steps, func(s Step) bool { return s.State == StepFailed }) {
		r.Steps = append(r.Steps, Step{Name: StepStopped, State: StepFailed, Started: now, Finished: now, Err: why})
	}
}

// Deployed is what the last sync that brought a stack up left running.
type Deployed struct {
	Commit   string             `json:"commit"`
	At       time.Time          `json:"at"`
	Services map[string]Service `json:"services"`
}

// Service is one service as deployed: its containers, and a SHA-256 of each
// tracked file it mounts, by the file's path in the host's directory.
type Service struct {
	Containers []string          `json:"containers"`
	Files      map[string]string `json:"files,omitempty"`
}

// Has reports whether the container is one this record is about.
func (s Service) Has(id string) bool { return slices.Contains(s.Containers, id) }

// Service returns the record of one service. A nil Deployed has none.
func (d *Deployed) Service(name string) (Service, bool) {
	if d == nil {
		return Service{}, false
	}
	s, ok := d.Services[name]
	return s, ok
}

type record struct {
	// Runs are the newest first.
	Runs     []Run     `json:"runs"`
	Deployed *Deployed `json:"deployed,omitempty"`
	Paused   *Pause    `json:"paused,omitempty"`
	Watch    *Watch    `json:"watch,omitempty"`
	// Fine is the commit of the checkout the stack last ran as it has it.
	Fine string `json:"fine,omitempty"`
	// Cleared is the ID of a sync that failed or left the stack unsettled
	// and after which the stack was seen as Git has it and healthy.
	Cleared string `json:"cleared,omitempty"`
}

// Watch is what the agent last found wrong with a stack, for the messages it
// sends (M5). It is kept, so a restart neither repeats a message nor loses
// count.
type Watch struct {
	// Kind is what is wrong, such as drifted or unhealthy.
	Kind string `json:"kind"`
	// Seen is how many looks in a row found it so.
	Seen int `json:"seen"`
	// Told is what a message last said was wrong, "" when none did since
	// the stack was last right.
	Told string `json:"told,omitempty"`
}

// Pause is who paused the automatic sync of a stack (R40) and when.
type Pause struct {
	User string    `json:"user"`
	At   time.Time `json:"at"`
}

// Store is the files in one directory.
type Store struct {
	Dir string
	mu  sync.Mutex
}

// stackName is the names of the stacks a history is kept for, which go into
// file names.
var stackName = regexp.MustCompile(`^[0-9][0-9]-[A-Za-z0-9._-]+$`)

// NameRule says which stacks have a history and can be synced.
const NameRule = "a history is kept only for stacks named NN-<letters, digits, dots, dashes and underscores>; rename the directory"

// IsName reports whether a history can be kept for the stack.
func IsName(stack string) bool { return stackName.MatchString(stack) && stack == filepath.Base(stack) }

func (s *Store) path(stack string) (string, error) {
	if !IsName(stack) {
		return "", fmt.Errorf("%s: %s", stack, NameRule)
	}
	return filepath.Join(s.Dir, "stacks", stack+".json"), nil
}

func (s *Store) read(stack string) (record, error) {
	var r record
	path, err := s.path(stack)
	if err != nil {
		return r, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return record{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// write replaces the file of a stack.
func (s *Store) write(stack string, r record) error {
	path, err := s.path(stack)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, data)
}

// writeFile replaces a file in one step, so a reader finds the old one or the
// new one.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".stack-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Runs returns the syncs of a stack, the newest first.
func (s *Store) Runs(stack string) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	return r.Runs, err
}

// Last returns the newest sync of a stack, nil when there is none.
func (s *Store) Last(stack string) (*Run, error) {
	runs, err := s.Runs(stack)
	if err != nil || len(runs) == 0 {
		return nil, err
	}
	return &runs[0], nil
}

// Deployed returns what the last sync of a stack deployed, nil when no sync
// has.
func (s *Store) Deployed(stack string) (*Deployed, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	return r.Deployed, err
}

// Put adds a sync, or replaces the one with its ID, and drops the oldest
// beyond Keep.
func (s *Store) Put(run Run) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(run.Stack)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(r.Runs, func(have Run) bool { return have.ID == run.ID }); i >= 0 {
		r.Runs[i] = run
	} else {
		r.Runs = slices.Insert(r.Runs, 0, run)
	}
	r.Runs = r.Runs[:min(len(r.Runs), Keep)]
	return s.write(run.Stack, r)
}

// SetDeployed notes what a sync of a stack left running.
func (s *Store) SetDeployed(stack string, d Deployed) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	if err != nil {
		return err
	}
	r.Deployed = &d
	return s.write(stack, r)
}

// Paused returns the pause of a stack's automatic sync, nil when it is not
// paused.
func (s *Store) Paused(stack string) (*Pause, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	return r.Paused, err
}

// SetPaused pauses the automatic sync of a stack, or starts it again with
// nil.
func (s *Store) SetPaused(stack string, p *Pause) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	if err != nil {
		return err
	}
	r.Paused = p
	return s.write(stack, r)
}

// Watched returns what the agent last found wrong with a stack, nil when
// nothing.
func (s *Store) Watched(stack string) (*Watch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	return r.Watch, err
}

// SetWatched notes what the agent found wrong with a stack, nil for nothing.
func (s *Store) SetWatched(stack string, w *Watch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	if err != nil {
		return err
	}
	r.Watch = w
	return s.write(stack, r)
}

// KeepMessages is how many messages the agent keeps.
const KeepMessages = 200

// Message is one the agent made for Discord (M5) and what became of it. It
// holds names, commits and reasons, never a value from an .env file (R27).
type Message struct {
	ID int64     `json:"id"`
	At time.Time `json:"at"`
	// Stack is the application it is about, "" for the host.
	Stack string `json:"stack,omitempty"`
	Title string `json:"title"`
	// Text is the body, in Discord's markdown.
	Text   string `json:"text,omitempty"`
	Footer string `json:"footer,omitempty"`
	// Tone is bad, warn or good.
	Tone  string `json:"tone"`
	State string `json:"state"`
	// Err is why it could not be sent.
	Err string `json:"error,omitempty"`
}

// What became of a message.
const (
	// Waiting is a message in the queue.
	Waiting = "waiting"
	Sent    = "sent"
	// NotSent is a message that failed, did not fit in the queue, or was
	// left when the agent stopped; Err says which.
	NotSent = "not sent"
	// Kept is a message of a host that sends none: it has no webhook.
	Kept = "kept"
)

// Messages returns the messages kept, the oldest first.
func (s *Store) Messages() ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []Message
	path := filepath.Join(s.Dir, "messages.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return list, nil
}

// SetMessages replaces the messages kept with the last KeepMessages of list.
func (s *Store) SetMessages(list []Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(list[max(0, len(list)-KeepMessages):])
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(s.Dir, "messages.json"), data)
}

// Fine returns the commit of the checkout a stack last ran as it has it, ""
// when that is not known.
func (s *Store) Fine(stack string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	return r.Fine, err
}

// SetFine notes the commit of the checkout a stack runs as it has it.
func (s *Store) SetFine(stack, commit string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	if err != nil {
		return err
	}
	r.Fine = commit
	return s.write(stack, r)
}

// Cleared returns the ID of the last sync of a stack that failed or left it
// unsettled and after which it was right, "" when none is known.
func (s *Store) Cleared(stack string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	return r.Cleared, err
}

// SetCleared notes that the stack was right after the sync id.
func (s *Store) SetCleared(stack, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.read(stack)
	if err != nil {
		return err
	}
	r.Cleared = id
	return s.write(stack, r)
}

// HostWatched returns what the agent last found wrong with the host as a
// whole, nil when nothing.
func (s *Store) HostWatched() (*Watch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var w *Watch
	data, err := os.ReadFile(filepath.Join(s.Dir, "host.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(s.Dir, "host.json"), err)
	}
	return w, nil
}

// SetHostWatched notes what the agent found wrong with the host, nil for
// nothing.
func (s *Store) SetHostWatched(w *Watch) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(w)
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(s.Dir, "host.json"), data)
}

// Interrupted marks every sync that is still Running as Failed and returns
// them. It is for an agent that starts: one that was running then did not
// end.
func (s *Store) Interrupted(now time.Time) ([]Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.Dir, "stacks"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var errs []error
	var ended []Run
	for _, e := range entries {
		stack, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !stackName.MatchString(stack) {
			continue
		}
		r, err := s.read(stack)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		changed := false
		for i := range r.Runs {
			if r.Runs[i].Result == Running {
				r.Runs[i].Result, r.Runs[i].Finished = Failed, now.UTC()
				r.Runs[i].Err = "the agent stopped before the sync ended"
				r.Runs[i].Stop(now.UTC(), r.Runs[i].Err)
				changed = true
				ended = append(ended, r.Runs[i])
			}
		}
		if changed {
			errs = append(errs, s.write(stack, r))
		}
	}
	return ended, errors.Join(errs...)
}
