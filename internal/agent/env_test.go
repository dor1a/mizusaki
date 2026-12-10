package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/compose"
)

func TestEnvKeys(t *testing.T) {
	got := envKeys([]byte("# a comment\n\nA=1\nexport B = two\n  C=\nD\n9X=no\nE=has=equals\n"))
	for _, k := range []string{"A", "B", "C", "D", "E"} {
		if !got[k] {
			t.Errorf("%s is missing", k)
		}
	}
	if len(got) != 5 {
		t.Errorf("%v", got)
	}
	// A line inside a quoted value is no key; KEY: value is one; a long line
	// does not end the reading.
	got = envKeys([]byte("TOKEN='line one\nOTHER=only-in-value\nline three'\nNEXT=1\nCOLON: placeholder\nLONG=" + strings.Repeat("x", 2<<20) + "\nLAST=\n"))
	for _, k := range []string{"TOKEN", "NEXT", "COLON", "LONG", "LAST"} {
		if !got[k] {
			t.Errorf("%s is missing", k)
		}
	}
	if got["OTHER"] {
		t.Error("a line inside a quoted value was read as a key")
	}
	if got := envKeys([]byte("\ufeffREQUIRED=\n")); !got["REQUIRED"] {
		t.Errorf("a byte order mark: %v", got)
	}
	if got := envKeys([]byte("A=\"x \\\" still\nB=in\"\nC=1\n")); got["B"] || !got["C"] {
		t.Errorf("an escaped quote: %v", got)
	}
}

func TestCheckEnv(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{dir: dir, compose: compose.Client{Dir: dir}}
	if err := a.checkEnv(context.Background(), "", "", ""); err != nil {
		t.Errorf("without an env file setting: %v", err)
	}
	// Without the setting a stack takes the .env in its directory.
	if err := os.MkdirAll(filepath.Join(dir, "50-apps"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "50-apps", ".env.example"), []byte("TOKEN=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.checkEnv(context.Background(), "", "", "50-apps"); err == nil || !strings.Contains(err.Error(), "50-apps/.env lacks a key that 50-apps/.env.example lists: TOKEN") {
		t.Errorf("a stack's own .env: %v", err)
	}
	a.compose.EnvFile = filepath.Join(dir, ".env")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "DB_PASSWORD=hunter2\nEMPTY=\n")
	if err := a.checkEnv(context.Background(), "", "", ""); err != nil {
		t.Errorf("without an example: %v", err)
	}
	write(".env.example", "DB_PASSWORD=\nEMPTY=\n")
	if err := a.checkEnv(context.Background(), "", "", ""); err != nil {
		t.Errorf("with every key: %v", err)
	}
	write(".env.example", "DB_PASSWORD=\nEMPTY=\nTOKEN=\nAPI_KEY=example-value\n")
	err := a.checkEnv(context.Background(), "", "", "")
	if err == nil {
		t.Fatal("missing keys were taken")
	}
	msg := err.Error()
	for _, want := range []string{".env lacks 2 keys that .env.example lists: API_KEY, TOKEN"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q has no %q", msg, want)
		}
	}
	for _, value := range []string{"hunter2", "example-value"} {
		if strings.Contains(msg, value) {
			t.Errorf("%q shows a value", msg)
		}
	}
}
