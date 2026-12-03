package targets

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/notices"
)

func TestKeepHostKey(t *testing.T) {
	stored := map[string]any{"host": "a.example", "port": 22, "host_key": "ssh-ed25519 OLD", "host_key_pending": "ssh-ed25519 NEW"}
	tests := []struct {
		name        string
		oldType     string
		oldCfg      any
		newCfg      map[string]any
		wantKey     any
		wantPending any
	}{
		{"same server keeps keys", "sftp", stored, map[string]any{"host": "a.example"}, "ssh-ed25519 OLD", "ssh-ed25519 NEW"},
		{"client key ignored", "sftp", stored, map[string]any{"host": "a.example", "host_key": "ssh-ed25519 EVIL"}, "ssh-ed25519 OLD", "ssh-ed25519 NEW"},
		{"other host drops keys", "sftp", stored, map[string]any{"host": "b.example", "host_key": "ssh-ed25519 OLD"}, nil, nil},
		{"other port drops keys", "sftp", stored, map[string]any{"host": "a.example", "port": 2222}, nil, nil},
		{"new target", "", nil, map[string]any{"host": "a.example", "host_key": "ssh-ed25519 EVIL"}, nil, nil},
		{"type change", "s3", map[string]any{"host_key": "x"}, map[string]any{"host": "a.example"}, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := KeepHostKey(tc.oldType, tc.oldCfg, "sftp", tc.newCfg).(map[string]any)
			if !ok {
				t.Fatalf("not a map")
			}
			if got["host_key"] != tc.wantKey || got["host_key_pending"] != tc.wantPending {
				t.Errorf("got host_key=%v pending=%v, want %v %v", got["host_key"], got["host_key_pending"], tc.wantKey, tc.wantPending)
			}
		})
	}
}

func TestStoredTargetHostKey(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ctx := context.Background()
	st := NewTargetStore(database, nil)
	n := notices.NewService(database)
	tgt, err := st.Create(ctx, TargetInput{Name: "offsite", Type: "sftp", Config: map[string]any{"host": "a.example", "username": "u"}})
	if err != nil {
		t.Fatal(err)
	}
	tf := TOFU{Rec: TargetKeyRecorder(database, tgt.ID), Notices: n, ID: "target:1", Label: "t"}

	if err := tf.Handle(ctx, HostKeyEvent{Kind: "recorded", Key: "ssh-ed25519 ONE"}); err != nil {
		t.Fatal(err)
	}
	var changed *HostKeyChangedError
	if err := tf.Handle(ctx, HostKeyEvent{Kind: "recorded", Key: "ssh-ed25519 EVIL"}); !errors.As(err, &changed) {
		t.Fatalf("racing record: err = %v, want HostKeyChangedError", err)
	}

	// Editing the target must neither drop nor replace the recorded key.
	if _, err := st.Update(ctx, tgt.ID, TargetInput{Name: "offsite", Type: "sftp", Config: map[string]any{"host": "a.example", "username": "v"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.AcceptHostKey(ctx, tgt.ID, n); err != nil {
		t.Fatal(err)
	}
	got, err := st.Get(ctx, tgt.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := got.Config.(map[string]any)
	if cfg["host_key"] != "ssh-ed25519 EVIL" || cfg["host_key_pending"] != nil || cfg["username"] != "v" {
		t.Errorf("after accept: %v", cfg)
	}
	if err := st.AcceptHostKey(ctx, tgt.ID, n); !errors.Is(err, ErrNoPendingHostKey) {
		t.Errorf("second accept: err = %v", err)
	}
}

func TestRecordedKeyNoticeStays(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ctx := context.Background()
	tgt, err := NewTargetStore(database, nil).Create(ctx, TargetInput{Name: "offsite", Type: "sftp", Config: map[string]any{"host": "a.example", "username": "u"}})
	if err != nil {
		t.Fatal(err)
	}
	n := notices.NewService(database)
	tf := TOFU{Rec: TargetKeyRecorder(database, tgt.ID), Notices: n, ID: "target:1", Label: "t"}
	recorded := func() string {
		t.Helper()
		open, err := n.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range open {
			if x.Key == RecordedNoticeKey("target:1") {
				return x.Body
			}
		}
		return ""
	}
	handle := func(ev HostKeyEvent) {
		t.Helper()
		var changed *HostKeyChangedError
		if err := tf.Handle(ctx, ev); err != nil && !errors.As(err, &changed) {
			t.Fatal(err)
		}
	}
	handle(HostKeyEvent{Kind: "recorded", Key: "ssh-ed25519 ONE", Fingerprint: "SHA256:one"})
	handle(HostKeyEvent{Kind: "matched", Key: "ssh-ed25519 ONE"})
	if !strings.Contains(recorded(), "SHA256:one") {
		t.Fatal("the notice was gone after the next connection")
	}
	if _, err := database.Exec(`UPDATE notices SET created_at = datetime('now', '-8 days')`); err != nil {
		t.Fatal(err)
	}
	handle(HostKeyEvent{Kind: "matched", Key: "ssh-ed25519 ONE"})
	if recorded() != "" {
		t.Error("the notice is still open after a week")
	}

	// A new server for the target records a new key, and the notice names
	// that one.
	for _, fp := range []string{"SHA256:two", "SHA256:three"} {
		if _, err := database.Exec(`UPDATE backup_targets SET config_json = json_remove(config_json, '$.host_key')`); err != nil {
			t.Fatal(err)
		}
		handle(HostKeyEvent{Kind: "recorded", Key: "ssh-ed25519 " + fp, Fingerprint: fp})
		if !strings.Contains(recorded(), fp) {
			t.Errorf("notice doesn't name %s", fp)
		}
	}
	handle(HostKeyEvent{Kind: "changed", Key: "ssh-ed25519 FOUR", Fingerprint: "SHA256:four", OldFingerprint: "SHA256:three"})
	if recorded() != "" {
		t.Error("the recorded key's notice is open next to the one about its change")
	}

	// The pending key and its notice move together.
	handle(HostKeyEvent{Kind: "changed", Key: "ssh-ed25519 FIVE", Fingerprint: "SHA256:five", OldFingerprint: "SHA256:three"})
	open, err := n.Open(ctx)
	if err != nil || len(open) != 1 || !strings.Contains(open[0].Body, "SHA256:five") {
		t.Errorf("notice after a second change: %+v (%v)", open, err)
	}
	ResolveHostKeyNotices(ctx, n, 1)
	if open, _ := n.Open(ctx); len(open) != 0 {
		t.Errorf("left open: %+v", open)
	}
}
