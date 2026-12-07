// Package run runs the commands the agent reads state with.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// Func runs a command in dir with exactly env and returns what it printed. A
// command that fails returns an error that holds the end of its stderr.
type Func func(ctx context.Context, dir string, env []string, name string, args ...string) (stdout []byte, stderr string, err error)

// Command is the Func that runs real commands.
func Command(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// PWD keeps dir as written. Compose takes its working directory from it,
	// and a symlink resolved there would change every relative mount's path.
	cmd.Dir, cmd.Env = dir, append(append([]string{}, env...), "PWD="+dir)
	// A child left holding the pipes must not keep Run waiting.
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		what := name
		if len(args) > 0 {
			what += " " + args[0]
		}
		var exit *exec.ExitError
		if tail := lastLine(stderr.String()); tail != "" && errors.As(err, &exit) {
			err = fmt.Errorf("%s: %s (%w)", what, tail, err)
		} else {
			err = fmt.Errorf("%s: %w", what, err)
		}
	}
	return stdout.Bytes(), stderr.String(), err
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
