package agents

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func enrolledSession(t *testing.T, svc *Service) *ConnectedAgent {
	t.Helper()
	ctx := context.Background()
	res, err := svc.Create(ctx, "edge-1")
	if err != nil {
		t.Fatal(err)
	}
	en, err := svc.Enroll(ctx, enrollReq(res.Token))
	if err != nil {
		t.Fatal(err)
	}
	a, err := svc.Get(ctx, en.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	ag := newConnectedAgent(en.AgentID, "edge-1", func() {})
	ag.certFP = a.CertFingerprint
	return ag
}

func holdWriteLock(t *testing.T, svc *Service) *sql.Tx {
	t.Helper()
	tx, err := svc.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func rowStatus(t *testing.T, svc *Service, id string) (status string, since sql.NullString) {
	t.Helper()
	if err := svc.db.QueryRow(`SELECT status, online_since FROM agents WHERE id = ?`, id).Scan(&status, &since); err != nil {
		t.Fatal(err)
	}
	return status, since
}

func waitStatus(t *testing.T, svc *Service, id, want string, online bool) {
	t.Helper()
	end := time.Now().Add(20 * time.Second)
	for {
		status, since := rowStatus(t, svc, id)
		if status == want && since.Valid == online {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("agent row: status %q, online_since %v, want %q", status, since, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAgentConnectsWhileDatabaseIsBusy(t *testing.T) {
	svc, _ := newTestService(t)
	ag := enrolledSession(t, svc)

	tx := holdWriteLock(t, svc)
	if err := svc.markOnline(context.Background(), ag, HelloPayload{Hostname: "edge-host"}); err != nil {
		t.Fatalf("markOnline while the database is busy: %v", err)
	}
	if svc.GetConnected(ag.ID) != ag {
		t.Fatal("session not registered")
	}
	if status, _ := rowStatus(t, svc, ag.ID); status != "offline" {
		t.Fatalf("row written while the lock was held: %q", status)
	}
	_ = tx.Rollback()
	waitStatus(t, svc, ag.ID, "online", true)

	tx = holdWriteLock(t, svc)
	svc.markOffline(ag)
	_ = tx.Rollback()
	waitStatus(t, svc, ag.ID, "offline", false)
}

// A late offline write of an old session must not mark a newer one offline.
func TestLateOfflineWriteKeepsNewerSession(t *testing.T) {
	svc, _ := newTestService(t)
	ctx := context.Background()
	old := enrolledSession(t, svc)
	if err := svc.markOnline(ctx, old, HelloPayload{}); err != nil {
		t.Fatal(err)
	}
	tx := holdWriteLock(t, svc)
	svc.markOffline(old)
	cur := newConnectedAgent(old.ID, old.Name, func() {})
	cur.certFP = old.certFP
	done := make(chan error, 1)
	go func() { done <- svc.markOnline(ctx, cur, HelloPayload{}) }()
	time.Sleep(200 * time.Millisecond)
	_ = tx.Rollback()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	waitStatus(t, svc, old.ID, "online", true)
}

// A session accepted without a row write ends when its certificate was
// replaced before the write went through.
func TestBusyStatusRefusesReplacedCert(t *testing.T) {
	svc, _ := newTestService(t)
	ag := enrolledSession(t, svc)
	ag.certFP = "replaced"
	tx := holdWriteLock(t, svc)
	defer func() { _ = tx.Rollback() }()
	if err := svc.markOnline(context.Background(), ag, HelloPayload{}); err == nil {
		t.Fatal("a session with a replaced certificate was accepted")
	}
	if svc.GetConnected(ag.ID) != nil {
		t.Fatal("refused session stayed registered")
	}
}
