package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dor1a/mizusaki/internal/agent"
	"github.com/dor1a/mizusaki/internal/auth"
	"github.com/dor1a/mizusaki/internal/hook"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/web"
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
		errs = append(errs, errors.New("MIZUSAKI_AGENTS is required: a list such as web1=http://192.0.2.1:7788,web2=http://192.0.2.2:7788"))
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
	if s.PublicURL != "" && !rootURL(s.PublicURL) {
		errs = append(errs, fmt.Errorf("MIZUSAKI_PUBLIC_URL must be an http or https address with no path, query or user name, such as https://mizusaki.example.com, got %q", redacted(s.PublicURL)))
	}
	if !slices.Contains(s.Scopes, "openid") {
		errs = append(errs, fmt.Errorf("MIZUSAKI_OIDC_SCOPES must include openid, got %q", strings.Join(s.Scopes, " ")))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return &s, nil
}

// loadLinkPreview reads what link previews show (R59). MIZUSAKI_PUBLIC_URL,
// which oidc needs anyway, makes the preview's address and image absolute;
// with none, previews have no address and no built-in card.
// MIZUSAKI_OG_IMAGE replaces the card, and shows without a public URL too.
func loadLinkPreview(get func(key, def string) string) (web.LinkPreview, error) {
	p := web.LinkPreview{
		PublicURL: strings.TrimRight(get("MIZUSAKI_PUBLIC_URL", ""), "/"),
		Image:     strings.TrimSpace(get("MIZUSAKI_OG_IMAGE", "")),
	}
	var errs []error
	if p.PublicURL != "" && !rootURL(p.PublicURL) {
		errs = append(errs, fmt.Errorf("MIZUSAKI_PUBLIC_URL must be an http or https address with no path, query or user name, such as https://mizusaki.example.com, got %q", redacted(p.PublicURL)))
	}
	if p.Image != "" && !imageURL(p.Image) {
		errs = append(errs, fmt.Errorf("MIZUSAKI_OG_IMAGE must be an http or https address with a host and no user name, such as https://cdn.example.com/mizusaki.png, got %q", redacted(p.Image)))
	}
	return p, errors.Join(errs...)
}

// loadWebhook checks the secret of the GitHub webhook (R60) as it is set:
// GitHub signs with it byte for byte, so it is not trimmed. Empty leaves the
// webhook out, and the agents go by their poll alone.
func loadWebhook(secret string) (string, error) {
	switch {
	case secret == "":
		return "", nil
	case strings.TrimSpace(secret) != secret:
		return "", errors.New("MIZUSAKI_WEBHOOK_SECRET starts or ends with white space; GitHub would sign with it as typed there, so set it without")
	case utf8.RuneCountInString(secret) < hook.MinSecretLength:
		return "", fmt.Errorf("MIZUSAKI_WEBHOOK_SECRET must be at least %d characters; `openssl rand -hex 32` makes one", hook.MinSecretLength)
	}
	return secret, nil
}

// hookAgents are the agents a webhook delivery tells of a push.
func hookAgents(agents []*server.Agent) []hook.Agent {
	list := make([]hook.Agent, len(agents))
	for i, a := range agents {
		list[i] = hook.Agent{Name: a.Name, Fetch: a.Fetch}
	}
	return list
}

// rootURL tells whether s is an http or https address with no path, query
// or fragment: the server serves from the root, and the address goes into
// pages, so it must hold no user name or password either.
func rootURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && webURL(u) && u.Path == "" && !strings.ContainsAny(s, "?#")
}

// imageURL tells whether s is an address a link preview can fetch the
// picture from. It goes into pages too.
func imageURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && webURL(u)
}

// webURL tells whether u is http or https with a well-formed host name, a
// port in range if it has one, and no user name or password.
func webURL(u *url.URL) bool {
	if (u.Scheme != "https" && u.Scheme != "http") || !hostName(u.Hostname()) || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		return err == nil && n >= 1 && n <= 65535
	}
	return true
}

// hostName tells whether h is an IP address or a host name with no empty
// label and, in ASCII, only letters, digits, hyphens and underscores. Other
// characters pass, for an internationalized name; the browser checks the rest.
func hostName(h string) bool {
	if net.ParseIP(h) != nil {
		return true
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if l == "" {
			return false
		}
		for _, c := range l {
			if c < 0x80 && !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// redacted is s for an error message, with any password hidden.
func redacted(s string) string {
	if u, err := url.Parse(s); err == nil {
		return u.Redacted()
	}
	return "the address given"
}
