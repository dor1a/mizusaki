// Package server asks the agents for the state of their hosts. It keeps
// nothing: every answer is worked out by an agent when it is asked (R8).
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
)

const (
	dialLimit = 5 * time.Second
	// callLimit is longer than an agent takes at most to work out a report.
	callLimit = 80 * time.Second
	maxAnswer = 16 << 20
)

// Agent is one host's agent.
type Agent struct {
	// Name is the host's name in the web UI and its paths.
	Name string
	url  string
	// token is the agent's own, sent with every request to it.
	token string
	http  *http.Client
}

// NewAgent returns the agent at base, which is http://host:port.
func NewAgent(name, base, token string) (*Agent, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("the address of agent %s must be http://host:port or https://host:port", name)
	}
	return &Agent{Name: name, url: u.Scheme + "://" + u.Host, token: token, http: &http.Client{
		Transport: &http.Transport{
			// No proxy: the agents are on the tailnet or the LAN, and the
			// token is for them alone.
			DialContext:         (&net.Dialer{Timeout: dialLimit}).DialContext,
			TLSHandshakeTimeout: dialLimit,
			IdleConnTimeout:     time.Minute,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// ErrNoStack means the host has no stack of that name.
var ErrNoStack = errors.New("no such application on this host")

// Status asks for the state of the host's stacks.
func (a *Agent) Status(ctx context.Context) (protocol.Report, error) {
	var r protocol.Report
	return r, a.get(ctx, protocol.PathStatus, &r)
}

// Diff asks for what Git has for a stack and the host does not.
func (a *Agent) Diff(ctx context.Context, stack string) (protocol.Diff, error) {
	var d protocol.Diff
	return d, a.get(ctx, strings.Replace(protocol.PathDiff, "{stack}", url.PathEscape(stack), 1), &d)
}

func (a *Agent) get(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	resp, err := a.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("the agent did not answer within %s", callLimit)
		}
		return fmt.Errorf("the agent cannot be reached: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errors.New("the agent refused the token")
	}
	if v := resp.Header.Get(protocol.VersionHeader); v == "" {
		return fmt.Errorf("what answers at %s is not a mizusaki agent", a.url)
	} else if v != protocol.Version {
		return fmt.Errorf("the agent speaks protocol %s and this server %s; run the same release of both", v, protocol.Version)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("the agent's answer broke off: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return ErrNoStack
	}
	if resp.StatusCode != http.StatusOK {
		var e protocol.Error
		if json.Unmarshal(body, &e) != nil || e.Error == "" {
			e.Error = resp.Status
		}
		return errors.New(e.Error)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("the agent's answer cannot be read: %w", err)
	}
	return nil
}
