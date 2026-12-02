package swarmconvert

import (
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/swarmgolden"
)

func TestSpecHash(t *testing.T) {
	three, five := uint64(3), uint64(5)
	base := func() swarm.ServiceSpec {
		return swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "web_app", Labels: map[string]string{LabelNamespace: "web"}},
			TaskTemplate: swarm.TaskSpec{
				ContainerSpec: &swarm.ContainerSpec{
					Image:   "nginx:1",
					Env:     []string{"A=1"},
					Secrets: []*swarm.SecretReference{{SecretName: "s", File: &swarm.SecretReferenceFileTarget{Name: "s"}}},
				},
				Networks: []swarm.NetworkAttachmentConfig{{Target: "web_default"}, {Target: "web_back"}},
			},
			Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &three}},
			EndpointSpec: &swarm.EndpointSpec{Ports: []swarm.PortConfig{{TargetPort: 80, PublishedPort: 8080}}},
		}
	}
	nets := map[string]string{"id1": "web_default", "id2": "web_back"}
	h := SpecHash(base(), nil)
	tests := []struct {
		name   string
		mutate func(*swarm.ServiceSpec)
		same   bool
	}{
		{"replicas don't count", func(s *swarm.ServiceSpec) { s.Mode.Replicated.Replicas = &five }, true},
		{"the label itself doesn't count", func(s *swarm.ServiceSpec) { s.Labels[agents.LabelSpecHash] = "x" }, true},
		{"the pinned digest doesn't count", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Image = "nginx:1@sha256:" + strings.Repeat("a", 64)
		}, true},
		{"secret ids don't count", func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Secrets[0].SecretID = "abc" }, true},
		{"networks by id and in another order", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.Networks = []swarm.NetworkAttachmentConfig{{Target: "id2"}, {Target: "id1"}}
		}, true},
		{"daemon defaults", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Isolation = "default"
			s.TaskTemplate.Runtime = swarm.RuntimeContainer
			s.TaskTemplate.ForceUpdate = 4
			s.TaskTemplate.ContainerSpec.DNSConfig = &swarm.DNSConfig{}
			s.TaskTemplate.Placement = &swarm.Placement{Platforms: []swarm.Platform{{Architecture: "amd64", OS: "linux"}}}
			s.EndpointSpec.Mode = swarm.ResolutionModeVIP
			s.EndpointSpec.Ports[0].Protocol = "tcp"
		}, true},
		{"env order and a repeated variable", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Env = []string{"A=0", "A=1"}
		}, true},
		{"image counts", func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Image = "nginx:2" }, false},
		{"an added env variable counts", func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.Env = append(s.TaskTemplate.ContainerSpec.Env, "B=2")
		}, false},
		{"an env value counts", func(s *swarm.ServiceSpec) { s.TaskTemplate.ContainerSpec.Env = []string{"A=2"} }, false},
		{"a published port counts", func(s *swarm.ServiceSpec) { s.EndpointSpec.Ports[0].PublishedPort = 8081 }, false},
		{"mode counts", func(s *swarm.ServiceSpec) { s.Mode = swarm.ServiceMode{Global: &swarm.GlobalService{}} }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := base()
			tt.mutate(&s)
			if got := SpecHash(s, nets); (got == h) != tt.same {
				t.Fatalf("hash %s vs %s, same = %t\n%v", got, h, tt.same, Diff(s, base(), nets))
			}
		})
	}
	orig := base()
	labelled := WithSpecHash(orig)
	if labelled.Labels[agents.LabelSpecHash] != h || orig.Labels[agents.LabelSpecHash] != "" || *orig.Mode.Replicated.Replicas != 3 {
		t.Fatalf("labelled %v, original %v", labelled.Labels, orig.Labels)
	}
}

func TestNormalImage(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("b", 64)
	tests := []struct{ in, want string }{
		{"nginx", "nginx:latest"},
		{"nginx:1.29", "nginx:1.29"},
		{"nginx:1.29" + digest, "nginx:1.29"},
		{"nginx:latest" + digest, "nginx:latest"},
		{"docker.io/library/nginx:1.29", "nginx:1.29"},
		{"registry.lab:5000/team/app:2" + digest, "registry.lab:5000/team/app:2"},
		{"nginx" + digest, "nginx" + digest},
	}
	for _, tt := range tests {
		if got := normalImage(tt.in, false); got != tt.want {
			t.Errorf("normalImage(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if normalImage("nginx", false) != normalImage("nginx:latest"+digest, false) {
		t.Error("an image without a tag and its pinned form differ")
	}
	if got := normalImage("nginx:1.29"+digest, true); got != "nginx:1.29"+digest {
		t.Errorf("a digest from the file is dropped: %q", got)
	}
}

// A digest the file pins is part of the hash; one the manager adds to a
// tag is not.
func TestSpecHashKeepsDigestFromTheFile(t *testing.T) {
	a, b := "@sha256:"+strings.Repeat("a", 64), "@sha256:"+strings.Repeat("b", 64)
	spec := func(image, label string) swarm.ServiceSpec {
		return swarm.ServiceSpec{
			Annotations:  swarm.Annotations{Name: "web_app", Labels: map[string]string{LabelImage: label}},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: image}},
		}
	}
	if SpecHash(spec("app:1"+a, "app:1"+a), nil) == SpecHash(spec("app:1"+b, "app:1"+a), nil) {
		t.Error("another digest than the file pins hashes the same")
	}
	if SpecHash(spec("app:1", "app:1"), nil) != SpecHash(spec("app:1"+b, "app:1"), nil) {
		t.Error("the digest the manager pins counts")
	}
}

// The spec the CLI sent for a golden case and the spec the daemon kept
// after the deploy hash the same: what a deploy writes is recognised when
// it is read back.
func TestSpecHashSurvivesTheDaemon(t *testing.T) {
	cases, err := swarmgolden.LoadAll(casesDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			if len(c.Stored) != len(c.Services) {
				t.Fatalf("%d stored specs for %d services", len(c.Stored), len(c.Services))
			}
			for i, sent := range c.Services {
				stored := c.Stored[i]
				if stored.Name != sent.Name {
					t.Fatalf("stored %s next to sent %s", stored.Name, sent.Name)
				}
				names := storedNetworkNames(t, sent, stored)
				pinned := pinImage(stored)
				if got, want := SpecHash(pinned, names), SpecHash(sent, nil); got != want {
					t.Errorf("%s: stored spec hashes differently; differs in %v", sent.Name, Diff(pinned, sent, names))
				}
			}
		})
	}
}

// storedNetworkNames pairs the network ids the daemon stored with the
// names the CLI sent; the daemon keeps the attachments in order.
func storedNetworkNames(t *testing.T, sent, stored swarm.ServiceSpec) map[string]string {
	t.Helper()
	a, b := sent.TaskTemplate.Networks, stored.TaskTemplate.Networks
	if len(a) != len(b) {
		t.Fatalf("%s: %d networks sent, %d stored", sent.Name, len(a), len(b))
	}
	out := map[string]string{}
	for i := range a {
		out[b[i].Target] = a[i].Target
	}
	return out
}

// pinImage pins the image as a manager does with registry queries on.
func pinImage(spec swarm.ServiceSpec) swarm.ServiceSpec {
	if c := spec.TaskTemplate.ContainerSpec; c != nil {
		cc := *c
		cc.Image = normalImage(cc.Image, false) + "@sha256:" + strings.Repeat("c", 64)
		spec.TaskTemplate.ContainerSpec = &cc
	}
	return spec
}
