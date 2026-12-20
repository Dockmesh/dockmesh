package swarmread

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// objDaemon is fakeDaemon with secrets and configs.
type objDaemon struct {
	*fakeDaemon
	secrets []swarm.Secret
	configs []swarm.Config
}

func (f *objDaemon) SecretList(context.Context, client.SecretListOptions) (client.SecretListResult, error) {
	return client.SecretListResult{Items: f.secrets}, nil
}

func (f *objDaemon) ConfigList(context.Context, client.ConfigListOptions) (client.ConfigListResult, error) {
	return client.ConfigListResult{Items: f.configs}, nil
}

// ConfigInspect resolves names and id prefixes, as dockerd does.
func (f *objDaemon) ConfigInspect(_ context.Context, id string, _ client.ConfigInspectOptions) (client.ConfigInspectResult, error) {
	for _, c := range f.configs {
		if c.ID == id || c.Spec.Name == id || strings.HasPrefix(c.ID, id) {
			return client.ConfigInspectResult{Config: c}, nil
		}
	}
	return client.ConfigInspectResult{}, cerrdefs.ErrNotFound
}

var (
	secretID = strings.Repeat("s", 25)
	configID = strings.Repeat("c", 25)
)

func newObjDaemon(state swarm.LocalNodeState, control bool) *objDaemon {
	return &objDaemon{
		fakeDaemon: &fakeDaemon{state: state, control: control, service: secretService()},
		secrets: []swarm.Secret{{ID: secretID, Spec: swarm.SecretSpec{
			Annotations: swarm.Annotations{Name: "db_pw"}, Data: []byte("hunter2-secret-value"),
		}}},
		configs: []swarm.Config{{ID: configID, Spec: swarm.ConfigSpec{
			Annotations: swarm.Annotations{Name: "app.conf"}, Data: []byte("config-body-value"),
		}}},
	}
}

func TestObjectsNeedManager(t *testing.T) {
	for _, st := range []struct {
		state   swarm.LocalNodeState
		control bool
	}{{swarm.LocalNodeStateInactive, false}, {swarm.LocalNodeStateActive, false}} {
		d := newObjDaemon(st.state, st.control)
		if _, err := Objects(context.Background(), d, agents.FrameReqSwarmObjects, nil); !errors.Is(err, agents.ErrNotSwarmManager) {
			t.Errorf("%v/%v: %v", st.state, st.control, err)
		}
	}
}

// The list never carries data, not even a config's, which dockerd
// returns in a list.
func TestObjectsListWithoutData(t *testing.T) {
	d := newObjDaemon(swarm.LocalNodeStateActive, true)
	out, err := Objects(context.Background(), d, agents.FrameReqSwarmObjects, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "hunter2") || strings.Contains(string(b), "config-body") || strings.Contains(string(b), "Y29uZmln") {
		t.Fatalf("data in the list: %s", b)
	}
	resp := out.(agents.SwarmObjectsResp)
	if len(resp.Secrets) != 1 || len(resp.Configs) != 1 {
		t.Fatalf("%+v", resp)
	}
}

func TestConfigContentByExactID(t *testing.T) {
	d := newObjDaemon(swarm.LocalNodeStateActive, true)
	read := func(id string) (any, error) {
		p, _ := json.Marshal(agents.SwarmConfigContentReq{ID: id})
		return Objects(context.Background(), d, agents.FrameReqSwarmConfigContent, p)
	}
	out, err := read(configID)
	if err != nil {
		t.Fatal(err)
	}
	if c := out.(agents.SwarmConfigContentResp); string(c.Data) != "config-body-value" || c.Name != "app.conf" {
		t.Fatalf("%+v", c)
	}
	// A prefix or a secret's id must not resolve to some other object.
	for _, id := range []string{configID[:12], secretID, "app.conf", "../x", ""} {
		if _, err := read(id); err == nil {
			t.Errorf("%q answered", id)
		}
	}
}
