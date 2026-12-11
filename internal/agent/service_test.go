package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dor1a/mizusaki/internal/protocol"
)

// TestService reads a service as Git has it and as Docker runs it (R35).
func TestService(t *testing.T) {
	f := newFollower(t)
	f.commit(f.upstream, map[string]string{"h1/deploy/secretvalue/x": "a\n", "h1/deploy/secretvalue/y": "a\n"})
	f.git(f.clone, "pull", "-q")
	f.binds["50-apps"] = []string{"deploy/secretvalue", "shared"}
	f.written["50-apps"] = []string{"deploy/${TOKEN}", "shared"}
	sv, err := f.api.agent.Service(context.Background(), "50-apps", "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(sv.Mounts) != 2 || sv.Mounts[0].Source != "../deploy/${TOKEN}" || sv.Mounts[0].Tracked != 2 || sv.Mounts[0].Changed != 0 ||
		sv.Mounts[1].Source != "../shared" || sv.Mounts[1].Tracked != 1 || sv.Mounts[1].Type != "bind" {
		t.Errorf("mounts %+v", sv.Mounts)
	}
	if len(sv.EnvFiles) != 1 || sv.EnvFiles[0].Path != "./.env" || !sv.EnvFiles[0].Host || !sv.EnvFiles[0].Optional || !sv.EnvFiles[0].Missing {
		t.Errorf("env files %+v", sv.EnvFiles)
	}
	if len(sv.Containers) != 1 || sv.Containers[0].ID != "50-apps" || sv.Containers[0].Digest != "sha256:dig" ||
		len(sv.Containers[0].Events) != 1 || *sv.Containers[0].Events[0].ExitCode != 1 {
		t.Errorf("containers %+v", sv.Containers)
	}
	data, _ := json.Marshal(sv)
	if strings.Contains(string(data), "secretvalue") || strings.Contains(string(data), f.clone) {
		t.Errorf("a value or a host path got out: %s", data)
	}

	if _, err := f.api.agent.Service(context.Background(), "50-apps", "nope"); !errors.Is(err, errNoService) {
		t.Errorf("no such service: %v", err)
	}
	if _, err := f.api.agent.Service(context.Background(), "../h1", "web"); !errors.Is(err, errNoStack) {
		t.Errorf("no such stack: %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks/50-apps/services/web", nil)
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("t", 32))
	req.Header.Set(protocol.VersionHeader, protocol.Version)
	f.api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"name":"web"`) {
		t.Errorf("the API: %d %s", rec.Code, rec.Body)
	}
}
