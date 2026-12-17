// Package status compares a stack as Compose reads it now with the containers
// that run. It only compares: reading both sides is the caller's.
package status

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
)

// Sync is whether the containers are the ones the files describe.
type Sync string

const (
	Synced    Sync = "Synced"
	OutOfSync Sync = "OutOfSync"
	// Unknown is for a stack whose desired state could not be worked out.
	Unknown Sync = "Unknown"
)

// Health is how the containers run.
type Health string

const (
	Healthy Health = "Healthy"
	// Completed is a container that was meant to end and did, without an error.
	Completed   Health = "Completed"
	Progressing Health = "Progressing"
	Missing     Health = "Missing"
	Degraded    Health = "Degraded"
)

// worse orders the health of a service's containers and a stack's services,
// the one that stands for all of them last.
var worse = []Health{Completed, Healthy, Progressing, Missing, Degraded}

// Settle is how long a container without a health check has to run with no
// restart to count as healthy.
const Settle = 2 * time.Minute

// FilesLabel set to FilesIgnore on a service keeps changes to its mounted
// files from making it OutOfSync, for one that reads them again by itself.
const (
	FilesLabel  = "mizusaki.files"
	FilesIgnore = "ignore"
)

// ProtectedLabel set to "true" on a service keeps every sync off it, for one
// a sync runs through: the agent itself, the Docker socket proxy or the VPN
// (R58). A person brings it up on the host.
const ProtectedLabel = "mizusaki.protected"

// Guarded reports whether ct is protected by its own label. It counts
// whatever the files say now, so a commit that drops the label and changes
// the service does not have the next sync replace what it runs through.
func Guarded(ct docker.Container) bool {
	v, ok := ct.Labels[ProtectedLabel]
	return ok && v != "false"
}

// Service is the status of one service, and why it is not simply Synced and
// Healthy.
type Service struct {
	Name   string   `json:"name"`
	Sync   Sync     `json:"sync"`
	Health Health   `json:"health"`
	Why    []string `json:"why,omitempty"`
	// Mounts is set when files mounted into it changed since its container
	// was made. Compose does not see that, so a sync recreates it.
	Mounts bool `json:"mounts,omitempty"`
	// Git is why a sync to the commit in Git would change it, when Git has
	// what the checkout does not. Sync does not count it: it compares the
	// checkout with what runs.
	Git []string `json:"git,omitempty"`
	// Protected is set for a service no sync touches (R58), by the files or
	// by the label of a container that runs.
	Protected bool `json:"protected,omitempty"`
	// Held is set when it is the label of a container, which counts whatever
	// the files say. It stays in the agent.
	Held bool `json:"-"`
	// Containers are in the order of their numbers.
	Containers []Container `json:"containers,omitempty"`
}

// Container is one container and how it runs. It goes by its short ID and
// the number Compose gave it: a container_name can hold a value from .env.
type Container struct {
	ID     string `json:"id"`
	Number int    `json:"number,omitempty"`
	// State is Docker's, and Check its health check's, "" without one.
	State string `json:"state"`
	// Sync is whether it is the container the files describe, "" for one of
	// no service.
	Sync     Sync      `json:"sync,omitempty"`
	Check    string    `json:"check,omitempty"`
	Health   Health    `json:"health"`
	Restarts int       `json:"restarts,omitempty"`
	Started  time.Time `json:"started,omitzero"`
}

func containerOf(ct docker.Container, sync Sync, health Health) Container {
	return Container{ID: ct.ID[:min(12, len(ct.ID))], Number: ct.Number, State: ct.State, Sync: sync, Check: ct.Health, Health: health,
		Restarts: ct.RestartCount, Started: ct.StartedAt}
}

// Stack is the status of one stack.
type Stack struct {
	Name   string `json:"name"`
	Sync   Sync   `json:"sync"`
	Health Health `json:"health,omitempty"`
	// Services are in the order of their names.
	Services []Service `json:"services,omitempty"`
	// Orphans are in the order of their services. Compose leaves them running,
	// so they do not count as OutOfSync.
	Orphans []Orphan `json:"orphans,omitempty"`
	// Pending is what Git has for the stack and the checkout does not, nil
	// when there is nothing or Git is not followed.
	Pending *git.Pending `json:"pending,omitempty"`
	// New is set for a stack that is in Git only: the checkout does not have
	// it yet.
	New bool `json:"new,omitempty"`
	// Manual is set for a stack that is manual, brought up on the host by a person (R32).
	Manual bool `json:"manual,omitempty"`
	// Auto is set for a stack the host syncs on its own (R36), and Prune for
	// one whose syncs remove the containers of services gone from Git (R39).
	Auto  bool `json:"auto,omitempty"`
	Prune bool `json:"prune,omitempty"`
	// Paused is the pause of its automatic sync (R40), nil when there is none.
	Paused *history.Pause `json:"paused,omitempty"`
	// Last is its newest sync, nil when it was never synced.
	Last *history.Run `json:"last,omitempty"`
	// Err is why the status is Unknown.
	Err string `json:"error,omitempty"`
}

// Behind notes what Git has for the stack and the checkout does not. What
// runs is then not what Git says, whatever the containers are like.
func (s *Stack) Behind(p git.Pending) {
	if len(p.Files) == 0 && p.Elsewhere == 0 {
		return
	}
	s.Pending = &p
	if s.Sync != Unknown {
		s.Sync = OutOfSync
	}
}

// OnHost reports whether only a person on the host brings the stack up: it
// is Manual, or protected whole, so that a sync has nothing to bring up.
func (s Stack) OnHost() bool {
	return s.Manual || len(s.Services) > 0 && !slices.ContainsFunc(s.Services, func(sv Service) bool { return !sv.Protected })
}

// Drifted reports whether a service that a sync can bring up is not as the
// files describe it.
func (s Stack) Drifted() bool {
	return slices.ContainsFunc(s.Services, func(sv Service) bool { return !sv.Protected && sv.Sync != Synced })
}

// Prunable reports whether prune can remove what Git no longer has: Compose
// removes every orphan or none, so a protected one keeps them all (R58).
func (s Stack) Prunable() bool {
	return len(s.Orphans) > 0 && !slices.ContainsFunc(s.Orphans, func(o Orphan) bool { return o.Protected })
}

// Orphan is a container of the project whose service is gone from the files.
// It goes by its short ID: a container_name can hold a value from .env.
type Orphan struct {
	ID      string `json:"id"`
	Service string `json:"service"`
	// Container is how it runs. Its health counts for nothing else.
	Container Container `json:"container"`
	// Protected is set when its label keeps prune off it (R58).
	Protected bool `json:"protected,omitempty"`
}

// Input is everything Compare looks at.
type Input struct {
	Stack   string
	Project compose.Project
	// Dir is the directory of the stack's Compose file, and Version the
	// version of Compose the hashes are from.
	Dir, Version string
	// Containers are those of the project.
	Containers []docker.Container
	// Changed returns the tracked files mounted into a service that changed
	// since one of its containers was made.
	Changed func(compose.Service, docker.Container) ([]string, error)
	// Known are the services in every profile. Those outside Project have no
	// status of their own and are no orphans.
	Known []string
	Now   time.Time
}

// Compare works out the status of a stack.
func Compare(in Input) (Stack, error) {
	st := Stack{Name: in.Stack, Sync: Synced, Health: Completed}
	byService := map[string][]docker.Container{}
	for _, ct := range in.Containers {
		byService[ct.Service] = append(byService[ct.Service], ct)
	}
	for _, want := range in.Project.Services {
		s, err := in.service(want, byService[want.Name])
		if err != nil {
			return Stack{}, fmt.Errorf("%s: %w", want.Name, err)
		}
		delete(byService, want.Name)
		if s.Sync == OutOfSync {
			st.Sync = OutOfSync
		}
		st.Health = worst(st.Health, s.Health)
		st.Services = append(st.Services, s)
	}
	for name, cts := range byService {
		if slices.Contains(in.Known, name) {
			continue
		}
		for _, ct := range cts {
			health, _ := healthOf(ct, in.Now)
			st.Orphans = append(st.Orphans, Orphan{ID: ct.ID[:min(12, len(ct.ID))], Service: name, Container: containerOf(ct, "", health), Protected: Guarded(ct)})
		}
	}
	slices.SortFunc(st.Orphans, func(a, b Orphan) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.ID, b.ID))
	})
	return st, nil
}

func (in *Input) service(want compose.Service, have []docker.Container) (Service, error) {
	s := Service{Name: want.Name, Sync: Synced, Health: Completed}
	outOfSync := func(why string) {
		s.Sync = OutOfSync
		if !slices.Contains(s.Why, why) {
			s.Why = append(s.Why, why)
		}
	}
	switch v, ok := want.Labels[ProtectedLabel]; {
	case ok && v != "true" && v != "false":
		return Service{}, fmt.Errorf("label %s has a value other than \"true\" and \"false\"", ProtectedLabel)
	default:
		s.Held = slices.ContainsFunc(have, Guarded)
		s.Protected = v == "true" || s.Held
	}
	if len(have) == 0 && want.Scale > 0 && ends(want.Restart) {
		// stack.sh removes a container that did its work, and `up` makes it
		// again, so a missing one is as good as one that exited 0.
		s.Why = append(s.Why, "finished and removed, or not run yet")
		return s, nil
	}
	if len(have) < want.Scale {
		s.Health = Missing
		outOfSync(fmt.Sprintf("%d of %d containers", len(have), want.Scale))
	} else if len(have) > want.Scale {
		outOfSync(fmt.Sprintf("%d containers, want %d", len(have), want.Scale))
	}
	for _, ct := range have {
		if ct.Hash != want.Hash {
			outOfSync(in.differs(ct))
		}
		health, why := healthOf(ct, in.Now)
		s.Health = worst(s.Health, health)
		sync := Synced
		if ct.Hash != want.Hash {
			sync = OutOfSync
		}
		s.Containers = append(s.Containers, containerOf(ct, sync, health))
		if why != "" && !slices.Contains(s.Why, why) {
			s.Why = append(s.Why, why)
		}
		if v, ok := want.Labels[FilesLabel]; ok {
			if v != FilesIgnore {
				return Service{}, fmt.Errorf("label %s has a value other than %q", FilesLabel, FilesIgnore)
			}
			continue
		}
		if ct.State != "running" {
			// It reads its files when it starts.
			continue
		}
		files, err := in.Changed(want, ct)
		if err != nil {
			return Service{}, err
		}
		if len(files) > 0 {
			// Only how many: a path in a mount can be chosen by a value
			// from an .env file (R27).
			why := "a file it mounts changed since it started"
			if n := len(files); n > 1 {
				why = fmt.Sprintf("%d files it mounts changed since it started", n)
			}
			outOfSync(why)
			s.Mounts = true
		}
	}
	slices.SortFunc(s.Containers, func(a, b Container) int {
		return cmp.Or(cmp.Compare(a.Number, b.Number), cmp.Compare(a.ID, b.ID))
	})
	return s, nil
}

// differs says why a container's hash is not the one Compose gives now, as
// far as its labels tell.
func (in *Input) differs(ct docker.Container) string {
	switch {
	case ct.WorkingDir != in.Dir:
		return fmt.Sprintf("brought up from %s, not %s", ct.WorkingDir, in.Dir)
	case ct.ComposeVersion != in.Version:
		return fmt.Sprintf("configuration differs; made by Compose %s, now %s", ct.ComposeVersion, in.Version)
	}
	return "configuration differs"
}

// ends reports whether a service with this restart setting is meant to end. A
// service with none written may have been forgotten, so it does not count.
func ends(restart string) bool {
	return restart == "no" || restart == "on-failure" || strings.HasPrefix(restart, "on-failure:")
}

func healthOf(ct docker.Container, now time.Time) (Health, string) {
	up := now.Sub(ct.StartedAt)
	switch ct.State {
	case "running":
	case "exited":
		if ct.ExitCode == 0 && (ct.RestartPolicy == "" || ends(ct.RestartPolicy)) {
			return Completed, ""
		}
		return Degraded, fmt.Sprintf("exited with code %d", ct.ExitCode)
	case "restarting":
		return Degraded, fmt.Sprintf("restarting, %d times so far, last exit code %d", ct.RestartCount, ct.ExitCode)
	case "created":
		return Degraded, "created but never started"
	default:
		return Degraded, ct.State
	}
	switch {
	case ct.Health == "healthy":
		return Healthy, ""
	case ct.Health == "unhealthy":
		return Degraded, "its health check fails"
	case ct.RestartCount > 0 && up < Settle:
		return Degraded, fmt.Sprintf("restarted %d times, up for %s", ct.RestartCount, up.Round(time.Second))
	case ct.Health != "":
		return Progressing, "its health check has not passed yet"
	case up < Settle:
		return Progressing, fmt.Sprintf("up for %s", up.Round(time.Second))
	}
	return Healthy, ""
}

func worst(a, b Health) Health {
	if slices.Index(worse, b) > slices.Index(worse, a) {
		return b
	}
	return a
}
