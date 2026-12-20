package swarmwrite

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

func uiSecret(id, name, key, version string) swarm.Secret {
	return swarm.Secret{ID: id, Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: name, Labels: uiLabels(key, version)}}}
}

func refsService(id, name string, labels map[string]string, state swarm.UpdateState, refs ...*swarm.SecretReference) swarm.Service {
	s := swarm.Service{ID: id, Spec: swarm.ServiceSpec{
		Annotations:  swarm.Annotations{Name: name, Labels: labels},
		TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "nginx", Secrets: refs}},
	}}
	s.Version.Index = 7
	if state != "" {
		s.UpdateStatus = &swarm.UpdateStatus{State: state}
	}
	return s
}

func secretRef(id, name, target string) *swarm.SecretReference {
	return &swarm.SecretReference{SecretID: id, SecretName: name, File: &swarm.SecretReferenceFileTarget{Name: target, UID: "1000", GID: "1000", Mode: os.FileMode(0o400)}}
}

func TestSwitchRefs(t *testing.T) {
	hash := strings.Repeat("a", 64)
	newHash := strings.Repeat("b", 64)
	stackLabels := map[string]string{agents.LabelStackNamespace: "sec", agents.LabelSpecHash: hash}
	objects := []swarm.Secret{
		uiSecret("v1", "tok_v1", "tok", "1"), uiSecret("v2", "tok_v2", "tok", "2"),
		{ID: "other", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "db_pw"}}},
		{ID: "fake", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "tok_v9"}}},
	}
	stackReq := agents.SwarmServiceRefsReq{Kind: agents.SwarmObjectSecret, Key: "tok", ServiceID: "s1", Service: "sec_api", Stack: "sec",
		Version: 7, SpecHash: newHash, FromIDs: []string{"v1"}, ToID: "v2", ToName: "tok_v2"}
	outsideReq := stackReq
	outsideReq.Service, outsideReq.Stack, outsideReq.Version, outsideReq.SpecHash = "tools", "", 0, ""
	tests := []struct {
		name    string
		svc     swarm.Service
		req     agents.SwarmServiceRefsReq
		action  string
		wantErr string
	}{
		{"stack service", refsService("s1", "sec_api", stackLabels, "", secretRef("v1", "tok_v1", "tok"), secretRef("other", "db_pw", "db_pw")), stackReq, agents.SwarmActionUpdated, ""},
		{"outside service", refsService("s1", "tools", nil, "", secretRef("v1", "tok_v1", "/run/tok")), outsideReq, agents.SwarmActionUpdated, ""},
		{"already switched", refsService("s1", "sec_api", stackLabels, "", secretRef("v2", "tok_v2", "tok")), stackReq, agents.SwarmActionUnchanged, ""},
		{"updating", refsService("s1", "sec_api", stackLabels, swarm.UpdateStateUpdating, secretRef("v1", "tok_v1", "tok")), stackReq, agents.SwarmActionBusy, ""},
		{"changed since the hash", func() swarm.Service {
			s := refsService("s1", "sec_api", stackLabels, "", secretRef("v1", "tok_v1", "tok"))
			s.Version.Index = 8
			return s
		}(), stackReq, agents.SwarmActionBusy, ""},
		{"replaced service", refsService("s9", "sec_api", stackLabels, "", secretRef("v1", "tok_v1", "tok")), stackReq, "", "gone or was replaced"},
		{"stack service sent as outside", refsService("s1", "tools", stackLabels, "", secretRef("v1", "tok_v1", "tok")), outsideReq, "", "Dockmesh stack"},
		{"outside service sent as stack", refsService("s1", "sec_api", nil, "", secretRef("v1", "tok_v1", "tok")), stackReq, "", "not deployed by Dockmesh"},
		{"target not ours", refsService("s1", "sec_api", stackLabels, "", secretRef("v1", "tok_v1", "tok")),
			func() agents.SwarmServiceRefsReq { r := stackReq; r.ToID, r.ToName = "fake", "tok_v9"; return r }(), "", "not in the Swarm"},
		{"old id of another secret", refsService("s1", "sec_api", stackLabels, "", secretRef("other", "db_pw", "db_pw")),
			func() agents.SwarmServiceRefsReq { r := stackReq; r.FromIDs = []string{"other"}; return r }(), agents.SwarmActionUnchanged, ""},
		{"old id of an unlabelled object named like a version", refsService("s1", "sec_api", stackLabels, "", secretRef("fake", "tok_v9", "tok")),
			func() agents.SwarmServiceRefsReq { r := stackReq; r.FromIDs = []string{"fake"}; return r }(), agents.SwarmActionUnchanged, ""},
		{"hash without stack", refsService("s1", "tools", nil, "", secretRef("v1", "tok_v1", "tok")),
			func() agents.SwarmServiceRefsReq { r := outsideReq; r.SpecHash = newHash; return r }(), "", "invalid spec hash"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := fakeDaemon{secrets: objects, services: []swarm.Service{tc.svc}}
			res, err := SwitchRefs(context.Background(), &f, tc.req)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want %q", err, tc.wantErr)
				}
				if len(f.updates) != 0 {
					t.Fatalf("refused switch updated %v", f.writes)
				}
				return
			}
			if err != nil || res.Action != tc.action {
				t.Fatalf("res %+v err %v, want %s", res, err, tc.action)
			}
			if tc.action != agents.SwarmActionUpdated {
				if len(f.updates) != 0 {
					t.Fatalf("%s updated %v", tc.action, f.writes)
				}
				return
			}
			if len(f.updates) != 1 {
				t.Fatalf("updates %v", f.writes)
			}
			u := f.updates[0]
			if u.Version.Index != tc.svc.Version.Index {
				t.Fatalf("update version %d, want %d", u.Version.Index, tc.svc.Version.Index)
			}
			before := tc.svc.Spec.TaskTemplate.ContainerSpec.Secrets
			after := u.Spec.TaskTemplate.ContainerSpec.Secrets
			if len(after) != len(before) {
				t.Fatalf("refs %d, want %d", len(after), len(before))
			}
			for i, r := range after {
				if before[i].SecretID == "v1" {
					if r.SecretID != "v2" || r.SecretName != "tok_v2" || *r.File != *before[i].File {
						t.Fatalf("switched ref %+v file %+v, want v2 with %+v", r, r.File, before[i].File)
					}
				} else if *r != *before[i] {
					t.Fatalf("other ref changed: %+v", r)
				}
			}
			if before[0].SecretID != "v1" {
				t.Fatal("the original spec was changed in place")
			}
			wantLabel := tc.svc.Spec.Labels[agents.LabelSpecHash]
			if tc.req.SpecHash != "" {
				wantLabel = tc.req.SpecHash
			}
			if got := u.Spec.Labels[agents.LabelSpecHash]; got != wantLabel {
				t.Fatalf("spec hash %q, want %q", got, wantLabel)
			}
			if tc.svc.Spec.Labels[agents.LabelSpecHash] != "" && tc.svc.Spec.Labels[agents.LabelSpecHash] != hash {
				t.Fatal("the service's labels were changed in place")
			}
		})
	}
}

func TestSwitchRefsWorker(t *testing.T) {
	f := fakeDaemon{worker: true}
	req := agents.SwarmServiceRefsReq{Kind: agents.SwarmObjectSecret, Key: "tok", ServiceID: "s1", Service: "tools", FromIDs: []string{"v1"}, ToID: "v2", ToName: "tok_v2"}
	if _, err := SwitchRefs(context.Background(), &f, req); err == nil {
		t.Fatal("a worker switched a service")
	}
}

func TestSwitchedSpecConfigs(t *testing.T) {
	spec := swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Configs: []*swarm.ConfigReference{
		{ConfigID: "c1", ConfigName: "site_v1", File: &swarm.ConfigReferenceFileTarget{Name: "/etc/site.conf", Mode: 0o444}},
		{ConfigID: "c9", ConfigName: "other"},
	}}}}
	got, changed := SwitchedSpec(spec, agents.SwarmObjectConfig, map[string]bool{"c1": true}, "c2", "site_v2")
	if !changed {
		t.Fatal("not changed")
	}
	refs := got.TaskTemplate.ContainerSpec.Configs
	if refs[0].ConfigID != "c2" || refs[0].ConfigName != "site_v2" || refs[0].File.Name != "/etc/site.conf" || refs[0].File.Mode != 0o444 || refs[1].ConfigID != "c9" {
		t.Fatalf("refs %+v %+v", refs[0], refs[1])
	}
	if spec.TaskTemplate.ContainerSpec.Configs[0].ConfigID != "c1" {
		t.Fatal("original changed")
	}
	if _, changed := SwitchedSpec(spec, agents.SwarmObjectSecret, map[string]bool{"c1": true}, "c2", "site_v2"); changed {
		t.Fatal("a config id switched a secret")
	}
}
