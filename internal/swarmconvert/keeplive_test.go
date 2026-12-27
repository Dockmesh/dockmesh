package swarmconvert

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/swarmgolden"
)

// Keeping the running spec of a service changed outside Dockmesh writes a
// file that converts back to exactly that spec and leaves the other
// services as they were.
func TestKeepLiveRoundTrip(t *testing.T) {
	cases, err := swarmgolden.LoadAll(casesDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			svcs, nets, names := runningFrom(c)
			for i := range nets {
				if !strings.HasPrefix(nets[i].Name, c.Stack()+"_") {
					continue
				}
				labels := map[string]string{agents.LabelDockmeshStack: c.Stack()}
				for k, v := range nets[i].Labels {
					labels[k] = v
				}
				nets[i].Labels = labels
			}
			before := map[string]string{}
			for _, s := range loadCase(t, c).Services {
				before[s.Name] = SpecHash(s, nil)
			}
			changed := svcs[0]
			cc := *changed.Spec.TaskTemplate.ContainerSpec
			cc.Env = append(slices.Clone(cc.Env), "ADDED_OUTSIDE=yes")
			changed.Spec.TaskTemplate.ContainerSpec = &cc

			var env strings.Builder
			taken := map[string]bool{}
			for k, v := range c.Env {
				env.WriteString(k + "=" + v + "\n")
				taken[k] = true
			}
			kept, err := KeepLive(c.Stack(), string(c.Compose), []swarm.Service{changed}, nets, taken, map[string]bool{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range kept.Findings {
				t.Errorf("finding %s", f)
			}
			for _, k := range kept.EnvKeys {
				if c.Env[k] != "" {
					t.Errorf("variable %s of the environment file reused", k)
				}
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(kept.Compose), 0o600); err != nil {
				t.Fatal(err)
			}
			envFiles, err := filepath.Glob(filepath.Join(c.Dir, "*.env"))
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range envFiles {
				b, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, filepath.Base(f)), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			project, err := compose.LoadProject(context.Background(), dir, c.Stack(), env.String()+kept.Env)
			if err != nil {
				t.Fatalf("load kept file: %v\n%s", err, kept.Compose)
			}
			res, err := Convert(project, c.Stack())
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range res.Services {
				got := SpecHash(s, nil)
				switch {
				case s.Name == changed.Spec.Name:
					if want := SpecHash(changed.Spec, names); got != want {
						t.Errorf("%s: kept file converts to another spec; differs in %v\n%s", s.Name, Diff(changed.Spec, s, names), kept.Compose)
					}
				case got != before[s.Name]:
					t.Errorf("%s: another service changed with the kept one\n%s", s.Name, kept.Compose)
				}
			}
		})
	}
}
