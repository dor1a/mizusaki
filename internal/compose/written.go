package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Written is a service as its files have it in Git, before Compose puts in
// the values of variables: a ${NAME} stays as it is (R35). It holds the
// names of what the service sets in its containers, not their values.
type Written struct {
	Image string
	// EnvFiles are its env_file entries.
	EnvFiles []EnvFile
	// Environment are the names it sets in its containers.
	Environment []string
	// Variables are the names of the variables its files use.
	Variables []string
	Volumes   []Volume
	// Ports are as written, such as ${PORT}:80 or 127.0.0.1:9000:9000/udp.
	Ports    []string
	Networks []string
}

// EnvFile is one env_file entry. Path is absolute, as Compose resolves it.
type EnvFile struct {
	Path     string
	Required bool
}

// Volume is one of its mounts. A bind's Source is absolute, as Compose
// resolves it.
type Volume struct {
	Type, Source, Target string
	ReadOnly             bool
}

// Written reads the services of a stack as their files have them.
func (c *Client) Written(ctx context.Context, stack string) (map[string]Written, error) {
	out, err := c.config(ctx, stack, nil, "--no-interpolate", "--format", "json")
	if err != nil {
		return nil, err
	}
	var raw struct {
		Services map[string]json.RawMessage
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("docker compose config: %w", err)
	}
	services := map[string]Written{}
	for name, data := range raw.Services {
		w, err := written(data)
		if err != nil {
			return nil, fmt.Errorf("docker compose config, service %s: %w", name, err)
		}
		services[name] = w
	}
	return services, nil
}

func written(data json.RawMessage) (Written, error) {
	var s struct {
		Image       string
		EnvFile     []EnvFile `json:"env_file"`
		Environment json.RawMessage
		Volumes     []struct {
			Type, Source, Target string
			ReadOnly             bool `json:"read_only"`
		}
		Ports    []json.RawMessage
		Networks json.RawMessage
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return Written{}, err
	}
	w := Written{Image: s.Image, EnvFiles: s.EnvFile}
	w.Environment = names(s.Environment)
	w.Networks = names(s.Networks)
	for _, v := range s.Volumes {
		w.Volumes = append(w.Volumes, Volume{Type: v.Type, Source: v.Source, Target: v.Target, ReadOnly: v.ReadOnly})
	}
	for _, p := range s.Ports {
		w.Ports = append(w.Ports, port(p))
	}
	var all any
	if err := json.Unmarshal(data, &all); err != nil {
		return Written{}, err
	}
	found := map[string]bool{}
	walk(all, func(text string) {
		for _, name := range Variables(text) {
			found[name] = true
		}
	})
	w.Variables = slices.Sorted(maps.Keys(found))
	return w, nil
}

// names are the keys of a map, or the names in a list of NAME or NAME=value.
// A value is never kept.
func names(data json.RawMessage) []string {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) == nil {
		return slices.Sorted(maps.Keys(m))
	}
	var list []string
	if json.Unmarshal(data, &list) == nil {
		var out []string
		for _, item := range list {
			name, _, _ := strings.Cut(item, "=")
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}
	return nil
}

// port is a port as written: a string kept as it is, or the long form put
// back into host_ip:published:target/protocol.
func port(data json.RawMessage) string {
	var short string
	if json.Unmarshal(data, &short) == nil {
		return short
	}
	var long struct {
		Target    any
		Published any
		Protocol  string
		HostIP    string `json:"host_ip"`
	}
	if json.Unmarshal(data, &long) != nil {
		return "?"
	}
	text := fmt.Sprint(long.Target)
	if long.Published != nil && fmt.Sprint(long.Published) != "" {
		text = fmt.Sprint(long.Published) + ":" + text
	}
	if long.HostIP != "" {
		text = long.HostIP + ":" + text
	}
	if long.Protocol != "" && long.Protocol != "tcp" {
		text += "/" + long.Protocol
	}
	return text
}

// walk calls f with every string in v, not the keys of maps.
func walk(v any, f func(string)) {
	switch v := v.(type) {
	case string:
		f(v)
	case []any:
		for _, item := range v {
			walk(item, f)
		}
	case map[string]any:
		for _, item := range v {
			walk(item, f)
		}
	}
}

// Variables are the names of the variables text uses: $NAME, ${NAME} and
// ${NAME:-default} and the like. $$ is a dollar sign, not a variable.
func Variables(text string) []string {
	var list []string
	for i := 0; i < len(text); i++ {
		if text[i] != '$' || i+1 >= len(text) {
			continue
		}
		next := text[i+1]
		switch {
		case next == '$':
			i++
		case next == '{':
			end := i + 2
			for end < len(text) && isName(text[end], end == i+2) {
				end++
			}
			if end > i+2 {
				list = append(list, text[i+2:end])
			}
			i = end - 1
		case isName(next, true):
			end := i + 1
			for end < len(text) && isName(text[end], end == i+1) {
				end++
			}
			list = append(list, text[i+1:end])
			i = end - 1
		}
	}
	return list
}

func isName(b byte, first bool) bool {
	return b == '_' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || !first && b >= '0' && b <= '9'
}

// Literal returns the bind sources the stack's files give without a
// variable, as Compose resolves them. One that a value from the environment
// picks is not among them: it can hold a secret (R27).
func (c *Client) Literal(ctx context.Context, stack string) (map[string]bool, error) {
	services, err := c.Written(ctx, stack)
	if err != nil {
		return nil, err
	}
	return LiteralOf(services), nil
}

// LiteralOf is Literal for the services Written read.
func LiteralOf(services map[string]Written) map[string]bool {
	literal := map[string]bool{}
	for _, s := range services {
		for _, v := range s.Volumes {
			if v.Type == "bind" && !strings.Contains(v.Source, "$") {
				literal[v.Source] = true
			}
		}
	}
	return literal
}
