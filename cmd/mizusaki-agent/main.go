// Command mizusaki-agent runs on each Docker host. It works out the state of
// the host's stacks; as a service it only answers its health check so far
// (docs/PLAN.md).
//
//	mizusaki-agent              run the agent (configured through MIZUSAKI_AGENT_* variables)
//	mizusaki-agent status       print whether each stack matches the checkout, and its health
//	mizusaki-agent healthcheck  exit 0 if the local agent answers /healthz
//	mizusaki-agent version      print the version
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dor1a/mizusaki/internal/buildinfo"
	"github.com/dor1a/mizusaki/internal/httpd"
)

const defaultListen = ":7788"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	version := func() error {
		_, err := fmt.Fprintln(stdout, buildinfo.Version)
		return err
	}
	commands := map[string]func() error{
		"serve":       serve,
		"status":      func() error { return printStatus(stdout) },
		"healthcheck": healthcheck,
		"version":     version,
	}
	name := "serve"
	if len(args) > 0 {
		name, args = args[0], args[1:]
	}
	cmd, ok := commands[name]
	var err error
	switch {
	case !ok:
		err = fmt.Errorf("unknown command %q (use serve, status, healthcheck or version)", name)
	case len(args) > 0:
		err = fmt.Errorf("%s takes no arguments", name)
	default:
		err = cmd()
	}
	if err != nil {
		fmt.Fprintln(stderr, "mizusaki-agent:", err)
		return 1
	}
	return 0
}

func listenAddr() string {
	if v := os.Getenv("MIZUSAKI_AGENT_LISTEN"); v != "" {
		return v
	}
	return defaultListen
}

func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := httpd.Listen(listenAddr())
	if err != nil {
		return fmt.Errorf("MIZUSAKI_AGENT_LISTEN: %w", err)
	}
	mux := http.NewServeMux()
	httpd.Health(mux)
	slog.Info("mizusaki-agent listening", "addr", ln.Addr().String(), "version", buildinfo.Version)
	return httpd.Serve(ctx, ln, mux)
}

func healthcheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return httpd.Check(ctx, listenAddr())
}
