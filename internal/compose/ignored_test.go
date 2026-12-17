package compose

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/dockmesh/dockmesh/internal/composekeys"
)

// leafKeys lists the JSON paths of a compose-go type down to the keys
// that table does not look into.
func leafKeys(t reflect.Type, prefix string, table composekeys.Table) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-":
			continue
		case f.Anonymous:
			out = append(out, leafKeys(f.Type, prefix, table)...)
			continue
		}
		path := prefix + name
		if table.Walked[path] || table.Named[path] {
			out = append(out, leafKeys(f.Type, path+".", table)...)
			continue
		}
		out = append(out, path)
	}
	return out
}

// Every key compose-go knows is either applied or listed as ignored, so a
// compose-go update can't add one that is dropped silently.
func TestEveryKeyIsAppliedOrListed(t *testing.T) {
	known := map[string]bool{"jobs": true}
	check := func(table composekeys.Table, typ reflect.Type, prefix string) {
		for _, key := range leafKeys(typ, "", table) {
			_, listed := ignoredMessages[prefix+key]
			if listed == table.Mapped[key] {
				t.Errorf("%s: applied = %v, listed as ignored = %v", prefix+key, table.Mapped[key], listed)
			}
			known[prefix+key] = true
		}
	}
	check(hostServiceKeys, reflect.TypeFor[composetypes.ServiceConfig](), "")
	check(hostNetworkKeys, reflect.TypeFor[composetypes.NetworkConfig](), "networks.*.")
	if len(ignoredMessages) != len(IgnoredKeys) {
		t.Error("IgnoredKeys has a key twice")
	}
	for _, k := range IgnoredKeys {
		if !known[k.Key] {
			t.Errorf("%s is listed as ignored, but compose-go has no such key", k.Key)
		}
	}
	for _, key := range leafKeys(reflect.TypeFor[composetypes.VolumeConfig](), "", composekeys.Table{}) {
		if !slices.Contains([]string{"name", "driver", "driver_opts", "external", "labels"}, key) {
			t.Errorf("top-level volumes: %s is not applied and not listed", key)
		}
	}
}

func TestComposeWarnings(t *testing.T) {
	proj := project(t, `services:
  web:
    image: app
    init: true
    pull_policy: missing
    ports: ["8080:80"]
    volumes: ["./data:/data:z", "/srv:/srv"]
    ulimits: {nofile: 1024}
    networks: {default: {ipv4_address: 10.1.0.2}}
    deploy:
      mode: replicated
      replicas: 1
      update_config: {parallelism: 2, monitor: 5s}
      resources: {limits: {cpus: "0.5"}}
  db:
    image: app
    restart: always
    healthcheck: {test: [CMD, x], interval: 5s}
    scale: 2
  plain:
    image: app
    depends_on: [db]
  debug:
    image: app
    profiles: [debug]
networks:
  default: {ipam: {config: [{subnet: 10.1.0.0/16}]}}
  ext: {external: true}
`)
	var got []string
	for _, w := range ComposeWarnings(proj, EngineClassic) {
		if w.Message == "" {
			t.Errorf("%s has no message", w.Key)
		}
		got = append(got, w.Service+":"+w.Key)
	}
	want := []string{":networks.default.ipam", "db:scale", "debug:profiles", "web:deploy.resources",
		"web:deploy.update_config.monitor", "web:init", "web:networks.ipv4_address", "web:ulimits", "web:volumes.bind.selinux"}
	if !slices.Equal(got, want) {
		t.Errorf("warnings = %v\nwant       %v", got, want)
	}
}

func TestDeployReturnsComposeWarnings(t *testing.T) {
	e := newEngine(testImages)
	res, err := e.service(t).DeployProject(t.Context(), project(t, "services:\n  web:\n    image: app\n    shm_size: 1g\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ComposeWarnings) != 1 || res.ComposeWarnings[0].Service != "web" || res.ComposeWarnings[0].Key != "shm_size" {
		t.Errorf("warnings = %+v", res.ComposeWarnings)
	}
}
