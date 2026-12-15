package web

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// lang is the language a page is shown in (R54). Every text is written in
// English, the default, and a catalog maps it to another language. A text the
// catalog lacks shows in English. API answers, logs and Discord messages stay
// in English.
type lang string

const (
	english lang = "en"
	korean  lang = "ko"
	// langCookie keeps the language a browser chose in the sidebar's menu.
	langCookie = "mizusaki_lang"
	// langHeader carries the language of the page an HTMX request comes
	// from, so a part that reloads matches its page even after another tab
	// switched.
	langHeader = "X-Mizusaki-Lang"
	// langAge is how long the browser keeps that choice.
	langAge = 365 * 24 * 60 * 60
)

// langOption is one language on offer. Name is the language in itself.
type langOption struct {
	Code    lang
	Name    string
	Current bool
}

// langs are the languages on offer, in the order of the menu.
var langs = []langOption{{Code: english, Name: "English"}, {Code: korean, Name: "한국어"}}

var catalogs = map[lang]map[string]string{korean: ko}

// builtCatalogs are, by language, the formats the code builds texts with: by
// ui's sibling uif, many and ago. A text the code built reads in the page's
// language by its format. Only these are matched, so a text from an agent
// is never taken apart by a format of a page that happens to fit it.
var builtCatalogs = map[lang]map[string]string{korean: koBuilt}

// catalogFormat is an English format of a catalog, matched against a text
// the code built with it, so the text reads in the page's language too.
type catalogFormat struct {
	format string
	re     *regexp.Regexp
}

// formats are the English formats the code builds texts with, the longest
// first so a format that holds another is tried before it.
var formats = func() []catalogFormat {
	verb := regexp.MustCompile(`%[sdv]`)
	var out []catalogFormat
	for k := range koBuilt {
		if !verb.MatchString(k) {
			continue
		}
		p := regexp.QuoteMeta(k)
		p = strings.NewReplacer("%s", "(.+?)", "%v", "(.+?)", "%d", `(-?\d+)`).Replace(p)
		out = append(out, catalogFormat{format: k, re: regexp.MustCompile("(?s)^" + p + "$")})
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].format) != len(out[j].format) {
			return len(out[i].format) > len(out[j].format)
		}
		return out[i].format < out[j].format
	})
	return out
}()

// requestLang is the language of the page a request comes from, or else the
// one the browser chose, or English.
func requestLang(r *http.Request) lang {
	if r == nil {
		return english
	}
	if l := lang(r.Header.Get(langHeader)); l == english || catalogs[l] != nil {
		return l
	}
	if c, err := r.Cookie(langCookie); err == nil {
		if l := lang(c.Value); catalogs[l] != nil {
			return l
		}
	}
	return english
}

// T translates a text: one the catalog has as it is, or one the code built
// with a format of builtCatalogs, whose parts are translated as well when the
// catalog has them. Any other text stays as it is, such as what an agent answered.
func (l lang) T(s string) string {
	cat := catalogs[l]
	if cat == nil {
		return s
	}
	if t, ok := cat[s]; ok {
		return t
	}
	return l.built(s)
}

// built translates a text the code built: one of builtCatalogs as it is, or
// one made with a format of it. Of its parts only a count many wrote is
// translated: the rest are names and errors from outside, which stay as
// they are, so a service named "auto" or an error "Git: 2 files" stays so.
func (l lang) built(s string) string {
	built := builtCatalogs[l]
	if built == nil {
		return s
	}
	if t, ok := built[s]; ok {
		return t
	}
	for _, f := range formats {
		m := f.re.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		args := make([]any, len(m)-1)
		for i, part := range m[1:] {
			args[i] = l.count(part)
		}
		return fmt.Sprintf(strings.NewReplacer("%d", "%s", "%v", "%s").Replace(built[f.format]), args...)
	}
	return s
}

// count translates a count many wrote, such as "2 files", and leaves any
// other text as it is.
func (l lang) count(s string) string {
	built := builtCatalogs[l]
	for _, f := range formats {
		if !strings.HasPrefix(f.format, "%d ") {
			continue
		}
		if m := f.re.FindStringSubmatch(s); m != nil {
			return fmt.Sprintf(strings.NewReplacer("%d", "%s").Replace(built[f.format]), m[1])
		}
	}
	return s
}

// F translates an English format and fills it in. Every argument goes in as
// text, so a template can pass a count to a %s.
func (l lang) F(format string, args ...any) string {
	strs := make([]any, len(args))
	for i, a := range args {
		strs[i] = fmt.Sprint(a)
	}
	return fmt.Sprintf(l.T(format), strs...)
}

// ui marks a text the code shows on a page, so the catalog test finds it. The
// page translates it when it renders.
func ui(s string) string { return s }

// uif builds a text the code shows on a page from a format the catalog test
// finds. The page translates it by its format when it renders.
func uif(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// setLang keeps the language the menu posts and shows the page it was on
// again.
func (s *Server) setLang(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	l := lang(r.PostForm.Get("lang"))
	if l != english && catalogs[l] == nil {
		http.Error(w, "unknown language", http.StatusBadRequest)
		return
	}
	// The cookie holds only a language, so it needs no Secure flag.
	http.SetCookie(w, &http.Cookie{Name: langCookie, Value: string(l), Path: "/", MaxAge: langAge, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, localPath(r.PostForm.Get("back")), http.StatusSeeOther)
}

// localPath returns back when it is a path on this server, and / otherwise,
// so the form can never send the browser to another site.
func localPath(back string) string {
	if !strings.HasPrefix(back, "/") || strings.HasPrefix(back, "//") || strings.ContainsAny(back, "\\\r\n") {
		return "/"
	}
	u, err := url.Parse(back)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return back
}
