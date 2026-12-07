package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	real := filepath.Join(t.TempDir(), "stack", "h1")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "compose")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		want Config
		err  string
	}{
		{"nothing set", nil, Config{}, "MIZUSAKI_AGENT_DIR is required"},
		{"relative", map[string]string{"MIZUSAKI_AGENT_DIR": "compose"}, Config{}, "must be an absolute path"},
		{"not there", map[string]string{"MIZUSAKI_AGENT_DIR": "/nope"}, Config{}, "MIZUSAKI_AGENT_DIR:"},
		{"a symlink stays as written", map[string]string{"MIZUSAKI_AGENT_DIR": link + "/", "MIZUSAKI_AGENT_COMPOSE_ENV": "HOST, TZ"},
			Config{Dir: link, CloneDir: real, Pass: []string{"HOST", "TZ"}}, ""},
		{"both given", map[string]string{"MIZUSAKI_AGENT_DIR": "/a", "MIZUSAKI_AGENT_CLONE_DIR": "/b/h1/"}, Config{Dir: "/a", CloneDir: "/b/h1", Pass: []string{}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := LoadConfig(func(name string) (string, bool) { v, ok := c.env[name]; return v, ok })
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("got %v, want %q", err, c.err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
	none := func(string) (string, bool) { return "", false }
	if _, err := New(Config{Dir: link, CloneDir: t.TempDir()}, none); err == nil || !strings.Contains(err.Error(), "is not the same directory") {
		t.Errorf("another directory: %v", err)
	}
	if _, err := New(Config{Dir: link, CloneDir: real, Pass: []string{"HOST"}}, none); err != nil {
		t.Errorf("a variable that is not set: %v", err)
	}
}
