package swarmconvert

import (
	"reflect"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// The CLI's compose schema has no dns_opt, so no golden recording holds
// it; host-gateway, several addresses per host, ALL and RESET are covered
// here too.
func TestContainerOptionsBeyondTheGoldenCase(t *testing.T) {
	res, err := convertYAML(t, `services:
  a:
    image: alpine
    init: false
    dns_opt: ["ndots:2", rotate]
    extra_hosts:
      - "host.docker.internal=host-gateway"
      - "v6.internal=2001:db8::5"
      - "multi.internal=10.0.0.1,10.0.0.2"
    cap_add: [all, net_admin]
    cap_drop: [RESET, net_raw]
    ulimits:
      nofile: 1024
      core:
        soft: -1
        hard: -1
    logging:
      driver: local
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.NotConverted) != 0 {
		t.Fatalf("not converted %v", res.NotConverted)
	}
	spec := res.Services[0]
	c := spec.TaskTemplate.ContainerSpec
	if c.Init == nil || *c.Init {
		t.Errorf("init %v, want an explicit false", c.Init)
	}
	if c.DNSConfig == nil || !reflect.DeepEqual(c.DNSConfig.Options, []string{"ndots:2", "rotate"}) || len(c.DNSConfig.Nameservers) != 0 {
		t.Errorf("dns %+v", c.DNSConfig)
	}
	wantHosts := []string{"host-gateway host.docker.internal", "10.0.0.1 multi.internal", "10.0.0.2 multi.internal", "2001:db8::5 v6.internal"}
	if !reflect.DeepEqual(c.Hosts, wantHosts) {
		t.Errorf("hosts %q, want %q", c.Hosts, wantHosts)
	}
	if !reflect.DeepEqual(c.CapabilityAdd, []string{"ALL"}) || !reflect.DeepEqual(c.CapabilityDrop, []string{"CAP_NET_RAW"}) {
		t.Errorf("caps add %v drop %v", c.CapabilityAdd, c.CapabilityDrop)
	}
	wantUlimits := []*container.Ulimit{{Name: "core", Soft: -1, Hard: -1}, {Name: "nofile", Soft: 1024, Hard: 1024}}
	if !reflect.DeepEqual(c.Ulimits, wantUlimits) {
		t.Errorf("ulimits %+v", c.Ulimits)
	}
	if d := spec.TaskTemplate.LogDriver; d == nil || d.Name != "local" || len(d.Options) != 0 {
		t.Errorf("log driver %+v", d)
	}
	req := agents.SwarmDeployReq{Stack: "unit", Services: []agents.SwarmServiceWrite{{Spec: WithSpecHash(spec)}}}
	for _, n := range res.Networks {
		n.Labels[agents.LabelDockmeshStack] = "unit"
		req.Networks = append(req.Networks, n)
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("the agent refuses the converted spec: %v", err)
	}
}

func TestContainerOptionsBadValues(t *testing.T) {
	_, err := convertYAML(t, "services:\n  a:\n    image: alpine\n    dns: [resolver.local]\n")
	if err == nil || !strings.Contains(err.Error(), "not an IP address") {
		t.Fatalf("err = %v", err)
	}
}

func TestEffectiveCaps(t *testing.T) {
	tests := []struct {
		add, drop, wantAdd, wantDrop []string
	}{
		{nil, nil, nil, nil},
		{[]string{"net_admin", "CAP_NET_ADMIN"}, []string{"NET_ADMIN", "mknod"}, []string{"CAP_NET_ADMIN"}, []string{"CAP_MKNOD"}},
		{[]string{"ALL", "SYS_TIME"}, []string{"ALL"}, []string{"ALL"}, nil},
		{nil, []string{"all", "net_raw"}, nil, []string{"ALL"}},
		{[]string{"RESET"}, []string{"RESET"}, nil, nil},
	}
	for _, tt := range tests {
		add, drop := effectiveCaps(tt.add, tt.drop)
		if !reflect.DeepEqual(add, tt.wantAdd) || !reflect.DeepEqual(drop, tt.wantDrop) {
			t.Errorf("effectiveCaps(%v, %v) = %v, %v; want %v, %v", tt.add, tt.drop, add, drop, tt.wantAdd, tt.wantDrop)
		}
	}
}
