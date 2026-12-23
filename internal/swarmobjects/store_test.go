package swarmobjects

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

func newStore(t *testing.T, encrypt bool) *Store {
	t.Helper()
	db, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sec, err := secrets.New(filepath.Join(t.TempDir(), "key"), encrypt)
	if err != nil {
		t.Fatal(err)
	}
	addClusters(t, db)
	return NewStore(db, sec)
}

func addClusters(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO clusters (id, name, origin_host) VALUES ('c1', 'c1', 'local'), ('c2', 'c2', 'local')`); err != nil {
		t.Fatal(err)
	}
}

func stored(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT value_sealed FROM swarm_object_versions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func TestCreateSealsAndOpens(t *testing.T) {
	tests := []struct {
		name    string
		encrypt bool
		kind    string
		wantErr error
		sealed  bool
	}{
		{"secret, encryption on", true, KindSecret, nil, true},
		{"secret, encryption off", false, KindSecret, ErrEncryptionOff, false},
		{"config, encryption on", true, KindConfig, nil, true},
		{"config, encryption off", false, KindConfig, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t, tc.encrypt)
			ctx := context.Background()
			value := []byte("hunter2-value\x00\xff")
			o, err := s.Create(ctx, "c1", tc.kind, "db_pw", "alice", value)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if got := stored(t, s); len(got) != 0 {
					t.Fatalf("refused create stored %d rows", len(got))
				}
				return
			}
			v, ok := o.Active()
			if !ok || v.Version != 1 || v.SwarmName != "db_pw_v1" || v.CreatedBy != "alice" {
				t.Fatalf("active = %+v %v", v, ok)
			}
			for _, raw := range stored(t, s) {
				if strings.Contains(raw, "hunter2") || secrets.IsSealed(raw) != tc.sealed {
					t.Fatalf("stored %q, sealed want %v", raw, tc.sealed)
				}
			}
			got, err := s.Value(ctx, o, 1)
			if err != nil || string(got) != string(value) {
				t.Fatalf("value = %q, %v", got, err)
			}
		})
	}
}

func TestNamesAreUniquePerClusterAndKind(t *testing.T) {
	s := newStore(t, true)
	ctx := context.Background()
	if _, err := s.Create(ctx, "c1", KindSecret, "tok", "", []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "c1", KindSecret, "tok", "", []byte("b")); !errors.Is(err, ErrExists) {
		t.Fatalf("second create: %v", err)
	}
	for _, c := range []struct{ cluster, kind string }{{"c2", KindSecret}, {"c1", KindConfig}} {
		if _, err := s.Create(ctx, c.cluster, c.kind, "tok", "", []byte("c")); err != nil {
			t.Fatalf("%s/%s: %v", c.cluster, c.kind, err)
		}
	}
}

func TestCreateNeedsTheCluster(t *testing.T) {
	s := newStore(t, true)
	if _, err := s.Create(context.Background(), "gone", KindSecret, "tok", "", []byte("a")); !errors.Is(err, ErrNoCluster) {
		t.Fatalf("create on a removed cluster: %v", err)
	}
	if v := stored(t, s); len(v) != 0 {
		t.Fatalf("%d values stored for a removed cluster", len(v))
	}
}

func TestDeleteErasesValueAndFreesName(t *testing.T) {
	s := newStore(t, true)
	ctx := context.Background()
	o, err := s.Create(ctx, "c1", KindSecret, "tok", "", []byte("first"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "c1", KindSecret, "tok"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
	if _, err := s.Value(ctx, o, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("value after delete: %v", err)
	}
	for _, raw := range stored(t, s) {
		if raw != "" {
			t.Fatalf("deleted value still stored: %q", raw)
		}
	}
	again, err := s.Create(ctx, "c1", KindSecret, "tok", "", []byte("second"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Value(ctx, again, 1); string(got) != "second" {
		t.Fatalf("recreated value = %q", got)
	}
	names, err := s.ActiveNames(ctx, "c1", KindSecret)
	if err != nil || len(names) != 1 || names["tok"] != "tok_v1" {
		t.Fatalf("active names = %v, %v", names, err)
	}
}

func TestDropAndSwarmID(t *testing.T) {
	s := newStore(t, true)
	ctx := context.Background()
	o, err := s.Create(ctx, "c1", KindConfig, "app.conf", "", []byte("x=1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSwarmID(ctx, o, 1, "abc123"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "c1", KindConfig, "app.conf")
	if err != nil || got.Versions[0].SwarmID != "abc123" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if err := s.Drop(ctx, o); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List(ctx, "c1", KindConfig); len(list) != 0 || len(stored(t, s)) != 0 {
		t.Fatalf("drop left %v", list)
	}
}

func TestEncryptionTurnedOffLater(t *testing.T) {
	dir := t.TempDir()
	db, err := dbtest.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	addClusters(t, db)
	on, err := secrets.New(filepath.Join(dir, "key"), true)
	if err != nil {
		t.Fatal(err)
	}
	o, err := NewStore(db, on).Create(context.Background(), "c1", KindSecret, "tok", "", []byte("v"))
	if err != nil {
		t.Fatal(err)
	}
	off, err := secrets.New(filepath.Join(dir, "key"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(db, off).Value(context.Background(), o, 1); !errors.Is(err, secrets.ErrSealedButDisabled) {
		t.Fatalf("value with encryption off: %v", err)
	}
}

func TestRotate(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, true)
	o, err := s.Create(ctx, "c1", KindSecret, "tok", "alice", []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	v2, err := s.Rotate(ctx, o, "bob", []byte("two"))
	if err != nil || v2.Version != 2 || v2.SwarmName != "tok_v2" {
		t.Fatalf("rotate %+v %v", v2, err)
	}
	if _, err := s.Rotate(ctx, o, "bob", []byte("stale")); !errors.Is(err, ErrChanged) {
		t.Fatalf("rotate from a stale read: %v", err)
	}
	o, _ = s.Get(ctx, "c1", KindSecret, "tok")
	if a, _ := o.Active(); a.Version != 2 || a.CreatedBy != "bob" {
		t.Fatalf("active %+v", a)
	}
	if r := o.Retiring(); len(r) != 1 || r[0].Version != 1 {
		t.Fatalf("retiring %+v", r)
	}
	if got, err := s.Value(ctx, o, 2); err != nil || string(got) != "two" {
		t.Fatalf("value v2 %q %v", got, err)
	}
	if names, _ := s.ActiveNames(ctx, "c1", KindSecret); names["tok"] != "tok_v2" {
		t.Fatalf("active names %v", names)
	}
	for _, v := range stored(t, s) {
		if !secrets.IsSealed(v) || strings.Contains(v, "two") {
			t.Fatalf("stored %q", v)
		}
	}

	if err := s.Gone(ctx, o, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Value(ctx, o, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("value of a gone version: %v", err)
	}
	o, _ = s.Get(ctx, "c1", KindSecret, "tok")
	if len(o.Versions) != 1 || len(o.Retiring()) != 0 {
		t.Fatalf("versions %+v", o.Versions)
	}
	if n, _ := s.NextVersion(ctx, o); n != 3 {
		t.Fatalf("next %d, want 3: a gone version's number is not reused", n)
	}
	v3, err := s.Rotate(ctx, o, "bob", []byte("three"))
	if err != nil || v3.Version != 3 {
		t.Fatalf("rotate %+v %v", v3, err)
	}
	if err := s.Gone(ctx, o, 3); err != nil {
		t.Fatal(err)
	}
	if o, _ = s.Get(ctx, "c1", KindSecret, "tok"); func() bool { a, ok := o.Active(); return !ok || a.Version != 3 }() {
		t.Fatalf("Gone touched the active version: %+v", o.Versions)
	}

	if err := s.UndoRotate(ctx, o, 3, 2); err != nil {
		t.Fatal(err)
	}
	o, _ = s.Get(ctx, "c1", KindSecret, "tok")
	if a, _ := o.Active(); a.Version != 2 || len(o.Versions) != 1 {
		t.Fatalf("after undo %+v", o.Versions)
	}
	if got, _ := s.Value(ctx, o, 2); string(got) != "two" {
		t.Fatalf("value after undo %q", got)
	}
}

func TestRotateSecretNeedsEncryption(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, false)
	o, err := s.Create(ctx, "c1", KindConfig, "site", "alice", []byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rotate(ctx, o, "alice", []byte("b")); err != nil {
		t.Fatalf("config rotate without encryption: %v", err)
	}
	sec := o
	sec.Kind = KindSecret
	if _, err := s.Rotate(ctx, sec, "alice", []byte("c")); !errors.Is(err, ErrEncryptionOff) {
		t.Fatalf("secret rotate without encryption: %v", err)
	}
}
