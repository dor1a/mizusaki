package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // a host without zoneinfo still reads the windows' zones

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/protocol"
)

// SettingsFile is mizusaki's settings in the repository (R2), by its path
// from the top.
const SettingsFile = ".cd/mizusaki.json"

// Settings are what the repository says about the stacks.
type Settings struct {
	// Manual are patterns of <host directory>/<stack> for the stacks that are
	// manual, brought up on the host by a person (R32), matched as
	// path.Match does.
	Manual []string `json:"manual"`
	// Auto are the stacks the host syncs on its own after each fetch (R36).
	Auto []string `json:"auto"`
	// Prune are the stacks whose syncs remove the containers of services no
	// longer in Git (R39).
	Prune []string `json:"prune"`
	// Windows are times of day in which no automatic sync starts (R38).
	Windows []Window `json:"windows"`
}

// Window is a time of day, from From up to To in the time zone Zone, in
// which no automatic sync starts. To before From runs over midnight.
type Window struct {
	From string `json:"from"`
	To   string `json:"to"`
	Zone string `json:"zone"`

	from, to time.Duration
	loc      *time.Location
}

func (w *Window) parse() error {
	var err error
	if w.from, err = clock(w.From); err != nil {
		return err
	}
	if w.to, err = clock(w.To); err != nil {
		return err
	}
	if w.from == w.to {
		return fmt.Errorf("a window from %s to %s is empty", w.From, w.To)
	}
	if w.Zone == "" {
		return fmt.Errorf("the window from %s to %s has no zone, such as Asia/Seoul or UTC", w.From, w.To)
	}
	if w.loc, err = time.LoadLocation(w.Zone); err != nil {
		return fmt.Errorf("the window from %s to %s: %w", w.From, w.To, err)
	}
	return nil
}

// clock reads HH:MM as the time since midnight.
func clock(v string) (time.Duration, error) {
	t, err := time.Parse("15:04", v)
	if err != nil || len(v) != len("15:04") {
		return 0, fmt.Errorf("%q is not a time of day as HH:MM", v)
	}
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute, nil
}

// on reports whether the window is on at now.
func (w Window) on(now time.Time) bool {
	t := now.In(w.loc)
	d := time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second
	if w.from < w.to {
		return w.from <= d && d < w.to
	}
	return d >= w.from || d < w.to
}

// String is the window as the web UI shows it.
func (w Window) String() string {
	return fmt.Sprintf("%s-%s %s", w.From, w.To, w.Zone)
}

func parseSettings(data []byte) (Settings, error) {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Settings{}, fmt.Errorf("%s: something follows the JSON object", SettingsFile)
	}
	for key, list := range map[string][]string{"manual": s.Manual, "auto": s.Auto, "prune": s.Prune} {
		for _, p := range list {
			if _, err := path.Match(p, ""); err != nil || p == "" || strings.Count(p, "/") > 1 {
				return Settings{}, fmt.Errorf("%s: %s: %q is not a pattern of <host directory>/<stack>", SettingsFile, key, p)
			}
		}
	}
	for i := range s.Windows {
		if err := s.Windows[i].parse(); err != nil {
			return Settings{}, fmt.Errorf("%s: windows: %w", SettingsFile, err)
		}
	}
	return s, nil
}

// IsManual reports whether the stack in the host's directory at prefix (as
// git.Checkout has it) is manual, brought up on the host by a person.
func (s Settings) IsManual(prefix, stack string) bool {
	return matches(s.Manual, prefix, stack)
}

// IsAuto reports whether the host syncs the stack on its own. A manual-only
// stack never is, whatever auto says (R36).
func (s Settings) IsAuto(prefix, stack string) bool {
	return matches(s.Auto, prefix, stack) && !s.IsManual(prefix, stack)
}

// IsPrune reports whether a sync of the stack removes the containers of
// services no longer in Git.
func (s Settings) IsPrune(prefix, stack string) bool {
	return matches(s.Prune, prefix, stack)
}

// Window is the sync window on at now, if any.
func (s Settings) Window(now time.Time) (Window, bool) {
	for _, w := range s.Windows {
		if w.on(now) {
			return w, true
		}
	}
	return Window{}, false
}

func matches(patterns []string, prefix, stack string) bool {
	key := path.Join(strings.TrimSuffix(prefix, "/"), stack)
	for _, p := range patterns {
		if ok, _ := path.Match(p, key); ok {
			return true
		}
	}
	return false
}

// settings reads the settings the host follows: those of the branch in Git as
// last fetched, or those in the checkout's work tree, committed or not, when
// there is no branch to follow. A repository without the file has none.
func (a *Agent) settings(ctx context.Context, src string) (Settings, error) {
	var data []byte
	if a.source != nil && src != "" {
		var ok bool
		var err error
		if data, ok, err = a.source.Show(ctx, src, SettingsFile); err != nil || !ok {
			return Settings{}, err
		}
	} else {
		top, err := a.repo.Top(ctx)
		if err != nil {
			return Settings{}, err
		}
		data, err = os.ReadFile(filepath.Join(top, filepath.FromSlash(SettingsFile)))
		if errors.Is(err, fs.ErrNotExist) {
			return Settings{}, nil
		} else if err != nil {
			return Settings{}, err
		}
	}
	return parseSettings(data)
}

// stackNames are the stacks of the host: those in the checkout, and those
// Git has at commit that the checkout does not yet.
func (a *Agent) stackNames(ctx context.Context, prefix, commit string) ([]string, error) {
	names, err := a.compose.Stacks()
	if err != nil {
		return nil, fmt.Errorf("the stacks in the checkout cannot be read: %w", err)
	}
	if a.source == nil || commit == "" {
		return names, nil
	}
	files, err := a.source.Files(ctx, commit, strings.TrimSuffix(prefix, "/"))
	if err != nil {
		return nil, fmt.Errorf("the stacks in Git cannot be read: %w", err)
	}
	for _, f := range files {
		name, file, _ := strings.Cut(strings.TrimPrefix(f, prefix), "/")
		if file == compose.File && compose.IsStack(name) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// settingsAnswer answers how the agent is set up and the settings in Git it
// follows, with the stacks of the host each pattern applies to (R43). An auto
// pattern leaves out a stack that manual wins over, as the sync does.
func (s *API) settingsAnswer(w http.ResponseWriter, req *http.Request) {
	ctx, cancel := context.WithTimeout(req.Context(), statusLimit)
	defer cancel()
	a := s.agent
	out := s.setup
	if v, err := a.compose.Version(ctx); err == nil {
		out.Compose = v
	}
	f := protocol.SettingsFile{Path: SettingsFile}
	read := func() (Settings, error) {
		if a.source == nil {
			return a.settings(ctx, "")
		}
		fetched, err := a.source.Fetched()
		if err != nil {
			return Settings{}, err
		}
		if fetched.At.IsZero() {
			return Settings{}, errors.New("not fetched from Git yet")
		}
		if f.Commit, err = a.source.Tip(ctx); err != nil {
			return Settings{}, err
		}
		return a.settings(ctx, f.Commit)
	}
	set, err := read()
	var c git.Checkout
	var names []string
	if err == nil {
		if c, err = a.repo.Checkout(ctx); err != nil {
			err = fmt.Errorf("the checkout cannot be read: %w", err)
		}
	}
	if err == nil {
		names, err = a.stackNames(ctx, c.Prefix, f.Commit)
	}
	if err != nil {
		f.Err = err.Error()
		out.File = f
		answer(w, http.StatusOK, out)
		return
	}
	// patterns are the stacks each pattern applies to; skip leaves out one
	// that another setting wins over.
	patterns := func(list []string, skip func(string) bool) []protocol.Pattern {
		var all []protocol.Pattern
		for _, p := range list {
			pt := protocol.Pattern{Pattern: p}
			for _, name := range names {
				if matches([]string{p}, c.Prefix, name) && !skip(name) {
					pt.Stacks = append(pt.Stacks, name)
				}
			}
			all = append(all, pt)
		}
		return all
	}
	none := func(string) bool { return false }
	manual := func(name string) bool { return set.IsManual(c.Prefix, name) }
	f.Manual, f.Auto, f.Prune = patterns(set.Manual, none), patterns(set.Auto, manual), patterns(set.Prune, none)
	now := a.now()
	for _, win := range set.Windows {
		f.Windows = append(f.Windows, protocol.Window{From: win.From, To: win.To, Zone: win.Zone, On: win.on(now)})
	}
	out.File = f
	answer(w, http.StatusOK, out)
}
