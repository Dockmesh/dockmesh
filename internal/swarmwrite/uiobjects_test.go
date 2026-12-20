package swarmwrite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

func uiLabels(name, version string) map[string]string {
	return map[string]string{agents.LabelDockmeshObject: agents.ObjectKindUI, agents.LabelDockmeshKey: name, agents.LabelDockmeshVersion: version}
}

func TestObjectCreate(t *testing.T) {
	good := agents.UIObjectCreateReq{Kind: agents.SwarmObjectSecret, Name: "tok_v1", Labels: uiLabels("tok", "1"), Data: []byte("v")}
	tests := []struct {
		name   string
		daemon fakeDaemon
		req    agents.UIObjectCreateReq
		want   string // error part; "" = created
	}{
		{"created", fakeDaemon{}, good, ""},
		{"config", fakeDaemon{}, agents.UIObjectCreateReq{Kind: agents.SwarmObjectConfig, Name: "app.conf_v2", Labels: uiLabels("app.conf", "2"), Data: []byte("x")}, ""},
		{"worker", fakeDaemon{worker: true}, good, "manager"},
		{"name taken by the CLI", fakeDaemon{secrets: []swarm.Secret{{ID: "x", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "tok_v1"}}}}}, good, "exists"},
		{"name taken by an old version", fakeDaemon{secrets: []swarm.Secret{{ID: "x", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "tok_v1", Labels: uiLabels("tok", "1")}}}}}, good, "exists"},
		{"name does not match labels", fakeDaemon{}, agents.UIObjectCreateReq{Kind: agents.SwarmObjectSecret, Name: "other_v1", Labels: uiLabels("tok", "1"), Data: []byte("v")}, "does not match"},
		{"stack labels", fakeDaemon{}, agents.UIObjectCreateReq{Kind: agents.SwarmObjectSecret, Name: "tok_v1", Labels: stackLabels("web", "tok"), Data: []byte("v")}, "labels"},
		{"extra label", fakeDaemon{}, agents.UIObjectCreateReq{Kind: agents.SwarmObjectSecret, Name: "tok_v1",
			Labels: map[string]string{agents.LabelDockmeshObject: agents.ObjectKindUI, agents.LabelDockmeshKey: "tok", agents.LabelDockmeshVersion: "1", "x": "y"}, Data: []byte("v")}, "other labels"},
		{"empty", fakeDaemon{}, agents.UIObjectCreateReq{Kind: agents.SwarmObjectSecret, Name: "tok_v1", Labels: uiLabels("tok", "1")}, "data"},
		{"secret too large", fakeDaemon{}, agents.UIObjectCreateReq{Kind: agents.SwarmObjectSecret, Name: "tok_v1", Labels: uiLabels("tok", "1"), Data: make([]byte, agents.MaxStackObjectBytes+1)}, "data"},
		{"daemon refuses", fakeDaemon{failObject: "tok_v1"}, good, "name conflicts"},
		{"bare name taken", fakeDaemon{secrets: []swarm.Secret{{ID: "x", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "tok"}}}}}, good, "named tok exists"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.daemon
			before := len(f.secrets) + len(f.configs)
			res, err := ObjectCreate(context.Background(), &f, tc.req)
			if tc.want == "" {
				if err != nil || res.Name != tc.req.Name || res.ID == "" {
					t.Fatalf("res %+v err %v", res, err)
				}
				if len(f.secrets)+len(f.configs) != before+1 {
					t.Fatalf("writes %v", f.writes)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
			if len(f.writes) != 0 {
				t.Fatalf("refused create wrote %v", f.writes)
			}
		})
	}
}

func TestObjectRemove(t *testing.T) {
	ui := swarm.Secret{ID: "s1", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "tok_v1", Labels: uiLabels("tok", "1")}}}
	stack := swarm.Secret{ID: "s2", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "web_pw_aaaaaaaa", Labels: stackLabels("web", "pw")}}}
	cli := swarm.Secret{ID: "s3", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "outside"}}}
	using := func(id string, previous bool) swarm.Service {
		spec := swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "api"}, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
			Secrets: []*swarm.SecretReference{{SecretID: id, SecretName: "tok_v1"}},
		}}}
		if previous {
			return swarm.Service{ID: "svc", Spec: swarm.ServiceSpec{Annotations: spec.Annotations, TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{}}}, PreviousSpec: &spec}
		}
		return swarm.Service{ID: "svc", Spec: spec}
	}
	tests := []struct {
		name   string
		daemon fakeDaemon
		req    agents.UIObjectRemoveReq
		want   string // error part
		action string
	}{
		{"removed", fakeDaemon{secrets: []swarm.Secret{ui}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s1", Name: "tok_v1"}, "", agents.SwarmActionRemoved},
		{"already gone", fakeDaemon{}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s1", Name: "tok_v1"}, "", agents.SwarmActionMissing},
		{"same name, other id", fakeDaemon{secrets: []swarm.Secret{ui}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "other", Name: "tok_v1"}, "", agents.SwarmActionMissing},
		{"stack object", fakeDaemon{secrets: []swarm.Secret{stack}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s2", Name: "web_pw_aaaaaaaa"}, "not created on the cluster page", ""},
		{"created outside", fakeDaemon{secrets: []swarm.Secret{cli}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s3", Name: "outside"}, "not created on the cluster page", ""},
		{"in use", fakeDaemon{secrets: []swarm.Secret{ui}, services: []swarm.Service{using("s1", false)}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s1", Name: "tok_v1"}, "in use by 1 service", ""},
		{"in use by previous spec", fakeDaemon{secrets: []swarm.Secret{ui}, services: []swarm.Service{using("s1", true)}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s1", Name: "tok_v1"}, "in use by 1 service", ""},
		{"bad id", fakeDaemon{}, agents.UIObjectRemoveReq{Kind: "secret", ID: "", Name: "tok_v1"}, "invalid", ""},
		{"worker", fakeDaemon{worker: true, secrets: []swarm.Secret{ui}}, agents.UIObjectRemoveReq{Kind: "secret", ID: "s1", Name: "tok_v1"}, "manager", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.daemon
			res, err := ObjectRemove(context.Background(), &f, tc.req)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err %v, want %q", err, tc.want)
				}
				if len(f.writes) != 0 {
					t.Fatalf("refused remove wrote %v", f.writes)
				}
				return
			}
			if err != nil || res.Result.Action != tc.action {
				t.Fatalf("res %+v err %v", res, err)
			}
			if tc.action == agents.SwarmActionRemoved && !slices.Equal(f.writes, []string{"secretrm s1"}) {
				t.Fatalf("writes %v", f.writes)
			}
		})
	}
}

func TestUIObjectNames(t *testing.T) {
	tests := []struct {
		swarmName, name string
		want            bool
	}{
		{"tok", "tok", true},
		{"tok_v1", "tok", true},
		{"tok_v12", "tok", true},
		{"tok_v0", "tok", false},
		{"tok_v1x", "tok", false},
		{"tok2_v1", "tok", false},
		{"web_tok_v1", "tok", false},
	}
	for _, tc := range tests {
		if got := agents.IsUIObjectVersionOf(tc.swarmName, tc.name); got != tc.want {
			t.Errorf("IsUIObjectVersionOf(%q, %q) = %v", tc.swarmName, tc.name, got)
		}
	}
	for name, want := range map[string]bool{"tok": true, "app.conf": true, "tok_v1": false, "tok_v": true, "-x": false, strings.Repeat("a", agents.MaxUIObjectName+1): false} {
		if got := agents.ValidUIObjectName(name); got != want {
			t.Errorf("ValidUIObjectName(%q) = %v", name, got)
		}
	}
	if errors.Is(agents.ValidateUIObjectCreate(agents.UIObjectCreateReq{}), agents.ErrSwarmWriteRefused) != true {
		t.Error("empty create not refused")
	}
}
