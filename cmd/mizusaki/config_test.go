package main

import (
	"strings"
	"testing"
)

func from(env map[string]string) func(key, def string) string {
	return func(key, def string) string {
		if v := env[key]; v != "" {
			return v
		}
		return def
	}
}

func TestLoadAgents(t *testing.T) {
	token := strings.Repeat("t", 32)
	agents, err := loadAgents(from(map[string]string{"MIZUSAKI_AGENTS": "web-1=http://h1:7788, db=https://h2", "MIZUSAKI_TOKEN_WEB_1": token, "MIZUSAKI_TOKEN_DB": token}))
	if err != nil || len(agents) != 2 || agents[0].Name != "web-1" || agents[1].Name != "db" {
		t.Errorf("got %+v, %v", agents, err)
	}
	for _, c := range []struct{ name, list, want string }{
		{"none", "", "MIZUSAKI_AGENTS is required"},
		{"no address", "a", "is not name=http://host:port"},
		{"a name for a path", "a/b=http://h", "is not name=http://host:port"},
		{"upper case", "A=http://h", "is not name=http://host:port"},
		{"twice", "a=http://h,a=http://h2", "a is in the list twice"},
		{"no token", "b=http://h", "MIZUSAKI_TOKEN_B must be"},
		{"a short token", "c=http://h", "MIZUSAKI_TOKEN_C must be"},
		{"not an address", "a=h:7788", "must be http://host:port"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadAgents(from(map[string]string{"MIZUSAKI_AGENTS": c.list, "MIZUSAKI_TOKEN_A": token, "MIZUSAKI_TOKEN_C": "hunter2"}))
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestLoadAuth(t *testing.T) {
	full := func(change ...string) map[string]string {
		env := map[string]string{"MIZUSAKI_AUTH": "oidc", "MIZUSAKI_PUBLIC_URL": "https://m.example.com/", "MIZUSAKI_OIDC_ISSUER": "https://sso.example.com",
			"MIZUSAKI_OIDC_CLIENT_ID": "m", "MIZUSAKI_OIDC_CLIENT_SECRET": "hunter2", "MIZUSAKI_SESSION_KEY": strings.Repeat("k", 32)}
		for i := 0; i < len(change); i += 2 {
			env[change[i]] = change[i+1]
		}
		return env
	}
	if s, err := loadAuth(from(map[string]string{"MIZUSAKI_AUTH": "none"})); s != nil || err != nil {
		t.Errorf("none: %+v, %v", s, err)
	}
	if s, err := loadAuth(from(full())); err != nil || s.PublicURL != "https://m.example.com" || s.Group != "mizusaki-users" {
		t.Errorf("oidc: %+v, %v", s, err)
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"not set", nil, "MIZUSAKI_AUTH is required"},
		{"a typo", full("MIZUSAKI_AUTH", "odic"), "MIZUSAKI_AUTH must be"},
		{"no secret", full("MIZUSAKI_OIDC_CLIENT_SECRET", ""), "MIZUSAKI_OIDC_CLIENT_SECRET is required"},
		{"a short key", full("MIZUSAKI_SESSION_KEY", "hunter2"), "at least 32 bytes"},
		{"a path", full("MIZUSAKI_PUBLIC_URL", "https://example.com/m"), "with no path"},
		{"no openid", full("MIZUSAKI_OIDC_SCOPES", "email"), "must include openid"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := loadAuth(from(c.env)); err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("got %v, want %q", err, c.want)
			}
		})
	}
}

// The preview settings are optional; the public URL loses a trailing slash
// and both must be http or https addresses (R59).
func TestLoadLinkPreview(t *testing.T) {
	p, err := loadLinkPreview(from(map[string]string{}))
	if err != nil || p.PublicURL != "" || p.Image != "" {
		t.Errorf("none set: %+v, %v", p, err)
	}
	p, err = loadLinkPreview(from(map[string]string{
		"MIZUSAKI_PUBLIC_URL": "https://mizusaki.example.com/",
		"MIZUSAKI_OG_IMAGE":   " https://cdn.example.com/card.png ",
	}))
	if err != nil || p.PublicURL != "https://mizusaki.example.com" || p.Image != "https://cdn.example.com/card.png" {
		t.Errorf("both set: %+v, %v", p, err)
	}
	// A bad address is refused, and a password in it stays out of the
	// message.
	for _, c := range []struct{ key, value string }{
		{"MIZUSAKI_PUBLIC_URL", "https://mizusaki.example.com/app"},
		{"MIZUSAKI_PUBLIC_URL", "https://mizusaki.example.com?"},
		{"MIZUSAKI_PUBLIC_URL", "https://mizusaki.example.com#"},
		{"MIZUSAKI_PUBLIC_URL", "https://user:secret@mizusaki.example.com"},
		{"MIZUSAKI_PUBLIC_URL", "https://:443"},
		{"MIZUSAKI_OG_IMAGE", "/static/card.png"},
		{"MIZUSAKI_OG_IMAGE", "https://user:secret@cdn.example.com/card.png"},
		{"MIZUSAKI_OG_IMAGE", "https://:443/card.png"},
		{"MIZUSAKI_OG_IMAGE", "https://cdn.example.com:99999/card.png"},
		{"MIZUSAKI_OG_IMAGE", "https://cdn..example.com/card.png"},
		{"MIZUSAKI_PUBLIC_URL", "https://mizusaki..example.com"},
	} {
		if _, err := loadLinkPreview(from(map[string]string{c.key: c.value})); err == nil || !strings.Contains(err.Error(), c.key) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s=%q: %v", c.key, c.value, err)
		}
	}
}

// Names a browser takes pass: an internationalized one, an IP address, a
// trailing dot, a port.
func TestPreviewAddressesThatPass(t *testing.T) {
	for _, ok := range []string{"https://우리.example", "http://192.0.2.1:8080", "https://[::1]", "https://status.example.com.", "https://a_b.example.com"} {
		if _, err := loadLinkPreview(from(map[string]string{"MIZUSAKI_PUBLIC_URL": ok, "MIZUSAKI_OG_IMAGE": ok + "/card.png"})); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

func TestLoadWebhook(t *testing.T) {
	long := strings.Repeat("s", 32)
	for _, c := range []struct{ name, secret, want string }{
		{"none", "", ""},
		{"long enough", long, ""},
		{"32 characters of more bytes", strings.Repeat("가", 32), ""},
		{"short", long[1:], "at least 32 characters"},
		{"11 characters of 33 bytes", strings.Repeat("가", 11), "at least 32 characters"},
		{"a space at the end", long + " ", "white space"},
		{"a line break at the start", "\n" + long, "white space"},
	} {
		t.Run(c.name, func(t *testing.T) {
			secret, err := loadWebhook(c.secret)
			switch {
			case c.want == "" && (err != nil || secret != c.secret):
				t.Errorf("got %q, %v", secret, err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), strings.TrimSpace(c.secret))):
				t.Errorf("got %v", err)
			}
		})
	}
}
