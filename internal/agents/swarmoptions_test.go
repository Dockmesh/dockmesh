package agents

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
)

func TestValidContainerSpec(t *testing.T) {
	yes, minute, negative := true, time.Minute, -time.Second
	tests := []struct {
		name string
		set  func(c *swarm.ContainerSpec)
		want string
	}{
		{"plain", func(*swarm.ContainerSpec) {}, ""},
		{"every option", func(c *swarm.ContainerSpec) {
			c.User, c.Dir, c.Hostname = "405:100", "/srv/app", "{{.Node.Hostname}}-{{.Task.Slot}}"
			c.Init, c.StopGracePeriod, c.StopSignal = &yes, &minute, "SIGRTMIN+3"
			c.TTY, c.OpenStdin, c.ReadOnly = true, true, true
			c.CapabilityAdd, c.CapabilityDrop = []string{"CAP_NET_ADMIN"}, []string{"ALL"}
			c.Sysctls = map[string]string{"net.core.somaxconn": "1024", "kernel.shmmax": "1", "fs.mqueue.msg_max": "20"}
			c.Ulimits = []*container.Ulimit{{Name: "nofile", Soft: 1024, Hard: 4096}, {Name: "core", Soft: -1, Hard: -1}}
			c.DNSConfig = &swarm.DNSConfig{
				Nameservers: []netip.Addr{netip.MustParseAddr("9.9.9.9"), netip.MustParseAddr("2001:db8::1")},
				Search:      []string{"example.internal"}, Options: []string{"ndots:2", "rotate"},
			}
			c.Hosts = []string{"10.0.0.5 db.internal", "2001:db8::5 v6.internal", "host-gateway host.docker.internal"}
		}, ""},
		{"numeric signal", func(c *swarm.ContainerSpec) { c.StopSignal = "15" }, ""},
		{"short signal", func(c *swarm.ContainerSpec) { c.StopSignal = "TERM" }, ""},
		{"user with shell", func(c *swarm.ContainerSpec) { c.User = "root;id" }, "user"},
		{"relative dir", func(c *swarm.ContainerSpec) { c.Dir = "srv" }, "working_dir"},
		{"hostname newline", func(c *swarm.ContainerSpec) { c.Hostname = "a\nb" }, "hostname"},
		{"negative grace", func(c *swarm.ContainerSpec) { c.StopGracePeriod = &negative }, "stop_grace_period"},
		{"bad signal", func(c *swarm.ContainerSpec) { c.StopSignal = "kill -9" }, "stop_signal"},
		{"bare cap", func(c *swarm.ContainerSpec) { c.CapabilityDrop = []string{"net_raw"} }, "not a capability"},
		{"node sysctl", func(c *swarm.ContainerSpec) { c.Sysctls = map[string]string{"kernel.panic": "1"} }, "can't be set"},
		{"vm sysctl", func(c *swarm.ContainerSpec) { c.Sysctls = map[string]string{"vm.overcommit_memory": "1"} }, "can't be set"},
		{"sysctl value newline", func(c *swarm.ContainerSpec) { c.Sysctls = map[string]string{"net.core.somaxconn": "1\n2"} }, "invalid value"},
		{"unknown ulimit", func(c *swarm.ContainerSpec) { c.Ulimits = []*container.Ulimit{{Name: "as", Soft: 1, Hard: 1}} }, "invalid ulimit"},
		{"nil ulimit", func(c *swarm.ContainerSpec) { c.Ulimits = []*container.Ulimit{nil} }, "invalid ulimit"},
		{"twice ulimit", func(c *swarm.ContainerSpec) {
			c.Ulimits = []*container.Ulimit{{Name: "nofile", Soft: 1, Hard: 1}, {Name: "nofile", Soft: 2, Hard: 2}}
		}, "invalid ulimit"},
		{"soft over hard", func(c *swarm.ContainerSpec) { c.Ulimits = []*container.Ulimit{{Name: "nofile", Soft: 9, Hard: 1}} }, "soft must be"},
		{"zoned dns", func(c *swarm.ContainerSpec) {
			c.DNSConfig = &swarm.DNSConfig{Nameservers: []netip.Addr{netip.MustParseAddr("fe80::1%eth0")}}
		}, "DNS server"},
		{"bad search", func(c *swarm.ContainerSpec) { c.DNSConfig = &swarm.DNSConfig{Search: []string{"a b"}} }, "search domain"},
		{"bad dns option", func(c *swarm.ContainerSpec) { c.DNSConfig = &swarm.DNSConfig{Options: []string{"ndots 2"}} }, "DNS option"},
		{"hosts line with alias", func(c *swarm.ContainerSpec) { c.Hosts = []string{"10.0.0.5 a b"} }, "extra host"},
		{"hosts bad address", func(c *swarm.ContainerSpec) { c.Hosts = []string{"10.0.0.300 a"} }, "invalid address"},
		{"groups", func(c *swarm.ContainerSpec) { c.Groups = []string{"docker"} }, "container options"},
		{"oom score", func(c *swarm.ContainerSpec) { c.OomScoreAdj = 5 }, "container options"},
		{"seccomp", func(c *swarm.ContainerSpec) {
			c.Privileges = &swarm.Privileges{Seccomp: &swarm.SeccompOpts{Mode: swarm.SeccompModeUnconfined}}
		}, "privileges"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := swarm.ContainerSpec{Image: "alpine", Privileges: &swarm.Privileges{}}
			tt.set(&c)
			err := validContainerSpec("web_app", c)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidLogDriver(t *testing.T) {
	long := strings.Repeat("x", maxOptionValue+1)
	tests := []struct {
		name string
		d    *swarm.Driver
		ok   bool
	}{
		{"none", nil, true},
		{"json-file", &swarm.Driver{Name: "json-file", Options: map[string]string{"max-size": "10m", "tag": "{{.Name}}"}}, true},
		{"plugin", &swarm.Driver{Name: "grafana/loki-docker-driver:3.3", Options: map[string]string{"loki-url": "http://loki:3100/push"}}, true},
		{"empty name", &swarm.Driver{}, false},
		{"bad option key", &swarm.Driver{Name: "local", Options: map[string]string{"a b": "1"}}, false},
		{"long value", &swarm.Driver{Name: "local", Options: map[string]string{"tag": long}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validLogDriver("web_app", tt.d); (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestContainerOptionsOfRequest(t *testing.T) {
	yes := true
	spec := func(set func(*swarm.ServiceSpec)) SwarmServiceWrite {
		s := swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "alpine"}}}
		set(&s)
		return SwarmServiceWrite{Spec: s}
	}
	r := SwarmDeployReq{Services: []SwarmServiceWrite{
		spec(func(s *swarm.ServiceSpec) {}),
		spec(func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.User = "1"
			s.TaskTemplate.LogDriver = &swarm.Driver{Name: "local"}
		}),
		spec(func(s *swarm.ServiceSpec) {
			s.TaskTemplate.ContainerSpec.User = "2"
			s.TaskTemplate.ContainerSpec.Init = &yes
			s.TaskTemplate.ContainerSpec.DNSConfig = &swarm.DNSConfig{Options: []string{"ndots:1"}}
		}),
	}}
	if got, want := r.ContainerOptions(), []string{"dns_opt", "init", "logging", "user"}; !slices.Equal(got, want) {
		t.Fatalf("options %v, want %v", got, want)
	}
	if got := (SwarmDeployReq{Services: []SwarmServiceWrite{spec(func(*swarm.ServiceSpec) {})}}).ContainerOptions(); len(got) != 0 {
		t.Fatalf("plain spec needs %v", got)
	}
}
