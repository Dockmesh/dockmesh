package swarmwrite

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
)

const hash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeDaemon struct {
	worker     bool
	services   []swarm.Service
	networks   []network.Summary
	failCreate string
	cutOff     bool
	secrets    []swarm.Secret
	configs    []swarm.Config
	objBusy    int
	failObject string
	netBusy    int
	writes     []string
	updates    []client.ServiceUpdateOptions
	creates    []client.ServiceCreateOptions
}

func (f *fakeDaemon) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	sw := swarm.Info{LocalNodeState: swarm.LocalNodeStateActive, ControlAvailable: !f.worker}
	return client.SystemInfoResult{Info: system.Info{Swarm: sw}}, nil
}

func prefixed(f client.Filters, name string) bool {
	if len(f.Clone()["name"]) == 0 {
		return true
	}
	for n := range f.Clone()["name"] {
		if strings.HasPrefix(name, n) {
			return true
		}
	}
	return false
}

func (f *fakeDaemon) ServiceList(_ context.Context, o client.ServiceListOptions) (client.ServiceListResult, error) {
	var out []swarm.Service
	for _, s := range f.services {
		if prefixed(o.Filters, s.Spec.Name) {
			out = append(out, s)
		}
	}
	return client.ServiceListResult{Items: out}, nil
}

// labelled reports whether labels carry every key=value label filter of f.
func labelled(f client.Filters, labels map[string]string) bool {
	for kv := range f.Clone()["label"] {
		k, v, _ := strings.Cut(kv, "=")
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (f *fakeDaemon) SecretList(_ context.Context, o client.SecretListOptions) (client.SecretListResult, error) {
	var out []swarm.Secret
	for _, s := range f.secrets {
		if prefixed(o.Filters, s.Spec.Name) && labelled(o.Filters, s.Spec.Labels) {
			out = append(out, s)
		}
	}
	return client.SecretListResult{Items: out}, nil
}

func (f *fakeDaemon) ConfigList(_ context.Context, o client.ConfigListOptions) (client.ConfigListResult, error) {
	var out []swarm.Config
	for _, c := range f.configs {
		if prefixed(o.Filters, c.Spec.Name) && labelled(o.Filters, c.Spec.Labels) {
			out = append(out, c)
		}
	}
	return client.ConfigListResult{Items: out}, nil
}

func (f *fakeDaemon) SecretCreate(_ context.Context, o client.SecretCreateOptions) (client.SecretCreateResult, error) {
	if o.Spec.Name == f.failObject {
		return client.SecretCreateResult{}, errors.New("rpc error: name conflicts")
	}
	f.writes = append(f.writes, "secretcreate "+o.Spec.Name)
	f.secrets = append(f.secrets, swarm.Secret{ID: "sec-" + o.Spec.Name, Spec: o.Spec})
	return client.SecretCreateResult{ID: "sec-" + o.Spec.Name}, nil
}

func (f *fakeDaemon) ConfigCreate(_ context.Context, o client.ConfigCreateOptions) (client.ConfigCreateResult, error) {
	if o.Spec.Name == f.failObject {
		return client.ConfigCreateResult{}, errors.New("rpc error: name conflicts")
	}
	f.writes = append(f.writes, "configcreate "+o.Spec.Name)
	f.configs = append(f.configs, swarm.Config{ID: "cfg-" + o.Spec.Name, Spec: o.Spec})
	return client.ConfigCreateResult{ID: "cfg-" + o.Spec.Name}, nil
}

func (f *fakeDaemon) SecretRemove(_ context.Context, id string, _ client.SecretRemoveOptions) (client.SecretRemoveResult, error) {
	if f.objBusy > 0 {
		f.objBusy--
		return client.SecretRemoveResult{}, errors.New("secret is in use by the following service")
	}
	f.writes = append(f.writes, "secretrm "+id)
	return client.SecretRemoveResult{}, nil
}

func (f *fakeDaemon) ConfigRemove(_ context.Context, id string, _ client.ConfigRemoveOptions) (client.ConfigRemoveResult, error) {
	if f.objBusy > 0 {
		f.objBusy--
		return client.ConfigRemoveResult{}, errors.New("config is in use by the following service")
	}
	f.writes = append(f.writes, "configrm "+id)
	return client.ConfigRemoveResult{}, nil
}

func (f *fakeDaemon) ServiceCreate(ctx context.Context, o client.ServiceCreateOptions) (client.ServiceCreateResult, error) {
	if f.cutOff {
		<-ctx.Done()
		return client.ServiceCreateResult{}, ctx.Err()
	}
	if o.Spec.Name == f.failCreate {
		return client.ServiceCreateResult{}, errors.New("no such image")
	}
	f.writes = append(f.writes, "create "+o.Spec.Name)
	f.creates = append(f.creates, o)
	return client.ServiceCreateResult{ID: "id-" + o.Spec.Name}, nil
}

func (f *fakeDaemon) ServiceUpdate(_ context.Context, id string, o client.ServiceUpdateOptions) (client.ServiceUpdateResult, error) {
	f.writes = append(f.writes, "update "+id)
	f.updates = append(f.updates, o)
	return client.ServiceUpdateResult{}, nil
}

func (f *fakeDaemon) ServiceRemove(_ context.Context, id string, _ client.ServiceRemoveOptions) (client.ServiceRemoveResult, error) {
	f.writes = append(f.writes, "rm "+id)
	return client.ServiceRemoveResult{}, nil
}

func (f *fakeDaemon) NetworkList(_ context.Context, o client.NetworkListOptions) (client.NetworkListResult, error) {
	var out []network.Summary
	for _, n := range f.networks {
		if prefixed(o.Filters, n.Name) {
			out = append(out, n)
		}
	}
	return client.NetworkListResult{Items: out}, nil
}

func (f *fakeDaemon) NetworkCreate(_ context.Context, name string, o client.NetworkCreateOptions) (client.NetworkCreateResult, error) {
	if o.Scope != "swarm" || o.Labels[agents.LabelStackNamespace] == "" {
		return client.NetworkCreateResult{}, errors.New("bad create")
	}
	f.writes = append(f.writes, "netcreate "+name)
	return client.NetworkCreateResult{ID: "net-" + name}, nil
}

func (f *fakeDaemon) NetworkRemove(_ context.Context, id string, _ client.NetworkRemoveOptions) (client.NetworkRemoveResult, error) {
	if f.netBusy > 0 {
		f.netBusy--
		return client.NetworkRemoveResult{}, errors.New("network has active endpoints")
	}
	if id == "gone" {
		return client.NetworkRemoveResult{}, cerrdefs.ErrNotFound
	}
	f.writes = append(f.writes, "netrm "+id)
	return client.NetworkRemoveResult{}, nil
}

func svcSpec(stack, name string) swarm.ServiceSpec {
	return swarm.ServiceSpec{
		Annotations: swarm.Annotations{
			Name:   stack + "_" + name,
			Labels: map[string]string{agents.LabelStackNamespace: stack, agents.LabelSpecHash: hash},
		},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{
				Image:      "nginx:1",
				Labels:     map[string]string{agents.LabelStackNamespace: stack},
				Privileges: &swarm.Privileges{},
			},
			Networks: []swarm.NetworkAttachmentConfig{{Target: stack + "_default"}},
		},
		Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{}},
	}
}

func deployReq(services ...string) agents.SwarmDeployReq {
	const stack = "web"
	r := agents.SwarmDeployReq{
		Stack: stack,
		Networks: []network.CreateRequest{{
			Name: stack + "_default", Driver: "overlay",
			Labels: map[string]string{agents.LabelStackNamespace: stack, agents.LabelDockmeshStack: stack},
		}},
	}
	for _, s := range services {
		r.Services = append(r.Services, agents.SwarmServiceWrite{Spec: svcSpec(stack, s), RegistryAuth: "auth"})
	}
	return r
}

func ptr[T any](v T) *T { return &v }

func TestDeploy(t *testing.T) {
	own := map[string]string{agents.LabelStackNamespace: "web", agents.LabelDockmeshStack: "web"}
	ownSvc := map[string]string{agents.LabelStackNamespace: "web", agents.LabelSpecHash: hash}
	cli := map[string]string{agents.LabelStackNamespace: "web"}
	other := map[string]string{agents.LabelStackNamespace: "other", agents.LabelDockmeshStack: "other"}
	tests := []struct {
		name    string
		daemon  fakeDaemon
		req     func() agents.SwarmDeployReq
		wantErr string
		writes  []string
		check   func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp)
	}{
		{
			name:   "fresh stack creates network then services",
			req:    func() agents.SwarmDeployReq { return deployReq("app", "db") },
			writes: []string{"netcreate web_default", "create web_app", "create web_db"},
			check: func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp) {
				if !f.creates[0].QueryRegistry || f.creates[0].EncodedRegistryAuth != "auth" {
					t.Errorf("create options %+v: want digest pinning and registry auth", f.creates[0])
				}
				if resp.Error != "" || len(resp.Services) != 2 || resp.Services[0].Action != agents.SwarmActionCreated {
					t.Errorf("resp %+v", resp)
				}
			},
		},
		{
			name: "existing service is updated with its version, replicas kept",
			daemon: fakeDaemon{
				networks: []network.Summary{{Network: network.Network{Name: "web_default", ID: "n1", Driver: "overlay", Scope: "swarm", Labels: own}}},
				services: []swarm.Service{{
					ID: "s1", Meta: swarm.Meta{Version: swarm.Version{Index: 7}},
					Spec: swarm.ServiceSpec{
						Annotations:  swarm.Annotations{Name: "web_app", Labels: ownSvc},
						Mode:         swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: ptr(uint64(4))}},
						TaskTemplate: swarm.TaskSpec{ForceUpdate: 3},
					},
				}},
			},
			req:    func() agents.SwarmDeployReq { return deployReq("app") },
			writes: []string{"update s1"},
			check: func(t *testing.T, f *fakeDaemon, resp agents.SwarmDeployResp) {
				u := f.updates[0]
				if u.Version.Index != 7 || *u.Spec.Mode.Replicated.Replicas != 4 || u.Spec.TaskTemplate.ForceUpdate != 3 || !u.QueryRegistry {
					t.Errorf("update options %+v", u)
				}
				if resp.Networks[0].Action != agents.SwarmActionExists {
					t.Errorf("network %+v", resp.Networks[0])
				}
			},
		},
		{
			name: "existing network with drift is kept and warned about",
			daemon: fakeDaemon{networks: []network.Summary{{Network: network.Network{
				Name: "web_default", ID: "n1", Driver: "overlay", Scope: "swarm", Internal: true, Labels: own,
			}}}},
			req:    func() agents.SwarmDeployReq { return deployReq("app") },
			writes: []string{"create web_app"},
			check: func(t *testing.T, _ *fakeDaemon, resp agents.SwarmDeployResp) {
				if len(resp.Networks[0].Warnings) != 1 {
					t.Errorf("warnings %v", resp.Networks[0].Warnings)
				}
			},
		},
		{
			name: "network of another stack refuses before any write",
			daemon: fakeDaemon{networks: []network.Summary{{Network: network.Network{
				Name: "web_default", Driver: "overlay", Scope: "swarm", Labels: other,
			}}}},
			req:     func() agents.SwarmDeployReq { return deployReq("app") },
			wantErr: "network web_default exists and was not created by Dockmesh for stack web",
		},
		{
			name: "network of a CLI stack with the same name refuses",
			daemon: fakeDaemon{networks: []network.Summary{{Network: network.Network{
				Name: "web_default", Driver: "overlay", Scope: "swarm", Labels: cli,
			}}}},
			req:     func() agents.SwarmDeployReq { return deployReq("app") },
			wantErr: "not created by Dockmesh",
		},
		{
			name: "local network with the name refuses",
			daemon: fakeDaemon{networks: []network.Summary{{Network: network.Network{
				Name: "web_default", Driver: "bridge", Scope: "local", Labels: own,
			}}}},
			req:     func() agents.SwarmDeployReq { return deployReq("app") },
			wantErr: "not scoped to the Swarm",
		},
		{
			name: "existing network less isolated than the file refuses",
			daemon: fakeDaemon{networks: []network.Summary{{Network: network.Network{
				Name: "web_default", Driver: "overlay", Scope: "swarm", Labels: own,
			}}}},
			req: func() agents.SwarmDeployReq {
				r := deployReq("app")
				r.Networks[0].Options = map[string]string{"encrypted": ""}
				return r
			},
			wantErr: "is not encrypted",
		},
		{
			name: "service of a CLI stack with the same name refuses",
			daemon: fakeDaemon{services: []swarm.Service{{
				ID: "s9", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "web_app", Labels: cli}},
			}}},
			req:     func() agents.SwarmDeployReq { return deployReq("app") },
			wantErr: "not deployed by Dockmesh",
		},
		{
			name: "external secret resolved by name",
			daemon: fakeDaemon{secrets: []swarm.Secret{
				{ID: "sec1", Spec: swarm.SecretSpec{Annotations: swarm.Annotations{Name: "db_pass"}}},
			}},
			req: func() agents.SwarmDeployReq {
				r := deployReq("app")
				r.Services[0].Spec.TaskTemplate.ContainerSpec.Secrets = []*swarm.SecretReference{{SecretName: "db_pass"}}
				return r
			},
			writes: []string{"netcreate web_default", "create web_app"},
			check: func(t *testing.T, f *fakeDaemon, _ agents.SwarmDeployResp) {
				if id := f.creates[0].Spec.TaskTemplate.ContainerSpec.Secrets[0].SecretID; id != "sec1" {
					t.Errorf("secret id %q", id)
				}
			},
		},
		{
			name: "unknown external secret refuses",
			req: func() agents.SwarmDeployReq {
				r := deployReq("app")
				r.Services[0].Spec.TaskTemplate.ContainerSpec.Secrets = []*swarm.SecretReference{{SecretName: "nope"}}
				return r
			},
			wantErr: "external secret nope not found",
		},
		{
			name: "service without the stack label refuses before any write",
			daemon: fakeDaemon{services: []swarm.Service{{
				ID: "s9", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "web_db"}},
			}}},
			req:     func() agents.SwarmDeployReq { return deployReq("app", "db") },
			wantErr: "service web_db exists and was not deployed by Dockmesh for stack web",
		},
		{
			name: "missing external network refuses",
			req: func() agents.SwarmDeployReq {
				r := deployReq("app")
				r.ExternalNetworks = []string{"shared"}
				return r
			},
			wantErr: "external network shared not found",
		},
		{
			name:   "local external network refuses",
			daemon: fakeDaemon{networks: []network.Summary{{Network: network.Network{Name: "shared", Scope: "local"}}}},
			req: func() agents.SwarmDeployReq {
				r := deployReq("app")
				r.ExternalNetworks = []string{"shared"}
				return r
			},
			wantErr: "not scoped to the Swarm",
		},
		{
			name:    "worker refuses",
			daemon:  fakeDaemon{worker: true},
			req:     func() agents.SwarmDeployReq { return deployReq("app") },
			wantErr: agents.ErrNotSwarmManager.Error(),
		},
		{
			name:   "failed write stops and reports what was done",
			daemon: fakeDaemon{failCreate: "web_b"},
			req:    func() agents.SwarmDeployReq { return deployReq("a", "b", "c") },
			writes: []string{"netcreate web_default", "create web_a"},
			check: func(t *testing.T, _ *fakeDaemon, resp agents.SwarmDeployResp) {
				if !strings.Contains(resp.Error, "web_b") || len(resp.Services) != 2 || resp.Services[1].Action != agents.SwarmActionFailed {
					t.Errorf("resp %+v", resp)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.daemon
			resp, err := Deploy(context.Background(), &f, tt.req())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if len(f.writes) != 0 {
					t.Fatalf("writes %v after a refusal", f.writes)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(f.writes, ",") != strings.Join(tt.writes, ",") {
				t.Fatalf("writes = %v, want %v", f.writes, tt.writes)
			}
			if tt.check != nil {
				tt.check(t, &f, resp)
			}
		})
	}
}

func TestValidateDeploy(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(r *agents.SwarmDeployReq)
		want   string
	}{
		{"ok", func(*agents.SwarmDeployReq) {}, ""},
		{"bad stack", func(r *agents.SwarmDeployReq) { r.Stack = "Web" }, "invalid stack name"},
		{"no services", func(r *agents.SwarmDeployReq) { r.Services = nil }, "1 to"},
		{"foreign name", func(r *agents.SwarmDeployReq) { r.Services[0].Spec.Name = "other_app" }, "must start with web_"},
		{"no stack label", func(r *agents.SwarmDeployReq) { delete(r.Services[0].Spec.Labels, agents.LabelStackNamespace) }, "lacks the stack label"},
		{"no hash", func(r *agents.SwarmDeployReq) { r.Services[0].Spec.Labels[agents.LabelSpecHash] = "x" }, "spec hash"},
		{"plugin", func(r *agents.SwarmDeployReq) { r.Services[0].Spec.TaskTemplate.PluginSpec = &swarm.RuntimeSpec{} }, "only container"},
		{"no new privileges", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Privileges.NoNewPrivileges = true
		}, "privileges"},
		{"oom score", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.OomScoreAdj = -1000
		}, "container options"},
		{"isolation", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Isolation = "hyperv"
		}, "container options"},
		{"groups", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Groups = []string{"docker"}
		}, "container options"},
		{"unnormalized cap", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.CapabilityAdd = []string{"SYS_ADMIN"}
		}, "not a capability"},
		{"bad log driver", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.LogDriver = &swarm.Driver{Name: "-x"}
		}, "logging driver"},
		{"relative bind", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{{Type: "bind", Source: "data"}}
		}, "absolute"},
		{"npipe", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Mounts = []mount.Mount{{Type: "npipe", Source: "x"}}
		}, "mount type"},
		{"unknown network", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.Networks = []swarm.NetworkAttachmentConfig{{Target: "host"}}
		}, "doesn't name"},
		{"host network", func(r *agents.SwarmDeployReq) {
			r.ExternalNetworks = []string{"host"}
			r.Services[0].Spec.TaskTemplate.Networks = []swarm.NetworkAttachmentConfig{{Target: "host"}}
		}, "local to each node"},
		{"bridge network", func(r *agents.SwarmDeployReq) { r.Networks[0].Driver = "bridge" }, "only overlay"},
		{"ingress network", func(r *agents.SwarmDeployReq) { r.Networks[0].Ingress = true }, "ingress"},
		{"network without label", func(r *agents.SwarmDeployReq) { delete(r.Networks[0].Labels, agents.LabelDockmeshStack) }, "lacks the stack labels"},
		{"network of another name", func(r *agents.SwarmDeployReq) { r.Networks[0].Name = "b_default" }, "named web_<network>"},
		{"secret by id", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Secrets = []*swarm.SecretReference{{SecretID: "x", SecretName: "s"}}
		}, "by name only"},
		{"runtime config", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Configs = []*swarm.ConfigReference{{ConfigName: "c", Runtime: &swarm.ConfigReferenceRuntimeTarget{}}}
		}, "by name only"},
		{"reserved container label", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Labels["com.docker.compose.project"] = "victim"
		}, "reserved for Dockmesh"},
		{"tunnel opt-in", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Labels["dockmesh.tunnel"] = "true"
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Labels["dockmesh.tunnel.ports"] = "8080"
		}, ""},
		{"tunnel opt-in as a service label", func(r *agents.SwarmDeployReq) { r.Services[0].Spec.Labels["dockmesh.tunnel"] = "true" }, "reserved for Dockmesh"},
		{"component label on a container", func(r *agents.SwarmDeployReq) {
			r.Services[0].Spec.TaskTemplate.ContainerSpec.Labels["dockmesh.component"] = "proxy"
		}, "reserved for Dockmesh"},
		{"reserved service label", func(r *agents.SwarmDeployReq) { r.Services[0].Spec.Labels["dockmesh.component"] = "x" }, "reserved for Dockmesh"},
		{"reserved network label", func(r *agents.SwarmDeployReq) { r.Networks[0].Labels["dockmesh.component"] = "x" }, "reserved for Dockmesh"},
		{"duplicate service", func(r *agents.SwarmDeployReq) { r.Services = append(r.Services, r.Services[0]) }, "listed twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := deployReq("app")
			tt.mutate(&r)
			err := r.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || !errors.Is(err, agents.ErrSwarmWriteRefused) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestRemove(t *testing.T) {
	own := map[string]string{agents.LabelStackNamespace: "web", agents.LabelDockmeshStack: "web"}
	ownSvc := map[string]string{agents.LabelStackNamespace: "web", agents.LabelSpecHash: hash}
	tests := []struct {
		name    string
		daemon  fakeDaemon
		req     agents.SwarmRemoveReq
		wantErr string
		writes  []string
		actions []string
	}{
		{
			name: "services before networks, gone ones missing",
			daemon: fakeDaemon{
				services: []swarm.Service{{ID: "s1", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "web_app", Labels: ownSvc}}}},
				networks: []network.Summary{{Network: network.Network{Name: "web_default", ID: "n1", Scope: "swarm", Labels: own}}},
				netBusy:  2,
			},
			req:     agents.SwarmRemoveReq{Stack: "web", Services: []string{"web_app", "web_old"}, Networks: []string{"web_default"}},
			writes:  []string{"rm s1", "netrm n1"},
			actions: []string{"removed", "missing", "removed"},
		},
		{
			name:    "network gone meanwhile counts as removed",
			daemon:  fakeDaemon{networks: []network.Summary{{Network: network.Network{Name: "web_x", ID: "gone", Scope: "swarm", Labels: own}}}},
			req:     agents.SwarmRemoveReq{Stack: "web", Networks: []string{"web_x"}},
			actions: []string{"removed"},
		},
		{
			name: "service of another stack refuses before any removal",
			daemon: fakeDaemon{services: []swarm.Service{
				{ID: "s1", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "web_app", Labels: ownSvc}}},
				{ID: "s2", Spec: swarm.ServiceSpec{Annotations: swarm.Annotations{Name: "web_x", Labels: map[string]string{agents.LabelStackNamespace: "web"}}}},
			}},
			req:     agents.SwarmRemoveReq{Stack: "web", Services: []string{"web_app", "web_x"}},
			wantErr: "service web_x was not deployed by Dockmesh for stack web",
		},
		{
			name:    "network of another stack refuses",
			daemon:  fakeDaemon{networks: []network.Summary{{Network: network.Network{Name: "shared", ID: "n2", Scope: "swarm", Labels: map[string]string{agents.LabelStackNamespace: "web"}}}}},
			req:     agents.SwarmRemoveReq{Stack: "web", Networks: []string{"shared"}},
			wantErr: "network shared was not created by Dockmesh for stack web",
		},
		{
			name:    "name outside the stack refuses",
			req:     agents.SwarmRemoveReq{Stack: "web", Services: []string{"api_app"}},
			wantErr: "must start with web_",
		},
		{
			name:    "worker refuses",
			daemon:  fakeDaemon{worker: true},
			req:     agents.SwarmRemoveReq{Stack: "web", Services: []string{"web_app"}},
			wantErr: agents.ErrNotSwarmManager.Error(),
		},
	}
	old := networkRemoveWait
	networkRemoveWait = time.Millisecond
	t.Cleanup(func() { networkRemoveWait = old })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.daemon
			resp, err := Remove(context.Background(), &f, tt.req)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if len(f.writes) != 0 {
					t.Fatalf("writes %v after a refusal", f.writes)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Join(f.writes, ",") != strings.Join(tt.writes, ",") {
				t.Fatalf("writes = %v, want %v", f.writes, tt.writes)
			}
			var got []string
			for _, r := range append(resp.Services, resp.Networks...) {
				got = append(got, r.Action)
			}
			if strings.Join(got, ",") != strings.Join(tt.actions, ",") {
				t.Fatalf("actions = %v, want %v", got, tt.actions)
			}
		})
	}
}

// A write cut off by the deadline is reported as unknown, never as failed.
func TestDeployCutOff(t *testing.T) {
	f := fakeDaemon{cutOff: true}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	resp, err := Deploy(ctx, &f, deployReq("app"))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Services) != 1 || resp.Services[0].Action != agents.SwarmActionUnknown || resp.Error == "" {
		t.Fatalf("resp %+v", resp)
	}
}
