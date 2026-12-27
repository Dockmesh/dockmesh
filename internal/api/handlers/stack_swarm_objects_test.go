package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/settings"
	"github.com/dockmesh/dockmesh/internal/swarmconvert"
)

const objectStack = `services:
  api:
    image: registry.example/api:1
    secrets: [db_pw]
    configs:
      - source: app_conf
        target: /etc/app.conf
  web:
    image: registry.example/web:1
    configs: [motd]
secrets:
  db_pw:
    environment: DB_PW
configs:
  app_conf:
    file: ./app.conf
  motd:
    content: hello ${GREETING}
`

const objectEnv = "DB_PW=hunter2-secret\nGREETING=world\n"

var objectName = regexp.MustCompile(`^sec_(db_pw|app_conf|motd)_[0-9a-f]{8}$`)

func newObjectStack(t *testing.T, e *swarmDeployEnv) {
	t.Helper()
	if _, err := e.mgr.Create("sec", objectStack, objectEnv); err != nil {
		t.Fatal(err)
	}
	writeStackFiles(t, e, "sec", map[string]string{"app.conf": "listen 8080\n"})
}

// confirmedDeploy deploys stack sec as root and confirms the files the
// preview lists as changed outside Dockmesh.
func (e *swarmDeployEnv) confirmedDeploy(t *testing.T) (int, string) {
	t.Helper()
	p := e.preview(t, "sec")
	rr := e.do(http.MethodPost, "/api/v1/stacks/sec/swarm-deploy?cluster=c1&confirm_external="+p.ConfirmToken,
		e.login("root").AccessToken, swarmDeployRequest{PlanHash: p.PlanHash})
	return rr.Code, rr.Body.String()
}

func TestSwarmDeployStackObjects(t *testing.T) {
	e := newSwarmDeployEnv(t)
	newObjectStack(t, e)

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	rr := e.do(http.MethodGet, "/api/v1/stacks/sec/swarm-preview?cluster=c1", e.login("root").AccessToken, nil)
	if strings.Contains(rr.Body.String(), "hunter2") || strings.Contains(rr.Body.String(), "listen 8080") {
		t.Fatalf("preview carries a value: %s", rr.Body)
	}
	p := e.preview(t, "sec")
	if !p.Deployable || len(p.Objects) != 3 {
		t.Fatalf("preview %+v", p)
	}
	byKey := map[string]swarmObjectPlan{}
	for _, o := range p.Objects {
		byKey[o.Key] = o
		if !objectName.MatchString(o.Name) || o.Status != objectNew {
			t.Errorf("object %+v", o)
		}
	}
	if s := byKey["db_pw"]; s.Kind != agents.SwarmObjectSecret || s.Size != 0 || !slices.Equal(s.Services, []string{"sec_api"}) {
		t.Errorf("secret plan %+v", s)
	}
	if c := byKey["app_conf"]; c.Size != len("listen 8080\n") || !slices.Equal(c.Services, []string{"sec_api"}) {
		t.Errorf("config plan %+v", c)
	}

	code, body := e.confirmedDeploy(t)
	if code != http.StatusOK || strings.Contains(body, "hunter2") {
		t.Fatalf("deploy %d: %s", code, body)
	}
	req := e.fake.deploys[0]
	data := map[string]string{}
	for _, o := range req.Objects {
		data[o.Labels[agents.LabelDockmeshKey]] = string(o.Data)
		if o.Labels[agents.LabelStackNamespace] != "sec" || o.Labels[agents.LabelDockmeshObject] != agents.ObjectKindStack {
			t.Errorf("labels %v", o.Labels)
		}
	}
	if data["db_pw"] != "hunter2-secret" || data["app_conf"] != "listen 8080\n" || data["motd"] != "hello world" {
		t.Fatalf("object data %q", data)
	}
	var api, web *agents.SwarmServiceWrite
	for i := range req.Services {
		switch req.Services[i].Spec.Name {
		case "sec_api":
			api = &req.Services[i]
		case "sec_web":
			web = &req.Services[i]
		}
	}
	cs := api.Spec.TaskTemplate.ContainerSpec
	if cs.Secrets[0].SecretName != byKey["db_pw"].Name || cs.Secrets[0].File.Name != "db_pw" ||
		cs.Configs[0].ConfigName != byKey["app_conf"].Name || cs.Configs[0].File.Name != "/etc/app.conf" {
		t.Fatalf("api refs %+v %+v", cs.Secrets[0], cs.Configs[0])
	}
	if slices.ContainsFunc(cs.Env, func(kv string) bool { return strings.Contains(kv, "hunter2") }) {
		t.Fatalf("secret value in the service env: %v", cs.Env)
	}
	if web.Spec.TaskTemplate.ContainerSpec.Configs[0].ConfigName != byKey["motd"].Name {
		t.Fatalf("web refs %+v", web.Spec.TaskTemplate.ContainerSpec.Configs)
	}
	if len(e.fake.collects) != 2 || len(e.fake.collects[0].Keep) != 3 || e.fake.collects[1].Keep != nil {
		t.Fatalf("collects %+v: want one keeping the deploy's objects before it and one after the rollout", e.fake.collects)
	}

	// Same values: same names, nothing new.
	p = e.preview(t, "sec")
	for _, o := range p.Objects {
		if o.Status != objectUnchanged || o.Name != byKey[o.Key].Name {
			t.Errorf("redeploy plan %+v", o)
		}
	}

	// A new value is a new object; its name changes the plan hash.
	if _, err := e.mgr.Update("sec", objectStack, "DB_PW=hunter3-secret\nGREETING=world\n"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.deploy("root", "sec", p.PlanHash); code != http.StatusConflict {
		t.Fatalf("deploy with the old plan hash after a value change: %d", code)
	}
	p2 := e.preview(t, "sec")
	for _, o := range p2.Objects {
		changed := o.Key == "db_pw"
		if changed != (o.Name != byKey[o.Key].Name) {
			t.Errorf("%s: name %s, before %s", o.Key, o.Name, byKey[o.Key].Name)
		}
		if changed && o.Status != objectNewVersion {
			t.Errorf("%s status %s", o.Key, o.Status)
		}
	}
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("deploy of the new value %d: %s", code, body)
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(logs.String(), "hunter3") || strings.Contains(logs.String(), "listen 8080") {
		t.Fatalf("a value reached the log:\n%s", logs.String())
	}
}

func TestSwarmStackObjectRefusals(t *testing.T) {
	e := newSwarmDeployEnv(t)
	tests := []struct {
		name, src, env string
		files          map[string]string
		key, code      string
	}{
		{"env missing", "services:\n  a:\n    image: nginx\n    secrets: [pw]\nsecrets:\n  pw:\n    environment: NOPE\n", "", nil, "secrets.pw", "swarm_object_env_empty"},
		{"env empty", "services:\n  a:\n    image: nginx\n    secrets: [pw]\nsecrets:\n  pw:\n    environment: PW\n", "PW=\n", nil, "secrets.pw", "swarm_object_env_empty"},
		{"file missing", "services:\n  a:\n    image: nginx\n    configs: [c]\nconfigs:\n  c:\n    file: ./nope.conf\n", "", nil, "configs.c.file", "swarm_config_file_missing"},
		{"file outside", "services:\n  a:\n    image: nginx\n    configs: [c]\nconfigs:\n  c:\n    file: ../other/x.conf\n", "", nil, "configs.c.file", "swarm_config_file_outside"},
		{"file absolute", "services:\n  a:\n    image: nginx\n    configs: [c]\nconfigs:\n  c:\n    file: /etc/passwd\n", "", nil, "configs.c.file", "swarm_config_file_outside"},
		{"file too large", "services:\n  a:\n    image: nginx\n    configs: [c]\nconfigs:\n  c:\n    file: big.conf\n", "", map[string]string{"big.conf": strings.Repeat("x", agents.MaxStackObjectBytes+1)}, "configs.c", "swarm_object_too_large"},
		{"file empty", "services:\n  a:\n    image: nginx\n    configs: [c]\nconfigs:\n  c:\n    file: empty.conf\n", "", map[string]string{"empty.conf": ""}, "configs.c", "swarm_object_empty"},
		{"name too long", "services:\n  a:\n    image: nginx\n    secrets: [pw]\nsecrets:\n  pw:\n    environment: PW\n    name: " + strings.Repeat("n", 60) + "\n", "PW=x\n", nil, "secrets.pw", "swarm_object_name"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stack := "r" + string(rune('a'+i))
			if _, err := e.mgr.Create(stack, tt.src, tt.env); err != nil {
				t.Fatal(err)
			}
			if tt.files != nil {
				writeStackFiles(t, e, stack, tt.files)
			}
			p := e.preview(t, stack)
			if p.Deployable || !slices.ContainsFunc(p.Refusals, func(f swarmconvert.Finding) bool { return f.Key == tt.key && f.Code == tt.code }) {
				t.Fatalf("refusals %+v, want %s %s", p.Refusals, tt.key, tt.code)
			}
		})
	}
	var big strings.Builder
	files := map[string]string{}
	big.WriteString("services:\n  a:\n    image: nginx\n    configs: [")
	for i := 0; i < 17; i++ {
		if i > 0 {
			big.WriteString(", ")
		}
		big.WriteString("c" + string(rune('a'+i)))
		files["c"+string(rune('a'+i))+".conf"] = strings.Repeat("x", agents.MaxStackObjectBytes)
	}
	big.WriteString("]\nconfigs:\n")
	for i := 0; i < 17; i++ {
		n := "c" + string(rune('a'+i))
		big.WriteString("  " + n + ":\n    file: " + n + ".conf\n")
	}
	if _, err := e.mgr.Create("big", big.String(), ""); err != nil {
		t.Fatal(err)
	}
	writeStackFiles(t, e, "big", files)
	if p := e.preview(t, "big"); p.Deployable || !slices.ContainsFunc(p.Refusals, func(f swarmconvert.Finding) bool { return f.Code == "swarm_objects_too_large" }) {
		t.Fatalf("8 MiB of objects: %+v", p.Refusals)
	}
	if _, err := e.mgr.Create("lbl", "services:\n  a:\n    image: nginx\n    secrets: [pw]\nsecrets:\n  pw:\n    environment: PW\n    labels:\n      dockmesh.object: ui\n", "PW=x\n"); err != nil {
		t.Fatal(err)
	}
	if p := e.preview(t, "lbl"); p.Deployable || !slices.ContainsFunc(p.Refusals, func(f swarmconvert.Finding) bool { return f.Key == "secrets.pw labels dockmesh.object" }) {
		t.Fatalf("reserved label: %+v", p.Refusals)
	}
}

// A changed config file is listed with the stack's other files changed
// outside Dockmesh and needs the same confirmation.
func TestSwarmStackConfigFileTracked(t *testing.T) {
	e := newSwarmDeployEnv(t)
	newObjectStack(t, e)
	if p := e.preview(t, "sec"); !slices.Contains(p.ModifiedOutside, "app.conf") {
		t.Fatalf("a config file never confirmed: modified outside %v", p.ModifiedOutside)
	}
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	if p := e.preview(t, "sec"); len(p.ModifiedOutside) != 0 {
		t.Fatalf("after the confirmed deploy: modified outside %v", p.ModifiedOutside)
	}
	writeStackFiles(t, e, "sec", map[string]string{"app.conf": "listen 9090\n"})
	if p := e.preview(t, "sec"); !slices.Equal(p.ModifiedOutside, []string{"app.conf"}) {
		t.Fatalf("modified outside %v", p.ModifiedOutside)
	}
	if code, _, body := e.deploy("root", "sec", e.planHash(t, "sec")); code != http.StatusConflict || !strings.Contains(body, "modified_outside") {
		t.Fatalf("deploy with the changed file unconfirmed: %d %s", code, body)
	}
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("confirmed deploy %d: %s", code, body)
	}
	last := e.fake.deploys[len(e.fake.deploys)-1]
	if !slices.ContainsFunc(last.Objects, func(o agents.SwarmObjectWrite) bool { return string(o.Data) == "listen 9090\n" }) {
		t.Fatal("the confirmed file content was not deployed")
	}
}

// The stack's own secrets come with deploy rights: their values are in
// the stack's environment, which the deployer can read anyway.
func TestSwarmStackSecretsNeedNoSecretsView(t *testing.T) {
	e := newSwarmDeployEnv(t)
	newObjectStack(t, e)
	e.role("stack-deployer", []rbac.Perm{rbac.PermStacksDeploy, rbac.PermStacksView, rbac.PermContainersEnv}, rbac.Scope{Type: rbac.ScopeStack, Value: "sec"})
	e.user("dev", "stack-deployer")
	tok := e.login("dev").AccessToken
	p := e.preview(t, "sec")
	if !p.Deployable {
		t.Fatalf("preview %+v", p.Refusals)
	}
	rr := e.do(http.MethodPost, "/api/v1/stacks/sec/swarm-deploy?cluster=c1&confirm_external="+p.ConfirmToken, tok, swarmDeployRequest{PlanHash: p.PlanHash})
	if rr.Code != http.StatusOK {
		t.Fatalf("deploy by a stack deployer without secrets.view: %d %s", rr.Code, rr.Body)
	}
}

func TestSwarmStackObjectsOldManager(t *testing.T) {
	e := newSwarmDeployEnv(t)
	newObjectStack(t, e)
	e.fake.oldObjects = map[string]bool{"local": true}
	p := e.preview(t, "sec")
	if p.Deployable || !slices.ContainsFunc(p.Refusals, func(f swarmconvert.Finding) bool {
		return f.Key == "manager agent" && strings.Contains(f.Message, "stack secrets and configs")
	}) {
		t.Fatalf("preview with an old manager: %+v", p.Refusals)
	}
}

func TestSwarmStackDeleteRemovesObjects(t *testing.T) {
	e := newClusterStackEnv(t)
	newObjectStack(t, e)
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	e.fake.objects.Secrets = append(e.fake.objects.Secrets,
		agents.SwarmObject{ID: "cli", Name: "sec_cli", Labels: map[string]string{agents.LabelStackNamespace: "sec"}},
		agents.SwarmObject{ID: "other", Name: "other_pw_00000000", Labels: map[string]string{
			agents.LabelStackNamespace: "other", agents.LabelDockmeshObject: agents.ObjectKindStack, agents.LabelDockmeshKey: "pw",
		}})
	rr := e.do(http.MethodDelete, "/api/v1/stacks/sec", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("delete %d: %s", rr.Code, rr.Body)
	}
	rm := e.fake.removes[len(e.fake.removes)-1]
	if len(rm.Secrets) != 1 || !objectName.MatchString(rm.Secrets[0]) || len(rm.Configs) != 2 {
		t.Fatalf("remove %+v: want the stack's own secret and two configs only", rm)
	}
	if last := e.fake.collects[len(e.fake.collects)-1]; last.Stack != "sec" {
		t.Fatalf("no collect after the delete: %+v", e.fake.collects)
	}
}

// An own object that another stack's service uses stays: Docker would
// refuse to remove it and the delete would never finish.
func TestSwarmStackDeleteKeepsObjectsInUse(t *testing.T) {
	e := newClusterStackEnv(t)
	newObjectStack(t, e)
	if code, body := e.confirmedDeploy(t); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	e.fake.mu.Lock()
	shared := e.fake.objects.Secrets[0].Name
	e.fake.objects.Secrets[0].UsedBy = []agents.SwarmObjectUse{{ServiceID: "x", Service: "other_app", Stack: "other", Current: true}}
	e.fake.mu.Unlock()
	rr := e.do(http.MethodDelete, "/api/v1/stacks/sec", e.login("root").AccessToken, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("delete %d: %s", rr.Code, rr.Body)
	}
	rm := e.fake.removes[len(e.fake.removes)-1]
	if slices.Contains(rm.Secrets, shared) || !strings.Contains(rr.Body.String(), shared) {
		t.Fatalf("remove %+v, answer %s: want %s kept and listed", rm, rr.Body, shared)
	}
	if last := e.fake.collects[len(e.fake.collects)-1]; !slices.Contains(last.Keep, shared) {
		t.Fatalf("collect after the delete %+v doesn't keep %s", last, shared)
	}
}

func TestSwarmNamingKey(t *testing.T) {
	e := newSwarmDeployEnv(t)
	svc, err := secrets.New(filepath.Join(t.TempDir(), "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	e.h.Secrets = svc
	e.h.DB = e.db
	e.h.Settings = settings.NewStore(e.db)
	k1, err := e.h.swarmNamingKey(context.Background())
	if err != nil || len(k1) != 32 {
		t.Fatalf("key %x %v", k1, err)
	}
	if err := e.h.Settings.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored := e.h.Settings.Stored(settings.KeySwarmSecretNaming)
	if !secrets.IsSealed(stored) {
		t.Fatalf("stored key is not sealed: %q", stored)
	}
	k2, err := e.h.swarmNamingKey(context.Background())
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatalf("second read %x, want %x (%v)", k2, k1, err)
	}
	// Without its key the secrets service can't open the stored key; that
	// fails the deploy instead of replacing the key.
	off, err := secrets.New(filepath.Join(t.TempDir(), "key"), false)
	if err != nil {
		t.Fatal(err)
	}
	e.h.Secrets = off
	if _, err := e.h.swarmNamingKey(context.Background()); err == nil {
		t.Fatal("a sealed key without the secrets key: no error")
	}
	var after string
	if err := e.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, settings.KeySwarmSecretNaming).Scan(&after); err != nil || after != stored {
		t.Fatalf("stored key changed: %v", err)
	}
	for _, entry := range publicSettings(e.h.Settings.All()) {
		if entry.Key == settings.KeySwarmSecretNaming {
			t.Fatal("the naming key is listed in the settings")
		}
	}
}

// A config named after a plain hash by v0.7.0-rc.1 keeps its name, and so
// its service, until its value changes; new names carry a keyed hash.
func TestSwarmConfigNamesDontGiveTheValueAway(t *testing.T) {
	plain := func(key, value string) string {
		h := sha256.Sum256([]byte(value))
		return "sec_" + key + "_" + hex.EncodeToString(h[:4])
	}
	names := func(p swarmPreviewResponse) map[string]swarmObjectPlan {
		out := map[string]swarmObjectPlan{}
		for _, o := range p.Objects {
			out[o.Key] = o
		}
		return out
	}
	own := map[string]string{agents.LabelStackNamespace: "sec", agents.LabelDockmeshObject: agents.ObjectKindStack, agents.LabelDockmeshKey: "motd"}
	motd := plain("motd", "hello world")

	t.Run("new stack", func(t *testing.T) {
		e := newSwarmDeployEnv(t)
		newObjectStack(t, e)
		got := names(e.preview(t, "sec"))
		if got["motd"].Name == motd || got["app_conf"].Name == plain("app_conf", "listen 8080\n") {
			t.Fatalf("plain hash in %+v", got)
		}
	})
	t.Run("config of the release candidate", func(t *testing.T) {
		e := newSwarmDeployEnv(t)
		newObjectStack(t, e)
		e.fake.objects.Configs = []agents.SwarmObject{{ID: "c1", Name: motd, Labels: own}}
		if got := names(e.preview(t, "sec"))["motd"]; got.Name != motd || got.Status != objectUnchanged {
			t.Fatalf("motd %+v, want %s unchanged", got, motd)
		}
		if _, err := e.mgr.Update("sec", objectStack, "DB_PW=hunter2-secret\nGREETING=moon\n"); err != nil {
			t.Fatal(err)
		}
		if got := names(e.preview(t, "sec"))["motd"]; got.Name == plain("motd", "hello moon") || got.Status != objectNewVersion {
			t.Fatalf("motd after a change %+v", got)
		}
	})
	t.Run("same name from someone else", func(t *testing.T) {
		e := newSwarmDeployEnv(t)
		newObjectStack(t, e)
		e.fake.objects.Configs = []agents.SwarmObject{{ID: "c1", Name: motd}}
		if got := names(e.preview(t, "sec"))["motd"]; got.Name == motd {
			t.Fatalf("took over %s", motd)
		}
	})
	t.Run("configs unreadable", func(t *testing.T) {
		e := newSwarmDeployEnv(t)
		newObjectStack(t, e)
		e.h.SwarmOps = &unreadableObjects{fakeSwarm: e.fake}
		p := e.preview(t, "sec")
		if p.Deployable || !slices.ContainsFunc(p.Refusals, func(f swarmconvert.Finding) bool { return f.Code == "swarm_configs_unknown" }) {
			t.Fatalf("refusals %+v", p.Refusals)
		}
	})
	t.Run("list cut off", func(t *testing.T) {
		e := newSwarmDeployEnv(t)
		newObjectStack(t, e)
		e.fake.objects.Truncated = true
		if got := names(e.preview(t, "sec"))["motd"]; got.Name == motd {
			t.Fatal("a stack without services got the plain name")
		}
		e.fake.applied = true
		e.fake.deploys = []agents.SwarmDeployReq{{Stack: "sec", Services: []agents.SwarmServiceWrite{{Spec: swarm.ServiceSpec{
			Annotations: swarm.Annotations{Name: "sec_web", Labels: map[string]string{agents.LabelStackNamespace: "sec"}},
			TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{
				Image: "nginx", Configs: []*swarm.ConfigReference{{ConfigName: motd}},
			}},
		}}}}}
		if got := names(e.preview(t, "sec"))["motd"]; got.Name != motd {
			t.Fatalf("a running config was renamed to %s", got.Name)
		}
		e.fake.exportErr = errors.New("timeout")
		if p := e.preview(t, "sec"); p.Deployable {
			t.Fatal("deployable although the running configs are unknown")
		}
	})
}

func TestStackConfigsAsksTheNextManager(t *testing.T) {
	e := newSwarmDeployEnv(t)
	e.fake.objects.Configs = []agents.SwarmObject{{ID: "c1", Name: "sec_motd_1", Labels: map[string]string{
		agents.LabelStackNamespace: "sec", agents.LabelDockmeshObject: agents.ObjectKindStack, agents.LabelDockmeshKey: "motd",
	}}}
	e.h.SwarmOps = &offlineManagers{fakeSwarm: e.fake, offline: map[string]bool{"m1": true}}
	if live, err := e.h.stackConfigsOn(t.Context(), []string{"m1", "m2"}, "c1", "sec"); err != nil || !live["sec_motd_1"] {
		t.Errorf("first manager offline: %v, %v", live, err)
	}
	if live, err := e.h.stackConfigsOn(t.Context(), []string{"m1"}, "c1", "sec"); !errors.Is(err, host.ErrAgentOffline) {
		t.Errorf("every manager offline: %v, %v", live, err)
	}
}

type offlineManagers struct {
	*fakeSwarm
	offline map[string]bool
}

func (o *offlineManagers) SwarmObjects(ctx context.Context, id string) (agents.SwarmObjectsResp, error) {
	if o.offline[id] {
		return agents.SwarmObjectsResp{}, host.ErrAgentOffline
	}
	return o.fakeSwarm.SwarmObjects(ctx, id)
}

type unreadableObjects struct{ *fakeSwarm }

func (*unreadableObjects) SwarmObjects(context.Context, string) (agents.SwarmObjectsResp, error) {
	return agents.SwarmObjectsResp{}, errors.New("timeout")
}

func TestObjectNamesDifferByKind(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	secret := swarmconvert.StackObject{Kind: agents.SwarmObjectSecret, Key: "pw", Name: "sec_pw"}
	config := swarmconvert.StackObject{Kind: agents.SwarmObjectConfig, Key: "pw", Name: "sec_pw"}
	if swarmconvert.ObjectName(secret, "sec", []byte("x"), key) == swarmconvert.ObjectName(config, "sec", []byte("x"), key) {
		t.Error("a config and a secret of the same value share a hash")
	}
	// The names of deployed secrets must not change between releases.
	if got := swarmconvert.ObjectName(secret, "sec", []byte("x"), key); got != "sec_pw_15f7a590" {
		t.Errorf("secret name %s", got)
	}
}
