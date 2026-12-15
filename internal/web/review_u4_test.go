package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
)

// TestReviewU4 holds what the first cross-verification of U4 found.
func TestReviewU4(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return now.Add(time.Duration(h-12) * time.Hour) }

	// 1. A failed sync does not end the time the commit before it stayed
	// deployed; a sync that moved the checkout and found nothing to change
	// does, as it succeeded.
	got := historyEntries([]history.Run{
		{ID: "4", Stack: "s", From: "c", To: "d", Started: at(11), Finished: at(11), Result: history.Unchanged},
		{ID: "3", Stack: "s", From: "b", To: "c", Started: at(10), Finished: at(10), Result: history.Failed},
		{ID: "2", Stack: "s", From: "a", To: "b", Started: at(8), Finished: at(8), Result: history.Succeeded},
	}, "h/s", now)
	if !got[0].Deployed || got[0].Active != time.Hour || got[1].Deployed || got[2].Active != 3*time.Hour {
		t.Errorf("active: %+v", got)
	}

	// 2, 3. The command takes back the stack's directory alone: a name Git
	// reads as pathspec magic stays a name, and work staged before stays out
	// of the commit.
	if c := restoreCommand("abc", ":!lab/50-apps", "50-apps"); !strings.Contains(c, `-- ':(literal):!lab/50-apps'`) {
		t.Errorf("magic: %s", c)
	}
	if c := restoreCommand("abc", "h1/50-apps", "50-apps"); c != "git restore --source=abc --staged --worktree -- h1/50-apps &&\n  git commit -m 'Roll 50-apps back to abc' -- h1/50-apps" {
		t.Errorf("plain: %q", c)
	}
	if git, err := exec.LookPath("git"); err == nil {
		dir := t.TempDir()
		sh := func(script string) string {
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "PATH="+filepath.Dir(git)+":/bin:/usr/bin")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", script, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		sh(`git init -q . && mkdir -p ':!lab/50-apps' h/60-db && echo 1 > ':!lab/50-apps/a' && echo 1 > h/60-db/b && git add -A && git commit -qm one`)
		from := sh(`git rev-parse HEAD`)
		sh(`echo 2 > ':!lab/50-apps/a' && echo 2 > h/60-db/b && git add -A && git commit -qm two && echo new > h/60-db/c && git add h/60-db/c`)
		sh(restoreCommand(from, ":!lab/50-apps", "50-apps"))
		if files := sh(`git show --name-only --format= HEAD`); files != ":!lab/50-apps/a" {
			t.Errorf("the rollback commit changes %q", files)
		}
		if b, staged := sh(`cat h/60-db/b`), sh(`git diff --cached --name-only`); b != "2" || staged != "h/60-db/c" {
			t.Errorf("other work: b=%q staged=%q", b, staged)
		}
	}

	// 4. A run that runs now opens with the steps the agent has so far.
	h := pages(t, nil)
	edit = func(r *protocol.Report) {
		r.Syncing = &history.Run{ID: "r2", Stack: "50-apps", User: "Ann", Started: now, Result: history.Running,
			Steps: []history.Step{{Name: history.StepLock, State: history.StepDone}, {Name: history.StepFetch, State: history.StepRunning}}}
	}
	if op := get(h, "/apps/up/50-apps/node?key=op/r2").Body.String(); !strings.Contains(op, "Fetch from Git") {
		t.Errorf("a run that runs: %s", op)
	}
	edit = nil

	// 5. A sync that stopped before it moved the checkout shows the commit it
	// aimed at as its target, apart from the one deployed.
	s, err := New(Config{Version: "test", Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	v := nodeView{App: "s", History: historyEntries([]history.Run{{ID: "9", Stack: "s", From: "bbbbbbbbb", To: "bbbbbbbbb", Target: "ddddddddd",
		Started: at(10), Finished: at(10), Result: history.Failed, Commit: &history.Commit{ID: "ddddddddd", Author: "Dan", Subject: "feat: d"}}}, "h/s", now)}
	if err := s.tpls[english].ExecuteTemplate(&buf, "history-panel", v); err != nil {
		t.Fatal(err)
	}
	if out := buf.String(); !strings.Contains(out, ">Target</span><span><code>ddddddd</code>") {
		t.Errorf("target: %s", out)
	}

	// 7. The parts of a built text that are names stay as they are.
	if got := korean.T(uif("A container of %s, a service the files no longer have", "auto")); !strings.Contains(got, "auto") {
		t.Errorf("a service named auto: %q", got)
	}

	// 8. What the code builds for the list and the status shows in Korean.
	ko := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: langCookie, Value: "ko"}) }
	edit = func(r *protocol.Report) {
		if r.Source == nil {
			r.Source = &protocol.Source{}
		}
		r.Source.Fetched.Err = "disk full"
		for i := range r.Stacks {
			if r.Stacks[i].Name == "50-apps" {
				r.Stacks[i].Last = &history.Run{ID: "x", Result: history.Failed, Err: "boom"}
			}
		}
	}
	for _, path := range []string{"/", "/apps/up/50-apps/status"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", path, nil)
		ko(r)
		h.ServeHTTP(w, r)
		if out := w.Body.String(); strings.Contains(out, "The last fetch from Git failed") || path == "/" && strings.Contains(out, "the last sync failed") {
			t.Errorf("%s keeps English", path)
		}
	}
	edit = nil

	// 9. A count many wrote gets its unit once.
	if got := korean.F(", %s ahead", korean.T(many(2, "commit"))); got != ", 커밋 2개 앞섬" {
		t.Errorf("ahead: %q", got)
	}

	// 13 (second check). A sync that runs shows the commit it starts from
	// and the one it aims at apart.
	buf.Reset()
	v = nodeView{App: "s", History: historyEntries([]history.Run{{ID: "8", Stack: "s", From: "bbbbbbbbb", Target: "ddddddddd",
		Started: at(11), Result: history.Running, Commit: &history.Commit{ID: "ddddddddd", Author: "Dan", Subject: "feat: d"}}}, "h/s", now)}
	if err := s.tpls[english].ExecuteTemplate(&buf, "history-panel", v); err != nil {
		t.Fatal(err)
	}
	if out := buf.String(); !strings.Contains(out, "<code>bbbbbbb</code>") || !strings.Contains(out, ">Target</span><span><code>ddddddd</code>") {
		t.Errorf("a sync that runs: %s", out)
	}

	// 16, 18 (second check). The tab title translates a page's name only;
	// tabs and the filter of automatic sync show in Korean, keyed in English.
	inKorean := func(path string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", path, nil)
		ko(r)
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	for path, want := range map[string]string{
		"/settings":                         "<title>설정 · mizusaki</title>",
		"/?host=up":                         "<title>up · mizusaki</title>",
		"/":                                 `<option value="On">켜짐</option>`,
		"/apps/up/50-apps/node?key=svc/web": `data-tab="Events"`,
	} {
		if out := inKorean(path); !strings.Contains(out, want) {
			t.Errorf("%s has no %q", path, want)
		}
	}
	if out := inKorean("/apps/up/50-apps/node?key=svc/web"); !strings.Contains(out, ">요약<") || !strings.Contains(out, ">이벤트") {
		t.Errorf("tabs in Korean: %s", out)
	}

	// 15, 17, 21 (second check). A run of another stack does not open under
	// this one; an error that reads like a count stays as it is; a clone of
	// a run owns its commit.
	edit = func(r *protocol.Report) {
		r.Syncing = &history.Run{ID: "r2", Stack: "10-edge", User: "Eve", Started: now, Result: history.Running}
	}
	if op := get(h, "/apps/up/50-apps/node?key=op/r2").Body.String(); strings.Contains(op, "Eve") {
		t.Errorf("the run of another stack: %s", op)
	}
	edit = nil
	if got := korean.T(uif("The last fetch from Git failed: %s", "Git: 2 files")); !strings.HasSuffix(got, "Git: 2 files") {
		t.Errorf("an error: %q", got)
	}
	if got := korean.T(uif("%s changed in Git, not on the host yet", many(2, "file"))); !strings.Contains(got, "파일 2개") {
		t.Errorf("a count: %q", got)
	}
	a := history.Run{Commit: &history.Commit{Subject: "x"}}
	b := a.Clone()
	b.Commit.Subject = "y"
	if a.Commit.Subject != "x" {
		t.Error("a clone shares its commit")
	}

	// 11. The catalog test reads which argument goes where.
	for in, want := range map[string][]string{"%s on %s": {"1:s", "2:s"}, "%[1]s의 %[1]s": {"1:s", "1:s"}, "by %v": {"1:v"}, "100%": nil, "%[2]s보다 %[1]s개": {"2:s", "1:s"}, "%5[1]s": {"1:s"}, "%[1]5s %%": {"1:s"}} {
		if got := args(in); !slices.Equal(got, want) {
			t.Errorf("args(%q) = %v, want %v", in, got, want)
		}
	}
}
