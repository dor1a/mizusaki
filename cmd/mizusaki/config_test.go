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
