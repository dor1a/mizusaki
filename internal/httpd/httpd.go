// Package httpd holds what the server and the agent share for HTTP: serving
// until a signal arrives, the /healthz endpoint, and the healthcheck command
// that probes it from inside the container.
package httpd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ShutdownTimeout is how long Serve waits for open requests once its context
// ends.
const ShutdownTimeout = 10 * time.Second

// Health registers GET /healthz, which answers 200 while the process serves.
func Health(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "ok\n")
	})
}

// Serve serves h on ln until ctx ends, then shuts down. It returns nil after a
// clean shutdown and the error otherwise, including one from ln.
func Serve(ctx context.Context, ln net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), ShutdownTimeout)
	defer cancel()
	err := srv.Shutdown(shutdown)
	if serr := <-errc; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
		return serr
	}
	if err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// Listen opens the TCP listener the process serves on. The port must be a
// number from 1 to 65535: the image has no /etc/services to look a name up
// in, and the healthcheck command probes the port written in addr, which
// port 0 would not be.
func Listen(addr string) (net.Listener, error) {
	if _, _, err := splitAddr(addr); err != nil {
		return nil, err
	}
	return net.Listen("tcp", addr)
}

// Check asks the process listening on addr for /healthz and fails unless it
// answers 200 itself. An address with no host or an IPv4 wildcard host is
// probed on the IPv4 loopback. The IPv6 wildcard is probed on the IPv6
// loopback, then on the IPv4 one: such a listener may take IPv6 only, and a
// host may have no IPv6 loopback.
func Check(ctx context.Context, addr string) error {
	targets, err := probeURLs(addr)
	if err != nil {
		return err
	}
	client := &http.Client{
		// No proxy: the probe is for this process, whatever HTTP_PROXY says.
		Transport: &http.Transport{Proxy: nil},
		// A redirect is not this process answering 200.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var errs []error
	for _, target := range targets {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			errs = append(errs, err) // nothing answered on this loopback; the next may
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("healthz answered %s", resp.Status)
		}
		return nil
	}
	return errors.Join(errs...)
}

// probeURLs turns a listen address into the /healthz URLs to probe, in order.
// The host may be an IPv6 address with a zone.
func probeURLs(addr string) ([]string, error) {
	host, port, err := splitAddr(addr)
	if err != nil {
		return nil, err
	}
	hosts := []string{host}
	ip := net.ParseIP(host)
	switch {
	case host == "" || ip != nil && ip.IsUnspecified() && ip.To4() != nil:
		hosts = []string{"127.0.0.1"}
	case ip != nil && ip.IsUnspecified():
		hosts = []string{"::1", "127.0.0.1"}
	}
	urls := make([]string, len(hosts))
	for i, h := range hosts {
		u := url.URL{Scheme: "http", Host: net.JoinHostPort(h, strconv.Itoa(port)), Path: "/healthz"}
		urls[i] = u.String()
	}
	return urls, nil
}

// splitAddr splits a listen address into its host and its port, which must be
// a number from 1 to 65535.
func splitAddr(addr string) (string, int, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	n, err := strconv.Atoi(port)
	if err != nil || strings.TrimLeft(port, "0123456789") != "" || n < 1 || n > 65535 {
		return "", 0, fmt.Errorf("port %q is not a number from 1 to 65535", port)
	}
	return host, n, nil
}
