package db

import (
	"path/filepath"
	"testing"
)

// New installs deploy with docker compose's library, upgraded ones keep the
// classic engine until someone switches a host.
func TestHostEnginesMigration(t *testing.T) {
	for _, tt := range []struct {
		name     string
		upgraded bool
		want     string
	}{{"new install", false, "compose"}, {"upgrade", true, "classic"}} {
		t.Run(tt.name, func(t *testing.T) {
			database, err := Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			if tt.upgraded {
				if err := migrateUpTo(database, "20261211232529_session_rotated_at.sql"); err != nil {
					t.Fatal(err)
				}
			} else if err := Migrate(database); err != nil {
				t.Fatal(err)
			}
			if _, err := database.Exec(`INSERT INTO users (id, username, password) VALUES ('u1', 'admin', 'x')`); err != nil {
				t.Fatal(err)
			}
			// The second start finds a user in both cases and must change nothing.
			for range 2 {
				if err := Migrate(database); err != nil {
					t.Fatal(err)
				}
				var got string
				if err := database.QueryRow(`SELECT engine FROM host_engines WHERE host_id = '*'`).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != tt.want {
					t.Fatalf("default engine is %s, want %s", got, tt.want)
				}
			}
		})
	}
}
