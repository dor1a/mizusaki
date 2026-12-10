package run

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func TestQuiet(t *testing.T) {
	_, _, err := Command(context.Background(), t.TempDir(), nil, "sh", "-c", "echo TOKEN=s3cret >&2; exit 3")
	var exit *exec.ExitError
	if err == nil || !strings.Contains(err.Error(), "TOKEN=s3cret") || !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("the error: %v", err)
	}
	wrapped := fmt.Errorf("docker inspect: %w", err)
	if got, want := Quiet(wrapped), "docker inspect: sh -c: exit status 3"; got != want {
		t.Errorf("Quiet: %q, want %q", got, want)
	}
	if got := Quiet(errors.New("no value for TAG")); got != "no value for TAG" {
		t.Errorf("an error of no command: %q", got)
	}
	if Quiet(nil) != "" {
		t.Error("Quiet(nil)")
	}
}
