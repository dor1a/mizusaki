// Package web serves the server's pages: the applications of every host, and
// one application with its services, what Git has for it that the host does
// not, and its syncs. A sync (R29) is the one thing they change, and only as
// a POST from the pages themselves (R34).
//
// A page comes without the state, and each host's part of it loads by itself
// with HTMX, so a host that does not answer holds up no other.
package web

import (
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
	Log     *slog.Logger
}

// Server renders the pages.
type Server struct {
	cfg Config
	tpl *template.Template
	now func() time.Time
}

// New parses the templates.
func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg, now: time.Now}
	tpl, err := template.New("").Funcs(template.FuncMap{
		"asset": func(name string) string { return "/static/" + name + "?v=" + url.QueryEscape(cfg.Version) },
		"seg":   url.PathEscape,
		"short": func(commit string) string { return commit[:min(7, len(commit))] },
		"local": func(t time.Time) string { return t.Local().Format("2006-01-02 15:04 MST") },
		"ago":   s.ago,
		"took":  took,
		"class": class,
		"many":  many,
		"id":    shortID,
		"span":  func(a, b time.Time) string { return b.Sub(a).Round(time.Millisecond).String() },
		"state": stateClass,
		"text":  discordText,
		"age":   s.age,
		"first": firstLine,
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s.tpl = tpl
	if cfg.Auth != nil {
		cfg.Auth.OnErr = s.authError
	}
	return s, nil
}

// Handler returns the routes. With sign-in on, only /healthz, the static files
// and the sign-in routes are open.
func (s *Server) Handler() http.Handler {
	app := http.NewServeMux()
	app.HandleFunc("GET /{$}", s.home)
	app.HandleFunc("GET /hosts/{host}", s.host)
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
	app.HandleFunc("GET /settings/{host}", s.hostSettings)
	// A POST from another site, which a signed-in browser would send with
	// its cookie, is refused (R34).
	guarded := http.NewCrossOriginProtection().Handler(app)

	static, _ := fs.Sub(staticFS, "static")
	mux := http.NewServeMux()
	httpd.Health(mux)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	if a := s.cfg.Auth; a != nil {
		mux.HandleFunc("GET /login", a.Login)
		mux.HandleFunc("GET /oauth/callback", a.Callback)
		mux.HandleFunc("GET /logout", a.Logout)
		mux.HandleFunc("GET /signed-out", s.signedOut)
		mux.Handle("/", a.Require(guarded))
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

func (s *Server) render(w http.ResponseWriter, code int, name string, data any) {
	if p, ok := data.(page); ok {
		p.Version = s.cfg.Version
		data = p
	}
	var b strings.Builder
	if err := s.tpl.ExecuteTemplate(&b, name, data); err != nil {
		s.cfg.Log.Error("render", "template", name, "err", err)
		http.Error(w, "the page could not be rendered", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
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
	p := s.newPage(r, "notice", "Not found")
	p.Notice = notice{Title: "Not found", Text: "There is no host of that name.", Home: true}
	s.render(w, http.StatusNotFound, "notice", p)
	return nil
}

// home shows the applications of every host, or with ?host= those of one.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	p := s.newPage(r, "home", "")
	p.Shown = p.Hosts
	if name := r.URL.Query().Get("host"); name != "" {
		if !slices.Contains(p.Hosts, name) {
			p = s.newPage(r, "notice", "Not found")
			p.Notice = notice{Title: "Not found", Text: "There is no host of that name.", Home: true}
			s.render(w, http.StatusNotFound, "notice", p)
			return
		}
		p.Host, p.Title, p.Shown = name, name, []string{name}
	}
	s.render(w, http.StatusOK, "home", p)
}

// hostView is one host's part of the home page.
type hostView struct {
	Name   string
	Report protocol.Report
	Apps   []appRow
	// These count its applications that need a look.
	OutOfSync, Unhealthy, Unknown int
	Err                           string
	// Expand puts the services of each application under it, on the page of
	// the host picked in the sidebar.
	Expand bool
}

// Bad tells whether the host itself has a problem, whatever its applications
// are like.
func (v hostView) Bad() bool { return v.Err != "" || sourceIssue(v.Report.Source) != "" }

// SourceIssue is why the host may not show what Git has.
func (v hostView) SourceIssue() string { return sourceIssue(v.Report.Source) }

type appRow struct {
	status.Stack
	Notes []string
	More  int
}

// maxNotes is how many notes a row shows; the application's page has them all.
const maxNotes = 3

func (s *Server) host(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := hostView{Name: a.Name, Expand: r.URL.Query().Has("services")}
	report, err := a.Status(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			s.cfg.Log.Warn("agent", "host", a.Name, "err", err)
		}
		v.Err = err.Error()
		s.render(w, http.StatusOK, "host", v)
		return
	}
	v.Report = report
	for _, st := range report.Stacks {
		row := appRow{Stack: st, Notes: notes(st, !v.Expand)}
		if n := len(row.Notes); n > maxNotes {
			row.Notes, row.More = row.Notes[:maxNotes], n-maxNotes
		}
		switch st.Sync {
		case status.OutOfSync:
			v.OutOfSync++
		case status.Unknown:
			v.Unknown++
		}
		if st.Health == status.Degraded || st.Health == status.Missing {
			v.Unhealthy++
		}
		v.Apps = append(v.Apps, row)
	}
	s.render(w, http.StatusOK, "host", v)
}

// notes say why an application needs a look. The services' own are left out
// when they show in rows of their own.
func notes(st status.Stack, services bool) []string {
	var list []string
	if st.Err != "" {
		list = append(list, st.Err)
	}
	if l := st.Last; l != nil && l.Result == history.Failed {
		list = append(list, "the last sync failed: "+l.Err)
	} else if l != nil && l.Unsettled {
		list = append(list, "the last sync left it not as Git has it")
	}
	if p := st.Pending; p != nil {
		what := many(len(p.Files)+p.Elsewhere, "file") + " changed in Git, not on the host yet"
		if st.New {
			what = "new in Git, not on the host yet"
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
		list = append(list, many(n, "container")+" of a service that is not in the files")
	}
	return list
}

// sourceIssue is why the state may not be up to date with Git.
func sourceIssue(src *protocol.Source) string {
	switch {
	case src == nil:
		return ""
	case src.Fetched.Err != "":
		return "The last fetch from Git failed: " + src.Fetched.Err
	case src.Err != "":
		return "Git: " + src.Err
	}
	return ""
}

func (s *Server) app(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	name := r.PathValue("app")
	p := s.newPage(r, "app", name+" on "+a.Name)
	p.Host, p.App = a.Name, name
	s.render(w, http.StatusOK, "app", p)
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
}

func (s *Server) appStatus(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	v := appView{Host: a.Name}
	report, err := a.Status(r.Context())
	if err == nil {
		err = server.ErrNoStack
		for _, st := range report.Stacks {
			if st.Name == r.PathValue("app") {
				v.Stack, v.Report, v.SourceIssue, err = st, report, sourceIssue(report.Source), nil
			}
		}
	}
	if err != nil {
		v.Err, v.Gone = err.Error(), errors.Is(err, server.ErrNoStack)
		s.render(w, http.StatusOK, "app-status", v)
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
		if mounts, err = a.Mounts(r.Context(), v.Stack.Name); err != nil {
			v.MountsErr = err.Error()
		}
	}
	v.Nodes = s.tree(v, mounts)
	s.render(w, http.StatusOK, "app-status", v)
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
	p := s.newPage(r, "service", svc+" of "+app+" on "+a.Name)
	p.Host, p.App, p.Service = a.Name, app, svc
	s.render(w, http.StatusOK, "service", p)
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
		v.Err = "There is no such application or service on this host."
	case err != nil:
		v.Err = err.Error()
	default:
		v.Service = sv
	}
	s.render(w, http.StatusOK, "service-detail", v)
}

// diffView is what Git has for an application and the host does not.
type diffView struct {
	Host, App string
	// Key stands for the diff the page shows.
	Key   string
	Files []diffFile
	Cut   bool
	// Elsewhere is how many more files changed, not shown.
	Elsewhere int
	Err       string
}

func diffKey(d protocol.Diff) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d\x00%s", d.Elsewhere, d.Text))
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
		v.Key, v.Files, v.Cut, v.Elsewhere = diffKey(d), parseDiff(d.Text), d.Cut, d.Elsewhere
	}
	s.render(w, http.StatusOK, "app-diff", v)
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
	s.render(w, http.StatusOK, "app-history", v)
}

// syncView is the answer to a sync.
type syncView struct {
	Run history.Run
	Err string
}

// appSync asks the host's agent to sync the application. The page shows
// how it goes through its status and its history, which it reloads.
func (s *Server) appSync(w http.ResponseWriter, r *http.Request) {
	a := s.agent(w, r)
	if a == nil {
		return
	}
	user := "anonymous"
	if u := auth.UserFrom(r.Context()); u != nil {
		user = u.Name
	}
	var v syncView
	run, err := a.Sync(r.Context(), r.PathValue("app"), user)
	if err != nil {
		v.Err = err.Error()
	} else {
		v.Run = run
		s.cfg.Log.Info("sync asked", "host", a.Name, "app", run.Stack, "user", user)
	}
	w.Header().Set("HX-Trigger", "synced")
	s.render(w, http.StatusOK, "app-sync", v)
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
	s.render(w, http.StatusOK, "app-pause", v)
}

// notice is a page with one message.
type notice struct {
	Title, Text  string
	SignIn, Home bool
}

func (s *Server) signedOut(w http.ResponseWriter, _ *http.Request) {
	s.render(w, http.StatusOK, "notice", page{Page: "notice", Title: "Signed out",
		Notice: notice{Title: "Signed out", Text: "You are signed out of mizusaki.", SignIn: true}})
}

func (s *Server) authError(w http.ResponseWriter, _ *http.Request, code int, why auth.Failure) {
	n := notice{Title: "Sign-in failed", Text: "The sign-in did not go through. Try again.", SignIn: true}
	switch why {
	case auth.ProviderDown:
		n.Text = "The sign-in provider did not answer. Try again in a moment."
	case auth.NotInGroup:
		n = notice{Title: "No access", Text: "You signed in, but you are not in the group that may use mizusaki (" + s.cfg.Auth.Group() + ")."}
	}
	s.render(w, code, "notice", page{Page: "notice", Title: n.Title, Notice: n})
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
		return "never"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
}

// took is how long a sync ran, or "" while it runs.
func took(r history.Run) string {
	if r.Finished.IsZero() {
		return ""
	}
	return r.Finished.Sub(r.Started).Round(time.Second).String()
}
