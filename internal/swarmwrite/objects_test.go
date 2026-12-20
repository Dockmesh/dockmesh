package swarmwrite

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
)

func stackLabels(stack, key string) map[string]string {
	return map[string]string{
		agents.LabelStackNamespace: stack, agents.LabelDockmeshObject: agents.ObjectKindStack, agents.LabelDockmeshKey: key,
	}
}

// objectReq is deployReq("app") with app using stack secret pw and stack
// config conf.
func objectReq() agents.SwarmDeployReq {
	r := deployReq("app")
	r.Objects = []agents.SwarmObjectWrite{
		{Kind: agents.SwarmObjectSecret, Name: "web_pw_0badc0de", Labels: stackLabels("web", "pw"), Data: []byte("s3cret")},
		{Kind: agents.SwarmObjectConfig, Name: "web_conf_12345678", Labels: stackLabels("web", "conf"), Data: []byte("listen 80")},
	}
	cs := r.Services[0].Spec.TaskTemplate.ContainerSpec
	cs.Secrets = []*swarm.SecretReference{{SecretName: "web_pw_0badc0de", File: &swarm.SecretReferenceFileTarget{Name: "pw"}}}
	cs.Configs = []*swarm.ConfigReference{{ConfigName: "web_conf_12345678", File: &swarm.ConfigReferenceFileTarget{Name: "/etc/app.conf"}}}
	return r
}

func TestDeployStackObjects(t *testing.T) {
	tests := []struct {
		name    string
		daemon  fakeDaemon
		wantErr string
		writes  []string
		check   func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp)
	}{
		{
			name:   "missing objects are created before the services and referenced by id",
			writes: []string{"netcreate web_default", "secretcreate web_pw_0badc0de", "configcreate web_conf_12345678", "create web_app"},
			check: func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp) {
				cs := f.creates[0].Spec.TaskTemplate.ContainerSpec
				if cs.Secrets[0].SecretID != "sec-web_pw_0badc0de" || cs.Configs[0].ConfigID != "cfg-web_conf_12345678" {
					t.Errorf("refs %+v %+v", cs.Secrets[0], cs.Configs[0])
				}
				if len(resp.Secrets) != 1 || resp.Secrets[0].Action != agents.SwarmActionCreated || len(resp.Configs) != 1 {
					t.Errorf("resp %+v", resp)
				}
				if string(f.secrets[0].Spec.Data) != "s3cret" || f.secrets[0].Spec.Labels[agents.LabelDockmeshKey] != "pw" {
					t.Errorf("secret spec %+v", f.secrets[0].Spec)
				}
			},
		},
		{
			name: "an object of the stack with the same name is reused",
			daemon: fakeDaemon{
				secrets: []swarm.Secret{{ID: "s0", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "web_pw_0badc0de", Labels: stackLabels("web", "pw")}}}},
			},
			writes: []string{"netcreate web_default", "configcreate web_conf_12345678", "create web_app"},
			check: func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp) {
				if resp.Secrets[0].Action != agents.SwarmActionExists || resp.Secrets[0].ID != "s0" {
					t.Errorf("secrets %+v", resp.Secrets)
				}
				if id := f.creates[0].Spec.TaskTemplate.ContainerSpec.Secrets[0].SecretID; id != "s0" {
					t.Errorf("secret ref id %q", id)
				}
			},
		},
		{
			name: "a name another stack owns refuses before any write",
			daemon: fakeDaemon{
				secrets: []swarm.Secret{{ID: "s0", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "web_pw_0badc0de", Labels: stackLabels("other", "pw")}}}},
			},
			wantErr: "secret web_pw_0badc0de exists and was not created by Dockmesh for stack web",
		},
		{
			name: "a name the CLI created refuses before any write",
			daemon: fakeDaemon{
				configs: []swarm.Config{{ID: "c0", Spec: swarm.ConfigSpec{Annotations: swarm.Annotations{Name: "web_conf_12345678", Labels: map[string]string{agents.LabelStackNamespace: "web"}}}}},
			},
			wantErr: "config web_conf_12345678 exists and was not created by Dockmesh",
		},
		{
			name:   "a failed create stops before the services",
			daemon: fakeDaemon{failObject: "web_conf_12345678"},
			writes: []string{"netcreate web_default", "secretcreate web_pw_0badc0de"},
			check: func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp) {
				if !strings.Contains(resp.Error, "config web_conf_12345678") || len(resp.Services) != 0 {
					t.Errorf("resp %+v", resp)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.daemon
			resp, err := Deploy(context.Background(), &f, objectReq())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err %v, want %q", err, tc.wantErr)
				}
				if len(f.writes) != 0 {
					t.Fatalf("writes %v after a refusal", f.writes)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.writes, tc.writes) {
				t.Errorf("writes %v, want %v", f.writes, tc.writes)
			}
			if tc.check != nil {
				tc.check(t, &f, resp)
			}
		})
	}
}

func TestDeployExternalStillResolved(t *testing.T) {
	f := fakeDaemon{secrets: []swarm.Secret{{ID: "ext1", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "shared_token"}}}}}
	req := objectReq()
	cs := req.Services[0].Spec.TaskTemplate.ContainerSpec
	cs.Secrets = append(cs.Secrets, &swarm.SecretReference{SecretName: "shared_token", File: &swarm.SecretReferenceFileTarget{Name: "token"}})
	if _, err := Deploy(context.Background(), &f, req); err != nil {
		t.Fatal(err)
	}
	if id := f.creates[0].Spec.TaskTemplate.ContainerSpec.Secrets[1].SecretID; id != "ext1" {
		t.Errorf("external ref id %q", id)
	}

	f = fakeDaemon{}
	req = objectReq()
	cs = req.Services[0].Spec.TaskTemplate.ContainerSpec
	cs.Secrets = append(cs.Secrets, &swarm.SecretReference{SecretName: "shared_token", File: &swarm.SecretReferenceFileTarget{Name: "token"}})
	if _, err := Deploy(context.Background(), &f, req); err == nil || !strings.Contains(err.Error(), "external secret shared_token not found") {
		t.Fatalf("err %v", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("writes %v", f.writes)
	}
}

func TestValidateStackObjects(t *testing.T) {
	tests := []struct {
		name string
		edit func(o *agents.SwarmObjectWrite)
		want string
	}{
		{"kind", func(o *agents.SwarmObjectWrite) { o.Kind = "volume" }, "kind"},
		{"long name", func(o *agents.SwarmObjectWrite) { o.Name = strings.Repeat("a", 65) }, "invalid secret name"},
		{"name ends with a dash", func(o *agents.SwarmObjectWrite) { o.Name = "web_pw-" }, "invalid secret name"},
		{"other stack", func(o *agents.SwarmObjectWrite) { o.Labels = stackLabels("other", "pw") }, "lacks the stack labels"},
		{"no key", func(o *agents.SwarmObjectWrite) { delete(o.Labels, agents.LabelDockmeshKey) }, "lacks the stack labels"},
		{"reserved label", func(o *agents.SwarmObjectWrite) { o.Labels["dockmesh.spec-hash"] = "x" }, "reserved"},
		{"empty", func(o *agents.SwarmObjectWrite) { o.Data = nil }, "data must be"},
		{"too large", func(o *agents.SwarmObjectWrite) { o.Data = make([]byte, agents.MaxStackObjectBytes+1) }, "data must be"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := objectReq()
			tc.edit(&req.Objects[0])
			if err := req.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
	req := objectReq()
	big := make([]byte, agents.MaxStackObjectBytes)
	for i := 0; agents.MaxStackObjectBytes*(i+1) <= agents.MaxStackObjectsBytes+agents.MaxStackObjectBytes; i++ {
		req.Objects = append(req.Objects, agents.SwarmObjectWrite{Kind: agents.SwarmObjectConfig, Name: "web_big" + string(rune('a'+i)) + "_00000000", Labels: stackLabels("web", "big"), Data: big})
	}
	if err := req.Validate(); err == nil || !strings.Contains(err.Error(), "at most 8 MiB") {
		t.Fatalf("too much data in one deploy: %v", err)
	}
	req = objectReq()
	req.Objects = append(req.Objects, req.Objects[0])
	if err := req.Validate(); err == nil || !strings.Contains(err.Error(), "listed twice") {
		t.Fatalf("duplicate: %v", err)
	}
	if err := objectReq().Validate(); err != nil {
		t.Fatalf("valid request: %v", err)
	}
}

func TestRemoveStackObjects(t *testing.T) {
	f := fakeDaemon{
		objBusy: 2,
		secrets: []swarm.Secret{{ID: "s1", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "web_pw_aaaaaaaa", Labels: stackLabels("web", "pw")}}}},
		configs: []swarm.Config{{ID: "c1", Spec: swarm.ConfigSpec{Annotations: swarm.Annotations{Name: "web_conf_bbbbbbbb", Labels: stackLabels("web", "conf")}}}},
	}
	wait := objectRemoveWait
	objectRemoveWait = 0
	t.Cleanup(func() { objectRemoveWait = wait })
	resp, err := Remove(context.Background(), &f, agents.SwarmRemoveReq{
		Stack: "web", Secrets: []string{"web_pw_aaaaaaaa", "web_gone_cccccccc"}, Configs: []string{"web_conf_bbbbbbbb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.writes, []string{"secretrm s1", "configrm c1"}) {
		t.Errorf("writes %v", f.writes)
	}
	if len(resp.Secrets) != 2 || resp.Secrets[0].Action != agents.SwarmActionRemoved || resp.Secrets[1].Action != agents.SwarmActionMissing {
		t.Errorf("secrets %+v", resp.Secrets)
	}

	f = fakeDaemon{secrets: []swarm.Secret{{ID: "x", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "web_pw_aaaaaaaa", Labels: map[string]string{agents.LabelStackNamespace: "web"}}}}}}
	if _, err := Remove(context.Background(), &f, agents.SwarmRemoveReq{Stack: "web", Secrets: []string{"web_pw_aaaaaaaa"}}); err == nil ||
		!strings.Contains(err.Error(), "was not created by Dockmesh") {
		t.Fatalf("CLI secret: err %v", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("writes %v", f.writes)
	}
}

func TestCollectObjects(t *testing.T) {
	secret := func(id, name string, labels map[string]string) swarm.Secret {
		return swarm.Secret{ID: id, Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: name, Labels: labels}}}
	}
	uses := func(ids ...string) *swarm.ServiceSpec {
		cs := &swarm.ContainerSpec{}
		for _, id := range ids {
			cs.Secrets = append(cs.Secrets, &swarm.SecretReference{SecretID: id})
		}
		return &swarm.ServiceSpec{
			Annotations:  swarm.Annotations{Name: "web_app", Labels: map[string]string{agents.LabelStackNamespace: "web"}},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: cs},
		}
	}
	base := func() fakeDaemon {
		return fakeDaemon{
			secrets: []swarm.Secret{
				secret("v1", "web_pw_11111111", stackLabels("web", "pw")),
				secret("v2", "web_pw_22222222", stackLabels("web", "pw")),
				secret("v3", "web_pw_33333333", stackLabels("web", "pw")),
				secret("new", "web_pw_44444444", stackLabels("web", "pw")),
				secret("cli", "web_cli", map[string]string{agents.LabelStackNamespace: "web"}),
				secret("oth", "other_pw_11111111", stackLabels("other", "pw")),
			},
			services: []swarm.Service{{ID: "svc", Spec: *uses("v3"), PreviousSpec: uses("v2")}},
		}
	}
	tests := []struct {
		name    string
		edit    func(f *fakeDaemon)
		keep    []string
		writes  []string
		busy    string
		removed []string
	}{
		{
			name:    "only versions no spec names are removed",
			keep:    []string{"web_pw_44444444"},
			writes:  []string{"secretrm v1"},
			removed: []string{"web_pw_11111111"},
		},
		{
			name:    "without keep the not yet used version goes too",
			writes:  []string{"secretrm v1", "secretrm new"},
			removed: []string{"web_pw_11111111", "web_pw_44444444"},
		},
		{
			name: "a service of another stack using a version keeps it",
			edit: func(f *fakeDaemon) {
				f.services = append(f.services, swarm.Service{ID: "o", Spec: swarm.ServiceSpec{
					Annotations:  swarm.Annotations{Name: "other_app"},
					TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Secrets: []*swarm.SecretReference{{SecretID: "v1"}}}},
				}})
			},
			keep:   []string{"web_pw_44444444"},
			writes: nil,
		},
		{
			name: "nothing is removed while a service of the stack rolls out",
			edit: func(f *fakeDaemon) {
				f.services[0].UpdateStatus = &swarm.UpdateStatus{State: swarm.UpdateStateUpdating}
			},
			busy: "web_app",
		},
		{
			name: "a paused rollback keeps everything",
			edit: func(f *fakeDaemon) {
				f.services[0].UpdateStatus = &swarm.UpdateStatus{State: swarm.UpdateStateRollbackPaused}
			},
			busy: "web_app",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := base()
			if tc.edit != nil {
				tc.edit(&f)
			}
			resp, err := CollectObjects(context.Background(), &f, agents.SwarmObjectsGCReq{Stack: "web", Keep: tc.keep})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(f.writes, tc.writes) {
				t.Errorf("writes %v, want %v", f.writes, tc.writes)
			}
			if resp.Busy != tc.busy {
				t.Errorf("busy %q, want %q", resp.Busy, tc.busy)
			}
			var removed []string
			for _, r := range resp.Secrets {
				removed = append(removed, r.Name)
			}
			if !slices.Equal(removed, tc.removed) {
				t.Errorf("removed %v, want %v", removed, tc.removed)
			}
		})
	}
	f := fakeDaemon{worker: true}
	if _, err := CollectObjects(context.Background(), &f, agents.SwarmObjectsGCReq{Stack: "web"}); err == nil {
		t.Error("collect on a worker: no error")
	}
}

func TestStackObjectLogValue(t *testing.T) {
	o := agents.SwarmObjectWrite{Kind: agents.SwarmObjectSecret, Name: "web_pw_0badc0de", Data: []byte("s3cret-value")}
	for _, s := range []string{o.LogValue().String(), o.String(), o.GoString()} {
		if strings.Contains(s, "s3cret") {
			t.Errorf("%q carries the data", s)
		}
	}
}
