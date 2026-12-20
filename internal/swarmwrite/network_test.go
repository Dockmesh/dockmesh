package swarmwrite

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

type netCli struct {
	worker   bool
	nets     []network.Inspect
	created  []client.NetworkCreateOptions
	names    []string
	removed  []string
	listName string
}

func (c *netCli) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	var r client.SystemInfoResult
	r.Info.Swarm.LocalNodeState = swarm.LocalNodeStateActive
	r.Info.Swarm.ControlAvailable = !c.worker
	return r, nil
}

// NetworkList matches names by substring, as the daemon's name filter does.
func (c *netCli) NetworkList(_ context.Context, o client.NetworkListOptions) (client.NetworkListResult, error) {
	var out client.NetworkListResult
	for _, n := range c.nets {
		if strings.Contains(n.Name, c.listName) {
			out.Items = append(out.Items, network.Summary{Network: n.Network})
		}
	}
	return out, nil
}

func (c *netCli) NetworkInspect(_ context.Context, id string, _ client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	for _, n := range c.nets {
		if n.ID == id {
			return client.NetworkInspectResult{Network: n}, nil
		}
	}
	return client.NetworkInspectResult{}, cerrdefs.ErrNotFound
}

func (c *netCli) NetworkCreate(_ context.Context, name string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	c.names = append(c.names, name)
	c.created = append(c.created, o)
	c.nets = append(c.nets, overlay(strings.Repeat("a", 25), name, o.Labels))
	return client.NetworkCreateResult{ID: strings.Repeat("a", 25)}, nil
}

func (c *netCli) NetworkRemove(_ context.Context, id string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	c.removed = append(c.removed, id)
	return client.NetworkRemoveResult{}, nil
}

func overlay(id, name string, labels map[string]string) network.Inspect {
	return network.Inspect{Network: network.Network{ID: id, Name: name, Driver: "overlay", Scope: "swarm", Labels: labels}}
}

func createReq() agents.SwarmNetworkCreateReq {
	return agents.SwarmNetworkCreateReq{
		Name: "shared", Encrypted: true, Subnet: "10.30.0.0/24", Gateway: "10.30.0.1",
		Labels: map[string]string{agents.LabelDockmeshNetwork: "u1", "team": "web"},
	}
}

func TestNetworkCreateBuildsOnlyAnOverlay(t *testing.T) {
	c := &netCli{}
	res, err := NetworkCreate(context.Background(), c, createReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "shared" || len(c.created) != 1 || c.names[0] != "shared" {
		t.Fatalf("res %+v names %v", res, c.names)
	}
	o := c.created[0]
	if o.Driver != "overlay" || o.Scope != "swarm" || o.Attachable || o.Internal || o.Ingress || o.ConfigOnly || o.ConfigFrom != "" {
		t.Fatalf("options %+v", o)
	}
	if _, ok := o.Options["encrypted"]; !ok || len(o.Options) != 1 {
		t.Fatalf("driver options %v", o.Options)
	}
	if o.IPAM == nil || len(o.IPAM.Config) != 1 || o.IPAM.Config[0].Subnet != netip.MustParsePrefix("10.30.0.0/24") || o.IPAM.Config[0].Gateway != netip.MustParseAddr("10.30.0.1") {
		t.Fatalf("ipam %+v", o.IPAM)
	}
	if o.Labels["team"] != "web" || o.Labels[agents.LabelDockmeshNetwork] != "u1" {
		t.Fatalf("labels %v", o.Labels)
	}

	plain := createReq()
	plain.Encrypted, plain.Subnet, plain.Gateway = false, "", ""
	if _, err := NetworkCreate(context.Background(), c, plain); err == nil {
		t.Fatal("second create of the same name passed")
	}
	c.nets = nil
	if _, err := NetworkCreate(context.Background(), c, plain); err != nil {
		t.Fatal(err)
	}
	if o := c.created[len(c.created)-1]; o.Options != nil || o.IPAM != nil {
		t.Fatalf("plain network got %+v", o)
	}
}

func TestNetworkCreateRefusals(t *testing.T) {
	c := &netCli{nets: []network.Inspect{overlay("x1", "shared", nil)}}
	if _, err := NetworkCreate(context.Background(), c, createReq()); !errors.Is(err, agents.ErrSwarmWriteRefused) {
		t.Fatalf("existing name: %v", err)
	}
	c = &netCli{nets: []network.Inspect{overlay("x1", "shared-2", nil)}, listName: "shared"}
	if _, err := NetworkCreate(context.Background(), c, createReq()); err != nil {
		t.Fatalf("a longer name with the same prefix is no clash: %v", err)
	}
	if _, err := NetworkCreate(context.Background(), &netCli{worker: true}, createReq()); !errors.Is(err, agents.ErrNotSwarmManager) {
		t.Fatalf("worker: %v", err)
	}
	bad := createReq()
	bad.Labels = map[string]string{"team": "web"}
	if _, err := NetworkCreate(context.Background(), &netCli{}, bad); !errors.Is(err, agents.ErrSwarmWriteRefused) {
		t.Fatalf("without marker: %v", err)
	}
}

func TestNetworkRemoveChecksTheNetwork(t *testing.T) {
	id := func(c byte) string { return strings.Repeat(string(c), 25) }
	ingress := overlay(id('i'), "ingress", nil)
	ingress.Ingress = true
	local := network.Inspect{Network: network.Network{ID: id('l'), Name: "lan", Driver: "bridge", Scope: "local"}}
	c := &netCli{nets: []network.Inspect{
		overlay(id('a'), "shared", map[string]string{agents.LabelDockmeshNetwork: "u1"}),
		overlay(id('s'), "app_default", map[string]string{agents.LabelStackNamespace: "app"}),
		ingress, local,
	}}
	for _, tc := range []struct {
		req agents.SwarmNetworkRemoveReq
		ok  bool
	}{
		{agents.SwarmNetworkRemoveReq{ID: id('a'), Name: "other"}, false},
		{agents.SwarmNetworkRemoveReq{ID: id('s'), Name: "app_default"}, false},
		{agents.SwarmNetworkRemoveReq{ID: id('i'), Name: "ingress"}, false},
		{agents.SwarmNetworkRemoveReq{ID: id('l'), Name: "lan"}, false},
		{agents.SwarmNetworkRemoveReq{ID: id('z'), Name: "gone"}, false},
		{agents.SwarmNetworkRemoveReq{ID: "short", Name: "shared"}, false},
		{agents.SwarmNetworkRemoveReq{ID: id('a'), Name: "shared"}, true},
	} {
		_, err := NetworkRemove(context.Background(), c, tc.req)
		if tc.ok != (err == nil) {
			t.Errorf("%+v: %v", tc.req, err)
		}
		if !tc.ok && !errors.Is(err, agents.ErrSwarmWriteRefused) {
			t.Errorf("%+v: not a refusal: %v", tc.req, err)
		}
	}
	if len(c.removed) != 1 || c.removed[0] != id('a') {
		t.Fatalf("removed %v", c.removed)
	}
}
