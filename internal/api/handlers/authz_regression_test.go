package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/pquerna/otp/totp"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/apitokens"
	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/ratelimit"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

const testPassword = "correct horse battery"

type authzEnv struct {
	t      *testing.T
	db     *sql.DB
	h      *Handlers
	router chi.Router
	// wsEnded receives when the /ws/test handler returns.
	wsEnded chan struct{}
	// roleScopes are the scopes e.user assigns a test role on.
	roleScopes map[string][]rbac.Scope
}

// newAuthzEnv wires the real auth middleware, RBAC store, API tokens and
// notices against a migrated database, with the same route split as
// router.go: REST routes behind NewAuth, WebSocket routes outside it.
func newAuthzEnv(t *testing.T) *authzEnv {
	t.Helper()
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ctx := context.Background()
	authSvc := auth.NewService(database, []byte("0123456789abcdef0123456789abcdef"))
	roles := rbac.NewStore(database)
	if err := roles.Load(ctx); err != nil {
		t.Fatal(err)
	}
	tokens := apitokens.New(database)

	prevRBAC, prevTokens := middleware.RBACStore, middleware.APITokensStore
	middleware.RBACStore, middleware.APITokensStore = roles, tokens

	h := &Handlers{
		Auth:      authSvc,
		Roles:     roles,
		APITokens: tokens,
		Notices:   notices.NewService(database),
		Hosts:     host.NewRegistry(nil, nil),

		mfaDisableLimiter: ratelimit.New(5, time.Minute, time.Minute),
	}
	// Without a Docker daemon in the test, a host runs nothing.
	h.ownVolumeSets = func(ctx context.Context, hostID string) (host.OwnVolumes, error) {
		set, err := h.listOwnVolumes(ctx, hostID)
		if errors.Is(err, host.ErrNoDocker) || errors.Is(err, host.ErrAgentOffline) || errors.Is(err, host.ErrUnknownHost) {
			return host.OwnVolumes{}, nil
		}
		return set, err
	}
	// A server doesn't wait for its WebSocket handlers when it closes, and
	// these and their watchers read the stores that are put back here.
	var requests sync.WaitGroup
	t.Cleanup(func() {
		requests.Wait()
		h.wsWatchers.Wait()
		middleware.RBACStore, middleware.APITokensStore = prevRBAC, prevTokens
	})
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			defer requests.Done()
			next.ServeHTTP(w, r)
		})
	})
	r.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(authSvc))
		r.Get("/me", h.Me)
		r.Post("/ws/ticket", h.WSTicket)
		r.Delete("/mfa", h.MFADisable)
		r.Put("/users/{id}/password", h.ChangeUserPassword)
		r.Get("/settings/api-tokens", h.ListAPITokens)
		r.Post("/settings/api-tokens", h.CreateAPIToken)
		r.Delete("/settings/api-tokens/{id}", h.RevokeAPIToken)
		r.Delete("/users/{id}/mfa", h.MFAReset)
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Get("/needs-deploy", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
	})
	r.Get("/ws/logs/{id}", h.WSLogs)
	r.Get("/ws/exec/{id}", h.WSExec)
	r.Get("/ws/stats/{id}", h.WSStats)
	r.Get("/ws/events", h.WSEvents)
	// Minimal WS endpoint with the real auth + watcher, for tests that need
	// a live connection without Docker.
	wsEnded := make(chan struct{}, 1)
	r.Get("/ws/test", func(w http.ResponseWriter, r *http.Request) {
		defer func() { wsEnded <- struct{}{} }()
		r, ok := h.wsAuth(w, r, rbac.PermContainersExec)
		if !ok {
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		h.wsWatch(r, conn, rbac.PermContainersExec, &rbac.Resource{HostID: "local"})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	// Reports on every re-check whether the refreshed caller still sees
	// the local host, the way /ws/events filters its stream.
	r.Get("/ws/refresh", func(w http.ResponseWriter, r *http.Request) {
		r, ok := h.wsAuth(w, r, rbac.PermSystemView)
		if !ok {
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		done := make(chan struct{})
		var mu sync.Mutex
		h.wsWatchRefresh(r, conn, rbac.PermSystemView, nil, func(nr *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			_ = conn.WriteJSON(map[string]bool{"local": h.inReadScope(nr, "local", "")})
		})
		go func() {
			defer close(done)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		<-done
	})
	authSvc.SetAccessHooks(func(ctx context.Context) {
		if err := roles.Load(ctx); err != nil {
			t.Error(err)
		}
	}, h.SyncIdPAssignments)
	return &authzEnv{t: t, db: database, h: h, router: r, wsEnded: wsEnded, roleScopes: map[string][]rbac.Scope{}}
}

// user creates an account holding role on the scopes e.role gave it, or
// on everything.
func (e *authzEnv) user(name, role string) *auth.User {
	e.t.Helper()
	ctx := context.Background()
	u, err := e.h.Auth.CreateUser(ctx, name, "", testPassword, "")
	if err != nil {
		e.t.Fatal(err)
	}
	if role == "" {
		return u
	}
	scopes := e.roleScopes[role]
	if len(scopes) == 0 {
		scopes = []rbac.Scope{rbac.Global}
	}
	for _, s := range scopes {
		if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: u.ID, Role: role, Scope: s}); err != nil {
			e.t.Fatal(err)
		}
	}
	return u
}

// setRole replaces every assignment of the user with role on everything.
func (e *authzEnv) setRole(id, role string) {
	e.t.Helper()
	ctx := context.Background()
	for _, a := range e.h.Roles.UserAssignments(id) {
		if err := e.h.Roles.RemoveAssignment(ctx, a.ID); err != nil {
			e.t.Fatal(err)
		}
	}
	if _, err := e.h.Roles.AddAssignment(ctx, rbac.Assignment{UserID: id, Role: role, Scope: rbac.Global}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *authzEnv) login(name string) *auth.LoginResult {
	e.t.Helper()
	res, err := e.h.Auth.Login(context.Background(), name, testPassword, "test", "127.0.0.1")
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func (e *authzEnv) do(method, path, bearer string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			e.t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rr := httptest.NewRecorder()
	e.router.ServeHTTP(rr, req)
	return rr
}

func (e *authzEnv) ticket(bearer, perm string) string {
	e.t.Helper()
	rr := e.do(http.MethodPost, "/ws/ticket?for="+perm, bearer, nil)
	if rr.Code != http.StatusOK {
		e.t.Fatalf("ticket for %s: %d %s", perm, rr.Code, rr.Body)
	}
	var out struct{ Ticket string }
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Ticket
}

func (e *authzEnv) apiToken(bearer, role string) string {
	e.t.Helper()
	rr := e.do(http.MethodPost, "/settings/api-tokens", bearer, map[string]any{"name": "ci", "role": role})
	if rr.Code != http.StatusCreated {
		e.t.Fatalf("create token: %d %s", rr.Code, rr.Body)
	}
	var out struct{ Token string }
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Token
}

func TestMFADisableBypassIsClosed(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	u := e.user("alice", "admin")
	enr, err := e.h.Auth.StartTOTPEnrollment(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Each step below needs a fresh code: an accepted code can't be reused.
	code, _ := totp.GenerateCode(enr.Secret, time.Now().Add(-30*time.Second))
	if _, err := e.h.Auth.VerifyTOTPEnrollment(ctx, u.ID, code); err != nil {
		t.Fatal(err)
	}

	pending := e.login("alice")
	if !pending.MFARequired || pending.MFAToken == "" {
		t.Fatal("expected an MFA challenge")
	}
	if rr := e.do(http.MethodDelete, "/mfa", pending.MFAToken, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("mfa-pending token as Bearer: %d, want 401", rr.Code)
	}
	if rr := e.do(http.MethodGet, "/me", pending.MFAToken, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("mfa-pending token on /me: %d, want 401", rr.Code)
	}

	code, _ = totp.GenerateCode(enr.Secret, time.Now())
	full, err := e.h.Auth.VerifyLoginMFA(ctx, pending.MFAToken, code, "test", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodDelete, "/mfa", full.AccessToken, nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("disable without code: %d, want 400", rr.Code)
	}
	if on, _ := e.h.Auth.HasMFA(ctx, u.ID); !on {
		t.Fatal("MFA disabled without a code")
	}
	code, _ = totp.GenerateCode(enr.Secret, time.Now().Add(30*time.Second))
	if rr := e.do(http.MethodDelete, "/mfa", full.AccessToken, map[string]string{"code": code}); rr.Code != http.StatusNoContent {
		t.Fatalf("disable with code: %d %s", rr.Code, rr.Body)
	}
}

// Every WS endpoint must run as the ticket's identity: a user scoped away
// from the local host, or a role scoped to another host, gets 403 before
// the upgrade. Getting past auth shows up as 400 (httptest can't upgrade).
func TestWSHandlersEnforceScope(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	if err := e.h.Roles.CreateRole(ctx, rbac.RoleInput{
		Name: "remote-ops", Display: "Remote ops",
		Levels: rbac.Levels{"containers": "view"}, Extras: []string{"terminal"},
	}); err != nil {
		t.Fatal(err)
	}
	e.roleScopes["remote-ops"] = []rbac.Scope{{Type: "host", Host: "agent-elsewhere"}}
	e.user("free", "operator")
	tagged := e.user("tagged", "operator")
	e.scopeUser(tagged.ID, "prod")
	e.user("rolescoped", "remote-ops")

	endpoints := []struct{ perm, path string }{
		{"containers.exec", "/ws/exec/c1"},
		{"containers.logs", "/ws/logs/c1"},
		{"containers.view", "/ws/stats/c1"},
	}
	tests := []struct {
		user string
		want int
	}{
		{"free", http.StatusBadRequest},
		{"tagged", http.StatusForbidden},
		{"rolescoped", http.StatusForbidden},
	}
	for _, tt := range tests {
		access := e.login(tt.user).AccessToken
		for _, ep := range endpoints {
			t.Run(tt.user+ep.path, func(t *testing.T) {
				rr := e.do(http.MethodGet, ep.path+"?ticket="+e.ticket(access, ep.perm), "", nil)
				if rr.Code != tt.want {
					t.Errorf("%d, want %d: %s", rr.Code, tt.want, rr.Body)
				}
			})
		}
	}
}

func TestWSTicketsAreSingleUseAndBound(t *testing.T) {
	e := newAuthzEnv(t)
	e.user("op", "operator")
	access := e.login("op").AccessToken

	for _, ep := range []struct{ perm, path string }{
		{"containers.exec", "/ws/exec/c1"},
		{"containers.logs", "/ws/logs/c1"},
		{"containers.view", "/ws/stats/c1"},
		{"system.view", "/ws/events"},
	} {
		t.Run(ep.path, func(t *testing.T) {
			tk := e.ticket(access, ep.perm)
			if rr := e.do(http.MethodGet, ep.path+"?ticket="+tk, "", nil); rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden {
				t.Fatalf("first use rejected: %d", rr.Code)
			}
			if rr := e.do(http.MethodGet, ep.path+"?ticket="+tk, "", nil); rr.Code != http.StatusUnauthorized {
				t.Errorf("replay: %d, want 401", rr.Code)
			}
		})
	}

	logs := e.ticket(access, "containers.logs")
	if rr := e.do(http.MethodGet, "/ws/exec/c1?ticket="+logs, "", nil); rr.Code != http.StatusForbidden {
		t.Errorf("logs ticket on exec: %d, want 403", rr.Code)
	}
	if rr := e.do(http.MethodGet, "/ws/exec/c1?ticket="+access, "", nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("access token as ticket: %d, want 401", rr.Code)
	}
	e.user("v", "viewer")
	if rr := e.do(http.MethodPost, "/ws/ticket?for=containers.exec", e.login("v").AccessToken, nil); rr.Code != http.StatusForbidden {
		t.Errorf("viewer exec ticket: %d, want 403", rr.Code)
	}
}

func TestAPITokenFollowsOwner(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	owner := e.user("owner", "host-admin")
	token := e.apiToken(e.login("owner").AccessToken, "host-admin")

	if rr := e.do(http.MethodGet, "/needs-deploy", token, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("owned token, owner is host admin: %d", rr.Code)
	}

	e.setRole(owner.ID, "viewer")
	if rr := e.do(http.MethodGet, "/needs-deploy", token, nil); rr.Code != http.StatusForbidden {
		t.Errorf("owner demoted to viewer: %d, want 403", rr.Code)
	}
	if rr := e.do(http.MethodPost, "/ws/ticket?for=containers.exec", token, nil); rr.Code != http.StatusForbidden {
		t.Errorf("exec ticket after demotion: %d, want 403", rr.Code)
	}

	e.setRole(owner.ID, "host-admin")
	e.scopeUser(owner.ID, "prod")
	tk := e.ticket(token, "containers.exec")
	if rr := e.do(http.MethodGet, "/ws/exec/c1?ticket="+tk, "", nil); rr.Code != http.StatusForbidden {
		t.Errorf("owner scoped away from host: %d, want 403", rr.Code)
	}

	if err := e.h.Auth.DeleteUser(ctx, owner.ID); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodGet, "/me", token, nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("owner deleted: %d, want 401", rr.Code)
	}
}

func TestLegacyTokenKeepsWorkingAndRaisesNotice(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	e.user("admin", "admin")
	adminAccess := e.login("admin").AccessToken
	token := e.apiToken(adminAccess, "deployer")

	// What the migration does to a token whose creator wasn't recorded.
	if _, err := e.db.Exec(`UPDATE api_tokens SET legacy = 1, created_by_user_id = NULL`); err != nil {
		t.Fatal(err)
	}
	if rr := e.do(http.MethodGet, "/needs-deploy", token, nil); rr.Code != http.StatusNoContent {
		t.Errorf("legacy deployer token: %d, want 204", rr.Code)
	}
	if rr := e.do(http.MethodPost, "/settings/api-tokens", token, map[string]any{"name": "x", "role": "viewer"}); rr.Code != http.StatusForbidden {
		t.Errorf("legacy token minting a token: %d, want 403", rr.Code)
	}

	rr := e.do(http.MethodGet, "/settings/api-tokens", adminAccess, nil)
	var list []apitokens.Token
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Legacy {
		t.Fatalf("list = %+v, want one legacy token", list)
	}
	open, err := e.h.Notices.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 {
		t.Fatalf("open notices = %d, want the legacy-token notice", len(open))
	}
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	e := newAuthzEnv(t)
	u := e.user("pat", "operator")
	current, other := e.login("pat"), e.login("pat")

	rr := e.do(http.MethodPut, "/users/"+u.ID+"/password", current.AccessToken,
		map[string]string{"current_password": testPassword, "password": "another long password"})
	if rr.Code != http.StatusNoContent {
		t.Fatalf("change password: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodGet, "/me", current.AccessToken, nil); rr.Code != http.StatusOK {
		t.Errorf("own session ended: %d", rr.Code)
	}
	if rr := e.do(http.MethodGet, "/me", other.AccessToken, nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("other session still valid: %d", rr.Code)
	}
	if _, err := e.h.Auth.Refresh(context.Background(), other.RefreshToken); err == nil {
		t.Error("other session can still refresh")
	}

	e.user("root", "admin")
	admin := e.login("root").AccessToken
	if rr := e.do(http.MethodPut, "/users/"+u.ID+"/password", admin,
		map[string]string{"password": "reset by an admin"}); rr.Code != http.StatusNoContent {
		t.Fatalf("admin reset: %d %s", rr.Code, rr.Body)
	}
	if rr := e.do(http.MethodGet, "/me", current.AccessToken, nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("admin reset kept a session: %d", rr.Code)
	}
}

func (e *authzEnv) apiTokenWith(bearer string, body map[string]any) (string, int64) {
	e.t.Helper()
	rr := e.do(http.MethodPost, "/settings/api-tokens", bearer, body)
	if rr.Code != http.StatusCreated {
		e.t.Fatalf("create token: %d %s", rr.Code, rr.Body)
	}
	var out struct {
		Token string
		ID    int64
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Token, out.ID
}

func TestManageOthersTokenCantMintPastItsRole(t *testing.T) {
	e := newAuthzEnv(t)
	if err := e.h.Roles.CreateRole(context.Background(), rbac.RoleInput{
		Name: "token-rotator", Display: "Token rotator", Levels: rbac.Levels{"users": "manage"},
	}); err != nil {
		t.Fatal(err)
	}
	e.user("root", "admin")
	rotator := e.apiToken(e.login("root").AccessToken, "token-rotator")
	if rr := e.do(http.MethodPost, "/settings/api-tokens", rotator, map[string]any{"name": "x", "role": "admin"}); rr.Code != http.StatusForbidden {
		t.Errorf("rotator minting an admin token: %d, want 403", rr.Code)
	}
}

func TestAdminMFAResetRefusesOwnAccount(t *testing.T) {
	e := newAuthzEnv(t)
	u := e.user("root", "admin")
	access := e.login("root").AccessToken
	if rr := e.do(http.MethodDelete, "/users/"+u.ID+"/mfa", access, nil); rr.Code != http.StatusBadRequest {
		t.Errorf("self reset via admin route: %d, want 400", rr.Code)
	}
	other := e.user("other", "viewer")
	if rr := e.do(http.MethodDelete, "/users/"+other.ID+"/mfa", access, nil); rr.Code != http.StatusNoContent {
		t.Errorf("resetting another user: %d, want 204", rr.Code)
	}
}

func TestMFADisableIsRateLimited(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	u := e.user("mallory", "viewer")
	access := e.login("mallory").AccessToken
	enr, err := e.h.Auth.StartTOTPEnrollment(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := totp.GenerateCode(enr.Secret, time.Now())
	if _, err := e.h.Auth.VerifyTOTPEnrollment(ctx, u.ID, code); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if rr := e.do(http.MethodDelete, "/mfa", access, map[string]string{"code": "000000"}); rr.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d: %d, want 400", i+1, rr.Code)
		}
	}
	code, _ = totp.GenerateCode(enr.Secret, time.Now())
	if rr := e.do(http.MethodDelete, "/mfa", access, map[string]string{"code": code}); rr.Code != http.StatusTooManyRequests {
		t.Errorf("after 5 wrong codes, even a right one: %d, want 429", rr.Code)
	}
}

func TestTokenMintedByTokenIsCapped(t *testing.T) {
	e := newAuthzEnv(t)
	ctx := context.Background()
	e.user("owner", "operator")
	access := e.login("owner").AccessToken
	parent, parentID := e.apiTokenWith(access, map[string]any{"name": "p", "role": "operator", "expires_in_days": 1})
	_, childID := e.apiTokenWith(parent, map[string]any{"name": "c", "expires_in_days": 0})
	p, err := e.h.APITokens.Get(ctx, parentID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := e.h.APITokens.Get(ctx, childID)
	if err != nil {
		t.Fatal(err)
	}
	if c.ExpiresAt == nil || c.ExpiresAt.After(*p.ExpiresAt) {
		t.Errorf("child expires %v, parent %v: child must not outlive parent", c.ExpiresAt, p.ExpiresAt)
	}

	_, siblingID := e.apiTokenWith(access, map[string]any{"name": "s", "role": "viewer"})
	if rr := e.do(http.MethodDelete, "/settings/api-tokens/"+strconv.FormatInt(siblingID, 10), parent, nil); rr.Code != http.StatusNotFound {
		t.Errorf("token revoking its owner's other token: %d, want 404", rr.Code)
	}
	if rr := e.do(http.MethodDelete, "/settings/api-tokens/"+strconv.FormatInt(parentID, 10), parent, nil); rr.Code != http.StatusNoContent {
		t.Errorf("token revoking itself: %d, want 204", rr.Code)
	}
}

func TestMeShowsEffectiveTokenPermissions(t *testing.T) {
	e := newAuthzEnv(t)
	owner := e.user("owner", "operator")
	token := e.apiToken(e.login("owner").AccessToken, "operator")
	e.setRole(owner.ID, "viewer")
	rr := e.do(http.MethodGet, "/me", token, nil)
	var me struct{ Permissions []string }
	if err := json.Unmarshal(rr.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if len(me.Permissions) == 0 {
		t.Fatal("no permissions listed at all")
	}
	for _, p := range me.Permissions {
		if p == string(rbac.PermStacksDeploy) || p == string(rbac.PermContainersExec) {
			t.Errorf("/me lists %s although the owner is now a viewer", p)
		}
	}
}

// An open WebSocket must end when the session behind its ticket is revoked
// or the caller loses the permission, not only new connections.
func TestOpenWebSocketEndsWithItsSession(t *testing.T) {
	prev := wsRecheckInterval
	wsRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { wsRecheckInterval = prev })

	tests := []struct {
		name   string
		revoke func(e *authzEnv, u *auth.User)
	}{
		{"sessions revoked", func(e *authzEnv, u *auth.User) {
			if _, err := e.h.Auth.RevokeUserSessions(context.Background(), u.ID, ""); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"demoted to viewer", func(e *authzEnv, u *auth.User) {
			e.setRole(u.ID, "viewer")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newAuthzEnv(t)
			srv := httptest.NewServer(e.router)
			defer srv.Close()
			u := e.user("op", "operator")
			tk := e.ticket(e.login("op").AccessToken, "containers.exec")
			conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/test?ticket="+tk, nil)
			if resp != nil {
				resp.Body.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			select {
			case <-e.wsEnded:
				t.Fatal("connection ended before anything was revoked")
			case <-time.After(100 * time.Millisecond):
			}

			tt.revoke(e, u)
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _, err = conn.ReadMessage()
			if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
				t.Errorf("after revoking: %v, want policy-violation close", err)
			}
		})
	}
}

// A stream that filters by scope must use the caller's current scope: a
// user narrowed to a tag stops seeing the local host without reconnecting.
func TestWebSocketFilterFollowsScopeChange(t *testing.T) {
	prev := wsRecheckInterval
	wsRecheckInterval = 20 * time.Millisecond
	t.Cleanup(func() { wsRecheckInterval = prev })

	e := newAuthzEnv(t)
	srv := httptest.NewServer(e.router)
	defer srv.Close()
	u := e.user("op", "operator")
	tk := e.ticket(e.login("op").AccessToken, "system.view")
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/refresh?ticket="+tk, nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	read := func() bool {
		t.Helper()
		var m struct{ Local bool }
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		return m.Local
	}
	if !read() {
		t.Fatal("operator on everything: local host not visible")
	}
	e.scopeUser(u.ID, "elsewhere")
	deadline := time.Now().Add(2 * time.Second)
	for read() {
		if time.Now().After(deadline) {
			t.Fatal("narrowed caller still sees the local host on the open stream")
		}
	}
}

func TestPasswordChangeNeedsTwelveCharacters(t *testing.T) {
	e := newAuthzEnv(t)
	u := e.user("pat", "operator")
	tok := e.login("pat").AccessToken
	tests := []struct {
		name     string
		password string
		want     int
	}{
		{name: "11 characters", password: "abcdefghijk", want: http.StatusBadRequest},
		{name: "12 characters", password: "abcdefghijkl", want: http.StatusNoContent},
	}
	current := testPassword
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := e.do(http.MethodPut, "/users/"+u.ID+"/password", tok,
				map[string]string{"current_password": current, "password": tt.password})
			if rr.Code != tt.want {
				t.Fatalf("status %d, want %d: %s", rr.Code, tt.want, rr.Body)
			}
			if rr.Code == http.StatusNoContent {
				current = tt.password
			}
		})
	}
}
