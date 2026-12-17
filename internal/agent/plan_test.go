package agent

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

func TestServiceBlocks(t *testing.T) {
	text := `name: demo
x-common: &common
  restart: unless-stopped

services:
  web:
    image: nginx:${TAG}
    <<: *common
    # the port people use
    ports:
      - "8080:80"

  "db": &db
    image: postgres:17
    environment:
      POSTGRES_PASSWORD: ${PASSWORD}
  cache: # in memory
    image: valkey/valkey

volumes:
  data:
`
	blocks, ok := serviceBlocks(text)
	if !ok {
		t.Fatal("blocks not cut out")
	}
	if got := slices.Sorted(func(yield func(string) bool) {
		for n := range blocks {
			if !yield(n) {
				return
			}
		}
	}); !slices.Equal(got, []string{"cache", "db", "web"}) {
		t.Fatalf("services %v", got)
	}
	web := blocks["web"]
	if web.start != 6 || web.end != 11 {
		t.Errorf("web is lines %d to %d", web.start, web.end)
	}
	want := "  web:\n    image: nginx:${TAG}\n    <<: *common\n    # the port people use\n    ports:\n      - \"8080:80\"\n"
	if web.text != want {
		t.Errorf("web block:\n%s", web.text)
	}
	if b := blocks["db"]; b.start != 13 || b.end != 16 {
		t.Errorf("db is lines %d to %d", b.start, b.end)
	}
	if b := blocks["cache"]; b.text != "  cache: # in memory\n    image: valkey/valkey\n" {
		t.Errorf("cache block:\n%s", b.text)
	}
	for _, bad := range []string{
		"services: {web: {image: nginx}}\n",
		"services:\n    web:\n      image: nginx\n  db:\n    image: postgres\n",
		"services:\n  web:\n\timage: nginx\n",
		"version: '3'\n",
	} {
		if _, ok := serviceBlocks(bad); ok {
			t.Errorf("cut out of %q", bad)
		}
	}
	if blocks, ok := serviceBlocks("services:\n"); !ok || len(blocks) != 0 {
		t.Errorf("no services: %v %v", blocks, ok)
	}

	// A line of a block scalar is no comment, though it starts with #, and
	// a blank line in it does not end it.
	scalar := "services:\n  web:\n    command: |\n      run\n\n      # a line of the script\n  db:\n    entrypoint:\n      - >-\n        a\n        # b\n    image: x\n"
	if blocks, ok := serviceBlocks(scalar); !ok || blocks["web"].end != 6 || blocks["db"].end != 12 || !strings.HasSuffix(blocks["web"].text, "# a line of the script\n") {
		t.Errorf("block scalars: %+v %v", blocks, ok)
	}
	for _, line := range []string{"command: |", "command: >-", "- |", "- key: |2", "x: | # note"} {
		if !scalarStart.MatchString(line) {
			t.Errorf("%q starts no block scalar", line)
		}
	}
	for _, line := range []string{"command: echo a > b", "command: a |", "# x: |", "image: x"} {
		if scalarStart.MatchString(line) {
			t.Errorf("%q starts a block scalar", line)
		}
	}

	// sets looks at the service's own keys only.
	profiled := block{text: "  web:\n    image: x\n    profiles:\n      - jobs\n"}
	nested := block{text: "  web:\n    image: x\n    labels:\n      profiles: no\n"}
	if !profiled.sets("profiles") || nested.sets("profiles") || (block{}).sets("profiles") {
		t.Error("sets profiles")
	}
}

func TestTouching(t *testing.T) {
	diff := `diff --git a/s/docker-compose.yml b/s/docker-compose.yml
index 1111111..2222222 100644
--- a/s/docker-compose.yml
+++ b/s/docker-compose.yml
@@ -2,3 +2,3 @@ services:
   web:
-    image: nginx:1.27
+    image: nginx:1.29
     ports:
@@ -10,2 +10,3 @@ services:
   db:
     image: postgres:17
+    restart: always
`
	web := touching(diff, [2]int{2, 6}, [2]int{2, 6})
	if web == "" || !strings.Contains(web, "nginx:1.29") || strings.Contains(web, "restart: always") || !strings.Contains(web, "+++ b/s/docker-compose.yml") {
		t.Errorf("web hunks:\n%s", web)
	}
	db := touching(diff, [2]int{10, 11}, [2]int{10, 12})
	if strings.Contains(db, "nginx") || !strings.Contains(db, "restart: always") {
		t.Errorf("db hunks:\n%s", db)
	}
	if got := touching(diff, [2]int{20, 25}, [2]int{20, 25}); got != "" {
		t.Errorf("a block no hunk touches:\n%s", got)
	}
	// A service new in Git has no old lines.
	if got := touching(diff, [2]int{}, [2]int{10, 12}); !strings.Contains(got, "restart: always") {
		t.Errorf("new block:\n%s", got)
	}
	// A hunk that only adds lines right after a block's last line touches it.
	added := "--- a/f\n+++ b/f\n@@ -6,0 +7,2 @@\n+    a\n+    b\n"
	if got := touching(added, [2]int{2, 6}, [2]int{2, 8}); got == "" {
		t.Error("lines added at the end of a block")
	}
	// The lines a hunk shows around a change in the next block do not touch
	// a block.
	next := "--- a/f\n+++ b/f\n@@ -3,4 +3,4 @@\n   web:\n     image: a\n   db:\n-    image: b\n+    image: c\n"
	if got := touching(next, [2]int{3, 4}, [2]int{3, 4}); got != "" {
		t.Errorf("web, next to db:\n%s", got)
	}
	if got := touching(next, [2]int{5, 6}, [2]int{5, 6}); !strings.Contains(got, "image: c") {
		t.Errorf("db:\n%s", got)
	}
}

func TestBlockDiff(t *testing.T) {
	old := block{start: 2, end: 3, text: "  web:\n    image: a\n"}
	now := block{start: 2, end: 4, text: "  web:\n    image: a2\n    restart: always\n"}
	head := "diff --git a/h/s/docker-compose.yml b/h/s/docker-compose.yml\n--- a/h/s/docker-compose.yml\n+++ b/h/s/docker-compose.yml\n"
	if d, done := blockDiff("h/s/docker-compose.yml", old, now); !done || d != head+"@@ -2,2 +2,3 @@\n   web:\n-    image: a\n+    image: a2\n+    restart: always\n" {
		t.Errorf("changed:\n%s", d)
	}
	if d, done := blockDiff("f", old, old); !done || d != "" {
		t.Errorf("the same: %q", d)
	}
	if d, _ := blockDiff("f", block{}, now); !strings.Contains(d, "@@ -0,0 +2,3 @@\n+  web:\n") {
		t.Errorf("new:\n%s", d)
	}
	if d, _ := blockDiff("f", old, block{}); !strings.Contains(d, "@@ -2,2 +0,0 @@\n-  web:\n") {
		t.Errorf("gone:\n%s", d)
	}
	// Changes far apart in one block make two hunks.
	long := func(tag string) block {
		var b strings.Builder
		b.WriteString("  web:\n    image: " + tag + "\n")
		for i := range 10 {
			b.WriteString("    # " + strconv.Itoa(i) + "\n")
		}
		b.WriteString("    user: " + tag + "\n")
		return block{start: 5, end: 17, text: b.String()}
	}
	if d, _ := blockDiff("f", long("1"), long("2")); strings.Count(d, "@@ -") != 2 || !strings.Contains(d, "@@ -5,5 +5,5 @@") {
		t.Errorf("two hunks:\n%s", d)
	}
}

func TestDoneOf(t *testing.T) {
	services := []compose.Service{{Name: "web"}, {Name: "db"}, {Name: "new"}}
	before := map[string][]string{"web": {"a"}, "db": {"b"}, "old": {"c"}, "kept-orphan": {"d"}}
	after := map[string][]string{"web": {"e"}, "db": {"b"}, "new": {"f"}, "kept-orphan": {"d"}}
	all := func(string) bool { return true }
	got := doneOf(services, before, after, all, nil)
	want := []history.Done{{Service: "db", Action: history.Left}, {Service: "new", Action: history.Recreated}, {Service: "web", Action: history.Recreated}, {Service: "old", Action: history.Removed}}
	if !slices.Equal(got, want) {
		t.Errorf("all: %v", got)
	}
	got = doneOf(services, before, after, func(n string) bool { return n == "web" }, []string{"new"})
	if got[0] != (history.Done{Service: "db", Action: history.NotChosen}) || got[1] != (history.Done{Service: "new", Action: history.Protected}) || got[2] != (history.Done{Service: "web", Action: history.Recreated}) {
		t.Errorf("web only: %v", got)
	}
}

func TestBlockProtected(t *testing.T) {
	for text, want := range map[string]bool{
		"  web:\n    labels:\n      mizusaki.protected: \"true\"\n":                                        true,
		"  web:\n    image: a\n    labels:\n      a: b\n      mizusaki.protected: true  # x\n":             true,
		"  web:\n    labels:\n      'mizusaki.protected': 'true'\n":                                        true,
		"  web:\n    labels:\n      - mizusaki.protected=true\n":                                           true,
		"  web:\n    labels:\n    - \"mizusaki.protected=true\"\n    image: a\n":                           true,
		"  web:\n    labels: {a: b, mizusaki.protected: \"true\"}\n":                                       true,
		"  web:\n    labels: [\"mizusaki.protected=true\"]\n":                                              true,
		"  web:\n    labels: &l\n      mizusaki.protected: \"true\"\n":                                     true,
		"  web:\n    labels:\n      mizusaki.protected: \"false\"\n":                                       false,
		"  web:\n    labels:\n      # mizusaki.protected: true\n      a: b\n":                              false,
		"  web:\n    labels:\n      hikifune.protected: true\n":                                            false,
		"  web:\n    labels:\n      my.mizusaki.protected: true\n":                                         false,
		"  web:\n    labels:\n      mizusaki.protected: truely\n":                                          false,
		"  web:\n    environment:\n      mizusaki.protected: \"true\"\n":                                   false,
		"  web:\n    labels:\n      a: b\n    environment:\n      mizusaki.protected: \"true\"\n":          false,
		"  web:\n    build:\n      labels:\n        mizusaki.protected: \"true\"\n    image: a\n":          false,
		"  web:\n    labels:\n      foo: bar # mizusaki.protected: true\n":                                 false,
		"  web:\n    labels:\n      foo: \"a # b\"\n    # a comment\n      mizusaki.protected: \"true\"\n": true,
		"  web:\n    labels:\n    # a comment\n    - mizusaki.protected=true\n":                            true,
		"  web:\n    command: echo mizusaki.protected: true\n":                                             false,
	} {
		if got := (block{text: text}).protected(); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func TestEnvFiles(t *testing.T) {
	a := &Agent{dir: "/docker/compose"}
	text := `x-env: &env
  - ./shared.cfg
services:
  a:
    env_file: ./one.cfg  # the first
  b:
    env_file:
      - "two.cfg"
      - path: ../up/three.cfg
        required: false
      - {path: ./four.cfg, required: false}
    image: x
  c:
    env_file: [five.cfg, './six.cfg', "with, comma.cfg"]
  d:
    env_file: *env
  e:
    env_file:
    - ./${NAME}.cfg2
    - ./in-${A:-b}/seven.cfg
  f: {image: y, env_file: ./eight.cfg}
  h:
    env_file: "./runtime,prod.cfg"
  i:
    env_file:
    # a comment as far in as the list
    - ./ten.cfg # the tenth
  g:
    env_file: /docker/compose/up/nine.cfg
  j:
    env_file: [ { path: ./eleven.cfg, required: true }, ./twelve.cfg ]
  k:
    env_file: ./thirteen.cfg	# after a tab
  l:
    env_file:	"./fourteen.cfg"
  m:
    env_file:
      -	'./fifteen.cfg'	# after a tab
      - required: false
        path: ./sixteen.cfg
  n: {"image": "a # b", env_file: [./seventeen.cfg, {path: "./eighteen.cfg"}], command: x}
  o:
    env_file: &o
      - ./nineteen.cfg
  p:
    volumes: [./env_file:/y]
    env_file: *o
    # env_file: ./not.cfg
    volumes:
      - ./mounted.cfg:/x
`
	is, sure := a.envFiles(text, "h1/", "50-apps")
	if !sure {
		t.Fatal("not sure")
	}
	for _, n := range []string{"eleven", "twelve", "thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen"} {
		if !is("h1/50-apps/" + n + ".cfg") {
			t.Errorf("%s.cfg is none", n)
		}
	}
	if is, sure := a.envFiles(strings.ReplaceAll(text, "\n", "\r\n"), "h1/", "50-apps"); !sure || !is("h1/50-apps/one.cfg") || !is("h1/50-apps/ten.cfg") || !is("h1/50-apps/nineteen.cfg") {
		t.Error("with CRLF")
	}
	for f, want := range map[string]bool{
		"h1/50-apps/one.cfg": true, "h1/50-apps/two.cfg": true, "h1/up/three.cfg": true, "h1/50-apps/four.cfg": true, "h1/50-apps/five.cfg": true,
		"h1/50-apps/six.cfg": true, "h1/50-apps/shared.cfg": true, "h1/50-apps/any.cfg2": true, "h1/50-apps/in-x/seven.cfg": true,
		"h1/50-apps/eight.cfg": true, "h1/50-apps/with, comma.cfg": true, "h1/50-apps/runtime,prod.cfg": true, "h1/50-apps/ten.cfg": true, "h1/up/nine.cfg": true, "h1/50-apps/not.cfg": false, "h1/50-apps/mounted.cfg": false,
		"h1/50-apps/docker-compose.yml": false, "h1/60-new/one.cfg": false,
	} {
		if got := is(f); got != want {
			t.Errorf("%s: %v", f, got)
		}
	}
}

// What is written in a way that is not read leaves every file out (R27).
func TestEnvFilesUnsure(t *testing.T) {
	a := &Agent{dir: "/docker/compose"}
	for _, entry := range []string{
		"env_file: [\n      ./x.cfg\n    ]", "env_file:\n      [./x.cfg]", "env_file:\n      ./x.cfg", "env_file: ./x\n      .cfg",
		"env_file: \"./\\x78.cfg\"", "env_file: './it''s.cfg'", "env_file: !override [./x.cfg]", "env_file: |-\n      ./x.cfg", "env_file: *none",
		"env_file: [*one]", "env_file:\n      - *one", "env_file:\n      - &one ./x.cfg", "env_file:\n      -\n        path: ./x.cfg", "env_file:\n      - path:\n          ./x.cfg",
		"env_file: [{\"path\":\"./x.cfg\"}]", "? env_file\n    : ./x.cfg", "env_file: ./${A:-${B}}", "env_file: ~/x.cfg", "env_file: {path: ./x.cfg}",
		"image: y, env_file: ./x.cfg, a: b", "a: {env_file: ./x.cfg}, b: {env_file: ./y.cfg}", "env_file: ./x.cfg,", "env_file: &e\t!!seq [./x.cfg]",
	} {
		is, sure := a.envFiles("services:\n  web:\n    "+entry+"\n", "h1/", "50-apps")
		if sure && !is("h1/50-apps/x.cfg") {
			t.Errorf("%q", entry)
		}
	}
	if is, sure := a.envFiles("services:\n  web:\n    image: a # no env_file: here\n    volumes: [./env_file:/x]\n    env_file:\n", "h1/", "50-apps"); !sure || is("h1/50-apps/x.cfg") {
		t.Error("none is read as one")
	}
}

// A sync is refused for a protected service asked for by name, and for a
// stack that has no other (R58).
func TestProtectedRefused(t *testing.T) {
	r := protocol.Report{Stacks: []status.Stack{
		{Name: "00-host", Services: []status.Service{{Name: "agent", Protected: true}, {Name: "exporter"}}},
		{Name: "02-socket", Services: []status.Service{{Name: "proxy", Protected: true}}},
	}}
	if err := chosenIn(r, "00-host", []string{"exporter"}); err != nil {
		t.Errorf("exporter: %v", err)
	}
	if err := chosenIn(r, "00-host", []string{"agent", "exporter"}); err == nil || err.Error() != "agent is protected (mizusaki.protected): bring it up on the host" {
		t.Errorf("agent: %v", err)
	}
	if err := (&Agent{}).check(t.Context(), r, "02-socket"); err == nil || !strings.Contains(err.Error(), "every service of 02-socket is protected") {
		t.Errorf("02-socket: %v", err)
	}
}
