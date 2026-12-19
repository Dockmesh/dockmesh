package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/notify"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/settings"
	"github.com/dockmesh/dockmesh/internal/setup"
)

func TestMaterializeAgentURLs(t *testing.T) {
	tests := []struct {
		name      string
		listen    string
		agentURL  string
		wantAgent string
	}{
		{name: "derived from the port", listen: ":9443", wantAgent: "wss://dm.lan:9443/connect"},
		{name: "set by hand", listen: ":9443", agentURL: "wss://agents.example.org:443/connect", wantAgent: "wss://agents.example.org:443/connect"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := setup.ApplyValues{DataDir: filepath.Join(t.TempDir(), "dm"), BaseURL: "https://dm.lan:8080", AgentListen: tt.listen, AgentURL: tt.agentURL}
			v.Admin.Username = "admin"
			v.Admin.PasswordHash = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA"
			if err := os.MkdirAll(v.DataDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := materialize(context.Background(), v, ""); err != nil {
				t.Fatal(err)
			}
			conn, err := db.Open(filepath.Join(v.DataDir, "data", "dockmesh.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			st := settings.NewStore(conn)
			if err := st.Load(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := st.Get(settings.KeyAgentPublicURL, ""); got != tt.wantAgent {
				t.Errorf("agent URL %q, want %q", got, tt.wantAgent)
			}
			if fi, err := os.Stat(filepath.Join(v.DataDir, "stacks")); err != nil || !fi.IsDir() {
				t.Errorf("stacks dir: %v", err)
			}
		})
	}
}

// The wizard's minimum age lands in the settings; without one the setting
// stays unset, so updates are announced at once.
func TestMaterializeImageUpdateMinAge(t *testing.T) {
	three := 3
	for _, days := range []*int{&three, nil} {
		v := setup.ApplyValues{DataDir: filepath.Join(t.TempDir(), "dm"), BaseURL: "https://dm.lan:8080", ImageUpdateMinAgeDays: days}
		v.Admin.Username = "admin"
		v.Admin.PasswordHash = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA"
		if err := v.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(v.DataDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := materialize(context.Background(), v, ""); err != nil {
			t.Fatal(err)
		}
		conn, err := db.Open(filepath.Join(v.DataDir, "data", "dockmesh.db"))
		if err != nil {
			t.Fatal(err)
		}
		st := settings.NewStore(conn)
		if err := st.Load(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := ""
		if days != nil {
			want = "3"
		}
		if got := st.Stored(settings.KeyImageUpdateMinAge); got != want {
			t.Errorf("min age %v: stored %q, want %q", days, got, want)
		}
		conn.Close()
	}
}

func TestMaterializeCaddyRoute(t *testing.T) {
	v := setup.ApplyValues{DataDir: filepath.Join(t.TempDir(), "dm"), TLSMode: "caddy", BaseURL: "https://dm.example.org"}
	v.Proxy.ACMEEmail = "ops@example.org"
	v.Proxy.ImageUpdates = "pinned"
	v.Admin.Username = "admin"
	v.Admin.PasswordHash = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA"
	if err := v.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(v.DataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := materialize(context.Background(), v, ""); err != nil {
		t.Fatal(err)
	}
	conn, err := db.Open(filepath.Join(v.DataDir, "data", "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := settings.NewStore(conn)
	if err := st.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.Get(proxy.KeyEnabled, "") != "true" || st.Get(proxy.KeyACMEEmail, "") != "ops@example.org" {
		t.Errorf("proxy settings %q %q", st.Get(proxy.KeyEnabled, ""), st.Get(proxy.KeyACMEEmail, ""))
	}
	if got := st.Get(proxy.KeyImageUpdates, ""); got != "pinned" {
		t.Errorf("image update mode %q", got)
	}
	var host, upstream, mode string
	var enabled int
	if err := conn.QueryRow(`SELECT host, upstream, tls_mode, enabled FROM proxy_routes`).Scan(&host, &upstream, &mode, &enabled); err != nil {
		t.Fatal(err)
	}
	if host != "dm.example.org" || upstream != "127.0.0.1:8080" || mode != "auto" || enabled != 1 {
		t.Errorf("route %s → %s %s %d", host, upstream, mode, enabled)
	}
	routes, err := proxy.NewService(conn, nil, true).ListRoutes(context.Background())
	if err != nil || len(routes) != 1 {
		t.Fatalf("the proxy does not read the route: %v %d", err, len(routes))
	}
}

func TestMaterializeNotification(t *testing.T) {
	v := setup.ApplyValues{DataDir: filepath.Join(t.TempDir(), "dm"), BaseURL: "https://dm.lan:8080",
		Notifications: []setup.NotificationValues{{Type: "ntfy", Name: "ops", Config: []byte(`{"url":"https://ntfy.sh/dm","priority":4}`)}}}
	v.Admin.Username = "admin"
	v.Admin.PasswordHash = "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA"
	if err := v.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(v.DataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := materialize(context.Background(), v, ""); err != nil {
		t.Fatal(err)
	}
	conn, err := db.Open(filepath.Join(v.DataDir, "data", "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	svc := notify.NewService(conn)
	if err := svc.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	chs := svc.Channels()
	if len(chs) != 1 || chs[0].Type != "ntfy" || chs[0].Name != "ops" || !chs[0].Enabled {
		t.Fatalf("channels %+v", chs)
	}
}
