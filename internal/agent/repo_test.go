package agent

import "testing"

// Only the name of a repository leaves the agent: its URL can hold a
// password.
func TestRepoName(t *testing.T) {
	for url, want := range map[string]string{
		"git@git.example.com:me/deploy.git":                "deploy",
		"git@git.example.com:deploy.git":                   "deploy",
		"https://me:secret@git.example.com/me/deploy.git/": "deploy",
		"https://me:secret@git.example.com/me/deploy":      "deploy",
		"ssh://git@git.example.com:2222/me/deploy.git":     "deploy",
		"git@[2001:db8::1]:deploy.git":                     "deploy", "ssh://git@[2001:db8::1]:22/me/deploy.git": "deploy",
		"file:///srv/repo.git":              "repo",
		"https://me:secret@git.example.com": "", "https://me:secret@git.example.com/": "", "https://me:se%zz@git.example.com/x": "", "ssh://git.example.com:2222": "", "../deploy": "deploy",
		"/srv/repo": "repo",
	} {
		if got := repoName(url); got != want {
			t.Errorf("%s: %q, want %q", url, got, want)
		}
	}
}
