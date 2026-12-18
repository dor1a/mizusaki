// Package web serves the server's pages: the applications of every host, and
// one application with its services, what Git has for it that the host does
// not, and its syncs. A sync (R29) is the one thing they change, and only as
// a POST from the pages themselves (R34).
//
// A page comes without the state, which loads after it with HTMX. The
// application list asks every host at once and waits a few seconds at most
// for each, and the other pages load each host's part by itself, so a host
// that does not answer holds up no other for long.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/dor1a/mizusaki/internal/auth"
	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/httpd"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/server"
	"github.com/dor1a/mizusaki/internal/status"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Config is what the pages need.
type Config struct {
	// Agents are in the order their hosts are shown in.
	Agents []*server.Agent
	// Auth puts the pages behind sign-in; nil leaves access to the network.
	Auth    *auth.Auth
	Version string
	// LinkPreview is what link previews show (R59).
	LinkPreview LinkPreview
	// GitHub takes the deliveries of a GitHub webhook at POST /hooks/github,
	// outside sign-in (R60); nil leaves the route out.
	GitHub http.Handler
	Log    *slog.Logger
}

// Server renders the pages.
type Server struct {
	cfg Config
	// tpls are the templates parsed once per language (R54).
	tpls map[lang]*template.Template
	// og is the head's Open Graph part (R59).
	og  ogMeta
	now func() time.Time
}

// New parses the templates.
func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg, now: time.Now, tpls: map[lang]*template.Template{}, og: og(cfg.LinkPreview, cfg.Version)}
	for _, opt := range langs {
		l := opt.Code
		tpl, err := template.New("").Funcs(template.FuncMap{
			"asset": func(name string) string { return "/static/" + name + "?v=" + url.QueryEscape(cfg.Version) },
			"og":    func() ogMeta { return s.og },
			"seg":   url.PathEscape,
			"short": func(commit string) string { return commit[:min(7, len(commit))] },
			"local": func(t time.Time) string { return t.Local().Format("2006-01-02 15:04 MST") },
			"ago":   func(t time.Time) string { return l.T(s.ago(t)) },
			"took":  took,
			"spell": spell,
			"class": class,
			"many":  func(n int, noun string) string { return l.T(many(n, noun)) },
			"id":    shortID,
			"span":  func(a, b time.Time) string { return b.Sub(a).Round(time.Millisecond).String() },
			"state": stateClass,
			"text":  discordText,
			"age":   s.age,
			"first": firstLine,
			"tone":  tone,
			"keys": func(name string) []string {
				switch name {
				case "sync":
					return syncKeys
				case "health":
					return healthKeys
				}
				return autoKeys
			},
			"t":          l.T,
			"tf":         l.F,
			"lang":       func() string { return string(l) },
			"langHeader": func() string { return langHeader },
			"langs": func() []langOption {
				list := make([]langOption, len(langs))
				for i, o := range langs {
					o.Current = o.Code == l
					list[i] = o
				}
				return list
			},
		}).ParseFS(templateFS, "templates/*.html")
		if err != nil {
			return nil, err
		}
		s.tpls[l] = tpl
	}
	if cfg.Auth != nil {
		cfg.Auth.OnErr = s.authError
	}
	return s, nil
}

// Handler returns the routes. With sign-in on, only /healthz, the static files,
// the sign-in routes and the webhook, which checks a signature instead, are
// open.
func (s *Server) Handler() http.Handler {
	app := http.NewServeMux()
	app.HandleFunc("GET /{$}", s.home)
	app.HandleFunc("GET /list", s.list)
	app.HandleFunc("GET /side", s.side)
	app.HandleFunc("GET /apps/{host}/{app}", s.app)
	app.HandleFunc("GET /apps/{host}/{app}/status", s.appStatus)
	app.HandleFunc("GET /apps/{host}/{app}/diff", s.appDiff)
	app.HandleFunc("GET /apps/{host}/{app}/history", s.appHistory)
	app.HandleFunc("GET /apps/{host}/{app}/node", s.appNode)
	app.HandleFunc("GET /apps/{host}/{app}/services/{service}", s.service)
	app.HandleFunc("GET /apps/{host}/{app}/services/{service}/detail", s.serviceDetail)
	app.HandleFunc("POST /apps/{host}/{app}/sync", s.appSync)
	app.HandleFunc("POST /apps/{host}/{app}/pause", s.appPause)
	app.HandleFunc("GET /notifications", s.notifications)
	app.HandleFunc("GET /notifications/{host}", s.hostMessages)
	app.HandleFunc("GET /settings", s.settings)
	app.HandleFunc("GET /settings/parts", s.settingsParts)
	// A POST from another site, which a signed-in browser would send with
	// its cookie, is refused (R34).
	guarded := http.NewCrossOriginProtection().Handler(app)
	// The language can be picked before signing in, as on the page that says
	// why signing in failed. It is a POST that only sets a cookie, refused
	// from another site as well.
	lang := http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.setLang))

	static, _ := fs.Sub(staticFS, "static")
	mux := http.NewServeMux()
	httpd.Health(mux)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.Handle("POST /lang", lang)
	if s.cfg.GitHub != nil {
		mux.Handle("POST /hooks/github", s.cfg.GitHub)
	}
	if a := s.cfg.Auth; a != nil {
		mux.HandleFunc("GET /login", a.Login)
		mux.HandleFunc("GET /oauth/callback", a.Callback)
		mux.HandleFunc("GET /logout", a.Logout)
		mux.HandleFunc("GET /signed-out", s.signedOut)
		mux.Handle("/", s.linkPreviews(a.Require(guarded)))
	} else {
		mux.Handle("/", guarded)
	}
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// page is what every page template gets.
type page struct {
	Page, Title, Version string
	User                 *auth.User
	Initial              string
	// Hosts are the names in the sidebar; Host and App are what the page is
	// about. Shown are the hosts the home page has a part for: all of them,
	// or the one picked in the sidebar.
	Hosts, Shown []string
	Host, App    string
	// Service is the service a page is about.
	Service string
	Notice  notice
	// Server is the server's part of the settings page.
	Server *serverView
	// List is what the home page's list is filtered by.
	List listQuery
	// Back is the page's address, where the language menu returns to.
	Back string
}

func (s *Server) newPage(r *http.Request, name, title string) page {
	p := page{Page: name, Title: title, User: auth.UserFrom(r.Context())}
	if p.User != nil {
		p.Initial = initial(p.User.Name)
	}
	for _, a := range s.cfg.Agents {
		p.Hosts = append(p.Hosts, a.Name)
	}
	return p
}

// initial is the first letter or digit of name in upper case.
func initial(name string) string {
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return string(unicode.ToUpper(r))
		}
	}
	return "?"
}

// render writes the template name with data, in the language of the page r
// comes from (R54).
func (s *Server) render(w http.ResponseWriter, r *http.Request, code int, name string, data any) {
	if p, ok := data.(page); ok {
		p.Version = s.cfg.Version
		if r != nil && p.Back == "" {
			p.Back = r.URL.RequestURI()
		}
		data = p
	}
	l := requestLang(r)
	var b strings.Builder
	if err := s.tpls[l].ExecuteTemplate(&b, name, data); err != nil {
		s.cfg.Log.Error("render", "template", name, "err", err)
		http.Error(w, "the page could not be rendered", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", string(l))
	w.Header().Add("Vary", "Cookie, "+langHeader)
	w.WriteHeader(code)
	fmt.Fprint(w, b.String())
}

// agent finds the host a request is about, and answers 404 when there is none.
func (s *Server) agent(w http.ResponseWriter, r *http.Request) *server.Agent {
	for _, a := range s.cfg.Agents {
		if a.Name == r.PathValue("host") {
			return a
		}
	}
	p := s.newPage(r, "notice", requestLang(r).T(ui("Not found")))
	p.Notice = notice{Title: ui("Not found"), Text: ui("There is no host of that name."), Home: true}
	s.render(w, r, http.StatusNotFound, "notice", p)
	return nil
}

// home is the application list (R49 to R51): the page with its filters as
// the address has them, and the list itself loads from /list.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "home", "")
	if name := r.URL.Query().Get("host"); name != "" && !slices.Contains(p.Hosts, name) {
		p = s.newPage(r, "notice", requestLang(r).T(ui("Not found")))
		p.Notice = notice{Title: ui("Not found"), Text: ui("There is no host of that name."), Home: true}
		s.render(w, r, http.StatusNotFound, "notice", p)
		return
	}
	p.List = readQuery(r.URL.Query(), p.Hosts)
	p.Host, p.Title = p.List.Host, p.List.Host
	s.render(w, r, http.StatusOK, "home", p)
}

// maxNotes is how many notes a row shows; the application's page has them all.
const maxNotes = 3

// notes say why an application needs a look. The services' own are left out
// when they show in rows of their own.
func notes(st status.Stack, services bool) []string {
	var list []string
	if st.Err != "" {
		list = append(list, st.Err)
	}
	if l := st.Last; l != nil && l.Result == history.Failed {
		list = append(list, uif("the last sync failed: %s", l.Err))
	} else if l != nil && l.Unsettled {
		list = append(list, ui("the last sync left it not as Git has it"))
	}
	if p := st.Pending; p != nil {
		what := uif("%s changed in Git, not on the host yet", many(len(p.Files)+p.Elsewhere, "file"))
		if st.New {
			what = ui("new in Git, not on the host yet")
		}
		list = append(list, what)
	}
	for _, sv := range st.Services {
		if !services {
			break
		}
		if sv.Sync == status.Synced && (sv.Health == status.Healthy || sv.Health == status.Completed) {
			continue
		}
		list = append(list, sv.Name+": "+strings.Join(sv.Why, "; "))
	}
	if n := len(st.Orphans); n > 0 {
		list = append(list, uif("%s of a service that is not in the files", many(n, "container")))
	}
	return list
}

// sourceIssue is why the state may not be up to date with Git.
func sourceIssue(src *protocol.Source) string {
	switch {
	case src == nil:
		return ""
	case src.Fetched.Err != "":
		return uif("The last fetch from Git failed: %s", src.Fetched.Err)
	case src.Err != "":
		return uif("Git: %s", src.Err)
	}
	return ""
}

func (s *Server) app(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	name := r.PathValue("app")
	p := s.newPage(r, "app", name+" · "+a.Name)
	p.Host, p.App = a.Name, name
	s.render(w, r, http.StatusOK, "app", p)
}

// appView is the part of an application's page that loads again and again:
// its status panel and actions, and out of band its tree, its list of
// services and what Git has for it.
type appView struct {
	Host        string
	Stack       status.Stack
	Report      protocol.Report
	SourceIssue string
	Err         string
	// Gone is set when the host has no application of that name, so the
	// page drops its tree and list.
	Gone bool
	// Tip is the commit Git has, or the checkout's when Git is not followed,
	// and Last the one the last sync went to; nil when not known.
	Tip, Last *git.Commit
	// Syncing is set while a sync of this application runs.
	Syncing bool
	Nodes   []treeNode
	// MountsErr is why the files the services mount are not in the tree.
	MountsErr string
	// Next is what the page asks for as soon as it shows this, "" for nothing
	// before the next time it is due.
	Next string
}

func (s *Server) appStatus(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := appView{Host: a.Name}
	ctx, state, first := r.Context(), (*server.Agent).Status, quick(r) > 0
	if first {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, quickLimit)
		defer cancel()
		state = (*server.Agent).Last
	}
	report, err := state(a, ctx)
	if err == nil {
		err = server.ErrNoStack
		for _, st := range report.Stacks {
			if st.Name == r.PathValue("app") {
				v.Stack, v.Report, v.SourceIssue, err = st, report, sourceIssue(report.Source), nil
			}
		}
	}
	if first {
		// What it shows is from before, or nothing: the page asks on.
		v.Next = r.URL.EscapedPath()
		if err != nil {
			s.render(w, r, http.StatusOK, "app-asking", v)
			return
		}
	}
	if err != nil {
		v.Err, v.Gone = err.Error(), errors.Is(err, server.ErrNoStack)
		s.render(w, r, http.StatusOK, "app-status", v)
		return
	}
	tip := report.Checkout.Commit
	if src := report.Source; src != nil && src.Commit != "" {
		tip = src.Commit
	}
	if c, ok := report.Commits[tip]; ok {
		v.Tip = &c
	}
	if l := v.Stack.Last; l != nil {
		if c, ok := report.Commits[l.To]; ok {
			v.Last = &c
		}
	}
	v.Syncing = report.Syncing != nil && report.Syncing.Stack == v.Stack.Name
	var mounts protocol.Mounts
	if !v.Stack.New && v.Stack.Sync != status.Unknown {
		if mounts, err = a.Mounts(ctx, v.Stack.Name); err != nil && !first {
			v.MountsErr = err.Error()
		}
	}
	v.Nodes = s.tree(v, mounts)
	s.render(w, r, http.StatusOK, "app-status", v)
}

// shortID is a container's or an image's ID as docker ps shows it.
func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	return id[:min(12, len(id))]
}

// service shows what one service is wired to and what Docker says of it
// (R35).
func (s *Server) service(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	app, svc := r.PathValue("app"), r.PathValue("service")
	p := s.newPage(r, "service", svc+" · "+app+" · "+a.Name)
	p.Host, p.App, p.Service = a.Name, app, svc
	s.render(w, r, http.StatusOK, "service", p)
}

// serviceView is the part of a service's page that loads again and again.
type serviceView struct {
	Host, App string
	Service   protocol.Service
	Err       string
}

func (s *Server) serviceDetail(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := serviceView{Host: a.Name, App: r.PathValue("app")}
	sv, err := a.Service(r.Context(), v.App, r.PathValue("service"))
	switch {
	case errors.Is(err, server.ErrNoStack):
		v.Err = ui("There is no such application or service on this host.")
	case err != nil:
		v.Err = err.Error()
	default:
		v.Service = sv
	}
	s.render(w, r, http.StatusOK, "service-detail", v)
}

// diffView is what Git has for an application and the host does not.
type diffView struct {
	Host, App string
	// Key stands for the diff the page shows.
	Key   string
	Files []diffFile
	Cut   bool
	// Elsewhere is how many more files changed, not shown, and EnvFiles
	// how many env files.
	Elsewhere, EnvFiles int
	Err                 string
}

func diffKey(d protocol.Diff) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d\x00%d\x00%s", d.Elsewhere, d.EnvFiles, d.Text))
	return hex.EncodeToString(sum[:8])
}

// appDiff answers 204, which makes HTMX leave the page alone, when the page
// already shows this diff.
func (s *Server) appDiff(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := diffView{Host: a.Name, App: r.PathValue("app")}
	d, err := a.Diff(r.Context(), v.App)
	switch {
	case errors.Is(err, server.ErrNoStack):
		// The part above it says so.
	case err != nil:
		v.Err = err.Error()
	case r.URL.Query().Get("have") == diffKey(d):
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		v.Key, v.Files, v.Cut, v.Elsewhere, v.EnvFiles = diffKey(d), parseDiff(d.Text), d.Cut, d.Elsewhere, d.EnvFiles
	}
	s.render(w, r, http.StatusOK, "app-diff", v)
}

// historyView is the syncs of an application.
type historyView struct {
	Runs []history.Run
	Err  string
}

func (s *Server) appHistory(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	var v historyView
	runs, err := a.History(r.Context(), r.PathValue("app"))
	if err != nil && !errors.Is(err, server.ErrNoStack) {
		v.Err = err.Error()
	}
	v.Runs = runs
	s.render(w, r, http.StatusOK, "app-history", v)
}

// pauseView is the answer to a pause or to starting again.
type pauseView struct {
	App    string
	Paused bool
	Err    string
}

// appPause asks the host's agent to pause the automatic sync of the
// application (R40), or to start it again with paused=0.
func (s *Server) appPause(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	user := "anonymous"
	if u := auth.UserFrom(r.Context()); u != nil {
		user = u.Name
	}
	v := pauseView{App: r.PathValue("app"), Paused: r.FormValue("paused") != "0"}
	if _, err := a.Pause(r.Context(), v.App, user, v.Paused); err != nil {
		v.Err = err.Error()
	} else {
		s.cfg.Log.Info("automatic sync", "host", a.Name, "app", v.App, "paused", v.Paused, "user", user)
	}
	w.Header().Set("HX-Trigger", "synced")
	s.render(w, r, http.StatusOK, "app-pause", v)
}

// notice is a page with one message.
type notice struct {
	Title, Text  string
	SignIn, Home bool
}

func (s *Server) signedOut(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "notice", page{Page: "notice", Title: requestLang(r).T(ui("Signed out")),
		Notice: notice{Title: ui("Signed out"), Text: ui("You are signed out of mizusaki."), SignIn: true}})
}

func (s *Server) authError(w http.ResponseWriter, r *http.Request, code int, why auth.Failure) {
	n := notice{Title: ui("Sign-in failed"), Text: ui("The sign-in did not go through. Try again."), SignIn: true}
	switch why {
	case auth.ProviderDown:
		n.Text = ui("The sign-in provider did not answer. Try again in a moment.")
	case auth.NotInGroup:
		n = notice{Title: ui("No access"), Text: uif("You signed in, but you are not in the group that may use mizusaki (%s).", s.cfg.Auth.Group())}
	}
	// Its address is where the provider sent the browser back to, which works
	// only once, so the language menu goes to the start.
	s.render(w, r, code, "notice", page{Page: "notice", Title: requestLang(r).T(n.Title), Notice: n, Back: "/"})
}

// class is the color of a sync status or a health.
func class(v any) string {
	switch v {
	case status.Synced, status.Healthy, history.Succeeded:
		return "good"
	case status.OutOfSync:
		return "warn"
	case status.Progressing, history.Running:
		return "busy"
	case status.Degraded, status.Missing, history.Failed:
		return "bad"
	}
	return ""
}

// many is a count with its noun.
func many(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}

func (s *Server) ago(t time.Time) string {
	d := s.now().Sub(t)
	switch {
	case t.IsZero():
		return ui("never")
	case d < time.Minute:
		return ui("just now")
	case d < time.Hour:
		return uif("%dm ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return uif("%dh ago", int(d/time.Hour))
	}
	return uif("%dd ago", int(d/(24*time.Hour)))
}

// took is how long a sync ran, or "" while it runs.
func took(r history.Run) string {
	if r.Finished.IsZero() {
		return ""
	}
	return r.Finished.Sub(r.Started).Round(time.Second).String()
}
