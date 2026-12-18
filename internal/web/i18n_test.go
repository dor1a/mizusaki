package web

import (
	"go/ast"
	"go/parser"
	"go/token"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template/parse"
)

// plural is what many writes for a noun, as the catalog keys it.
func plural(noun string) []string { return []string{"%d " + noun, "%d " + noun + "s"} }

// templateTexts are the literal texts the templates pass to t and tf, and
// the formats many builds texts with for the nouns they pass to it.
func templateTexts(t *testing.T) (page, built, formats, printed []string) {
	t.Helper()
	s, err := New(Config{Version: "test", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	var walk func(parse.Node)
	walk = func(n parse.Node) {
		switch n := n.(type) {
		case *parse.ListNode:
			if n != nil {
				for _, c := range n.Nodes {
					walk(c)
				}
			}
		case *parse.ActionNode:
			if c := n.Pipe.Cmds; len(c) == 1 && len(c[0].Args) == 1 {
				if s, ok := c[0].Args[0].(*parse.StringNode); ok && wordsRe.MatchString(s.Text) {
					printed = append(printed, s.Text)
				}
			}
			walk(n.Pipe)
		case *parse.PipeNode:
			if n != nil {
				for _, c := range n.Cmds {
					walk(c)
				}
			}
		case *parse.CommandNode:
			if len(n.Args) > 1 {
				if id, ok := n.Args[0].(*parse.IdentifierNode); ok {
					switch id.Ident {
					case "t", "tf":
						if s, ok := n.Args[1].(*parse.StringNode); ok {
							page = append(page, s.Text)
							if id.Ident == "tf" {
								formats = append(formats, s.Text)
							}
						}
					case "many":
						if len(n.Args) > 2 {
							if s, ok := n.Args[2].(*parse.StringNode); ok {
								built = append(built, plural(s.Text)...)
							}
						}
					}
				}
			}
			for _, a := range n.Args {
				walk(a)
			}
		case *parse.IfNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.RangeNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.WithNode:
			walk(n.Pipe)
			walk(n.List)
			walk(n.ElseList)
		case *parse.TemplateNode:
			walk(n.Pipe)
		}
	}
	for _, tpl := range s.tpls[english].Templates() {
		if tpl.Tree != nil {
			walk(tpl.Tree.Root)
		}
	}
	return page, built, formats, printed
}

var (
	actionRe = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	svgRe    = regexp.MustCompile(`(?s)<svg.*?</svg>`)
	tagRe    = regexp.MustCompile(`(?s)<[^>]*>`)
	attrRe   = regexp.MustCompile(`\b(?:title|aria-label|placeholder|alt)="([^"]*)"`)
	wordsRe  = regexp.MustCompile(`[A-Za-z]{2,}`)
)

// writtenAsIs are words the templates write as they are on purpose: the
// name, and what a person types or reads in a shell.
var writtenAsIs = []string{"mizusaki", "mizusaki.files: ignore", "docker logs", "sha256:", "prune", ".env", ".cd/mizusaki.json", "POST /hooks/github"}

// templateLiterals are the words the templates write outside t and tf: text
// between tags and the text of attributes people read.
func templateLiterals(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("templates/*.html")
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates: %v", err)
	}
	var out []string
	for _, name := range files {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		s := svgRe.ReplaceAllString(actionRe.ReplaceAllString(string(src), "\x00"), "")
		for _, m := range attrRe.FindAllStringSubmatch(s, -1) {
			if v := strings.TrimSpace(strings.ReplaceAll(m[1], "\x00", "")); wordsRe.MatchString(v) {
				out = append(out, name+": "+v)
			}
		}
		for _, part := range strings.Split(tagRe.ReplaceAllString(s, "\x00"), "\x00") {
			part = strings.TrimSpace(html.UnescapeString(part))
			if wordsRe.MatchString(part) && !slices.Contains(writtenAsIs, part) {
				out = append(out, name+": "+part)
			}
		}
	}
	return out
}

// shownFields are the fields of the views whose text a page shows.
var shownFields = []string{"Title", "Text", "Msg", "Label", "Did", "Err", "DockerErr", "GitErr", "MountsErr"}

// codeLiterals are the words the package's code puts as they are into a
// field a page shows, without ui or uif.
func codeLiterals(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var out []string
	consts := map[string]*ast.BasicLit{}
	bare := func(field string, v ast.Expr) {
		lit, ok := v.(*ast.BasicLit)
		if id, isID := v.(*ast.Ident); isID {
			lit, ok = consts[id.Name]
		}
		if !ok || lit.Kind != token.STRING || !slices.Contains(shownFields, field) {
			return
		}
		if s, err := strconv.Unquote(lit.Value); err == nil && wordsRe.MatchString(s) {
			out = append(out, fset.Position(lit.Pos()).String()+": "+s)
		}
	}
	var parsed []*ast.File
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, f)
		ast.Inspect(f, func(n ast.Node) bool {
			if d, ok := n.(*ast.GenDecl); ok && d.Tok == token.CONST {
				for _, spec := range d.Specs {
					vs := spec.(*ast.ValueSpec)
					for i, name := range vs.Names {
						if i < len(vs.Values) {
							if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
								consts[name.Name] = lit
							}
						}
					}
				}
			}
			return true
		})
	}
	for _, f := range parsed {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok {
					bare(k.Name, n.Value)
				}
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && i < len(n.Rhs) {
						bare(sel.Sel.Name, n.Rhs[i])
					}
				}
			}
			return true
		})
	}
	return out
}

// args are the arguments a format reads, in order of the text, as
// "index:verb": "%[2]s of %[1]s" reads 2:s and 1:s.
func args(format string) []string {
	var out []string
	next := 1
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		if i < len(format) && format[i] == '%' {
			continue
		}
		n := next
		// Flags, width, precision and an [n] may come before the verb.
		for i < len(format) && strings.IndexByte("+-# 0123456789.*[", format[i]) >= 0 {
			if format[i] == '[' {
				j := strings.IndexByte(format[i:], ']')
				if j < 0 {
					return append(out, "bad")
				}
				n, _ = strconv.Atoi(format[i+1 : i+j])
				i += j
			}
			i++
		}
		if i >= len(format) || !('a' <= format[i] && format[i] <= 'z' || 'A' <= format[i] && format[i] <= 'Z') {
			continue // a % that is not a verb, as in "100%"
		}
		out = append(out, strconv.Itoa(n)+":"+string(format[i]))
		next = n + 1
	}
	return out
}

// codeTexts are the literal texts the package's code shows: those it passes
// to ui, T and F as they are, and the formats it builds texts with by uif and
// many.
func codeTexts(t *testing.T) (page, built, formats []string) {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			var fn string
			switch c := call.Fun.(type) {
			case *ast.Ident:
				fn = c.Name
			case *ast.SelectorExpr:
				fn = c.Sel.Name
			}
			arg := 0
			switch fn {
			case "ui", "uif", "T", "F":
			case "many":
				arg = 1
			default:
				return true
			}
			if len(call.Args) <= arg {
				return true
			}
			lit, ok := call.Args[arg].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			switch fn {
			case "many":
				built = append(built, plural(s)...)
			case "uif":
				built = append(built, s)
			case "F":
				formats = append(formats, s)
				page = append(page, s)
			default:
				page = append(page, s)
			}
			return true
		})
	}
	return page, built, formats
}

// The Korean catalog has every text the pages show, nothing more, and the
// same verbs in each format (R54).
func TestKoreanCoversEveryText(t *testing.T) {
	tPage, tBuilt, tFormats, printed := templateTexts(t)
	for _, s := range append(append(templateLiterals(t), codeLiterals(t)...), printed...) {
		t.Errorf("%q shows as it is: pass it to t in a template, or to ui in the code", s)
	}
	cPage, cBuilt, cFormats := codeTexts(t)
	// tf and F fill a format with text, so it reads every argument as %s.
	for _, k := range append(tFormats, cFormats...) {
		for _, a := range args(k) {
			if !strings.HasSuffix(a, ":s") {
				t.Errorf("%q reads %s: tf and F pass text, so use %%s", k, a)
			}
		}
	}
	check := func(name string, cat map[string]string, texts []string) {
		used := map[string]bool{}
		for _, s := range texts {
			used[s] = true
		}
		var missing []string
		for s := range used {
			if _, ok := cat[s]; !ok {
				missing = append(missing, s)
			}
		}
		slices.Sort(missing)
		for _, s := range missing {
			t.Errorf("no Korean in %s for %q", name, s)
		}
		for k := range cat {
			if !used[k] {
				t.Errorf("the Korean in %s for %q is used nowhere", name, k)
			}
		}
	}
	page, built := append(tPage, cPage...), append(tBuilt, cBuilt...)
	if len(page)+len(built) < 200 {
		t.Fatalf("only %d texts found; the walk misses some", len(page)+len(built))
	}
	check("ko", ko, page)
	check("koBuilt", koBuilt, built)
	all := map[string]string{}
	for k, v := range koBuilt {
		all[k] = v
	}
	for k, v := range ko {
		if _, ok := koBuilt[k]; ok {
			t.Errorf("%q is in both catalogs", k)
		}
		all[k] = v
	}
	for k, v := range all {
		if v == "" {
			t.Errorf("the Korean for %q is empty", k)
		}
		// The Korean reads each argument of the English once, as text.
		var want, got []string
		for _, a := range args(k) {
			want = append(want, strings.SplitN(a, ":", 2)[0]+":s")
		}
		got = args(v)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Errorf("%q reads %v and its Korean %q %v: each argument once, as %%s", k, want, v, got)
		}
	}
}

// T reads a text built with a format of the catalog in the page's language,
// its parts as well, and leaves a text it does not know as it is.
func TestTranslate(t *testing.T) {
	for in, want := range map[string]string{
		"Sync status":                          ko["Sync status"],
		"the last sync failed: disk full":      strings.Replace(koBuilt["the last sync failed: %s"], "%s", "disk full", 1),
		"web on h1 is up":                      "web on h1 is up",
		"3 containers":                         strings.Replace(koBuilt["%d containers"], "%s", "3", 1),
		"what an agent says, in its own words": "what an agent says, in its own words",
	} {
		if got := korean.T(in); got != want {
			t.Errorf("T(%q) = %q, want %q", in, got, want)
		}
	}
	if got := english.T("Sync status"); got != "Sync status" {
		t.Errorf("English: %q", got)
	}
}

// The menu sets the language for a year and goes back to the page, on this
// server only; pages and the parts that reload follow it (R54).
func TestLangSwitch(t *testing.T) {
	h := pages(t, nil)
	post := func(form url.Values, site string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/lang", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", site)
		h.ServeHTTP(w, r)
		return w
	}
	w := post(url.Values{"lang": {"ko"}, "back": {"/apps/up/50-apps?node=history"}}, "same-origin")
	c := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/apps/up/50-apps?node=history" || len(c) != 1 ||
		c[0].Name != langCookie || c[0].Value != "ko" || c[0].MaxAge != langAge || !c[0].HttpOnly || c[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("switch: %d %v %+v", w.Code, w.Header(), c)
	}
	for _, back := range []string{"https://evil.example/", "//evil.example/", "/\\evil", "x"} {
		if w := post(url.Values{"lang": {"ko"}, "back": {back}}, "same-origin"); w.Header().Get("Location") != "/" {
			t.Errorf("back %q went to %q", back, w.Header().Get("Location"))
		}
	}
	if w := post(url.Values{"lang": {"fr"}}, "same-origin"); w.Code != http.StatusBadRequest {
		t.Errorf("an unknown language: %d", w.Code)
	}
	if w := post(url.Values{"lang": {"ko"}}, "cross-site"); w.Code != http.StatusForbidden {
		t.Errorf("from another site: %d", w.Code)
	}

	get := func(path string, set func(*http.Request)) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", path, nil)
		if set != nil {
			set(r)
		}
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: langCookie, Value: "ko"}) }
	en := get("/apps/up/50-apps", nil)
	if !strings.Contains(en, `<html lang="en">`) || !strings.Contains(en, ">Fold all<") {
		t.Errorf("English by default: %s", en)
	}
	page := get("/apps/up/50-apps", cookie)
	for _, want := range []string{`<html lang="ko">`, `"X-Mizusaki-Lang": "ko"`, ">" + ko["Fold all"] + "<", `value="ko" aria-current="true"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page in Korean has no %q", want)
		}
	}
	// The toolbar comes in the status part, after the page loads.
	if status := get("/apps/up/50-apps/status", cookie); !strings.Contains(status, ">"+ko["History and rollback"]+"<") {
		t.Errorf("the status part in Korean: %s", status)
	}
	// A part that reloads follows the page it comes from, even when the
	// cookie says otherwise.
	part := get("/apps/up/50-apps/node?key=history", func(r *http.Request) { cookie(r); r.Header.Set(langHeader, "en") })
	if !strings.Contains(part, ">History and rollback<") {
		t.Errorf("a part of an English page: %s", part)
	}
	part = get("/apps/up/50-apps/node?key=history", func(r *http.Request) { r.Header.Set(langHeader, "ko") })
	if !strings.Contains(part, ko["History and rollback"]) || !strings.Contains(part, ko["Roll back to"]) {
		t.Errorf("a part of a Korean page: %s", part)
	}
}
