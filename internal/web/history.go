package web

import (
	"fmt"
	"strings"
	"time"

	"github.com/dor1a/mizusaki/internal/history"
)

// historyEntry is one sync in History (R52).
type historyEntry struct {
	Run history.Run
	// Took is how long it ran, so far while it runs.
	Took time.Duration
	// Active is how long the commit it deployed stayed deployed: until the
	// next sync that deployed another, or until now. Deployed is false for a
	// sync that did not succeed or did not move the commit.
	Deployed bool
	Active   time.Duration
	// Restore is the command that makes the commit rolling the stack back to
	// the commit before this sync (R53), "" when there is none.
	Restore string
}

// deployed says whether a sync moved the checkout to another commit and
// succeeded, so that commit is what runs. One that found nothing to change in
// the stack succeeded as well. A failed sync leaves the commit before it
// where it stands.
func deployed(r history.Run) bool {
	ok := r.Result == history.Succeeded || r.Result == history.Unchanged
	return ok && r.From != "" && r.To != "" && r.From != r.To
}

// historyEntries describes runs, the newest first, of the stack whose
// directory in the repository is dir, as they stand at now.
func historyEntries(runs []history.Run, dir string, now time.Time) []historyEntry {
	out := make([]historyEntry, len(runs))
	// next is when a newer sync deployed another commit, zero while none did.
	var next time.Time
	for i, r := range runs {
		e := historyEntry{Run: r}
		end := r.Finished
		if end.IsZero() {
			end = now
		}
		e.Took = end.Sub(r.Started)
		if deployed(r) {
			until := now
			if !next.IsZero() {
				until = next
			}
			e.Deployed = true
			e.Active = max(0, until.Sub(r.Finished))
			e.Restore = restoreCommand(r.From, dir, r.Stack)
			next = end
		}
		out[i] = e
	}
	return out
}

// restoreCommand makes the commit that puts the stack's directory back as it
// was at commit from (R53). It takes back the directory alone: the commits
// of a sync can change other stacks too, which git revert would undo as well.
// The commit names the path, so work staged before stays out of it, and a
// path Git would read as a pattern or as magic is marked literal. The two
// are joined by &&, so a restore that fails commits nothing.
func restoreCommand(from, dir, stack string) string {
	short := from[:min(7, len(from))]
	path := dir
	if strings.ContainsAny(dir, ":*?[\\") {
		path = ":(literal)" + dir
	}
	return fmt.Sprintf("git restore --source=%s --staged --worktree -- %s &&\n  git commit -m %s -- %s",
		from, shellQuote(path), shellQuote("Roll "+stack+" back to "+short), shellQuote(path))
}

// shellQuote quotes s for a POSIX shell when it needs it.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// spell writes a length of time the way the panels do: "45s", "12m",
// "3h 4m", "2d 3h".
func spell(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%dd %dh", int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour))
}
