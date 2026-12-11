//go:build linux

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

func writeAgentCert(t *testing.T, dir, id string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: id}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
}

// Only stacks the server deployed to this agent get their bind data
// moved, never next to data the agent already has.
func TestAdoptStackData(t *testing.T) {
	server := t.TempDir()
	if err := os.MkdirAll(filepath.Join(server, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := dbtest.Open(filepath.Join(server, "data", "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	for stack, host := range map[string]string{"web": "agent-1", "kept": "agent-1", "plain": "agent-1", "local-app": "local"} {
		if _, err := database.Exec(`INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status) VALUES (?, 'host', ?, ?, 'deployed')`, stack, host, host); err != nil {
			t.Fatal(err)
		}
	}
	database.Close()
	writeFiles(t, filepath.Join(server, "stacks"), map[string]string{
		"web/compose.yaml":       "services: {}\n",
		"web/data/db/file":       "old data",
		"web/config.ini":         "x=1",
		"kept/data/old":          "old",
		"plain/compose.yaml":     "services: {}\n",
		"local-app/data/private": "server only",
	})
	if err := os.Symlink("db/file", filepath.Join(server, "stacks", "web", "data", "link")); err != nil {
		t.Fatal(err)
	}

	agentData := t.TempDir()
	writeAgentCert(t, agentData, "agent-1")
	current := filepath.Join(agentData, "stacks")
	writeFiles(t, current, map[string]string{
		"web/compose.yaml": "services: {app: {image: nginx}}\n",
		"kept/data/new":    "new",
	})

	res, err := adoptStackData(server, agentData, current, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.adopted, []string{"web"}) || !slices.Equal(res.kept, []string{"kept"}) {
		t.Fatalf("first run: %+v", res)
	}
	// A second run finds nothing left to move.
	res, err = adoptStackData(server, agentData, current, os.Getuid(), os.Getgid())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.adopted) != 0 || !slices.Equal(res.kept, []string{"kept"}) {
		t.Fatalf("second run: %+v", res)
	}
	if b, err := os.ReadFile(filepath.Join(current, "web", "data", "db", "file")); err != nil || string(b) != "old data" {
		t.Fatalf("web data: %q %v", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(current, "web", "config.ini")); string(b) != "x=1" {
		t.Errorf("config.ini: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(current, "web", "compose.yaml")); string(b) != "services: {app: {image: nginx}}\n" {
		t.Errorf("compose.yaml replaced: %q", b)
	}
	if target, err := os.Readlink(filepath.Join(current, "web", "data", "link")); err != nil || target != "db/file" {
		t.Errorf("link: %q %v", target, err)
	}
	if b, _ := os.ReadFile(filepath.Join(server, "stacks", "web", "compose.yaml")); string(b) != "services: {}\n" {
		t.Error("the server's compose.yaml moved")
	}
	if _, err := os.Stat(filepath.Join(server, "stacks", "web", "data")); err == nil {
		t.Error("data left in the server's stacks dir")
	}
	if _, err := os.Stat(filepath.Join(current, "kept", "data", "old")); err == nil {
		t.Error("data moved next to the agent's own")
	}
	if _, err := os.Stat(filepath.Join(server, "stacks", "kept", "data", "old")); err != nil {
		t.Error("data of a kept stack gone from the server's dir")
	}
	if _, err := os.Stat(filepath.Join(current, "local-app")); err == nil {
		t.Error("a stack of the server's own host was moved")
	}
	if left, _ := filepath.Glob(filepath.Join(server, "data", "dockmesh.db-shm")); len(left) != 0 {
		t.Error("the server's database was opened in place")
	}
}
