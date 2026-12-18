package web

import (
	"reflect"
	"testing"

	"github.com/dor1a/mizusaki/internal/protocol"
)

// The repository part of the settings page shows the file once for the
// hosts that read it at the same commit, with the applications of all of
// them on each row as host/stack (R43).
func TestBuildRepo(t *testing.T) {
	file := func(commit string, edge, apps []string, on bool) protocol.SettingsFile {
		return protocol.SettingsFile{Path: ".cd/mizusaki.json", Commit: commit,
			Manual:  []protocol.Pattern{{Pattern: "*/10-*", Stacks: edge}},
			Auto:    []protocol.Pattern{{Pattern: "*/50-*", Stacks: apps}},
			Windows: []protocol.Window{{From: "00:50", To: "01:30", Zone: "Asia/Seoul", On: on}}}
	}
	t.Run("one commit", func(t *testing.T) {
		v := buildRepo([]string{"a", "b"}, []protocol.Settings{
			{File: file("c1", []string{"10-edge"}, []string{"50-apps"}, true)},
			{File: file("c1", []string{"10-edge"}, nil, true)},
		}, []string{"", ""})
		want := repoView{Files: []repoFile{{Path: ".cd/mizusaki.json", Commit: "c1", Short: "c1", Hosts: "a, b", Rows: []repoRow{
			{Kind: "manual", Pattern: "*/10-*", Apps: []string{"a/10-edge", "b/10-edge"}},
			{Kind: "auto", Pattern: "*/50-*", Apps: []string{"a/50-apps"}},
			{Kind: "sync window", Pattern: "00:50-01:30 Asia/Seoul", Window: true, On: true},
		}}}}
		if !reflect.DeepEqual(v, want) {
			t.Errorf("got %+v\nwant %+v", v, want)
		}
		if v.Split() || v.Problems != nil {
			t.Errorf("split %v, problems %v", v.Split(), v.Problems)
		}
	})
	t.Run("two commits and a host that did not answer", func(t *testing.T) {
		v := buildRepo([]string{"a", "b", "c", "d"}, []protocol.Settings{
			{File: file("c1", []string{"10-edge"}, nil, false)},
			{},
			{File: file("c2", nil, []string{"50-apps"}, false)},
			{File: file("c1", nil, nil, false)},
		}, []string{"", "the agent cannot be reached", "", ""})
		if !v.Split() || len(v.Problems) != 1 || len(v.Files) != 2 {
			t.Fatalf("got %+v", v)
		}
		if f := v.Files[0]; f.Commit != "c1" || f.Hosts != "a, d" || !reflect.DeepEqual(f.Rows[0].Apps, []string{"a/10-edge"}) || f.Rows[1].Apps != nil {
			t.Errorf("first file %+v", f)
		}
		if f := v.Files[1]; f.Commit != "c2" || f.Hosts != "c" || !reflect.DeepEqual(f.Rows[1].Apps, []string{"c/50-apps"}) {
			t.Errorf("second file %+v", f)
		}
		if want := []repoProblem{{Hosts: "b", Err: "the agent cannot be reached"}}; !reflect.DeepEqual(v.Problems, want) {
			t.Errorf("problems %+v", v.Problems)
		}
	})
	// Hosts that follow no repository read their work trees, which may
	// differ: each keeps its own table.
	t.Run("work trees", func(t *testing.T) {
		a := protocol.SettingsFile{Path: ".cd/mizusaki.json", Manual: []protocol.Pattern{{Pattern: "*/10-*", Stacks: []string{"10-edge"}}}}
		b := protocol.SettingsFile{Path: ".cd/mizusaki.json", Auto: []protocol.Pattern{{Pattern: "*/50-*", Stacks: []string{"50-apps"}}},
			Windows: []protocol.Window{{From: "01:00", To: "02:00", Zone: "UTC"}}}
		for _, order := range [][]int{{0, 1}, {1, 0}} {
			files := []protocol.SettingsFile{a, b}
			v := buildRepo([]string{"h0", "h1"}, []protocol.Settings{{File: files[order[0]]}, {File: files[order[1]]}}, []string{"", ""})
			if !v.Split() || len(v.Files) != 2 || len(v.Files[0].Rows)+len(v.Files[1].Rows) != 3 {
				t.Errorf("order %v: got %+v", order, v)
			}
		}
	})
	// Each host works out whether a window is on by its own clock: a zone of
	// Local makes them differ.
	t.Run("a window on at some hosts", func(t *testing.T) {
		w := func(on bool) protocol.Settings {
			return protocol.Settings{File: protocol.SettingsFile{Path: ".cd/mizusaki.json", Commit: "c1",
				Windows: []protocol.Window{{From: "01:00", To: "02:00", Zone: "Local", On: on}}}}
		}
		v := buildRepo([]string{"a", "b", "c"}, []protocol.Settings{w(false), w(true), w(true)}, []string{"", "", ""})
		if row := v.Files[0].Rows[0]; !row.On || row.OnAt != "b, c" {
			t.Errorf("got %+v", row)
		}
		v = buildRepo([]string{"a", "b"}, []protocol.Settings{w(true), w(true)}, []string{"", ""})
		if row := v.Files[0].Rows[0]; !row.On || row.OnAt != "" {
			t.Errorf("all on: got %+v", row)
		}
	})
	// Why a host cannot read the file can differ at one commit (which bad
	// pattern it meets first, its own checkout, a fetch not done yet), so
	// those hosts are listed apart and do not split the file.
	t.Run("files that cannot be read", func(t *testing.T) {
		bad := func(commit, err string) protocol.Settings {
			return protocol.Settings{File: protocol.SettingsFile{Path: ".cd/mizusaki.json", Commit: commit, Err: err}}
		}
		v := buildRepo([]string{"a", "b", "c", "d", "e"}, []protocol.Settings{
			{File: file("c1", nil, nil, false)},
			bad("c1", "manual: bad pattern"),
			bad("c1", "auto: bad pattern"),
			bad("", "not fetched from Git yet"),
			bad("c1", "manual: bad pattern"),
		}, []string{"", "", "", "", ""})
		if !v.Split() || len(v.Files) != 1 || v.Files[0].Hosts != "a" {
			t.Fatalf("got %+v", v)
		}
		want := []repoProblem{{Hosts: "b, e", Commit: "c1", Short: "c1", Err: "manual: bad pattern"}, {Hosts: "c", Commit: "c1", Short: "c1", Err: "auto: bad pattern"}, {Hosts: "d", Err: "not fetched from Git yet"}}
		if !reflect.DeepEqual(v.Problems, want) {
			t.Errorf("problems %+v", v.Problems)
		}
	})
}

// Commits are shortened to 7 characters, or to as many as tell apart two
// that begin alike, so two tables never show the same short commit.
func TestShortener(t *testing.T) {
	set := func(commit string) protocol.Settings {
		return protocol.Settings{File: protocol.SettingsFile{Commit: commit}}
	}
	short := shortener([]protocol.Settings{set("1234567aaaa"), set("89abcdef000"), set("")})
	if got := short("1234567aaaa"); got != "1234567" {
		t.Errorf("got %q", got)
	}
	short = shortener([]protocol.Settings{set("1234567aaaa"), set("1234567abbb"), set("1234567aaaa"), {}})
	if a, b := short("1234567aaaa"), short("1234567abbb"); a != "1234567aa" || b != "1234567ab" {
		t.Errorf("got %q and %q", a, b)
	}
	v := buildRepo([]string{"a", "b"}, []protocol.Settings{set("1234567aaaa"), set("1234567abbb")}, []string{"", ""})
	if v.Files[0].Short != "1234567aa" || v.Files[1].Short != "1234567ab" {
		t.Errorf("files %+v", v.Files)
	}
}
