// Package server asks the agents for the state of their hosts. It keeps
// nothing: every answer is worked out by an agent when it is asked (R8).
package server

import (
	"bytes"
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

	"github.com/dor1a/mizusaki/internal/history"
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

// Last asks for the last state the agent worked out, which it has at once. An
// agent that has none, or does not know the question, works out a new one.
func (a *Agent) Last(ctx context.Context) (protocol.Report, error) {
	var r protocol.Report
	return r, a.get(ctx, protocol.PathStatus+"?last", &r)
}

// Diff asks for what Git has for a stack and the host does not.
func (a *Agent) Diff(ctx context.Context, stack string) (protocol.Diff, error) {
	var d protocol.Diff
	return d, a.get(ctx, stackPath(protocol.PathDiff, stack), &d)
}

// Sync asks the agent to sync a stack as req asks (R45). It answers once the
// sync has started, with the run it started, or with why it did not start
// one.
func (a *Agent) Sync(ctx context.Context, stack string, req protocol.SyncRequest) (history.Run, error) {
	var r history.Run
	req.DryRun = false
	return r, a.call(ctx, http.MethodPost, stackPath(protocol.PathSync, stack), req, &r)
}

// Plan asks the agent what a sync of a stack as req asks would do, changing
// nothing (R47).
func (a *Agent) Plan(ctx context.Context, stack string, req protocol.SyncRequest) (protocol.Plan, error) {
	var p protocol.Plan
	req.DryRun = true
	return p, a.call(ctx, http.MethodPost, stackPath(protocol.PathSync, stack), req, &p)
}

// ServiceGit asks what Git has for one service of a stack (R48).
// ErrNoStack also stands for a service neither the checkout nor Git has.
func (a *Agent) ServiceGit(ctx context.Context, stack, service string) (protocol.ServiceGit, error) {
	var g protocol.ServiceGit
	path := strings.Replace(stackPath(protocol.PathServiceGit, stack), "{service}", url.PathEscape(service), 1)
	return g, a.get(ctx, path, &g)
}

// Pause asks the agent to pause the automatic sync of a stack for user, or to
// start it again. It answers with the pause, nil once started again.
func (a *Agent) Pause(ctx context.Context, stack, user string, paused bool) (*history.Pause, error) {
	var p *history.Pause
	return p, a.call(ctx, http.MethodPost, stackPath(protocol.PathPause, stack), protocol.PauseRequest{Paused: paused, User: user}, &p)
}

// Service asks what one service of a stack is wired to and what Docker
// says of its containers (R35). ErrNoStack also stands for a service the
// stack does not have.
func (a *Agent) Service(ctx context.Context, stack, service string) (protocol.Service, error) {
	var sv protocol.Service
	path := strings.Replace(stackPath(protocol.PathService, stack), "{service}", url.PathEscape(service), 1)
	return sv, a.get(ctx, path, &sv)
}

// Mounts asks for the mounts of each service of a stack.
func (a *Agent) Mounts(ctx context.Context, stack string) (protocol.Mounts, error) {
	var m protocol.Mounts
	return m, a.get(ctx, stackPath(protocol.PathMounts, stack), &m)
}

// Container asks what Docker says of one container of a stack, by its short
// ID. ErrNoStack also stands for a container the stack does not have.
func (a *Agent) Container(ctx context.Context, stack, id string) (protocol.Container, error) {
	var c protocol.Container
	path := strings.Replace(stackPath(protocol.PathContainer, stack), "{container}", url.PathEscape(id), 1)
	return c, a.get(ctx, path, &c)
}

// History asks for the syncs of a stack, the newest first.
func (a *Agent) History(ctx context.Context, stack string) ([]history.Run, error) {
	var runs []history.Run
	return runs, a.get(ctx, stackPath(protocol.PathHistory, stack), &runs)
}

// Messages asks for the messages the agent made for Discord, the newest
// first.
func (a *Agent) Messages(ctx context.Context) (protocol.Messages, error) {
	var m protocol.Messages
	return m, a.get(ctx, protocol.PathMessages, &m)
}

// Settings asks how the agent is set up and what the settings in Git it
// follows say (R43).
func (a *Agent) Settings(ctx context.Context) (protocol.Settings, error) {
	var s protocol.Settings
	return s, a.get(ctx, protocol.PathSettings, &s)
}

// URL is where the server reaches the agent.
// Fetch tells the agent that ref was pushed (R60), so it fetches now. The
// agent answers before it fetches.
func (a *Agent) Fetch(ctx context.Context, ref string) (protocol.FetchAnswer, error) {
	var out protocol.FetchAnswer
	err := a.call(ctx, http.MethodPost, protocol.PathFetch, protocol.FetchRequest{Ref: ref}, &out)
	if errors.Is(err, ErrNoStack) {
		// An agent of an earlier release has no such path.
		err = errors.New("the agent takes no fetch request; run the same release of both")
	}
	return out, err
}

func (a *Agent) URL() string { return a.url }

func stackPath(path, stack string) string {
	return strings.Replace(path, "{stack}", url.PathEscape(stack), 1)
}

func (a *Agent) get(ctx context.Context, path string, out any) error {
	return a.call(ctx, http.MethodGet, path, nil, out)
}

func (a *Agent) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var payload io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.url+path, payload)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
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
	if resp.StatusCode/100 != 2 {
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
