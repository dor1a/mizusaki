package agent

import (
	"testing"
	"time"
)

func TestSettings(t *testing.T) {
	s, err := parseSettings([]byte(`{"manual": ["*/00-host", "web1/02-socket"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		prefix, stack string
		want          bool
	}{
		{"web1/", "00-host", true},
		{"web2/", "00-host", true},
		{"web1/", "02-socket", true},
		{"web2/", "02-socket", false},
		{"web1/", "50-apps", false},
		// A checkout at the top of the repository has no host directory.
		{"", "00-host", false},
	} {
		if got := s.IsManual(c.prefix, c.stack); got != c.want {
			t.Errorf("%s%s: %v, want %v", c.prefix, c.stack, got, c.want)
		}
	}
	if s, err := parseSettings([]byte(`{"manual": ["00-host"]}`)); err != nil || !s.IsManual("", "00-host") {
		t.Errorf("a pattern without a host directory: %v", err)
	}
	for _, bad := range []string{
		`{"manual": ["web1/["]}`,
		`{"manual": [""]}`,
		`{"manual": ["a/b/c"]}`,
		`{"manaul": []}`,
		`{"manual": []} {}`,
		`{"auto": ["h1/50-apps"]}}`,
		`[`,
	} {
		if _, err := parseSettings([]byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

func TestAutoAndPrune(t *testing.T) {
	s, err := parseSettings([]byte(`{"manual": ["*/00-host"], "auto": ["*/*"], "prune": ["web1/50-*"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		prefix, stack string
		auto, prune   bool
	}{
		{"web1/", "50-apps", true, true},
		{"web2/", "50-apps", true, false},
		// A manual-only stack is never synced on its own.
		{"web1/", "00-host", false, false},
	} {
		if got := s.IsAuto(c.prefix, c.stack); got != c.auto {
			t.Errorf("auto %s%s: %v, want %v", c.prefix, c.stack, got, c.auto)
		}
		if got := s.IsPrune(c.prefix, c.stack); got != c.prune {
			t.Errorf("prune %s%s: %v, want %v", c.prefix, c.stack, got, c.prune)
		}
	}
	for _, bad := range []string{
		`{"auto": ["a/b/c"]}`,
		`{"prune": [""]}`,
	} {
		if _, err := parseSettings([]byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

func TestWindows(t *testing.T) {
	s, err := parseSettings([]byte(`{"windows": [
		{"from": "00:50", "to": "01:30", "zone": "Asia/Seoul"},
		{"from": "23:00", "to": "00:10", "zone": "UTC"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	at := func(v string) time.Time {
		t.Helper()
		x, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	for _, c := range []struct {
		now  string
		want string
	}{
		// 00:50 in Seoul is 15:50 UTC the day before.
		{"2026-12-09T15:50:00Z", "00:50-01:30 Asia/Seoul"},
		{"2026-12-09T16:29:59Z", "00:50-01:30 Asia/Seoul"},
		{"2026-12-09T16:30:00Z", ""},
		{"2026-12-09T15:49:59Z", ""},
		// Over midnight.
		{"2026-12-09T23:30:00Z", "23:00-00:10 UTC"},
		{"2026-12-10T00:05:00Z", "23:00-00:10 UTC"},
		{"2026-12-10T00:10:00Z", ""},
	} {
		w, on := s.Window(at(c.now))
		got := ""
		if on {
			got = w.String()
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.now, got, c.want)
		}
	}
	for _, bad := range []string{
		`{"windows": [{"from": "0:50", "to": "01:30", "zone": "UTC"}]}`,
		`{"windows": [{"from": "24:00", "to": "01:30", "zone": "UTC"}]}`,
		`{"windows": [{"from": "01:00", "to": "01:00", "zone": "UTC"}]}`,
		`{"windows": [{"from": "01:00", "to": "02:00"}]}`,
		`{"windows": [{"from": "01:00", "to": "02:00", "zone": "Mars/Base"}]}`,
		`{"windows": [{"from": "01:00", "to": "02:00", "zone": "UTC", "days": 1}]}`,
	} {
		if _, err := parseSettings([]byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}
