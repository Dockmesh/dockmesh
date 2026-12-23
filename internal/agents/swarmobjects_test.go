package agents

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"
)

func refService(id, name string, current, previous []string) swarm.Service {
	spec := func(ids []string) *swarm.ServiceSpec {
		cs := &swarm.ContainerSpec{}
		for _, x := range ids {
			cs.Secrets = append(cs.Secrets, &swarm.SecretReference{SecretID: x, SecretName: "n", File: &swarm.SecretReferenceFileTarget{Name: "t-" + name}})
			cs.Configs = append(cs.Configs, &swarm.ConfigReference{ConfigID: x, ConfigName: "n"})
		}
		return &swarm.ServiceSpec{Annotations: swarm.Annotations{Name: name, Labels: map[string]string{LabelStackNamespace: "st"}}, TaskTemplate: swarm.TaskSpec{ContainerSpec: cs}}
	}
	s := swarm.Service{ID: id, Spec: *spec(current)}
	if previous != nil {
		s.PreviousSpec = spec(previous)
	}
	return s
}

func TestSwarmObjectsUses(t *testing.T) {
	v1, v2 := strings.Repeat("1", 25), strings.Repeat("2", 25)
	secrets := []swarm.Secret{
		{ID: v1, Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "pw_v1", Labels: map[string]string{LabelDockmeshObject: "ui"}}}},
		{ID: v2, Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "pw_v2"}, Driver: &swarm.Driver{Name: "vault"}}},
	}
	configs := []swarm.Config{{ID: v1, Spec: swarm.ConfigSpec{Annotations: swarm.Annotations{Name: "c"}, Data: []byte("x"), Templating: &swarm.Driver{Name: "golang"}}}}
	svcs := []swarm.Service{
		refService("sa", "api", []string{v2}, []string{v1}),
		refService("sb", "web", []string{v1}, nil),
	}
	out := SwarmObjectsFrom(secrets, configs, svcs)
	if len(out.Secrets) != 2 || len(out.Configs) != 1 {
		t.Fatalf("%+v", out)
	}
	s1, s2 := out.Secrets[0], out.Secrets[1]
	if s1.Kind() != ObjectKindUI || s2.Kind() != ObjectKindExternal || s2.Driver != "vault" {
		t.Fatalf("kinds %q %q driver %q", s1.Kind(), s2.Kind(), s2.Driver)
	}
	// v1: api only through its previous spec, web currently.
	if len(s1.UsedBy) != 2 || s1.UsedBy[0].Service != "api" || s1.UsedBy[0].Current || !s1.UsedBy[0].Previous ||
		s1.UsedBy[1].Service != "web" || !s1.UsedBy[1].Current || s1.UsedBy[1].Target != "t-web" {
		t.Fatalf("v1 uses %+v", s1.UsedBy)
	}
	if len(s2.UsedBy) != 1 || !s2.UsedBy[0].Current || s2.UsedBy[0].Previous || s2.UsedBy[0].Stack != "st" {
		t.Fatalf("v2 uses %+v", s2.UsedBy)
	}
	if !out.Configs[0].Templated || len(out.Configs[0].UsedBy) != 2 {
		t.Fatalf("config %+v", out.Configs[0])
	}
}

func TestSanitizeSwarmObjects(t *testing.T) {
	id := strings.Repeat("a", 25)
	in := SwarmObjectsResp{Secrets: []SwarmObject{
		{ID: id, Name: "ok"},
		{ID: id, Name: "dup"},
		{ID: "BAD ID", Name: "x"},
		{ID: strings.Repeat("b", 25), Name: "../etc"},
		{ID: strings.Repeat("c", 25), Name: "used", UsedBy: []SwarmObjectUse{{ServiceID: "s1", Service: "a"}, {ServiceID: "s2", Service: "b", Current: true}}},
	}}
	out := SanitizeSwarmObjects(in)
	if len(out.Secrets) != 2 || out.Secrets[0].Name != "ok" || out.Secrets[1].Name != "used" {
		t.Fatalf("%+v", out.Secrets)
	}
	if u := out.Secrets[1].UsedBy; len(u) != 1 || u[0].ServiceID != "s2" {
		t.Fatalf("uses %+v", u)
	}
	big := SwarmObjectsResp{}
	for i := range maxSwarmObjects + 5 {
		big.Configs = append(big.Configs, SwarmObject{ID: fmt.Sprintf("%025d", i), Name: "c" + strconv.Itoa(i)})
	}
	if got := SanitizeSwarmObjects(big); len(got.Configs) != maxSwarmObjects || !got.Truncated {
		t.Fatalf("%d configs, truncated %v", len(got.Configs), got.Truncated)
	}
	used := SwarmObject{ID: id, Name: "ok"}
	for i := range maxSwarmServices + 1 {
		used.UsedBy = append(used.UsedBy, SwarmObjectUse{ServiceID: fmt.Sprintf("s%d", i), Service: "a", Previous: true})
	}
	if got := SanitizeSwarmObjects(SwarmObjectsResp{Secrets: []SwarmObject{used}}); len(got.Secrets[0].UsedBy) != maxSwarmServices || !got.Truncated {
		t.Fatalf("%d uses, truncated %v", len(got.Secrets[0].UsedBy), got.Truncated)
	}
}

func TestSanitizeConfigContent(t *testing.T) {
	req := SwarmConfigContentReq{ID: strings.Repeat("a", 25)}
	for _, tc := range []struct {
		resp SwarmConfigContentResp
		ok   bool
	}{
		{SwarmConfigContentResp{ID: req.ID, Name: "c", Data: []byte("x")}, true},
		{SwarmConfigContentResp{ID: strings.Repeat("b", 25), Name: "c"}, false},
		{SwarmConfigContentResp{ID: req.ID, Name: "../c"}, false},
		{SwarmConfigContentResp{ID: req.ID, Name: "c", Data: make([]byte, MaxConfigBytes+1)}, false},
	} {
		if _, ok := SanitizeConfigContent(req, tc.resp); ok != tc.ok {
			t.Errorf("%+v: %v", tc.resp.ID, ok)
		}
	}
}
