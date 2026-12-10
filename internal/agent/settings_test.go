package agent

import "testing"

func TestSettings(t *testing.T) {
	s, err := parseSettings([]byte(`{"manual": ["*/00-host", "sol/02-socket"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		prefix, stack string
		want          bool
	}{
		{"sol/", "00-host", true},
		{"atsui/", "00-host", true},
		{"sol/", "02-socket", true},
		{"atsui/", "02-socket", false},
		{"sol/", "50-apps", false},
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
		`{"manual": ["sol/["]}`,
		`{"manual": [""]}`,
		`{"manual": ["a/b/c"]}`,
		`{"manaul": []}`,
		`{"manual": []} {}`,
		`[`,
	} {
		if _, err := parseSettings([]byte(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}
