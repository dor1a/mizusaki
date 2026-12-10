// Command mizusaki-agent runs on each Docker host. It works out the state of
// the host's stacks for the server, and syncs one when the server asks: it
// brings the checkout up to Git and runs `docker compose up -d` on it as a
// person would (docs/PLAN.md, R29). It runs as the user who owns the checkout.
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
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dor1a/mizusaki/internal/agent"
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
	defer ln.Close()
	config, err := agent.LoadConfig(os.LookupEnv)
	if err != nil {
		return err
	}
	a, err := agent.New(config, os.LookupEnv)
	if err != nil {
		return err
	}
	api, err := agent.NewAPI(a, config, os.Getenv("MIZUSAKI_AGENT_TOKEN"), slog.Default())
	if err != nil {
		return err
	}
	if config.Repo == "" {
		slog.Warn("MIZUSAKI_AGENT_REPO is not set: changes in Git show only once the checkout has them")
	}
	followed := make(chan struct{})
	go func() {
		defer close(followed)
		api.Follow(ctx)
	}()
	slog.Info("mizusaki-agent listening", "addr", ln.Addr().String(), "version", buildinfo.Version, "dir", config.Dir)
	err = httpd.Serve(ctx, ln, api.Handler())
	stop()
	<-followed
	return err
}

func healthcheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return httpd.Check(ctx, listenAddr())
}
