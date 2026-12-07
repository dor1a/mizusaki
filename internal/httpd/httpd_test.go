package httpd

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func check(t *testing.T, addr string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return Check(ctx, addr)
}

func TestServeAnswersHealthUntilCancelled(t *testing.T) {
	ln := listen(t)
	addr := ln.Addr().String()
	mux := http.NewServeMux()
	Health(mux)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, mux) }()

	if err := check(t, addr); err != nil {
		t.Fatalf("Check while serving: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after cancel = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
	if err := check(t, addr); err == nil {
		t.Fatal("Check after shutdown succeeded")
	}
}

func TestServeReturnsTheListenerError(t *testing.T) {
	ln := listen(t)
	ln.Close()
	if err := Serve(context.Background(), ln, http.NewServeMux()); err == nil {
		t.Fatal("Serve on a closed listener returned nil")
	}
}

func TestHealthAnswersOnlyItsPath(t *testing.T) {
	mux := http.NewServeMux()
	Health(mux)
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/healthz", http.StatusOK},
		{"HEAD", "/healthz", http.StatusOK},
		{"POST", "/healthz", http.StatusMethodNotAllowed},
		{"GET", "/", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

func TestCheckProbesLoopbackForAWildcardHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{":" + port, "0.0.0.0:" + port, "[::]:" + port, "[0:0:0:0:0:0:0:0]:" + port, "127.0.0.1:" + port} {
		if err := check(t, addr); err != nil {
			t.Errorf("Check(%q) = %v", addr, err)
		}
	}
}

func TestCheckReachesAnIPv6OnlyListenerForTheIPv6Wildcard(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	mux := http.NewServeMux()
	Health(mux)
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := check(t, "[::]:"+port); err != nil {
		t.Fatalf("Check = %v", err)
	}
}

func TestListenRefusesAPortTheHealthcheckCannotProbe(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:0", ":0", "127.0.0.1:http-alt", "127.0.0.1:+80", "127.0.0.1:65536"} {
		if ln, err := Listen(addr); err == nil {
			ln.Close()
			t.Errorf("Listen(%q) succeeded, want an error", addr)
		}
	}
	free := listen(t)
	addr := free.Addr().String()
	free.Close()
	ln, err := Listen(addr)
	if err != nil {
		t.Fatalf("Listen(%q) = %v", addr, err)
	}
	ln.Close()
}

func TestCheckFailsUnless200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	err := check(t, srv.Listener.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("Check = %v, want an error naming 503", err)
	}
}

func TestCheckRefusesAnAddressWithoutPort(t *testing.T) {
	if err := check(t, "localhost"); err == nil {
		t.Fatal("Check(\"localhost\") returned nil")
	}
}

func TestProbeURLs(t *testing.T) {
	v4 := "http://127.0.0.1:7787/healthz"
	both := []string{"http://[::1]:7787/healthz", v4}
	for addr, want := range map[string][]string{
		":7787":                  {v4},
		"0.0.0.0:7787":           {v4},
		"[::ffff:0.0.0.0]:7787":  {v4},
		"[::]:7787":              both,
		"[0:0:0:0:0:0:0:0]:7787": both,
		"100.64.0.5:7788":        {"http://100.64.0.5:7788/healthz"},
		"[::1%lo]:7788":          {"http://[::1%25lo]:7788/healthz"},
		"[fe80::1%eth0]:80":      {"http://[fe80::1%25eth0]:80/healthz"},
	} {
		got, err := probeURLs(addr)
		if err != nil || strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("probeURLs(%q) = %q, %v; want %q", addr, got, err, want)
		}
	}
	for _, addr := range []string{"localhost", "127.0.0.1:http", ":0", ":65536", ":-1", ":+80"} {
		if got, err := probeURLs(addr); err == nil {
			t.Errorf("probeURLs(%q) = %q, want an error", addr, got)
		}
	}
}

func TestCheckReachesAnIPv6ListenerWithAZone(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1%lo]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback named lo here: %v", err)
	}
	mux := http.NewServeMux()
	Health(mux)
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := check(t, "[::1%lo]:"+port); err != nil {
		t.Fatalf("Check = %v", err)
	}
}

func TestCheckDoesNotFollowARedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			http.Redirect(w, r, "/ready", http.StatusFound)
		}
	}))
	defer srv.Close()
	err := check(t, srv.Listener.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("Check = %v, want an error naming 302", err)
	}
}
