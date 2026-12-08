package web

import "strings"

// diffFile is one file of a diff.
type diffFile struct {
	Name string
	// What is what happened to the file beyond its lines, such as new,
	// deleted, binary, or another mode.
	What  string
	Lines []diffLine
}

// diffLine is one line. Kind is add, del, hunk or "".
type diffLine struct{ Kind, Text string }

// parseDiff splits what `git diff` printed into files. Every line of a file's
// text starts with a blank, + or -, so a header is never mistaken for one.
func parseDiff(text string) []diffFile {
	var files []diffFile
	var f *diffFile
	inText := false
	for line := range strings.Lines(text) {
		line = strings.TrimRight(line, "\r\n")
		if rest, ok := strings.CutPrefix(line, "diff --git "); ok {
			files = append(files, diffFile{Name: headerName(rest)})
			f, inText = &files[len(files)-1], false
			continue
		}
		switch {
		case f == nil:
		case strings.HasPrefix(line, "@@"):
			inText = true
			f.Lines = append(f.Lines, diffLine{"hunk", line})
		case inText && strings.HasPrefix(line, "+"):
			f.Lines = append(f.Lines, diffLine{"add", line})
		case inText && strings.HasPrefix(line, "-"):
			f.Lines = append(f.Lines, diffLine{"del", line})
		case inText:
			f.Lines = append(f.Lines, diffLine{"", line})
		case strings.HasPrefix(line, "new file"):
			f.What = "new"
		case strings.HasPrefix(line, "deleted file"):
			f.What = "deleted"
		case strings.HasPrefix(line, "Binary files"):
			f.What = strings.TrimSpace(f.What + " binary")
		case strings.HasPrefix(line, "old mode "):
			f.What = "mode " + strings.TrimPrefix(line, "old mode ")
		case strings.HasPrefix(line, "new mode "):
			f.What += " to " + strings.TrimPrefix(line, "new mode ")
		case strings.HasPrefix(line, "rename from "):
			f.What = "renamed from " + strings.TrimPrefix(line, "rename from ")
		}
	}
	return files
}

// headerName takes the new name from `a/<old> b/<new>`.
func headerName(s string) string {
	if i := strings.LastIndex(s, " b/"); i >= 0 {
		return s[i+3:]
	}
	if i := strings.LastIndex(s, ` "b/`); i >= 0 {
		return strings.TrimSuffix(s[i+4:], `"`)
	}
	return s
}
