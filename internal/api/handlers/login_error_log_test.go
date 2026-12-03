package handlers

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The answer hides the cause of a failed sign-in; the log has to name it,
// without the credentials.
func TestLoginErrorIsLogged(t *testing.T) {
	e := newAuthzEnv(t)
	e.user("op", "operator")
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	if err := e.db.Close(); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	e.h.Login(w, httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(`{"username":"op","password":"`+testPassword+`"}`)))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", w.Code)
	}
	out := buf.String()
	if !strings.Contains(out, "auth: login") || !strings.Contains(out, "database is closed") {
		t.Errorf("log does not name the cause: %q", out)
	}
	if strings.Contains(out, testPassword) {
		t.Error("log contains the password")
	}
}
