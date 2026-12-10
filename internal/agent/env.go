package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// envKey is the name of a variable an env file sets.
var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// envKeys are the keys an env file sets, as Compose reads one: KEY=value or
// KEY: value lines, with comments, blank lines and an `export ` before the
// key allowed, and a value in quotes that runs over lines. The values are not
// kept.
func envKeys(data []byte) map[string]bool {
	keys := map[string]bool{}
	text := strings.TrimPrefix(string(data), "\ufeff")
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		at := strings.IndexAny(line, "=:")
		if at < 0 {
			if envKey.MatchString(line) {
				keys[line] = true
			}
			continue
		}
		key, value := strings.TrimSpace(line[:at]), strings.TrimSpace(line[at+1:])
		if envKey.MatchString(key) {
			keys[key] = true
		}
		// A quoted value runs to its closing quote, over lines if need be.
		if value == "" || (value[0] != '\'' && value[0] != '"') {
			continue
		}
		q := value[0]
		rest := value[1:]
		for !closes(rest, q) && i+1 < len(lines) {
			i++
			rest = lines[i]
		}
	}
	return keys
}

// closes reports whether text holds the quote q that ends a value, one not
// escaped with a backslash in double quotes.
func closes(text string, q byte) bool {
	for j := 0; j < len(text); j++ {
		switch {
		case q == '"' && text[j] == '\\':
			j++
		case text[j] == q:
			return true
		}
	}
	return false
}

// checkEnv says which keys the example beside the env file lists that the env
// file lacks (R41): `.env.example` for `.env`. It names the keys, never a
// value. The example is the one in Git at commit, from the checkout's
// directory at prefix, or the checkout's own with no commit. Without an env
// file setting each stack takes the .env in its directory, so the stack's
// own is checked, when a stack is given. Without an example there is
// nothing to check.
func (a *Agent) checkEnv(ctx context.Context, commit, prefix, stack string) error {
	envFile := a.compose.EnvFile
	if envFile == "" {
		if stack == "" {
			return nil
		}
		envFile = filepath.Join(a.dir, stack, ".env")
	}
	example := envFile + ".example"
	var want []byte
	if a.source != nil && commit != "" {
		rel, err := filepath.Rel(a.dir, example)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("%s is not in %s", example, a.dir)
		}
		data, ok, err := a.source.Show(ctx, commit, path.Join(prefix, filepath.ToSlash(rel)))
		if err != nil || !ok {
			return err
		}
		want = data
	} else {
		data, err := os.ReadFile(example)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		want = data
	}
	have, err := os.ReadFile(envFile)
	if errors.Is(err, fs.ErrNotExist) {
		have = nil
	} else if err != nil {
		return err
	}
	keys := envKeys(have)
	var missing []string
	for k := range envKeys(want) {
		if !keys[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	name := func(p string) string {
		if rel, err := filepath.Rel(a.dir, p); err == nil {
			return rel
		}
		return p
	}
	what, them := "a key", "it"
	if len(missing) > 1 {
		what, them = fmt.Sprintf("%d keys", len(missing)), "them"
	}
	return fmt.Errorf("%s lacks %s that %s lists: %s; add %s on the host, empty if need be", name(envFile), what, name(example), strings.Join(missing, ", "), them)
}
