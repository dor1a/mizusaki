package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Detail is what Docker says of one container for the page of its service
// (R35). It leaves out the environment, the logs and what the health checks
// printed: they can hold values from .env files (R27).
type Detail struct {
	ID         string
	State      string
	ExitCode   int
	OOMKilled  bool
	Restarts   int
	StartedAt  time.Time
	FinishedAt time.Time
	// Health is starting, healthy or unhealthy, "" without a health check.
	Health string
	Checks []Check
	// Image is the ID of its image.
	Image string
}

// Check is one run of a health check.
type Check struct {
	Start, End time.Time
	ExitCode   int
}

// Event is something Docker noted of a container: die, oom, restart or
// health_status with the status.
type Event struct {
	Time   time.Time
	Action string
	// ExitCode is set for die.
	ExitCode *int
}

// Detail inspects one container.
func (c *Client) Detail(ctx context.Context, id string) (Detail, error) {
	out, _, err := c.Run(ctx, "/", c.Env, "docker", "inspect", "--type", "container", "--", id)
	if err != nil {
		return Detail{}, err
	}
	var raw []struct {
		ID           string
		Image        string
		RestartCount int
		State        struct {
			Status     string
			ExitCode   int
			OOMKilled  bool
			StartedAt  time.Time
			FinishedAt time.Time
			Health     *struct {
				Status string
				Log    []struct {
					Start, End time.Time
					ExitCode   int
				}
			}
		}
	}
	if err := json.Unmarshal(out, &raw); err != nil || len(raw) != 1 {
		return Detail{}, fmt.Errorf("docker inspect of a container: %v", err)
	}
	r := raw[0]
	d := Detail{ID: r.ID, Image: r.Image, Restarts: r.RestartCount, State: r.State.Status, ExitCode: r.State.ExitCode,
		OOMKilled: r.State.OOMKilled, StartedAt: r.State.StartedAt, FinishedAt: r.State.FinishedAt}
	if h := r.State.Health; h != nil && h.Status != "none" {
		d.Health = h.Status
		for _, l := range h.Log {
			d.Checks = append(d.Checks, Check{Start: l.Start, End: l.End, ExitCode: l.ExitCode})
		}
	}
	return d, nil
}

// Digest returns the digest an image was pulled by, such as sha256:..., ""
// for one built here. The name of the repository is left out: it can come
// from a variable.
func (c *Client) Digest(ctx context.Context, image string) (string, error) {
	out, _, err := c.Run(ctx, "/", c.Env, "docker", "image", "inspect", "--format", "{{json .RepoDigests}}", "--", image)
	if err != nil {
		return "", err
	}
	var digests []string
	if err := json.Unmarshal(bytes.TrimSpace(out), &digests); err != nil {
		return "", fmt.Errorf("docker image inspect: %w", err)
	}
	for _, d := range digests {
		if _, digest, ok := strings.Cut(d, "@"); ok {
			return digest, nil
		}
	}
	return "", nil
}

// Events returns what Docker noted of a container since a time and up to
// another: die, oom, restart and health_status. Docker keeps only its recent
// events.
func (c *Client) Events(ctx context.Context, id string, since, until time.Time) ([]Event, error) {
	// Docker takes whole seconds and leaves out the second --until names,
	// so the end goes to the next one.
	end := until.Truncate(time.Second).Add(time.Second)
	out, _, err := c.Run(ctx, "/", c.Env, "docker", "events",
		"--since", strconv.FormatInt(since.Unix(), 10), "--until", strconv.FormatInt(end.Unix(), 10),
		"--filter", "type=container", "--filter", "container="+id,
		"--filter", "event=die", "--filter", "event=oom", "--filter", "event=restart", "--filter", "event=health_status",
		"--format", "{{json .}}")
	if err != nil {
		return nil, err
	}
	var events []Event
	for lines := bufio.NewScanner(bytes.NewReader(out)); lines.Scan(); {
		var raw struct {
			Action   string
			TimeNano int64 `json:"timeNano"`
			Actor    struct {
				Attributes map[string]string
			}
		}
		if json.Unmarshal(lines.Bytes(), &raw) != nil || raw.Action == "" {
			continue
		}
		// Only the action and the exit code: the other attributes are the
		// container's labels and name, which can hold values from .env.
		e := Event{Time: time.Unix(0, raw.TimeNano).UTC(), Action: raw.Action}
		if v, ok := raw.Actor.Attributes["exitCode"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				e.ExitCode = &n
			}
		}
		events = append(events, e)
	}
	return events, nil
}
