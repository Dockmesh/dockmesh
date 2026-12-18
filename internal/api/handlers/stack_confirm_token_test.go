package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// stoppedFilesHost is filesHost with no stack running, so a deploy also
// deploys the dependencies.
type stoppedFilesHost struct{ filesHost }

func (*stoppedFilesHost) StackStatus(context.Context, string) ([]compose.StatusEntry, error) {
	return nil, nil
}

type modifiedOutsideAnswer struct {
	Code  string   `json:"code"`
	Stack string   `json:"stack"`
	Files []string `json:"files"`
	Token string   `json:"confirm_token"`
}

func modifiedOutsideOf(t *testing.T, rr *httptest.ResponseRecorder) modifiedOutsideAnswer {
	t.Helper()
	var a modifiedOutsideAnswer
	if rr.Code != http.StatusConflict || json.Unmarshal(rr.Body.Bytes(), &a) != nil || a.Code != "modified_outside" || a.Token == "" {
		t.Fatalf("want a modified_outside answer with a token, got %d: %s", rr.Code, rr.Body)
	}
	return a
}

// confirmTokenOf is the confirm_token of a modified_outside answer.
func confirmTokenOf(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	return modifiedOutsideOf(t, rr).Token
}

// A confirmation covers the files the 409 listed with the content they had
// then: a file a container changes after the 409, or one that joins the
// list, makes the confirmed retry answer 409 again with the new list.
func TestConfirmBoundToListedFiles(t *testing.T) {
	e := newScopeEnv(t)
	mgr, err := stacks.NewManager(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.SetSumStore(stacks.NewSumStore(e.db))
	local := &stoppedFilesHost{filesHost{recordingHost: recordingHost{id: "local"}}}
	e.h.Stacks = mgr
	e.h.Hosts = host.NewFixedRegistry(local)
	e.h.StackLocks = stacklock.New()
	e.h.Audit = audit.NewService(e.db, "")
	e.h.Migrations = migration.NewService(e.db, e.h.Hosts, mgr, e.h.Deployments)
	e.h.Dependencies = stacks.NewDependencyStore(e.db)
	e.router.Group(func(r chi.Router) {
		r.Use(middleware.NewAuth(e.h.Auth))
		r.With(middleware.RequirePerm(rbac.PermStacksDeploy)).Post("/stacks/{name}/deploy", e.h.DeployStack)
	})
	e.user("root", "admin")
	tok := e.login("root").AccessToken
	if _, err := mgr.Create("app", "services:\n  web:\n    image: x\n    env_file: [db.env, extra.env]\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Deployments.Set(context.Background(), "app", "local", "deployed"); err != nil {
		t.Fatal(err)
	}
	dir, err := mgr.Dir("app")
	if err != nil {
		t.Fatal(err)
	}
	writeOutside(t, dir, "db.env", "PW=one\n")
	writeOutside(t, dir, "extra.env", "A=1\n")
	deploy := func(query string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/stacks/app/deploy"+query, tok, nil)
	}

	first := modifiedOutsideOf(t, deploy(""))
	if !slices.Equal(first.Files, []string{"db.env", "extra.env"}) {
		t.Fatalf("listed %v", first.Files)
	}
	if again := confirmTokenOf(t, deploy("")); again != first.Token {
		t.Fatalf("token moved without a change: %s, then %s", first.Token, again)
	}
	modifiedOutsideOf(t, deploy("?confirm_external=1"))

	writeOutside(t, dir, "db.env", "PW=two\n")
	second := modifiedOutsideOf(t, deploy("?confirm_external="+first.Token))
	if second.Token == first.Token || !slices.Equal(second.Files, []string{"db.env", "extra.env"}) {
		t.Fatalf("after a change between 409 and confirm: %+v", second)
	}
	if len(local.got) != 0 {
		t.Fatal("deployed with a confirmation of other content")
	}
	if rr := deploy("?confirm_external=" + second.Token); rr.Code != http.StatusOK {
		t.Fatalf("confirmed what was listed: %d %s", rr.Code, rr.Body)
	}
	if got := string(local.got[0]["db.env"]); got != "PW=two\n" {
		t.Fatalf("deployed %q", got)
	}

	// A file joining the list after the 409 is not covered either.
	writeOutside(t, dir, "db.env", "PW=three\n")
	third := modifiedOutsideOf(t, deploy(""))
	writeOutside(t, dir, "extra.env", "A=2\n")
	if fourth := modifiedOutsideOf(t, deploy("?confirm_external="+third.Token)); !slices.Equal(fourth.Files, []string{"db.env", "extra.env"}) {
		t.Fatalf("new list %v", fourth.Files)
	}

	// A deploy that also deploys a dependency confirms each stack with the
	// token of its own 409.
	if _, err := mgr.Create("db", "services:\n  db:\n    image: y\n", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.h.Dependencies.Set(context.Background(), "app", []string{"db"}); err != nil {
		t.Fatal(err)
	}
	depDir, err := mgr.Dir("db")
	if err != nil {
		t.Fatal(err)
	}
	writeOutside(t, depDir, "compose.yaml", "services:\n  db:\n    image: z\n")
	own := confirmTokenOf(t, deploy(""))
	dep := modifiedOutsideOf(t, deploy("?confirm_external="+own))
	if dep.Stack != "db" || dep.Token == own {
		t.Fatalf("dependency answer %+v", dep)
	}
	if rr := deploy("?confirm_external=" + dep.Token); rr.Code != http.StatusConflict {
		t.Fatalf("the dependency's token confirmed the stack itself: %d %s", rr.Code, rr.Body)
	}
	if rr := deploy("?confirm_external=" + own + "&confirm_external=" + dep.Token); rr.Code != http.StatusOK {
		t.Fatalf("both confirmed: %d %s", rr.Code, rr.Body)
	}
	if calls := local.took(); !slices.Equal(calls, []string{"deploy app", "deploy db", "deploy app"}) {
		t.Errorf("calls = %v", calls)
	}
}
