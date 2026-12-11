// Package compose asks the host's own docker compose what each stack should
// be.
//
// The configuration hash Compose labels a container with depends on more than
// the files in Git: on the version of Compose, on the path the stack is
// brought up from (a symlink is not resolved) and on the environment. The
// agent gets the same hash a person's `docker compose up` would only when all
// three are the same, so it runs the host's plugin, from the path people use,
// with no variables but the ones it is told to pass.
package compose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/dor1a/mizusaki/internal/run"
)

// File is the Compose file a directory must have to be a stack.
const File = "docker-compose.yml"

// Client runs docker compose for the stacks in one directory.
type Client struct {
	// Dir holds the stacks, written the way people write it when they bring
	// one up.
	Dir string
	// Env is the whole environment of docker compose; see Env.
	Env []string
	// EnvFile, when set, is the file every command takes the values of
	// variables from (--env-file), instead of the .env in each stack's
	// directory. It is written as in Dir.
	EnvFile string
	Run     run.Func
}

// Args are the arguments of docker for a command on a stack, as a person
// would type it in Dir: the stack's Compose file, and the env file when one
// is set.
func (c *Client) Args(stack string, args ...string) []string {
	a := []string{"compose"}
	if c.EnvFile != "" {
		a = append(a, "--env-file", c.EnvFile)
	}
	return slices.Concat(a, []string{"-f", "./" + stack + "/" + File}, args)
}

// Service is what Compose would make of one service now.
type Service struct {
	Name string
	// Hash is what `docker compose up` would label the container with.
	Hash string
	// Restart is the restart setting as written, "" when there is none.
	Restart string
	// Scale is how many containers the service has.
	Scale int
	// Binds are the absolute sources of its bind mounts.
	Binds []string
	// Mounts are all of its mounts, binds among them.
	Mounts []Mount
	Labels map[string]string
}

// Mount is one of a service's volumes: a bind, a volume or a tmpfs.
type Mount struct {
	Type, Source, Target string
}

// Project is a stack as Compose reads it.
type Project struct {
	Name     string
	Services []Service
}

// dockerEnv are the variables that tell the docker CLI where the daemon is.
var dockerEnv = []string{"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_API_VERSION",
	"DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"}

// Env returns the environment to run docker with: what the CLI needs, and the
// variables named in pass, for Compose files that read one a person's shell
// exports. Nothing else gets in, since a variable in the environment wins over
// the same one in a stack's .env file. A name in pass that is not set is left
// out, and only the stacks that use it are Unknown.
func Env(pass []string, lookup func(string) (string, bool)) []string {
	var env []string
	for _, name := range slices.Concat(dockerEnv, pass) {
		if v, ok := lookup(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// MinMajor and MinMinor are the first Compose whose `config --hash` gives the
// hash `up` labels containers with. Older ones leave out what env_file brings
// in, so every service with one would look changed.
const MinMajor, MinMinor = 5, 5

// Version returns the version of the Compose plugin docker finds, and an
// error when there is none or it is too old to compare with.
func (c *Client) Version(ctx context.Context) (string, error) {
	out, _, err := c.Run(ctx, c.Dir, c.Env, "docker", "compose", "version", "--short")
	if err != nil {
		return "", fmt.Errorf("docker compose does not run; the agent's image has none, so mount the host's plugin: %w", err)
	}
	v := strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	var major, minor int
	if _, err := fmt.Sscanf(v, "%d.%d", &major, &minor); err != nil {
		return "", fmt.Errorf("docker compose version says %q", v)
	}
	if major < MinMajor || major == MinMajor && minor < MinMinor {
		return "", fmt.Errorf("docker compose is %s; from %d.%d on, its config --hash can be compared with the containers", v, MinMajor, MinMinor)
	}
	return v, nil
}

var stackName = regexp.MustCompile(`^[0-9][0-9]-`)

// IsStack reports whether a directory of this name can be a stack: it starts
// with a two-digit tier. internal/history keeps a history, and so a sync, for
// a narrower set of names.
func IsStack(name string) bool { return stackName.MatchString(name) }

// Stacks lists the stacks in Dir in the order they are brought up: the
// directories that start with a two-digit tier and hold a Compose file. A
// host can have none yet, and Git give it the first.
func (c *Client) Stacks() ([]string, error) {
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return nil, err
	}
	var stacks []string
	for _, e := range entries {
		if !IsStack(e.Name()) {
			continue
		}
		info, err := os.Stat(filepath.Join(c.Dir, e.Name(), File))
		switch {
		case err == nil && info.Mode().IsRegular():
			stacks = append(stacks, e.Name())
		case err != nil && !errors.Is(err, os.ErrNotExist) && e.IsDir():
			return nil, err
		}
	}
	return stacks, nil
}

// Project reads a stack with its default profiles. A variable the files use
// without a default and nothing sets is an error: Compose would go on with an
// empty string, and the state worked out from it would be of a stack nobody
// wants.
func (c *Client) Project(ctx context.Context, stack string) (Project, error) {
	out, err := c.config(ctx, stack, nil, "--format", "json")
	if err != nil {
		return Project{}, err
	}
	// Only these fields are read: the rest of the output holds the stack's
	// secrets.
	var raw struct {
		Name     string
		Services map[string]struct {
			Restart string
			Scale   *int
			Deploy  *struct{ Replicas *int }
			Labels  map[string]string
			Volumes []Mount
		}
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return Project{}, fmt.Errorf("docker compose config: %w", err)
	}
	hashes, err := c.hashes(ctx, stack)
	if err != nil {
		return Project{}, err
	}
	p := Project{Name: raw.Name}
	for _, name := range slices.Sorted(maps.Keys(raw.Services)) {
		r := raw.Services[name]
		s := Service{Name: name, Hash: hashes[name], Restart: r.Restart, Scale: 1, Labels: r.Labels}
		if s.Hash == "" {
			return Project{}, fmt.Errorf("docker compose config --hash has no hash for %s", name)
		}
		if r.Deploy != nil && r.Deploy.Replicas != nil {
			s.Scale = *r.Deploy.Replicas
		}
		if r.Scale != nil {
			s.Scale = *r.Scale
		}
		for _, v := range r.Volumes {
			if v.Type == "bind" {
				s.Binds = append(s.Binds, v.Source)
			}
		}
		s.Mounts = r.Volumes
		p.Services = append(p.Services, s)
	}
	return p, nil
}

// AllServices lists the services of a stack in every profile.
func (c *Client) AllServices(ctx context.Context, stack string) ([]string, error) {
	out, err := c.config(ctx, stack, []string{"--profile", "*"}, "--services")
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

func (c *Client) hashes(ctx context.Context, stack string) (map[string]string, error) {
	out, err := c.config(ctx, stack, nil, "--hash", "*")
	if err != nil {
		return nil, err
	}
	hashes := map[string]string{}
	for lines := bufio.NewScanner(bytes.NewReader(out)); lines.Scan(); {
		if name, hash, ok := strings.Cut(strings.TrimSpace(lines.Text()), " "); ok {
			hashes[name] = strings.TrimSpace(hash)
		}
	}
	return hashes, nil
}

// unset is Compose's warning about a variable with no value, quoted or not by
// its logger.
var unset = regexp.MustCompile(`The \\?"([^"\\]+)\\?" variable is not set`)

func (c *Client) config(ctx context.Context, stack string, global []string, args ...string) ([]byte, error) {
	out, stderr, err := c.Run(ctx, c.Dir, c.Env, "docker", c.Args(stack, slices.Concat(global, []string{"config"}, args)...)...)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		// What Compose says can quote a line of an env file, secrets and all,
		// so it is for whoever may read that file to see.
		return nil, fmt.Errorf("docker compose cannot read the stack; `docker %s` in %s says why", strings.Join(c.Args(stack, "config", "--quiet"), " "), c.Dir)
	}
	var names []string
	for _, m := range unset.FindAllStringSubmatch(stderr, -1) {
		names = append(names, m[1])
	}
	if len(names) > 0 {
		slices.Sort(names)
		where := "the stack's .env"
		if c.EnvFile != "" {
			where = c.EnvFile
		}
		return nil, fmt.Errorf("no value for %s: set it in %s, or pass it with MIZUSAKI_AGENT_COMPOSE_ENV",
			strings.Join(slices.Compact(names), ", "), where)
	}
	return out, nil
}
