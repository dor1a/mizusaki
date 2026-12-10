// Package run runs the commands the agent reads state with.
package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Func runs a command in dir with exactly env and returns what it printed. A
// command that fails returns an error that holds the end of its stderr.
type Func func(ctx context.Context, dir string, env []string, name string, args ...string) (stdout []byte, stderr string, err error)

// Error is a command that failed, with the last line it wrote to stderr.
type Error struct {
	What   string // the command and its first argument
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("%s: %s (%v)", e.What, e.Stderr, e.Err)
	}
	return fmt.Sprintf("%s: %v", e.What, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Quiet is the message of err with what failed commands wrote to stderr left
// out, for where that cannot go: it can hold values from .env files.
func Quiet(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var e *Error
	for errors.As(err, &e) {
		if e.Stderr != "" {
			msg = strings.Replace(msg, e.Error(), fmt.Sprintf("%s: %v", e.What, e.Err), 1)
		}
		err = e.Err
	}
	return msg
}

// Command is the Func that runs real commands.
func Command(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, string, error) {
	return CommandFiles(ctx, dir, env, nil, name, args...)
}

// CommandFiles runs a command like Command and passes it files as well, from
// file descriptor 3 on, which it and what it starts keep open.
func CommandFiles(ctx context.Context, dir string, env []string, files []*os.File, name string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// PWD keeps dir as written. Compose takes its working directory from it,
	// and a symlink resolved there would change every relative mount's path.
	cmd.Dir, cmd.Env = dir, append(append([]string{}, env...), "PWD="+dir)
	cmd.ExtraFiles = files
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
		e := &Error{What: what, Err: err}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			e.Stderr = lastLine(stderr.String())
		}
		err = e
	}
	return stdout.Bytes(), stderr.String(), err
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
