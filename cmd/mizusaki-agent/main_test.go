package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/buildinfo"
)

func TestRun(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer healthy.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()

	for _, c := range []struct {
		name   string
		args   []string
		listen string
		code   int
		stdout string
		stderr string
	}{
		{name: "version", args: []string{"version"}, stdout: buildinfo.Version + "\n"},
		{name: "unknown command", args: []string{"sync"}, code: 1, stderr: `unknown command "sync"`},
		{name: "a version flag is not a command", args: []string{"--version"}, code: 1, stderr: `unknown command "--version"`},
		{name: "extra argument", args: []string{"version", "now"}, code: 1, stderr: "version takes no arguments"},
		{name: "extra argument to serve", args: []string{"serve", "now"}, code: 1, stderr: "serve takes no arguments"},
		{name: "healthcheck answered", args: []string{"healthcheck"}, listen: healthy.Listener.Addr().String()},
		{name: "healthcheck unanswered", args: []string{"healthcheck"}, listen: closed.Addr().String(), code: 1, stderr: "mizusaki-agent:"},
		{name: "listen address in use", args: nil, listen: healthy.Listener.Addr().String(), code: 1, stderr: "MIZUSAKI_AGENT_LISTEN:"},
		{name: "port 0", args: nil, listen: "127.0.0.1:0", code: 1, stderr: `MIZUSAKI_AGENT_LISTEN: port "0"`},
		{name: "port by name", args: nil, listen: "127.0.0.1:http-alt", code: 1, stderr: `MIZUSAKI_AGENT_LISTEN: port "http-alt"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("MIZUSAKI_AGENT_LISTEN", c.listen)
			var stdout, stderr bytes.Buffer
			if code := run(c.args, &stdout, &stderr); code != c.code {
				t.Fatalf("run(%q) = %d, want %d (stderr %q)", c.args, code, c.code, stderr.String())
			}
			if stdout.String() != c.stdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), c.stdout)
			}
			if c.stderr == "" && stderr.Len() > 0 || !strings.Contains(stderr.String(), c.stderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), c.stderr)
			}
		})
	}
}
