package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/protocol"
	"github.com/dor1a/mizusaki/internal/status"
)

// The host's lock outlives the agent that took it while a command a sync
// started still runs, as after a restart of the agent.
func TestLock(t *testing.T) {
	a := &Agent{history: &history.Store{Dir: t.TempDir()}}
	f, err := a.lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.lock(); !errors.Is(err, errLocked) {
		t.Fatalf("a second lock: %v", err)
	}
	// As run.CommandFiles passes it.
	cmd := exec.Command("sleep", "30")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := a.lock(); !errors.Is(err, errLocked) {
		t.Errorf("while the command runs: %v", err)
	}
	cmd.Process.Kill()
	cmd.Wait()
	g, err := a.lock()
	if err != nil {
		t.Fatalf("after the command: %v", err)
	}
	g.Close()
}

func TestCheckName(t *testing.T) {
	a := &Agent{}
	r := protocol.Report{Stacks: []status.Stack{{Name: "50-apps+qa"}}}
	if err := a.check(context.Background(), r, "50-apps+qa"); err == nil || !strings.Contains(err.Error(), history.NameRule) {
		t.Errorf("a name no history is kept for: %v", err)
	}
	if err := a.check(context.Background(), r, "60-other"); !errors.Is(err, errNoStack) {
		t.Errorf("a stack the host does not have: %v", err)
	}
}
