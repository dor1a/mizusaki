package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/dor1a/mizusaki/internal/agent"
	"github.com/dor1a/mizusaki/internal/auth"
	"github.com/dor1a/mizusaki/internal/server"
)

// Auth modes in MIZUSAKI_AUTH (R21).
const (
	authOIDC = "oidc"
	authNone = "none"
)

// agentName is what a host may be called. The name goes into paths, and into
// the name of the variable with its token.
var agentName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// loadAgents reads MIZUSAKI_AGENTS, a list of name=address, and the token of
// each from a variable of its own, so the list can live in Git.
func loadAgents(get func(key, def string) string) ([]*server.Agent, error) {
	var agents []*server.Agent
	var errs []error
	for _, item := range strings.FieldsFunc(get("MIZUSAKI_AGENTS", ""), func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		name, addr, ok := strings.Cut(item, "=")
		if !ok || !agentName.MatchString(name) {
			errs = append(errs, fmt.Errorf("MIZUSAKI_AGENTS: %q is not name=http://host:port with a name of lowercase letters, digits and hyphens", item))
			continue
		}
		if slices.ContainsFunc(agents, func(a *server.Agent) bool { return a.Name == name }) {
			errs = append(errs, fmt.Errorf("MIZUSAKI_AGENTS: %s is in the list twice", name))
			continue
		}
		key := "MIZUSAKI_TOKEN_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		token := get(key, "")
		if len(token) < agent.MinTokenLength {
			errs = append(errs, fmt.Errorf("%s must be the MIZUSAKI_AGENT_TOKEN of %s, which has at least %d characters", key, name, agent.MinTokenLength))
			continue
		}
		a, err := server.NewAgent(name, addr, token)
		if err != nil {
			errs = append(errs, fmt.Errorf("MIZUSAKI_AGENTS: %w", err))
			continue
		}
		agents = append(agents, a)
	}
	if len(agents) == 0 && len(errs) == 0 {
		errs = append(errs, errors.New("MIZUSAKI_AGENTS is required: a list such as web1=http://100.64.0.1:7788,web2=http://100.64.0.2:7788"))
	}
	return agents, errors.Join(errs...)
}

// loadAuth reads the sign-in settings. MIZUSAKI_AUTH has no default, so the
// server never starts open by accident; none returns nil settings and leaves
// access control to the network.
func loadAuth(get func(key, def string) string) (*auth.Settings, error) {
	switch mode := get("MIZUSAKI_AUTH", ""); mode {
	case authNone:
		return nil, nil
	case authOIDC:
	case "":
		return nil, fmt.Errorf("MIZUSAKI_AUTH is required: set it to %q or %q", authOIDC, authNone)
	default:
		return nil, fmt.Errorf("MIZUSAKI_AUTH must be %q or %q, got %q", authOIDC, authNone, mode)
	}
	s := auth.Settings{
		PublicURL:    strings.TrimRight(get("MIZUSAKI_PUBLIC_URL", ""), "/"),
		Issuer:       get("MIZUSAKI_OIDC_ISSUER", ""),
		ClientID:     get("MIZUSAKI_OIDC_CLIENT_ID", ""),
		ClientSecret: get("MIZUSAKI_OIDC_CLIENT_SECRET", ""),
		Group:        get("MIZUSAKI_OIDC_ALLOWED_GROUP", "mizusaki-users"),
		GroupsClaim:  get("MIZUSAKI_OIDC_GROUPS_CLAIM", "groups"),
		Scopes:       strings.Fields(get("MIZUSAKI_OIDC_SCOPES", "openid profile email")),
		SessionKey:   []byte(get("MIZUSAKI_SESSION_KEY", "")),
	}
	var errs []error
	for _, v := range []struct{ key, value string }{
		{"MIZUSAKI_PUBLIC_URL", s.PublicURL},
		{"MIZUSAKI_OIDC_ISSUER", s.Issuer},
		{"MIZUSAKI_OIDC_CLIENT_ID", s.ClientID},
		{"MIZUSAKI_OIDC_CLIENT_SECRET", s.ClientSecret},
		{"MIZUSAKI_SESSION_KEY", string(s.SessionKey)},
	} {
		if v.value == "" {
			errs = append(errs, fmt.Errorf("%s is required when MIZUSAKI_AUTH=%s", v.key, authOIDC))
		}
	}
	if n := len(s.SessionKey); n > 0 && n < 32 {
		errs = append(errs, fmt.Errorf("MIZUSAKI_SESSION_KEY must be at least 32 bytes, got %d", n))
	}
	if s.PublicURL != "" {
		// The server serves from the root, so the URL can have no path.
		u, err := url.Parse(s.PublicURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, fmt.Errorf("MIZUSAKI_PUBLIC_URL must be an http or https address with no path, such as https://mizusaki.example.com, got %q", s.PublicURL))
		}
	}
	if !slices.Contains(s.Scopes, "openid") {
		errs = append(errs, fmt.Errorf("MIZUSAKI_OIDC_SCOPES must include openid, got %q", strings.Join(s.Scopes, " ")))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &s, nil
}
