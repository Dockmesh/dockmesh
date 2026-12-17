package compose

import (
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"gopkg.in/yaml.v3"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// ImagesOf lists the images a deploy of a compose file pulls, for services,
// their pre_start hooks and mounts, with ${VAR} taken from envContent only,
// read with reading. It reads nothing but the given text, so it is safe
// for compose that is not going to run on this machine.
func ImagesOf(composeYAML, envContent string, reading envfile.Reading) []string {
	var doc struct {
		Services map[string]struct {
			Image    any `yaml:"image"`
			Volumes  any `yaml:"volumes"`
			PreStart any `yaml:"pre_start"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal([]byte(composeYAML), &doc) != nil {
		return nil
	}
	vars, err := interpolationEnv(envContent, reading)
	if err != nil {
		vars = envfile.ParseLegacy(envContent)
	}
	env := map[string]string{}
	for _, kv := range vars {
		k, v, _ := strings.Cut(kv, "=")
		env[strings.TrimSpace(k)] = v
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	var out []string
	add := func(v any) {
		img, _ := v.(string)
		if s, err := template.Substitute(img, lookup); err == nil && s != "" {
			out = append(out, s)
		}
	}
	mounted := func(volumes any) {
		for _, v := range mappings(volumes) {
			if v["type"] == "image" {
				add(v["source"])
			}
		}
	}
	for _, svc := range doc.Services {
		add(svc.Image)
		mounted(svc.Volumes)
		for _, hook := range mappings(svc.PreStart) {
			add(hook["image"])
			mounted(hook["volumes"])
		}
	}
	return out
}

// mappings returns the entries of a YAML list that are mappings.
func mappings(list any) []map[string]any {
	var out []map[string]any
	entries, _ := list.([]any)
	for _, e := range entries {
		if m, ok := e.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
