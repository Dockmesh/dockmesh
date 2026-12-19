package tunnel

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// fakeDocker answers the three calls DockerResolver makes.
type fakeDocker struct {
	client.APIClient
	c          container.InspectResponse
	nets       map[string]network.Inspect
	imageLabel string
}

func (f fakeDocker) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: f.c}, nil
}

func (f fakeDocker) NetworkInspect(_ context.Context, id string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	n, ok := f.nets[id]
	if !ok {
		return client.NetworkInspectResult{}, errors.New("no such network")
	}
	return client.NetworkInspectResult{Network: n}, nil
}

func (f fakeDocker) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	var res client.ImageInspectResult
	res.Config = &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Labels: map[string]string{}}}
	if f.imageLabel != "" {
		res.Config.Labels[TargetLabel] = f.imageLabel
	}
	return res, nil
}

func netOf(id, name, driver, subnet string) network.Inspect {
	var n network.Inspect
	n.ID, n.Name, n.Driver = id, name, driver
	n.IPAM.Config = []network.IPAMConfig{{Subnet: netip.MustParsePrefix(subnet)}}
	return n
}

func TestDockerResolver(t *testing.T) {
	lanBridge := netOf("lanbridge000000a", "sneaky", "bridge", "192.168.1.0/24")
	lanBridge.Options = map[string]string{"com.docker.network.bridge.name": "vmbr0"}
	nets := map[string]network.Inspect{
		"0123456789abcdef": netOf("0123456789abcdef", "app_default", "bridge", "172.20.0.0/16"),
		"overlay00000000a": netOf("overlay00000000a", "ingress_net", "overlay", "10.0.1.0/24"),
		"macvlan00000000a": netOf("macvlan00000000a", "lan", "macvlan", "192.168.1.0/24"),
		"lanbridge000000a": lanBridge,
	}
	ep := func(id, ip string) *network.EndpointSettings {
		return &network.EndpointSettings{NetworkID: id, IPAddress: netip.MustParseAddr(ip)}
	}
	base := func(eps map[string]*network.EndpointSettings, labels map[string]string) container.InspectResponse {
		return container.InspectResponse{
			Image:           "img",
			State:           &container.State{Running: true},
			HostConfig:      &container.HostConfig{},
			Config:          &container.Config{Labels: labels, ExposedPorts: network.PortSet{network.MustParsePort("80/tcp"): {}}},
			NetworkSettings: &container.NetworkSettings{Networks: eps},
		}
	}
	optIn := map[string]string{TargetLabel: "true"}
	tests := []struct {
		name       string
		c          container.InspectResponse
		imageLabel string
		wantOptIn  bool
		want       []Endpoint
	}{
		{name: "bridge", c: base(map[string]*network.EndpointSettings{"app_default": ep("0123456789abcdef", "172.20.0.5")}, optIn),
			wantOptIn: true, want: []Endpoint{{IP: netip.MustParseAddr("172.20.0.5"), Bridge: "br-0123456789ab"}}},
		{name: "overlay address is never a target", c: base(map[string]*network.EndpointSettings{"a_ingress": ep("overlay00000000a", "10.0.1.5")}, optIn),
			wantOptIn: true},
		{name: "macvlan address is never a target", c: base(map[string]*network.EndpointSettings{"lan": ep("macvlan00000000a", "192.168.1.9")}, optIn),
			wantOptIn: true},
		{name: "static address outside the subnet", c: base(map[string]*network.EndpointSettings{"app_default": ep("0123456789abcdef", "192.168.1.1")}, optIn),
			wantOptIn: true},
		{name: "network that names a LAN bridge", c: base(map[string]*network.EndpointSettings{"sneaky": ep("lanbridge000000a", "192.168.1.10")}, optIn),
			wantOptIn: true},
		{name: "label inherited from the image is no consent", c: base(map[string]*network.EndpointSettings{"app_default": ep("0123456789abcdef", "172.20.0.5")}, optIn),
			imageLabel: "true", want: []Endpoint{{IP: netip.MustParseAddr("172.20.0.5"), Bridge: "br-0123456789ab"}}},
		{name: "no label", c: base(map[string]*network.EndpointSettings{"app_default": ep("0123456789abcdef", "172.20.0.5")}, nil),
			want: []Endpoint{{IP: netip.MustParseAddr("172.20.0.5"), Bridge: "br-0123456789ab"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info, err := DockerResolver{Client: fakeDocker{c: tt.c, nets: nets, imageLabel: tt.imageLabel}, bridgesNIC: func(br string) bool { return br == "vmbr0" }}.Inspect(context.Background(), "web")
			if err != nil {
				t.Fatal(err)
			}
			if info.OptIn != tt.wantOptIn {
				t.Errorf("OptIn = %v, want %v", info.OptIn, tt.wantOptIn)
			}
			if len(info.Endpoints) != len(tt.want) {
				t.Fatalf("endpoints = %v, want %v", info.Endpoints, tt.want)
			}
			for i := range tt.want {
				if info.Endpoints[i] != tt.want[i] {
					t.Errorf("endpoint %d = %v, want %v", i, info.Endpoints[i], tt.want[i])
				}
			}
			if !info.ExposedTCP[80] {
				t.Error("port 80 not seen as exposed")
			}
		})
	}
}
