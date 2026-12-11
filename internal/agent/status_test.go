package agent

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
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
	repo := func(url string, more ...string) map[string]string {
		env := map[string]string{"MIZUSAKI_AGENT_DIR": "/a", "MIZUSAKI_AGENT_CLONE_DIR": "/a", "MIZUSAKI_AGENT_REPO": url}
		for i := 0; i < len(more); i += 2 {
			env[more[i]] = more[i+1]
		}
		return env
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
			Config{Dir: link, CloneDir: real, Pass: []string{"HOST", "TZ"}, Branch: "main", Data: "/data", Poll: 3 * time.Minute}, ""},
		{"both given", map[string]string{"MIZUSAKI_AGENT_DIR": "/a", "MIZUSAKI_AGENT_CLONE_DIR": "/b/h1/"}, Config{Dir: "/a", CloneDir: "/b/h1", Pass: []string{}, Branch: "main", Data: "/data", Poll: 3 * time.Minute}, ""},
		{"a repository", repo("git@example.com:me/stacks.git", "MIZUSAKI_AGENT_BRANCH", "prod/x", "MIZUSAKI_AGENT_DATA", "/d", "MIZUSAKI_AGENT_POLL", "30s"),
			Config{Dir: "/a", CloneDir: "/a", Pass: []string{}, Repo: "git@example.com:me/stacks.git", Branch: "prod/x", Data: "/d", Poll: 30 * time.Second}, ""},
		{"a user in an ssh URL", repo("ssh://git@example.com/me/stacks.git"),
			Config{Dir: "/a", CloneDir: "/a", Pass: []string{}, Repo: "ssh://git@example.com/me/stacks.git", Branch: "main", Data: "/data", Poll: 3 * time.Minute}, ""},
		{"a password in the URL", repo("https://me:hunter2@example.com/stacks.git"), Config{}, "must not hold a password or a token"},
		{"a token in the URL", repo("https://hunter2@example.com/stacks.git"), Config{}, "must not hold a password or a token"},
		{"a token in the query", repo("https://example.com/stacks.git?token=hunter2"), Config{}, "must not hold a password or a token"},
		{"an option for a URL", repo("--upload-pack=hunter2"), Config{}, "is not the URL of a repository"},
		{"a URL that is none", repo("https://me:hunter2@exa mple.com/"), Config{}, "is not the URL of a repository"},
		{"an option for a branch", repo("r", "MIZUSAKI_AGENT_BRANCH", "-x"), Config{}, "is not the name of a branch"},
		{"a range for a branch", repo("r", "MIZUSAKI_AGENT_BRANCH", "a..b"), Config{}, "is not the name of a branch"},
		{"a relative data directory", repo("r", "MIZUSAKI_AGENT_DATA", "data"), Config{}, "MIZUSAKI_AGENT_DATA must be an absolute path"},
		{"polling all the time", repo("r", "MIZUSAKI_AGENT_POLL", "1s"), Config{}, "MIZUSAKI_AGENT_POLL"},
		{"polling without a unit", repo("r", "MIZUSAKI_AGENT_POLL", "30"), Config{}, "MIZUSAKI_AGENT_POLL"},
		{"an env file in the directory", repo("r", "MIZUSAKI_AGENT_ENV_FILE", ".env"),
			Config{Dir: "/a", CloneDir: "/a", Pass: []string{}, EnvFile: "/a/.env", Repo: "r", Branch: "main", Data: "/data", Poll: 3 * time.Minute}, ""},
		{"an env file outside it", repo("r", "MIZUSAKI_AGENT_ENV_FILE", "../.env"), Config{}, "must be a file in MIZUSAKI_AGENT_DIR"},
		{"an absolute env file outside it", repo("r", "MIZUSAKI_AGENT_ENV_FILE", "/etc/env"), Config{}, "must be a file in MIZUSAKI_AGENT_DIR"},
		{"discord", repo("r", "MIZUSAKI_AGENT_DISCORD_WEBHOOK_URL", "https://discord.com/api/webhooks/1/hunter2",
			"MIZUSAKI_AGENT_DISCORD_AVATAR_URL", "https://example.com/a.png", "MIZUSAKI_AGENT_WEB_URL", "https://cd.example.com/apps/h1/"),
			Config{Dir: "/a", CloneDir: "/a", Pass: []string{}, Repo: "r", Branch: "main", Data: "/data", Poll: 3 * time.Minute,
				Webhook: "https://discord.com/api/webhooks/1/hunter2", Avatar: "https://example.com/a.png", WebURL: "https://cd.example.com/apps/h1"}, ""},
		{"not a webhook", repo("r", "MIZUSAKI_AGENT_DISCORD_WEBHOOK_URL", "https://discord.com/hunter2"), Config{}, "is not a Discord webhook URL"},
		{"a page that is none", repo("r", "MIZUSAKI_AGENT_WEB_URL", "cd.example.com/apps/h1"), Config{}, "MIZUSAKI_AGENT_WEB_URL is not the address"},
		{"a password in the page", repo("r", "MIZUSAKI_AGENT_WEB_URL", "https://me:hunter2@cd.example.com/"), Config{}, "MIZUSAKI_AGENT_WEB_URL is not the address"},
		{"an avatar that is none", repo("r", "MIZUSAKI_AGENT_DISCORD_AVATAR_URL", "a.png"), Config{}, "MIZUSAKI_AGENT_DISCORD_AVATAR_URL is not the address"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := LoadConfig(func(name string) (string, bool) { v, ok := c.env[name]; return v, ok })
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) || strings.Contains(err.Error(), "hunter2") {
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
