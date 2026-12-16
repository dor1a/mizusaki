package compose

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// fake answers docker compose by the last arguments of the command.
func fake(t *testing.T, stderr string, answers map[string]string) *Client {
	return &Client{Dir: "/docker/compose", Env: []string{"A=1"},
		Run: func(_ context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
			if dir != "/docker/compose" || !slices.Equal(env, []string{"A=1"}) || name != "docker" {
				t.Errorf("ran %s in %s with %q", name, dir, env)
			}
			line := strings.Join(args, " ")
			out, ok := answers[line]
			if !ok {
				t.Errorf("unexpected docker %s", line)
			}
			return []byte(out), stderr, nil
		}}
}

func TestProject(t *testing.T) {
	const base = "compose -f ./50-apps/docker-compose.yml config "
	answers := map[string]string{
		base + "--format json": `{"name":"50-apps","services":{
			"web":{"restart":"unless-stopped","labels":{"a":"b"},"environment":{"TOKEN":"secret"},"volumes":[
				{"type":"bind","source":"/docker/compose/50-apps/web","target":"/w"},{"type":"volume","source":"data","target":"/d"}]},
			"many":{"deploy":{"replicas":3}},"scaled":{"scale":0,"deploy":{"replicas":3}}}}`,
		base + "--hash *": "many aa\nscaled bb\nweb cc\n",
	}
	p, err := fake(t, "", answers).Project(context.Background(), "50-apps")
	if err != nil {
		t.Fatal(err)
	}
	want := Project{Name: "50-apps", Services: []Service{
		{Name: "many", Hash: "aa", Scale: 3},
		{Name: "scaled", Hash: "bb", Scale: 0},
		{Name: "web", Hash: "cc", Restart: "unless-stopped", Scale: 1, Binds: []string{"/docker/compose/50-apps/web"}, Labels: map[string]string{"a": "b"},
			Mounts: []Mount{{"bind", "/docker/compose/50-apps/web", "/w"}, {"volume", "data", "/d"}}},
	}}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("got %+v", p)
	}

	for _, stderr := range []string{
		`time="2026-01-02T03:04:05Z" level=warning msg="The \"HOST\" variable is not set. Defaulting to a blank string."` + "\n" +
			`time="2026-01-02T03:04:05Z" level=warning msg="The \"HOST\" variable is not set. Defaulting to a blank string."`,
		`WARN[0000] The "HOST" variable is not set. Defaulting to a blank string.`,
	} {
		if _, err := fake(t, stderr, answers).Project(context.Background(), "50-apps"); err == nil || !strings.HasPrefix(err.Error(), "no value for HOST:") {
			t.Errorf("unset variable: %v", err)
		}
	}
	answers[base+"--hash *"] = "many aa\nscaled bb\n"
	if _, err := fake(t, "", answers).Project(context.Background(), "50-apps"); err == nil || !strings.Contains(err.Error(), "no hash for web") {
		t.Errorf("no hash: %v", err)
	}
}

// TestErrorHidesOutput keeps a line of an env file, which Compose quotes when
// it cannot read it, out of what the agent reports.
func TestErrorHidesOutput(t *testing.T) {
	c := &Client{Dir: "/docker/compose", Run: func(context.Context, string, []string, string, ...string) ([]byte, string, error) {
		const said = `failed to read .env: line 3: unexpected character "+" in variable name "hunter2+x"`
		return nil, said, errors.New("docker compose: " + said)
	}}
	_, err := c.Project(context.Background(), "50-apps")
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "-f ./50-apps/docker-compose.yml config --quiet") {
		t.Errorf("got %v", err)
	}
}

func TestVersion(t *testing.T) {
	for out, want := range map[string]string{"5.6.1\n": "5.6.1", "v5.5.0": "5.5.0", "5.10.0-rc.1": "5.10.0-rc.1", "6.0.0": "6.0.0",
		"5.4.0": "", "2.40.3-desktop.1": "", "dev": ""} {
		got, err := fake(t, "", map[string]string{"compose version --short": out}).Version(context.Background())
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: got %q, %v", out, got, err)
		}
	}
}

func TestEnv(t *testing.T) {
	vars := map[string]string{"PATH": "/bin", "DOCKER_HOST": "tcp://127.0.0.1:2375", "HOST": "web1", "TOKEN": "x", "EMPTY": "", "COMPOSE_FILE": "y"}
	lookup := func(name string) (string, bool) { v, ok := vars[name]; return v, ok }
	env := Env([]string{"HOST", "EMPTY", "NOPE"}, lookup)
	if want := []string{"PATH=/bin", "DOCKER_HOST=tcp://127.0.0.1:2375", "HOST=web1", "EMPTY="}; !slices.Equal(env, want) {
		t.Errorf("got %q", env)
	}
}

func TestStacks(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"50-apps/docker-compose.yml", "00-host/docker-compose.yml", "99-wiki.md/docker-compose.yml",
		"60-empty/README.md", "apps/docker-compose.yml", "5-x/docker-compose.yml", "stack.sh"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&Client{Dir: dir}).Stacks()
	if want := []string{"00-host", "50-apps", "99-wiki.md"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := (&Client{Dir: t.TempDir()}).Stacks(); err != nil || len(got) != 0 {
		t.Errorf("no stacks: %q, %v", got, err)
	}
	if _, err := (&Client{Dir: filepath.Join(t.TempDir(), "none")}).Stacks(); err == nil {
		t.Error("a directory that is not there is no error")
	}
}

func TestArgs(t *testing.T) {
	c := &Client{Dir: "/docker/compose"}
	if got, want := c.Args("50-apps", "up", "-d"), []string{"compose", "-f", "./50-apps/docker-compose.yml", "up", "-d"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	c.EnvFile = "/docker/compose/.env"
	if got, want := c.Args("50-apps", "config"), []string{"compose", "--env-file", "/docker/compose/.env", "-f", "./50-apps/docker-compose.yml", "config"}; !slices.Equal(got, want) {
		t.Errorf("with an env file: got %q, want %q", got, want)
	}
}

func TestWritten(t *testing.T) {
	answers := map[string]string{
		"compose -f ./50-apps/docker-compose.yml config --no-interpolate --format json": `{"name":"50-apps","services":{"web":{
			"command":["sh","-c","echo $${HOME} ${TOKEN}"],
			"env_file":[{"path":"/c/h1/.env.web","required":true},{"path":"/c/h1/50-apps/${TOKEN}.env","required":false}],
			"environment":{"FROM_ENV":"${TOKEN}","PLAIN":"hello"},
			"image":"busybox:${TAG}",
			"networks":{"front":null},
			"ports":["${PORT}:80",{"target":9000,"published":"9000","protocol":"udp","host_ip":"127.0.0.1"}],
			"volumes":[{"type":"bind","source":"/c/h1/50-apps/config","target":"/etc/app","read_only":true},
				{"type":"bind","source":"/c/h1/deploy/${TOKEN}","target":"/x"},
				{"type":"volume","source":"${DATA_DIR}","target":"/data"},
				{"type":"tmpfs","target":"/tmp"}]},
			"list":{"environment":["A=1","B"],"networks":["back"],"labels":{"x":"$OTHER and $$NOT"}}}}`,
	}
	got, err := fake(t, "", answers).Written(context.Background(), "50-apps")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Written{
		"web": {Image: "busybox:${TAG}",
			EnvFiles:    []EnvFile{{"/c/h1/.env.web", true}, {"/c/h1/50-apps/${TOKEN}.env", false}},
			Environment: []string{"FROM_ENV", "PLAIN"},
			Variables:   []string{"DATA_DIR", "PORT", "TAG", "TOKEN"},
			Volumes: []Volume{{"bind", "/c/h1/50-apps/config", "/etc/app", true}, {"bind", "/c/h1/deploy/${TOKEN}", "/x", false},
				{"volume", "${DATA_DIR}", "/data", false}, {"tmpfs", "", "/tmp", false}},
			Ports:    []string{"${PORT}:80", "127.0.0.1:9000:9000/udp"},
			Networks: []string{"front"}},
		"list": {Environment: []string{"A", "B"}, Variables: []string{"OTHER"}, Networks: []string{"back"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	if strings.Contains(fmt.Sprint(got), "hello") {
		t.Error("a value is kept")
	}
	literal, err := fake(t, "", answers).Literal(context.Background(), "50-apps")
	if err != nil || !reflect.DeepEqual(literal, map[string]bool{"/c/h1/50-apps/config": true}) {
		t.Errorf("literal %v, %v", literal, err)
	}
}

func TestVariables(t *testing.T) {
	for text, want := range map[string][]string{
		"":                     nil,
		"$":                    nil,
		"a $$b $$$C":           {"C"},
		"${A:-x} ${B?err} $C1": {"A", "B", "C1"},
		"$1 ${} $_x":           {"_x"},
	} {
		if got := Variables(text); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q", text, got)
		}
	}
}
