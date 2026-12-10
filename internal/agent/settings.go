package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// SettingsFile is mizusaki's settings in the repository (R2), by its path
// from the top.
const SettingsFile = ".cd/mizusaki.json"

// Settings are what the repository says about the stacks.
type Settings struct {
	// Manual are patterns of <host directory>/<stack> for the stacks that are
	// synced by hand only (R32), matched as path.Match does.
	Manual []string `json:"manual"`
}

func parseSettings(data []byte) (Settings, error) {
	var s Settings
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Settings{}, fmt.Errorf("%s: %w", SettingsFile, err)
	}
	if dec.More() {
		return Settings{}, fmt.Errorf("%s: more than one JSON value", SettingsFile)
	}
	for _, p := range s.Manual {
		if _, err := path.Match(p, ""); err != nil || p == "" || strings.Count(p, "/") > 1 {
			return Settings{}, fmt.Errorf("%s: %q is not a pattern of <host directory>/<stack>", SettingsFile, p)
		}
	}
	return s, nil
}

// IsManual reports whether the stack in the host's directory at prefix (as
// git.Checkout has it) is synced by hand only.
func (s Settings) IsManual(prefix, stack string) bool {
	key := path.Join(strings.TrimSuffix(prefix, "/"), stack)
	for _, p := range s.Manual {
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
