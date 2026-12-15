package web

import (
	"html/template"
	"net/http"
	"strings"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
)

// notifications shows what each agent told Discord, or keeps when it has no
// webhook (M5). Each host's part loads by itself.
func (s *Server) notifications(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "notifications", requestLang(r).T(ui("Notifications")))
	p.Shown = p.Hosts
	s.render(w, r, http.StatusOK, "notifications", p)
}

// messagesView is one host's part of the notifications page: every message
// the agent keeps.
type messagesView struct {
	Name string
	protocol.Messages
	Err string
}

func (s *Server) hostMessages(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := messagesView{Name: a.Name}
	m, err := a.Messages(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			s.cfg.Log.Warn("agent", "host", a.Name, "err", err)
		}
		v.Err = err.Error()
		s.render(w, r, http.StatusOK, "host-messages", v)
		return
	}
	v.Messages = m
	s.render(w, r, http.StatusOK, "host-messages", v)
}

// stateClass is the badge class of what became of a message.
func stateClass(state string) string {
	switch state {
	case history.Sent:
		return "good"
	case history.NotSent:
		return "bad"
	}
	return ""
}

// discordText shows a message's text as Discord does for what the agent
// writes: characters escaped with a backslash, `code` and lines.
func discordText(s string) template.HTML {
	var b strings.Builder
	code := false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == '\\' && i+1 < len(rs) && !code:
			i++
			b.WriteString(template.HTMLEscapeString(string(rs[i])))
		case r == '`':
			if code {
				b.WriteString("</code>")
			} else {
				b.WriteString("<code>")
			}
			code = !code
		case r == '\n':
			if code {
				b.WriteString("</code>")
				code = false
			}
			b.WriteString("<br>")
		default:
			b.WriteString(template.HTMLEscapeString(string(r)))
		}
	}
	if code {
		b.WriteString("</code>")
	}
	return template.HTML(b.String())
}
