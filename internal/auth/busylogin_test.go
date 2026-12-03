package auth

import (
	"context"
	"testing"
	"time"
)

// A writer that keeps the write lock for longer than busy_timeout must not
// fail a sign-in or a token refresh.
func TestSignInWaitsForALongWriter(t *testing.T) {
	svc, database := newTestService(t)
	ctx := context.Background()
	if _, err := svc.CreateUser(ctx, "ada", "", "Correct-Horse-9", ""); err != nil {
		t.Fatal(err)
	}
	hold := func() {
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(6*time.Second, func() { _ = tx.Rollback() })
	}
	hold()
	res, err := svc.Login(ctx, "ada", "Correct-Horse-9", "test", "127.0.0.1")
	if err != nil {
		t.Fatalf("login while the database is busy: %v", err)
	}
	hold()
	if _, err := svc.Refresh(ctx, res.RefreshToken); err != nil {
		t.Fatalf("refresh while the database is busy: %v", err)
	}
	var failed, counted int
	if err := database.QueryRow(`SELECT failed_login_attempts, login_limit_count FROM users WHERE username = 'ada'`).Scan(&failed, &counted); err != nil {
		t.Fatal(err)
	}
	if failed != 0 || counted != 0 {
		t.Fatalf("counters after a successful sign-in: failed %d, counted %d, want 0", failed, counted)
	}
}
