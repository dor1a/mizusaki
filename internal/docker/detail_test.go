package docker

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDetail(t *testing.T) {
	var asked [][]string
	answers := map[string]string{
		"inspect": `[{"Id":"abc","Image":"sha256:img","RestartCount":3,
			"Config":{"Env":["TOKEN=hunter2"]},
			"State":{"Status":"running","ExitCode":0,"OOMKilled":true,"StartedAt":"2026-12-11T01:00:00Z","FinishedAt":"2026-12-11T00:59:00Z",
				"Health":{"Status":"unhealthy","FailingStreak":1,"Log":[{"Start":"2026-12-11T01:01:00Z","End":"2026-12-11T01:01:01Z","ExitCode":1,"Output":"hunter2"}]}}}]`,
		"image": `["registry.example.com/hunter2/app@sha256:dig"]` + "\n",
		"events": `{"status":"die","id":"abc","from":"app:hunter2","Type":"container","Action":"die","Actor":{"ID":"abc","Attributes":{"exitCode":"137","name":"hunter2"}},"time":1765414800,"timeNano":1765414800000000000}` + "\n" +
			`{"Type":"container","Action":"health_status: unhealthy","Actor":{"ID":"abc","Attributes":{"name":"hunter2"}},"timeNano":1765414860000000000}` + "\n",
	}
	c := Client{Run: func(_ context.Context, _ string, _ []string, _ string, args ...string) ([]byte, string, error) {
		asked = append(asked, args)
		return []byte(answers[args[0]]), "", nil
	}}
	d, err := c.Detail(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	at := func(min, sec int) time.Time { return time.Date(2026, 12, 11, 1, min, sec, 0, time.UTC) }
	want := Detail{ID: "abc", State: "running", OOMKilled: true, Restarts: 3, StartedAt: at(0, 0), FinishedAt: at(-1, 0),
		Health: "unhealthy", Checks: []Check{{Start: at(1, 0), End: at(1, 1), ExitCode: 1}}, Image: "sha256:img"}
	if !reflect.DeepEqual(d, want) {
		t.Errorf("got %+v", d)
	}
	digest, err := c.Digest(context.Background(), "sha256:img")
	if err != nil || digest != "sha256:dig" {
		t.Errorf("digest %q, %v", digest, err)
	}
	events, err := c.Events(context.Background(), "abc", at(0, 0), at(5, 0))
	if err != nil || len(events) != 2 || events[0].Action != "die" || *events[0].ExitCode != 137 ||
		events[1].Action != "health_status: unhealthy" || events[1].ExitCode != nil || !events[1].Time.Equal(time.Unix(1765414860, 0)) {
		t.Errorf("events %+v, %v", events, err)
	}
	if text := fmt.Sprintf("%+v %+v %s", d, events, digest); strings.Contains(text, "hunter2") {
		t.Errorf("a value got through: %s", text)
	}
	// The second the events end in is in them.
	if i := slices.IndexFunc(asked, func(a []string) bool { return a[0] == "events" }); i < 0 || !slices.Contains(asked[i], "container=abc") ||
		!slices.Contains(asked[i], fmt.Sprint(at(5, 1).Unix())) {
		t.Errorf("asked %q", asked)
	}
}
