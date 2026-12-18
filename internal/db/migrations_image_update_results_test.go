package db

import (
	"path/filepath"
	"testing"
	"time"
)

// The results of the single-host watcher carry over as checks of the
// server's own host, with the digest each update was announced for.
func TestImageUpdateResultsMigration(t *testing.T) {
	database, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := migrateUpTo(database, "20261218124216_stack_unfinished.sql"); err != nil {
		t.Fatal(err)
	}
	checked := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if _, err := database.Exec(`INSERT INTO image_update_checks
		(image, update_available, local_digest, remote_digest, error, notified_digest, checked_at)
		VALUES ('nginx:1.27', 1, 'sha256:old', 'sha256:new', '', 'sha256:new', ?),
		       ('redis:7', 0, 'sha256:r', 'sha256:r', 'boom', '', ?)`, checked, checked); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Migrate(database); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := database.Query(`SELECT target_kind, target_id, image, update_available, local_digest, remote_digest,
		error, notified_digest, checked_at FROM image_update_results ORDER BY image`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		kind, id, image       string
		update                bool
		local, remote, errMsg string
		notified              string
		checked               time.Time
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.kind, &r.id, &r.image, &r.update, &r.local, &r.remote, &r.errMsg, &r.notified, &r.checked); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	want := []row{
		{"host", "local", "nginx:1.27", true, "sha256:old", "sha256:new", "", "sha256:new", checked},
		{"host", "local", "redis:7", false, "sha256:r", "sha256:r", "boom", "", checked},
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v", got)
	}
	for i := range want {
		if got[i].checked.Equal(want[i].checked) {
			got[i].checked = want[i].checked
		}
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'image_update_checks'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("old table kept")
	}
}
