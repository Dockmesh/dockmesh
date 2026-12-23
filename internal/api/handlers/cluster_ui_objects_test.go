package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/swarmobjects"
)

// uiSwarm is objSwarm with the writes of the cluster page's objects.
type uiSwarm struct {
	*objSwarm
	creates  []agents.UIObjectCreateReq
	removes  []agents.UIObjectRemoveReq
	writeErr error
}

func (f *uiSwarm) SwarmObjectCreate(_ context.Context, _ string, req agents.UIObjectCreateReq) (agents.UIObjectCreateResp, error) {
	f.omu.Lock()
	defer f.omu.Unlock()
	if f.writeErr != nil {
		return agents.UIObjectCreateResp{}, f.writeErr
	}
	f.creates = append(f.creates, req)
	id := objID(byte('k' + len(f.creates)))
	o := agents.SwarmObject{ID: id, Name: req.Name, Labels: req.Labels, UsedBy: []agents.SwarmObjectUse{}}
	if req.Kind == agents.SwarmObjectSecret {
		f.objects.Secrets = append(f.objects.Secrets, o)
	} else {
		f.objects.Configs = append(f.objects.Configs, o)
	}
	return agents.UIObjectCreateResp{ID: id, Name: req.Name}, nil
}

func (f *uiSwarm) SwarmObjectRemove(_ context.Context, _ string, req agents.UIObjectRemoveReq) (agents.UIObjectRemoveResp, error) {
	f.omu.Lock()
	defer f.omu.Unlock()
	if f.writeErr != nil {
		return agents.UIObjectRemoveResp{}, f.writeErr
	}
	f.removes = append(f.removes, req)
	f.dropLocked(req.Kind, req.Name)
	return agents.UIObjectRemoveResp{Result: agents.SwarmWriteResult{Name: req.Name, ID: req.ID, Action: agents.SwarmActionRemoved}}, nil
}

// dropLocked removes an object as the docker CLI would.
func (f *uiSwarm) dropLocked(kind, name string) {
	del := func(o agents.SwarmObject) bool { return o.Name == name }
	if kind == agents.SwarmObjectSecret {
		f.objects.Secrets = slices.DeleteFunc(f.objects.Secrets, del)
	} else {
		f.objects.Configs = slices.DeleteFunc(f.objects.Configs, del)
	}
}

func (f *uiSwarm) setUsers(name string, uses ...agents.SwarmObjectUse) {
	f.omu.Lock()
	defer f.omu.Unlock()
	for i := range f.objects.Secrets {
		if f.objects.Secrets[i].Name == name {
			f.objects.Secrets[i].UsedBy = uses
		}
	}
}

const testSecretValue = "hunter2-swarm-value"

func newUIEnv(t *testing.T, encrypt bool) (*swarmDeployEnv, *uiSwarm) {
	t.Helper()
	e, f := newObjEnv(t)
	sec, err := secrets.New(filepath.Join(t.TempDir(), "key"), encrypt)
	if err != nil {
		t.Fatal(err)
	}
	e.h.SwarmObjects = swarmobjects.NewStore(e.db, sec)
	u := &uiSwarm{objSwarm: f}
	e.h.SwarmOps = u
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.Use(e.h.ClusterScope)
		r.With(middleware.RequirePerm(rbac.PermSecretsManage)).Post("/api/v1/clusters/{id}/secrets", e.h.CreateClusterSecret)
		r.With(middleware.RequirePerm(rbac.PermSecretsManage)).Delete("/api/v1/clusters/{id}/secrets/{name}", e.h.DeleteClusterSecret)
		r.With(middleware.RequirePerm(rbac.PermSecretsManage)).Post("/api/v1/clusters/{id}/secrets/{name}/push", e.h.PushClusterSecret)
		r.With(middleware.RequirePerm(rbac.PermSecretsManage)).Post("/api/v1/clusters/{id}/secrets/{name}/copy", e.h.CopyClusterSecret)
		r.With(middleware.RequirePerm(rbac.PermConfigsManage)).Post("/api/v1/clusters/{id}/configs", e.h.CreateClusterConfig)
		r.With(middleware.RequirePerm(rbac.PermConfigsManage)).Delete("/api/v1/clusters/{id}/configs/{name}", e.h.DeleteClusterConfig)
	})
	return e, u
}

func (e *swarmDeployEnv) createObj(kind string, body clusterObjectCreateRequest) (int, string) {
	rr := e.do(http.MethodPost, "/api/v1/clusters/c1/"+kind+"s", e.login("root").AccessToken, body)
	return rr.Code, rr.Body.String()
}

func (e *swarmDeployEnv) objAction(user, method, path string, body any) (int, string) {
	rr := e.do(method, "/api/v1/clusters/c1/"+path, e.login(user).AccessToken, body)
	return rr.Code, rr.Body.String()
}

// auditText is every audit detail written so far.
func (e *swarmDeployEnv) auditText(t *testing.T) string {
	t.Helper()
	rows, err := e.db.Query(`SELECT action, target, COALESCE(details, '') FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var a, tgt, d string
		if err := rows.Scan(&a, &tgt, &d); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, a, tgt, d)
	}
	return b.String()
}

func TestClusterSecretCreate(t *testing.T) {
	e, f := newUIEnv(t, true)
	code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue})
	if code != http.StatusCreated {
		t.Fatalf("create %d: %s", code, body)
	}
	if len(f.creates) != 1 {
		t.Fatalf("creates %+v", f.creates)
	}
	got := f.creates[0]
	if got.Name != "tok_v1" || got.Kind != "secret" || string(got.Data) != testSecretValue || !agents.OwnedUIObject(got.Labels, "tok") || got.Labels[agents.LabelDockmeshVersion] != "1" {
		t.Fatalf("create request %v labels %v", got, got.Labels)
	}
	var stored string
	if err := e.db.QueryRow(`SELECT value_sealed FROM swarm_object_versions`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !secrets.IsSealed(stored) || strings.Contains(stored, testSecretValue) {
		t.Fatalf("stored value not sealed: %q", stored)
	}
	if e.auditCount("cluster.secret_create") != 1 {
		t.Fatalf("audit: %s", e.auditText(t))
	}
	var list clusterObjectsResponse
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/secrets", &list); code != http.StatusOK {
		t.Fatalf("list %d: %s", code, body)
	}
	i := slices.IndexFunc(list.Objects, func(o clusterObject) bool { return o.Name == "tok_v1" })
	if i < 0 || !list.Objects[i].Stored || list.Objects[i].Missing || list.Objects[i].Key != "tok" || list.Objects[i].Kind != agents.ObjectKindUI || !list.SecretsEncrypted {
		t.Fatalf("list %+v", list)
	}
	var detail clusterObjectDetail
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/secrets/tok", &detail); code != http.StatusOK || detail.Object.Name != "tok_v1" || !detail.Object.Stored {
		t.Fatalf("detail by name %d: %s", code, body)
	}
	if strings.Contains(body+e.auditText(t), testSecretValue) {
		t.Fatal("the value leaked into an answer or the audit log")
	}
}

func TestClusterObjectCreateRefusals(t *testing.T) {
	big := strings.Repeat("x", agents.MaxStackObjectBytes+1)
	tests := []struct {
		name    string
		encrypt bool
		kind    string
		body    clusterObjectCreateRequest
		code    int
		errCode string
	}{
		{"secret without encryption", false, "secret", clusterObjectCreateRequest{Name: "tok", Value: "v"}, http.StatusConflict, "encryption_off"},
		{"name of an external secret", true, "secret", clusterObjectCreateRequest{Name: "shared_token", Value: "v"}, http.StatusConflict, "swarm_object_exists"},
		{"version-like name", true, "secret", clusterObjectCreateRequest{Name: "tok_v2", Value: "v"}, http.StatusBadRequest, "swarm_object_invalid"},
		{"bad name", true, "secret", clusterObjectCreateRequest{Name: "-x", Value: "v"}, http.StatusBadRequest, "swarm_object_invalid"},
		{"empty value", true, "secret", clusterObjectCreateRequest{Name: "tok", Value: ""}, http.StatusBadRequest, "swarm_object_invalid"},
		{"secret too large", true, "secret", clusterObjectCreateRequest{Name: "tok", Value: big}, http.StatusBadRequest, "swarm_object_invalid"},
		{"bad base64", true, "config", clusterObjectCreateRequest{Name: "c", Value: "!!", Encoding: "base64"}, http.StatusBadRequest, "swarm_object_invalid"},
		{"name of an external config", true, "config", clusterObjectCreateRequest{Name: "app.conf", Value: "v"}, http.StatusConflict, "swarm_object_exists"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e, f := newUIEnv(t, tc.encrypt)
			code, body := e.createObj(tc.kind, tc.body)
			if code != tc.code || !strings.Contains(body, tc.errCode) {
				t.Fatalf("%d: %s", code, body)
			}
			var n int
			_ = e.db.QueryRow(`SELECT COUNT(*) FROM swarm_objects`).Scan(&n)
			if len(f.creates) != 0 || n != 0 {
				t.Fatalf("refused create wrote: %d creates, %d rows", len(f.creates), n)
			}
		})
	}
}

// Configs are readable by design, so they don't need encryption.
func TestClusterConfigCreateWithoutEncryption(t *testing.T) {
	e, f := newUIEnv(t, false)
	if code, body := e.createObj("config", clusterObjectCreateRequest{Name: "site.conf", Value: "AAEC", Encoding: "base64"}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	if len(f.creates) != 1 || string(f.creates[0].Data) != "\x00\x01\x02" || f.creates[0].Name != "site.conf_v1" {
		t.Fatalf("creates %+v", f.creates)
	}
	var list clusterObjectsResponse
	if e.getJSON("root", "/api/v1/clusters/c1/secrets", &list); list.SecretsEncrypted {
		t.Fatal("secrets_encrypted set without encryption")
	}
}

func TestClusterObjectCreateFailureForgetsValue(t *testing.T) {
	e, f := newUIEnv(t, true)
	f.writeErr = fmt.Errorf("%w: a secret named tok_v1 exists", agents.ErrSwarmWriteRefused)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusConflict {
		t.Fatalf("%d: %s", code, body)
	}
	var n int
	_ = e.db.QueryRow(`SELECT COUNT(*) FROM swarm_object_versions`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d versions stored after a refused create", n)
	}
	f.writeErr = nil
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("retry %d: %s", code, body)
	}
}

// A secret removed with the CLI shows as missing and comes back from the
// stored value.
func TestClusterSecretPush(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	if code, body := e.objAction("root", http.MethodPost, "secrets/tok/push", nil); code != http.StatusOK || len(f.creates) != 1 {
		t.Fatalf("push while present %d: %s (%d creates)", code, body, len(f.creates))
	}
	f.omu.Lock()
	f.dropLocked("secret", "tok_v1")
	f.omu.Unlock()
	var list clusterObjectsResponse
	e.getJSON("root", "/api/v1/clusters/c1/secrets", &list)
	i := slices.IndexFunc(list.Objects, func(o clusterObject) bool { return o.Name == "tok_v1" })
	if i < 0 || !list.Objects[i].Missing || list.Objects[i].ID != "" {
		t.Fatalf("missing secret not listed: %+v", list.Objects)
	}
	var detail clusterObjectDetail
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/secrets/tok", &detail); code != http.StatusOK || !detail.Object.Missing {
		t.Fatalf("detail of a missing secret %d: %s", code, body)
	}
	code, body := e.objAction("root", http.MethodPost, "secrets/tok/push", nil)
	if code != http.StatusOK || len(f.creates) != 2 || string(f.creates[1].Data) != testSecretValue || f.creates[1].Name != "tok_v1" {
		t.Fatalf("push %d: %s", code, body)
	}
	if e.auditCount("cluster.secret_push") != 1 || strings.Contains(body+e.auditText(t), testSecretValue) {
		t.Fatalf("audit %s", e.auditText(t))
	}
	if code, body := e.objAction("root", http.MethodPost, "secrets/shared_token/push", nil); code != http.StatusNotFound || !strings.Contains(body, "swarm_object_not_stored") {
		t.Fatalf("push of an external secret %d: %s", code, body)
	}
}

func TestClusterSecretDelete(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	f.setUsers("tok_v1", agents.SwarmObjectUse{ServiceID: "svc1", Service: "sec_api", Stack: "sec", Previous: true})
	for _, tc := range []struct{ ref, code string }{
		{"tok", "swarm_object_in_use"},
		{"sec_db_pw_22222222", "swarm_object_owned"},
		{"shared_token", "swarm_object_external"},
	} {
		code, body := e.objAction("root", http.MethodDelete, "secrets/"+tc.ref, nil)
		if code != http.StatusConflict || !strings.Contains(body, tc.code) {
			t.Fatalf("delete %s: %d %s", tc.ref, code, body)
		}
	}
	if code, body := e.objAction("root", http.MethodDelete, "secrets/tok", nil); !strings.Contains(body, `"services":["sec_api"]`) {
		t.Fatalf("in use answer %d: %s", code, body)
	}
	if len(f.removes) != 0 {
		t.Fatalf("refused deletes removed %v", f.removes)
	}
	f.setUsers("tok_v1")
	if code, body := e.objAction("root", http.MethodDelete, "secrets/tok", nil); code != http.StatusNoContent {
		t.Fatalf("delete %d: %s", code, body)
	}
	if len(f.removes) != 1 || f.removes[0].Name != "tok_v1" {
		t.Fatalf("removes %+v", f.removes)
	}
	if _, err := e.h.SwarmObjects.Get(context.Background(), "c1", "secret", "tok"); !errors.Is(err, swarmobjects.ErrNotFound) {
		t.Fatalf("still stored: %v", err)
	}
	var sealed string
	if err := e.db.QueryRow(`SELECT value_sealed FROM swarm_object_versions`).Scan(&sealed); err != nil || sealed != "" {
		t.Fatalf("value kept after delete: %q %v", sealed, err)
	}
	if e.auditCount("cluster.secret_remove") != 1 {
		t.Fatalf("audit %s", e.auditText(t))
	}
}

// A consumer's name is shown only with stacks.view on the cluster.
func TestClusterSecretDeleteHidesServices(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: "v"}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	f.setUsers("tok_v1", agents.SwarmObjectUse{ServiceID: "svc1", Service: "sec_api", Stack: "sec", Current: true})
	e.role("sec-admin", []rbac.Perm{rbac.PermSecretsManage, rbac.PermSecretsView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.user("sa", "sec-admin")
	code, body := e.objAction("sa", http.MethodDelete, "secrets/tok", nil)
	if code != http.StatusConflict || strings.Contains(body, "sec_api") || !strings.Contains(body, `"hidden_services":1`) {
		t.Fatalf("%d: %s", code, body)
	}
}

const uiSecretStack = "services:\n  api:\n    image: registry.example/api:1\n    secrets: [tok]\nsecrets:\n  tok:\n    external: true\n"

// A stack naming a secret of the cluster page as external mounts its
// active version under the compose key; deleting the secret is refused
// while the stack references it.
func TestSwarmDeployResolvesClusterSecrets(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	if _, err := e.mgr.Create("sec", uiSecretStack, ""); err != nil {
		t.Fatal(err)
	}
	hash := e.planHash(t, "sec")
	if code, _, body := e.deploy("root", "sec", hash); code != http.StatusOK {
		t.Fatalf("deploy %d: %s", code, body)
	}
	refs := e.fake.deploys[0].Services[0].Spec.TaskTemplate.ContainerSpec.Secrets
	if len(refs) != 1 || refs[0].SecretName != "tok_v1" || refs[0].File == nil || refs[0].File.Name != "tok" {
		t.Fatalf("secret refs %+v", refs)
	}
	if len(e.fake.deploys[0].Objects) != 0 {
		t.Fatalf("a cluster secret was sent as a stack object: %v", e.fake.deploys[0].Objects)
	}
	if e.planHash(t, "sec") != hash {
		t.Fatal("plan hash changed between two previews")
	}
	code, body := e.objAction("root", http.MethodDelete, "secrets/tok", nil)
	if code != http.StatusConflict || !strings.Contains(body, "swarm_object_referenced") || !strings.Contains(body, `"stacks":["sec"]`) {
		t.Fatalf("delete while referenced %d: %s", code, body)
	}
	var detail clusterObjectDetail
	if e.getJSON("root", "/api/v1/clusters/c1/secrets/tok", &detail); !slices.Equal(detail.ReferencedBy, []string{"sec"}) {
		t.Fatalf("referenced_by %v", detail.ReferencedBy)
	}
	if len(f.removes) != 0 {
		t.Fatalf("removes %v", f.removes)
	}
}

func TestClusterSecretCopyRefusals(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: "v"}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	e.role("c1-secrets", []rbac.Perm{rbac.PermSecretsManage, rbac.PermSecretsView}, rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"})
	e.user("sa", "c1-secrets")
	for _, tc := range []struct {
		user, target string
		code         int
	}{
		{"root", "c1", http.StatusBadRequest},
		{"root", "", http.StatusBadRequest},
		{"sa", "c2", http.StatusForbidden},
		{"root", "c2", http.StatusNotFound},
	} {
		code, body := e.objAction(tc.user, http.MethodPost, "secrets/tok/copy", clusterObjectCopyRequest{Cluster: tc.target})
		if code != tc.code {
			t.Fatalf("copy by %s to %q: %d %s", tc.user, tc.target, code, body)
		}
	}
	if len(f.creates) != 1 {
		t.Fatalf("creates %d", len(f.creates))
	}
	if code, body := e.objAction("root", http.MethodPost, "secrets/shared_token/copy", clusterObjectCopyRequest{Cluster: "c2"}); code != http.StatusNotFound {
		t.Fatalf("copy of an external secret %d: %s", code, body)
	}
}

// Without a reachable manager the list still shows what Dockmesh stores,
// so a rebuilt Swarm's objects can be copied.
func TestClusterObjectsListWithoutManager(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: "v"}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	f.err = errors.New("manager gone")
	var list clusterObjectsResponse
	code, body := e.getJSON("root", "/api/v1/clusters/c1/secrets", &list)
	if code != http.StatusOK || list.ReadError == "" || len(list.Objects) != 1 || list.Objects[0].Missing || !list.Objects[0].Stored {
		t.Fatalf("%d: %s", code, body)
	}
	if code, body := e.getJSON("root", "/api/v1/clusters/c1/configs", nil); code == http.StatusOK {
		t.Fatalf("configs without stored ones answered %d: %s", code, body)
	}
}

// The value never shows in a log line the create request reaches.
func TestUIObjectCreateLogValue(t *testing.T) {
	req := agents.UIObjectCreateReq{Kind: "secret", Name: "tok_v1", Labels: uiLabels("tok", 1), Data: []byte(testSecretValue)}
	for _, s := range []string{fmt.Sprint(req), fmt.Sprintf("%v %+v %#v %s", req, req, req, req), req.LogValue().String()} {
		if strings.Contains(s, testSecretValue) {
			t.Fatalf("value printed: %s", s)
		}
	}
	b, _ := json.Marshal(clusterObjectCreateRequest{Name: "tok", Value: "x"})
	if !strings.Contains(string(b), `"value"`) {
		t.Fatalf("request shape %s", b)
	}
}

// Deleting by the Swarm name of a version erases the stored value as well,
// so the object can't be pushed back afterwards.
func TestClusterSecretDeleteBySwarmName(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: testSecretValue}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	if code, body := e.objAction("root", http.MethodDelete, "secrets/tok_v1", nil); code != http.StatusNoContent {
		t.Fatalf("delete %d: %s", code, body)
	}
	if len(f.removes) != 1 {
		t.Fatalf("removes %+v", f.removes)
	}
	if _, err := e.h.SwarmObjects.Get(context.Background(), "c1", "secret", "tok"); !errors.Is(err, swarmobjects.ErrNotFound) {
		t.Fatalf("still stored after delete by Swarm name: %v", err)
	}
	if code, body := e.objAction("root", http.MethodPost, "secrets/tok/push", nil); code != http.StatusNotFound {
		t.Fatalf("push after delete %d: %s", code, body)
	}
}

// A list the manager cut short can't prove a name is free or find every
// version, so writes are refused.
func TestClusterObjectWritesRefusedOnTruncatedList(t *testing.T) {
	e, f := newUIEnv(t, true)
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "tok", Value: "v"}); code != http.StatusCreated {
		t.Fatalf("%d: %s", code, body)
	}
	f.omu.Lock()
	f.objects.Truncated = true
	f.omu.Unlock()
	if code, body := e.createObj("secret", clusterObjectCreateRequest{Name: "other", Value: "v"}); code != http.StatusConflict || !strings.Contains(body, "swarm_object_refused") {
		t.Fatalf("create %d: %s", code, body)
	}
	if code, body := e.objAction("root", http.MethodDelete, "secrets/tok", nil); code != http.StatusConflict || !strings.Contains(body, "swarm_object_refused") {
		t.Fatalf("delete %d: %s", code, body)
	}
	if len(f.creates) != 1 || len(f.removes) != 0 {
		t.Fatalf("writes %d creates %d removes", len(f.creates), len(f.removes))
	}
}

// Deleting a cluster erases every version of the values stored for its
// page, those of other clusters stay; the Swarm keeps its objects and the
// audit entry carries only their number.
func TestDeleteClusterErasesStoredValues(t *testing.T) {
	e, f := newUIEnv(t, true)
	ctx := context.Background()
	store := e.h.SwarmObjects
	if _, err := e.db.Exec(`INSERT INTO clusters (id, name, origin_host) VALUES ('c2', 'other', 'a2')`); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ cluster, kind, name string }{{"c1", objectSecret, "tok"}, {"c1", objectSecret, "old"}, {"c1", objectConfig, "conf"}, {"c2", objectSecret, "tok"}} {
		o, err := store.Create(ctx, x.cluster, x.kind, x.name, "", []byte(testSecretValue))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Rotate(ctx, o, "", []byte(testSecretValue+"-2")); err != nil {
			t.Fatal(err)
		}
		if x.name == "old" {
			if err := store.Delete(ctx, o); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := len(f.objects.Secrets) + len(f.objects.Configs)
	root := e.login("root").User
	ctx = middleware.WithIdentity(ctx, middleware.Identity{UserID: root.ID, Access: e.h.Roles.AccessFor(root.ID)})

	var view clusterAccessView
	rr := clusterIDCall(ctx, e.h.ClusterAccess, http.MethodGet, "c1")
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil || view.Counts["secrets"] != 1 || view.Counts["configs"] != 1 {
		t.Fatalf("access %s", rr.Body)
	}
	if rr := clusterIDCall(ctx, e.h.DeleteCluster, http.MethodDelete, "c1"); rr.Code != http.StatusNoContent {
		t.Fatalf("delete %d: %s", rr.Code, rr.Body)
	}
	var objects, versions int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM swarm_objects WHERE cluster_id = 'c1'`).Scan(&objects); err != nil {
		t.Fatal(err)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM swarm_object_versions`).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if objects != 0 || versions != 2 {
		t.Errorf("%d objects of the deleted cluster, %d versions in all; want 0 and the 2 of the other cluster", objects, versions)
	}
	var compact string
	if err := e.db.QueryRow(`SELECT value FROM settings WHERE key = 'db.compact_pending'`).Scan(&compact); err != nil {
		t.Errorf("no compaction scheduled: %v", err)
	}
	if after := len(f.objects.Secrets) + len(f.objects.Configs); after != before {
		t.Errorf("the Swarm has %d objects, had %d", after, before)
	}
	text := e.auditText(t)
	if !strings.Contains(text, `"secrets":1`) || !strings.Contains(text, `"configs":1`) || strings.Contains(text, testSecretValue) {
		t.Errorf("audit %s", text)
	}
}

// A role with only Hosts: Manage deletes a cluster without stored values.
// With values it also needs the manage permission of their kind on the
// cluster; the preview names what is missing and a refused delete changes
// nothing.
func TestDeleteClusterWithValuesNeedsManage(t *testing.T) {
	both := []rbac.Perm{rbac.PermSecretsManage, rbac.PermConfigsManage}
	tests := []struct {
		name    string
		kinds   []string
		deleted bool // the values were deleted on the cluster page before
		extra   []rbac.Perm
		scope   rbac.Scope
		missing []rbac.Perm
	}{
		{name: "no values"},
		{name: "deleted values", kinds: []string{objectSecret, objectConfig}, deleted: true},
		{name: "secret", kinds: []string{objectSecret}, missing: both[:1]},
		{name: "config", kinds: []string{objectConfig}, missing: both[1:]},
		{name: "both", kinds: []string{objectSecret, objectConfig}, missing: both},
		{name: "manage on the cluster", kinds: []string{objectSecret, objectConfig}, extra: both, scope: rbac.Scope{Type: rbac.ScopeCluster, Host: "c1"}},
		{name: "manage on another cluster", kinds: []string{objectSecret}, extra: both, scope: rbac.Scope{Type: rbac.ScopeCluster, Host: "c2"}, missing: both[:1]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := newUIEnv(t, true)
			ctx := context.Background()
			store := e.h.SwarmObjects
			for _, kind := range tt.kinds {
				o, err := store.Create(ctx, "c1", kind, "x", "", []byte(testSecretValue))
				if err != nil {
					t.Fatal(err)
				}
				if tt.deleted {
					if err := store.Delete(ctx, o); err != nil {
						t.Fatal(err)
					}
				}
			}
			e.role("hosts-manager", []rbac.Perm{rbac.PermClustersCreate})
			u := e.user("hosta", "hosts-manager")
			if tt.extra != nil {
				e.role("values", tt.extra)
				if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: u.ID, Role: "values", Scope: tt.scope, Source: rbac.SourceManual}); err != nil {
					t.Fatal(err)
				}
			}
			ctx = middleware.WithIdentity(ctx, middleware.Identity{UserID: u.ID, Access: e.h.Roles.AccessFor(u.ID)})

			var view clusterAccessView
			rr := clusterIDCall(ctx, e.h.ClusterAccess, http.MethodGet, "c1")
			if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil || !slices.Equal(view.Missing, tt.missing) {
				t.Fatalf("access %d %s, want missing %v", rr.Code, rr.Body, tt.missing)
			}

			rr = clusterIDCall(ctx, e.h.DeleteCluster, http.MethodDelete, "c1")
			if tt.missing == nil {
				if rr.Code != http.StatusNoContent {
					t.Fatalf("delete %d %s", rr.Code, rr.Body)
				}
				return
			}
			var refusal struct {
				Error   string      `json:"error"`
				Code    string      `json:"code"`
				Missing []rbac.Perm `json:"missing"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &refusal); err != nil || rr.Code != http.StatusForbidden ||
				refusal.Code != "cluster_values_need_manage" || !slices.Equal(refusal.Missing, tt.missing) {
				t.Fatalf("delete %d %s", rr.Code, rr.Body)
			}
			for _, p := range tt.missing {
				if !strings.Contains(refusal.Error, string(p)) {
					t.Errorf("the message %q doesn't name %s", refusal.Error, p)
				}
			}
			for _, kind := range tt.kinds {
				if l, err := store.List(context.Background(), "c1", kind); err != nil || len(l) != 1 {
					t.Errorf("%s after the refused delete: %v %v", kind, l, err)
				}
			}
		})
	}
}
