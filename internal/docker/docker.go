// Package docker reads the containers Compose made on this host.
package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/run"
)

// Container is one container of a Compose project and how it runs.
type Container struct {
	ID, Name         string
	Project, Service string
	// Number is the one Compose gave it among the containers of its service,
	// 0 when it gave none.
	Number int
	// Hash, WorkingDir and ComposeVersion are what Compose noted when it made
	// the container: the hash of its configuration, the directory of the
	// Compose file, and its own version.
	Hash, WorkingDir, ComposeVersion string
	// State is Docker's: created, running, paused, restarting, removing,
	// exited or dead.
	State string
	// Health is starting, healthy or unhealthy, and "" without a health check.
	Health        string
	RestartPolicy string
	RestartCount  int
	ExitCode      int
	StartedAt     time.Time
	// Labels are all it has. They can hold values from .env files, so they
	// stay in the agent (R27).
	Labels map[string]string
}

// Client runs the docker CLI.
type Client struct {
	Env []string
	Run run.Func
}

// attempts is how often Containers starts over when a container goes away
// between listing and inspecting it.
const attempts = 3

// Containers returns the containers of every Compose project, without the
// one-off ones of `docker compose run`.
func (c *Client) Containers(ctx context.Context) ([]Container, error) {
	var err error
	for range attempts {
		var out []byte
		out, _, err = c.Run(ctx, "/", c.Env, "docker", "ps", "--all", "--quiet", "--no-trunc",
			"--filter", "label=com.docker.compose.project", "--filter", "label=com.docker.compose.oneoff=False")
		if err != nil {
			return nil, err
		}
		ids := strings.Fields(string(out))
		if len(ids) == 0 {
			return nil, nil
		}
		out, _, err = c.Run(ctx, "/", c.Env, "docker", append([]string{"inspect", "--type", "container"}, ids...)...)
		if err == nil {
			return parse(out)
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, err
}

func parse(data []byte) ([]Container, error) {
	var raw []struct {
		ID, Name     string
		RestartCount int
		State        struct {
			Status    string
			ExitCode  int
			StartedAt time.Time
			Health    *struct{ Status string }
		}
		HostConfig struct{ RestartPolicy struct{ Name string } }
		Config     struct{ Labels map[string]string }
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	list := make([]Container, 0, len(raw))
	for _, r := range raw {
		label := func(name string) string { return r.Config.Labels["com.docker.compose."+name] }
		ct := Container{
			ID: r.ID, Name: strings.TrimPrefix(r.Name, "/"),
			Project: label("project"), Service: label("service"),
			Hash: label("config-hash"), WorkingDir: label("project.working_dir"), ComposeVersion: label("version"),
			State: r.State.Status, RestartPolicy: r.HostConfig.RestartPolicy.Name, RestartCount: r.RestartCount,
			ExitCode: r.State.ExitCode, StartedAt: r.State.StartedAt, Labels: r.Config.Labels,
		}
		ct.Number, _ = strconv.Atoi(label("container-number"))
		// Docker says "none" for a health check that is turned off.
		if h := r.State.Health; h != nil && h.Status != "none" {
			ct.Health = h.Status
		}
		list = append(list, ct)
	}
	return list, nil
}
