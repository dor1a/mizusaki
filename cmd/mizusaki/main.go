// Command mizusaki is the server: it dials the agents and serves the web UI,
// which only shows things so far (docs/PLAN.md).
//
//	mizusaki              run the server (configured through MIZUSAKI_* variables)
//	mizusaki healthcheck  exit 0 if the local server answers /healthz
//	mizusaki version      print the version
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	_ "time/tzdata" // TZ works in an image without zoneinfo

	"github.com/dor1a/mizusaki/internal/auth"
	"github.com/dor1a/mizusaki/internal/buildinfo"
	"github.com/dor1a/mizusaki/internal/hook"
	"github.com/dor1a/mizusaki/internal/httpd"
	"github.com/dor1a/mizusaki/internal/web"
)

const defaultListen = ":7787"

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
		err = fmt.Errorf("unknown command %q (use serve, healthcheck or version)", name)
	case len(args) > 0:
		err = fmt.Errorf("%s takes no arguments", name)
	default:
		err = cmd()
	}
	if err != nil {
		fmt.Fprintln(stderr, "mizusaki:", err)
		return 1
	}
	return 0
}

func listenAddr() string {
	if v := os.Getenv("MIZUSAKI_LISTEN"); v != "" {
		return v
	}
	return defaultListen
}

// env reads a variable, or def when it is empty.
func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := httpd.Listen(listenAddr())
	if err != nil {
		return fmt.Errorf("MIZUSAKI_LISTEN: %w", err)
	}
	defer ln.Close()
	agents, agentsErr := loadAgents(env)
	settings, authErr := loadAuth(env)
	preview, previewErr := loadLinkPreview(env)
	secret, hookErr := loadWebhook(os.Getenv("MIZUSAKI_WEBHOOK_SECRET"))
	if err := errors.Join(agentsErr, authErr, previewErr, hookErr); err != nil {
		return err
	}
	config := web.Config{Agents: agents, Version: buildinfo.Version, LinkPreview: preview, Log: slog.Default()}
	if secret != "" {
		config.GitHub = hook.NewGitHub(secret, hookAgents(agents), slog.Default())
		slog.Info("GitHub webhook on", "path", "/hooks/github")
	}
	if settings != nil {
		config.Auth = auth.New(*settings, slog.Default())
	} else {
		slog.Warn("MIZUSAKI_AUTH=none: the web UI has no sign-in; listen only where those who may see it can reach it")
	}
	pages, err := web.New(config)
	if err != nil {
		return err
	}
	slog.Info("mizusaki listening", "addr", ln.Addr().String(), "version", buildinfo.Version, "agents", len(agents))
	return httpd.Serve(ctx, ln, pages.Handler())
}

func healthcheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return httpd.Check(ctx, listenAddr())
}
