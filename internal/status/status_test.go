package status

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/docker"
)

var now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// container is one of web that is as it should be, changed by edit.
func container(edit func(*docker.Container)) docker.Container {
	ct := docker.Container{Name: "s-web-1", Service: "web", Hash: "h", WorkingDir: "/d/s", ComposeVersion: "5.6.1",
		State: "running", RestartPolicy: "unless-stopped", StartedAt: now.Add(-time.Hour)}
	if edit != nil {
		edit(&ct)
	}
	return ct
}

func input(want compose.Service, have ...docker.Container) Input {
	return Input{Stack: "s", Project: compose.Project{Name: "s", Services: []compose.Service{want}}, Dir: "/d/s", Version: "5.6.1",
		Containers: have, Changed: func(compose.Service, docker.Container) ([]string, error) { return nil, nil }, Now: now}
}

func TestCompareService(t *testing.T) {
	web := compose.Service{Name: "web", Hash: "h", Restart: "unless-stopped", Scale: 1}
	with := func(edit func(*compose.Service)) compose.Service { s := web; edit(&s); return s }
	one := func(edit func(*docker.Container)) []docker.Container { return []docker.Container{container(edit)} }
	for _, c := range []struct {
		name   string
		want   compose.Service
		have   []docker.Container
		sync   Sync
		health Health
		why    string
	}{
		{"as it should be", web, one(nil), Synced, Healthy, ""},
		{"another hash", web, one(func(c *docker.Container) { c.Hash = "x" }), OutOfSync, Healthy, "configuration differs"},
		{"another hash from another path", web, one(func(c *docker.Container) { c.Hash, c.WorkingDir = "x", "/real/s" }),
			OutOfSync, Healthy, "brought up from /real/s, not /d/s"},
		{"another hash from another Compose", web, one(func(c *docker.Container) { c.Hash, c.ComposeVersion = "x", "5.5.0" }),
			OutOfSync, Healthy, "configuration differs; made by Compose 5.5.0, now 5.6.1"},
		{"another path with the same hash", web, one(func(c *docker.Container) { c.WorkingDir = "/real/s" }), Synced, Healthy, ""},
		{"no container", web, nil, OutOfSync, Missing, "0 of 1 containers"},
		{"no container, restart not written", with(func(s *compose.Service) { s.Restart = "" }), nil, OutOfSync, Missing, "0 of 1 containers"},
		{"no container, restart no", with(func(s *compose.Service) { s.Restart = "no" }), nil, Synced, Completed, "finished and removed, or not run yet"},
		{"no container, restart on-failure:3", with(func(s *compose.Service) { s.Restart = "on-failure:3" }), nil,
			Synced, Completed, "finished and removed, or not run yet"},
		{"scaled to none", with(func(s *compose.Service) { s.Scale = 0 }), nil, Synced, Completed, ""},
		{"one of two", with(func(s *compose.Service) { s.Scale = 2 }), one(nil), OutOfSync, Missing, "1 of 2 containers"},
		{"two of one", web, append(one(nil), one(nil)...), OutOfSync, Healthy, "2 containers, want 1"},
		{"just started", web, one(func(c *docker.Container) { c.StartedAt = now.Add(-30 * time.Second) }), Synced, Progressing, "up for 30s"},
		{"settled", web, one(func(c *docker.Container) { c.StartedAt = now.Add(-Settle) }), Synced, Healthy, ""},
		{"restarted long ago", web, one(func(c *docker.Container) { c.RestartCount = 4 }), Synced, Healthy, ""},
		{"restarted just now", web, one(func(c *docker.Container) { c.RestartCount, c.StartedAt = 4, now.Add(-5*time.Second) }),
			Synced, Degraded, "restarted 4 times, up for 5s"},
		{"restarting", web, one(func(c *docker.Container) { c.State, c.RestartCount, c.ExitCode = "restarting", 9, 2 }),
			Synced, Degraded, "restarting, 9 times so far, last exit code 2"},
		{"health check passes at once", web, one(func(c *docker.Container) { c.Health, c.StartedAt = "healthy", now }), Synced, Healthy, ""},
		{"health check pending", web, one(func(c *docker.Container) { c.Health = "starting" }), Synced, Progressing, "its health check has not passed yet"},
		{"health check pending after a restart", web,
			one(func(c *docker.Container) {
				c.Health, c.RestartCount, c.StartedAt = "starting", 1, now.Add(-time.Second)
			}),
			Synced, Degraded, "restarted 1 times, up for 1s"},
		{"health check fails", web, one(func(c *docker.Container) { c.Health = "unhealthy" }), Synced, Degraded, "its health check fails"},
		{"exited 0, meant to stay up", web, one(func(c *docker.Container) { c.State = "exited" }), Synced, Degraded, "exited with code 0"},
		{"exited 0, meant to end", web, one(func(c *docker.Container) { c.State, c.RestartPolicy = "exited", "on-failure" }), Synced, Completed, ""},
		{"exited 1, meant to end", web, one(func(c *docker.Container) { c.State, c.RestartPolicy, c.ExitCode = "exited", "no", 1 }),
			Synced, Degraded, "exited with code 1"},
		{"created", web, one(func(c *docker.Container) { c.State = "created" }), Synced, Degraded, "created but never started"},
		{"paused", web, one(func(c *docker.Container) { c.State = "paused" }), Synced, Degraded, "paused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, err := Compare(input(c.want, c.have...))
			if err != nil {
				t.Fatal(err)
			}
			s := st.Services[0]
			if s.Sync != c.sync || s.Health != c.health || strings.Join(s.Why, "; ") != c.why {
				t.Errorf("got %s %s %q, want %s %s %q", s.Sync, s.Health, s.Why, c.sync, c.health, c.why)
			}
			if st.Sync != s.Sync || st.Health != s.Health {
				t.Errorf("the stack is %s %s", st.Sync, st.Health)
			}
		})
	}
}

func TestCompareFiles(t *testing.T) {
	web := compose.Service{Name: "web", Hash: "h", Scale: 1}
	in := input(web, container(nil))
	in.Changed = func(_ compose.Service, ct docker.Container) ([]string, error) {
		if !ct.StartedAt.Equal(now.Add(-time.Hour)) {
			t.Errorf("asked about a container started at %s", ct.StartedAt)
		}
		return []string{"a.conf", "b.conf", "c.conf"}, nil
	}
	st, err := Compare(in)
	if err != nil {
		t.Fatal(err)
	}
	if s := st.Services[0]; s.Sync != OutOfSync || !s.Mounts || s.Why[0] != "3 files it mounts changed since it started" {
		t.Errorf("got %+v", s)
	}

	// A container that is not up reads them when it starts.
	in.Containers = []docker.Container{container(func(c *docker.Container) { c.State = "exited" })}
	if st, err := Compare(in); err != nil || st.Sync != Synced {
		t.Errorf("exited: %+v, %v", st, err)
	}
	in.Containers = []docker.Container{container(nil)}

	in.Project.Services[0].Labels = map[string]string{FilesLabel: FilesIgnore}
	if st, err := Compare(in); err != nil || st.Sync != Synced {
		t.Errorf("ignored: %+v, %v", st, err)
	}
	in.Project.Services[0].Labels = map[string]string{FilesLabel: "ignroe"}
	if _, err := Compare(in); err == nil || !strings.Contains(err.Error(), `web: label mizusaki.files has a value other than "ignore"`) {
		t.Errorf("a typo in the label: %v", err)
	}
	in.Project.Services[0].Labels = nil
	in.Changed = func(compose.Service, docker.Container) ([]string, error) { return nil, errors.New("no git") }
	if _, err := Compare(in); err == nil || err.Error() != "web: no git" {
		t.Errorf("got %v", err)
	}
}

func TestCompareStack(t *testing.T) {
	in := input(compose.Service{Name: "web", Hash: "h", Scale: 1}, container(nil),
		container(func(c *docker.Container) { c.ID, c.Name, c.Service = "0123456789abcdef", "s-old-1", "old" }),
		container(func(c *docker.Container) { c.ID, c.Name, c.Service = "fedcba9876543210", "s-former-1", "former" }),
		container(func(c *docker.Container) { c.Name, c.Service = "s-batch-1", "batch" }))
	in.Project.Services = append(in.Project.Services, compose.Service{Name: "gone", Hash: "g", Restart: "always", Scale: 1},
		compose.Service{Name: "init", Hash: "i", Restart: "no", Scale: 1})
	in.Known = []string{"web", "gone", "init", "batch"}
	st, err := Compare(in)
	if err != nil {
		t.Fatal(err)
	}
	var orphans []string
	for _, o := range st.Orphans {
		orphans = append(orphans, o.ID+" "+o.Service+" "+o.Container.ID+" "+string(o.Container.Health))
	}
	if st.Sync != OutOfSync || st.Health != Missing || !reflect.DeepEqual(orphans, []string{"fedcba987654 former fedcba987654 Healthy", "0123456789ab old 0123456789ab Healthy"}) {
		t.Errorf("got %s %s, orphans %q", st.Sync, st.Health, orphans)
	}
}

// The containers of a service go by their number, with how each runs.
func TestCompareContainers(t *testing.T) {
	in := input(compose.Service{Name: "web", Hash: "h", Scale: 2},
		container(func(c *docker.Container) {
			c.ID, c.Number, c.Hash, c.Health, c.RestartCount, c.StartedAt = "bbbbbbbbbbbbbbbb", 2, "x", "starting", 1, now.Add(-time.Second)
		}),
		container(func(c *docker.Container) { c.ID, c.Number = "aaaaaaaaaaaaaaaa", 1 }))
	st, err := Compare(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []Container{
		{ID: "aaaaaaaaaaaa", Number: 1, State: "running", Sync: Synced, Health: Healthy, Started: now.Add(-time.Hour)},
		{ID: "bbbbbbbbbbbb", Number: 2, State: "running", Sync: OutOfSync, Check: "starting", Health: Degraded, Restarts: 1, Started: now.Add(-time.Second)},
	}
	if got := st.Services[0].Containers; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestCompareProtected(t *testing.T) {
	web := compose.Service{Name: "web", Hash: "h", Restart: "unless-stopped", Scale: 1}
	labels := func(v string) map[string]string { return map[string]string{ProtectedLabel: v} }
	for _, c := range []struct {
		name        string
		files, runs map[string]string
		want        bool
	}{
		{"no label", nil, nil, false},
		{"in the files", labels("true"), nil, true},
		{"false in the files", labels("false"), nil, false},
		// A commit that drops the label must not have the next sync replace
		// the container that still runs with it.
		{"on the container alone", nil, labels("true"), true},
		{"false in the files, true on the container", labels("false"), labels("true"), true},
		{"a typo on the container", nil, labels("ture"), true},
	} {
		want := web
		want.Labels = c.files
		st, err := Compare(input(want, container(func(ct *docker.Container) { ct.Labels, ct.Hash = c.runs, "x" })))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if s := st.Services[0]; s.Protected != c.want || s.Sync != OutOfSync || st.Sync != OutOfSync || st.OnHost() != c.want || st.Drifted() == c.want {
			t.Errorf("%s: %+v, on the host %v, drifted %v", c.name, st, st.OnHost(), st.Drifted())
		}
	}

	// One that is not there, and one meant to end that is gone.
	for _, restart := range []string{"unless-stopped", "no"} {
		want := web
		want.Labels, want.Restart = labels("true"), restart
		if st, err := Compare(input(want)); err != nil || !st.Services[0].Protected {
			t.Errorf("no container, restart %s: %+v, %v", restart, st, err)
		}
	}
	want := web
	want.Labels = labels("yes")
	if _, err := Compare(input(want, container(nil))); err == nil || !strings.Contains(err.Error(), `web: label mizusaki.protected has a value other than "true" and "false"`) {
		t.Errorf("a typo in the files: %v", err)
	}

	// Next to one that is not protected the stack is a sync's to bring up.
	in := input(web, container(nil), container(func(ct *docker.Container) { ct.Service, ct.Labels = "agent", labels("true") }),
		container(func(ct *docker.Container) { ct.ID, ct.Service, ct.Labels = "0123456789abcdef", "gone", labels("true") }))
	in.Project.Services = append(in.Project.Services, compose.Service{Name: "agent", Hash: "other", Scale: 1})
	st, err := Compare(in)
	if err != nil || st.OnHost() || st.Drifted() || st.Sync != OutOfSync || len(st.Orphans) != 1 || !st.Orphans[0].Protected {
		t.Errorf("one of two: %+v, %v", st, err)
	}
	if (Stack{}).OnHost() || !(Stack{Manual: true}).OnHost() {
		t.Error("a stack without services, or a manual one")
	}
}
