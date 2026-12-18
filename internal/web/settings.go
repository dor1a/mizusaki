package web

import (
	"net/http"

	"github.com/dor1a/mizusaki/internal/protocol"
)

// serverView is the server's part of the settings page: its agents and how
// people sign in, without a token, the client secret or the session key.
type serverView struct {
	Agents []agentRow
	// Issuer is "" when the pages have no sign-in.
	PublicURL, Issuer, Group string
	// Webhook is whether the GitHub webhook is on (R60), not its secret.
	Webhook bool
}

type agentRow struct{ Name, URL string }

// settings shows how mizusaki is set up, read only (R43). The settings change
// with a commit in Git, and the rest in each process's env.
func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "settings", requestLang(r).T(ui("Settings")))
	p.Shown = p.Hosts
	v := &serverView{Webhook: s.cfg.GitHub != nil}
	for _, a := range s.cfg.Agents {
		v.Agents = append(v.Agents, agentRow{Name: a.Name, URL: a.URL()})
	}
	if s.cfg.Auth != nil {
		v.PublicURL, v.Issuer, v.Group = s.cfg.Auth.Shown()
	}
	p.Server = v
	s.render(w, r, http.StatusOK, "settings", p)
}

// settingsView is one host's part of the settings page.
type settingsView struct {
	Name     string
	Settings protocol.Settings
	Err      string
}

func (s *Server) hostSettings(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := settingsView{Name: a.Name}
	set, err := a.Settings(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			s.cfg.Log.Warn("agent", "host", a.Name, "err", err)
		}
		v.Err = err.Error()
	}
	v.Settings = set
	s.render(w, r, http.StatusOK, "host-settings", v)
}
