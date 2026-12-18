package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/auth"
)

const telegram = "TelegramBot (like TwitterBot)"

// linkPages is the server with no agents, sign-in a and link previews p.
func linkPages(t *testing.T, a *auth.Auth, p LinkPreview) http.Handler {
	t.Helper()
	s, err := New(Config{Auth: a, Version: "v1", LinkPreview: p, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	return s.Handler()
}

func fetchAs(h http.Handler, method, path, ua string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("User-Agent", ua)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func signInFor(t *testing.T) *auth.Auth {
	t.Helper()
	return auth.New(auth.Settings{PublicURL: "https://m.example.com", Issuer: "http://127.0.0.1:1", ClientID: "m", ClientSecret: "s", Group: "g",
		GroupsClaim: "groups", Scopes: []string{"openid"}, SessionKey: []byte(strings.Repeat("k", 32))}, nil)
}

// With sign-in on, a link-preview fetcher gets the link-preview page on any
// page, and people are still sent to sign in (R59).
func TestLinkPreviewWithSignIn(t *testing.T) {
	h := linkPages(t, signInFor(t), LinkPreview{PublicURL: "https://m.example.com"})
	for _, path := range []string{"/", "/list", "/apps/up/50-apps", "/nope"} {
		w := fetchAs(h, "GET", path, telegram, nil)
		body := w.Body.String()
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, w.Code)
		}
		for _, want := range []string{
			`<meta property="og:title" content="mizusaki">`,
			`<meta property="og:description" content="` + description + `">`,
			`<meta property="og:url" content="https://m.example.com/">`,
			`<meta property="og:image" content="https://m.example.com/static/og.png?v=v1">`,
			`<meta property="og:image:width" content="1200">`,
			`<meta name="twitter:card" content="summary_large_image">`,
			`href="/login">Sign in</a>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %s in\n%s", path, want, body)
			}
		}
		if !strings.Contains(w.Header().Get("Vary"), "User-Agent") {
			t.Errorf("%s: Vary %q", path, w.Header().Get("Vary"))
		}
	}
	for _, ua := range []string{"Mozilla/5.0 (Macintosh) Safari/605.1.15", ""} {
		if w := fetchAs(h, "GET", "/", ua, nil); w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/login") {
			t.Errorf("%q: %d %s", ua, w.Code, w.Header().Get("Location"))
		}
	}
	if w := fetchAs(h, "GET", "/list", telegram, map[string]string{"HX-Request": "true"}); w.Code == http.StatusOK {
		t.Errorf("HTMX: %d", w.Code)
	}
	if w := fetchAs(h, "POST", "/apps/up/50-apps/sync", telegram, nil); w.Code == http.StatusOK {
		t.Errorf("POST: %d", w.Code)
	}
	if w := fetchAs(h, "HEAD", "/", "Discordbot/2.0", nil); w.Code != http.StatusOK {
		t.Errorf("HEAD: %d", w.Code)
	}
	if w := fetchAs(h, "GET", "/static/og.png", telegram, nil); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("card: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
}

// MIZUSAKI_OG_IMAGE replaces the card, and with no public URL the preview has
// no address and no image. Without sign-in, every page carries the preview
// (R59).
func TestLinkPreviewSettings(t *testing.T) {
	body := fetchAs(linkPages(t, signInFor(t), LinkPreview{PublicURL: "https://m.example.com", Image: "https://cdn.example.com/card.png"}), "GET", "/", telegram, nil).Body.String()
	if !strings.Contains(body, `<meta property="og:image" content="https://cdn.example.com/card.png">`) || strings.Contains(body, "og:image:width") {
		t.Errorf("own image:\n%s", body)
	}
	body = fetchAs(linkPages(t, nil, LinkPreview{}), "GET", "/", "Mozilla/5.0", nil).Body.String()
	if strings.Contains(body, "og:image") || strings.Contains(body, "og:url") || !strings.Contains(body, `<meta name="twitter:card" content="summary">`) {
		t.Errorf("no public URL:\n%s", body)
	}
	body = fetchAs(linkPages(t, nil, LinkPreview{PublicURL: "https://m.example.com"}), "GET", "/", "Mozilla/5.0", nil).Body.String()
	if !strings.Contains(body, `<meta property="og:image" content="https://m.example.com/static/og.png?v=v1">`) {
		t.Errorf("without sign-in:\n%s", body)
	}
}

func TestPreviewAgent(t *testing.T) {
	for ua, want := range map[string]bool{
		"TelegramBot (like TwitterBot)":                                     true,
		"Mozilla/5.0 (compatible; Discordbot/2.0; +https://discordapp.com)": true,
		"facebookexternalhit/1.1;kakaotalk-scrap/1.0;":                      true,
		"Mozilla/5.0 (compatible; line-poker/1.0)":                          true,
		"Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)":        true,
		"Mozilla/5.0 (iPhone) KAKAOTALK 10.4.5":                             false,
		"Mozilla/5.0 (Linux; Android 14) Line/14.1.0":                       false,
		"Mozilla/5.0 (Macintosh) Safari/605.1.15":                           false,
	} {
		if previewAgent(ua) != want {
			t.Errorf("%q: want %v", ua, want)
		}
	}
}
