package docker

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

const inspected = `[{"Id":"abc","Name":"/s-web-1","RestartCount":2,
	"State":{"Status":"running","ExitCode":0,"StartedAt":"2026-01-02T03:04:05.123456789Z","Health":{"Status":"healthy"}},
	"HostConfig":{"RestartPolicy":{"Name":"unless-stopped","MaximumRetryCount":0}},
	"Config":{"Labels":{"com.docker.compose.project":"s","com.docker.compose.service":"web","com.docker.compose.config-hash":"h",
		"com.docker.compose.project.working_dir":"/d/s","com.docker.compose.version":"5.6.1"}}},
	{"Id":"def","Name":"/s-off-1","State":{"Status":"created","StartedAt":"0001-01-01T00:00:00Z","Health":{"Status":"none"}},"Config":{"Labels":null}}]`

func TestContainers(t *testing.T) {
	gone := 1
	c := Client{Run: func(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, string, error) {
		if args[0] == "ps" {
			return []byte("abc\ndef\n"), "", nil
		}
		if gone > 0 {
			gone--
			return []byte("[]"), "", errors.New("no such container")
		}
		return []byte(inspected), "", nil
	}}
	got, err := c.Containers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []Container{
		{ID: "abc", Name: "s-web-1", Project: "s", Service: "web", Hash: "h", WorkingDir: "/d/s", ComposeVersion: "5.6.1", State: "running",
			Health: "healthy", RestartPolicy: "unless-stopped", RestartCount: 2, StartedAt: time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC),
			Labels: map[string]string{"com.docker.compose.project": "s", "com.docker.compose.service": "web", "com.docker.compose.config-hash": "h",
				"com.docker.compose.project.working_dir": "/d/s", "com.docker.compose.version": "5.6.1"}},
		{ID: "def", Name: "s-off-1", State: "created"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	gone = attempts
	if _, err := c.Containers(context.Background()); err == nil {
		t.Error("containers that keep going away are no error")
	}
}
