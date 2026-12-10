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
	Target   string    `json:"target,omitempty"`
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

// write replaces the file in one step, so a reader finds the old one or the
// new one.
func (s *Store) write(stack string, r record) error {
	path, err := s.path(stack)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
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

// Interrupted marks every sync that is still Running as Failed. It is for an
// agent that starts: one that was running then did not end.
func (s *Store) Interrupted(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.Dir, "stacks"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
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
				changed = true
			}
		}
		if changed {
			errs = append(errs, s.write(stack, r))
		}
	}
	return errors.Join(errs...)
}
