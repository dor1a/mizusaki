package web

import (
	"net/http"
	"net/url"
	"strings"
)

// description is what link previews and search engines show under the name.
const description = "Keeps the Docker Compose stacks on each host in line with a Git repository, with one agent per host"

// LinkPreview is what link previews show (R59).
type LinkPreview struct {
	// PublicURL is where browsers reach mizusaki, with no trailing slash. The
	// preview's address and the built-in card must be absolute, so with no
	// URL the preview has neither; Image still shows.
	PublicURL string
	// Image is the address of the picture to show; empty shows the built-in
	// card at /static/og.png.
	Image string
}

// ogMeta is the head's Open Graph part, the same on every page.
type ogMeta struct {
	Description string
	URL         string
	Image       string
	// Width and Height are set for the built-in card only.
	Width, Height int
}

// og builds the Open Graph part from the settings.
func og(p LinkPreview, version string) ogMeta {
	m := ogMeta{Description: description}
	if p.PublicURL != "" {
		m.URL = p.PublicURL + "/"
	}
	switch {
	case p.Image != "":
		m.Image = p.Image
	case p.PublicURL != "":
		m.Image = p.PublicURL + "/static/og.png?v=" + url.QueryEscape(version)
		m.Width, m.Height = 1200, 630
	}
	return m
}

// previewAgents are parts of the User-Agent that link-preview fetchers send,
// in lower case. They fetch a link to show its title and picture, and cannot
// sign in. Discord, Slack, Meta, X, WhatsApp and Kakao document theirs;
// facebookexternalhit also covers the strings KakaoTalk, LINE and Apple
// Messages send, and whatsapp covers Signal on Android. The rest are the
// strings the apps send without documenting them.
var previewAgents = []string{
	"facebookexternalhit",
	"facebot",
	"twitterbot",
	"discordbot",
	"slackbot-linkexpanding",
	"telegrambot",
	"linkedinbot",
	"whatsapp",
	"kakaotalk-scrap",
	"line-poker",
	"skypeuripreview",
}

// previewAgent tells whether ua is a link-preview fetcher's.
func previewAgent(ua string) bool {
	ua = strings.ToLower(ua)
	for _, p := range previewAgents {
		if strings.Contains(ua, p) {
			return true
		}
	}
	return false
}

// linkPreviews gives link-preview fetchers the link-preview page in place of
// the sign-in redirect, which they would follow to the provider's sign-in
// page and show that (R59). People are sent to sign in as before. The answer
// depends on the User-Agent and HX-Request, so caches are told so.
func (s *Server) linkPreviews(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "User-Agent, HX-Request")
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.Header.Get("HX-Request") == "" && previewAgent(r.UserAgent()) {
			s.render(w, r, http.StatusOK, "linkpreview", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}
