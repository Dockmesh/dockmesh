//go:build linux

package main

import (
	"context"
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

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Only the directories that the containers of a stack deployed to this
// agent bind-mount are moved, never next to the agent's own data, and the
// old place points at the new one.
func TestAdoptStackData(t *testing.T) {
	server := t.TempDir()
	if err := os.MkdirAll(filepath.Join(server, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := dbtest.Open(filepath.Join(server, "data", "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	for stack, host := range map[string]string{"web": "agent-1", "kept": "agent-1", "rc": "agent-1", "local-app": "local"} {
		if _, err := database.Exec(`INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status) VALUES (?, 'host', ?, ?, 'deployed')`, stack, host, host); err != nil {
			t.Fatal(err)
		}
	}
	database.Close()
	stacksDir := filepath.Join(server, "stacks")
	writeFiles(t, stacksDir, map[string]string{
		"web/compose.yaml":       "services: {}\n",
		"web/nginx.conf":         "user-authored",
		"web/conf/site.conf":     "user-authored dir, not mounted",
		"web/data/db/file":       "old data",
		"web/cache/c":            "cache",
		"kept/data/old":          "old",
		"rc/data/old":            "old",
		"local-app/data/private": "server only",
	})
	if err := os.Symlink("db/file", filepath.Join(stacksDir, "web", "data", "link")); err != nil {
		t.Fatal(err)
	}
	agentData := t.TempDir()
	writeAgentCert(t, agentData, "agent-1")
	current := filepath.Join(agentData, "stacks")
	binds := func(_ context.Context, name string) ([]string, error) {
		d := filepath.Join(stacksDir, name)
		return map[string][]string{
			"web":       {filepath.Join(d, "data"), filepath.Join(d, "cache", "sub"), filepath.Join(d, "nginx.conf"), "/var/run/docker.sock"},
			"kept":      {filepath.Join(d, "data")},
			"rc":        {filepath.Join(current, "rc", "data")},
			"local-app": {filepath.Join(d, "data")},
		}[name], nil
	}

	writeFiles(t, current, map[string]string{"web/compose.yaml": "services: {app: {image: nginx}}\n", "kept/data/new": "new"})
	if err := os.MkdirAll(filepath.Join(current, "rc", "data"), 0o750); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	res, err := adoptStackData(ctx, server, agentData, current, os.Getuid(), os.Getgid(), binds)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(res.adopted)
	slices.Sort(res.kept)
	if !slices.Equal(res.adopted, []string{"web"}) || !slices.Equal(res.kept, []string{"kept", "rc"}) || len(res.failed) != 0 {
		t.Fatalf("first run: %+v", res)
	}
	res, err = adoptStackData(ctx, server, agentData, current, os.Getuid(), os.Getgid(), binds)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(res.kept)
	if len(res.adopted) != 0 || !slices.Equal(res.kept, []string{"kept", "rc"}) || len(res.failed) != 0 {
		t.Fatalf("second run: %+v", res)
	}

	if got := readFile(t, filepath.Join(current, "web", "data", "db", "file")); got != "old data" {
		t.Errorf("web data %q", got)
	}
	if got := readFile(t, filepath.Join(current, "web", "cache", "c")); got != "cache" {
		t.Errorf("web cache %q", got)
	}
	if target, err := os.Readlink(filepath.Join(current, "web", "data", "link")); err != nil || target != "db/file" {
		t.Errorf("link inside the data: %q %v", target, err)
	}
	// A stack redeployed after an earlier move uses the new place; its old
	// data is reported and stays.
	if got := readFile(t, filepath.Join(stacksDir, "rc", "data", "old")); got != "old" {
		t.Errorf("rc data %q", got)
	}
	// The old place leads to the new one, for containers restarted before
	// their next deploy.
	if target, err := os.Readlink(filepath.Join(stacksDir, "web", "data")); err != nil || target != filepath.Join(current, "web", "data") {
		t.Errorf("old place: %q %v", target, err)
	}
	if got := readFile(t, filepath.Join(stacksDir, "web", "data", "db", "file")); got != "old data" {
		t.Errorf("through the old place: %q", got)
	}
	for _, p := range []string{"web/nginx.conf", "web/conf/site.conf", "web/compose.yaml", "kept/data/old", "local-app/data/private"} {
		if fi, err := os.Lstat(filepath.Join(stacksDir, p)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s left the server's stacks dir: %v", p, err)
		}
	}
	for _, p := range []string{"kept/data/old", "local-app", "web/nginx.conf", "web/conf"} {
		if _, err := os.Lstat(filepath.Join(current, p)); err == nil {
			t.Errorf("%s moved to the agent", p)
		}
	}
	if got := readFile(t, filepath.Join(current, "web", "compose.yaml")); got != "services: {app: {image: nginx}}\n" {
		t.Errorf("agent's compose.yaml %q", got)
	}
	if _, err := os.Lstat(filepath.Join(server, "data", "dockmesh.db-shm")); err == nil {
		t.Error("the server's database was opened in place")
	}
}

// A stack dir that is a link is never followed.
func TestAdoptStackDataSkipsLinkedStackDir(t *testing.T) {
	server := t.TempDir()
	if err := os.MkdirAll(filepath.Join(server, "data"), 0o700); err != nil {
		t.Fatal(err)
	}
	database, err := dbtest.Open(filepath.Join(server, "data", "dockmesh.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status) VALUES ('web', 'host', 'agent-1', 'agent-1', 'deployed')`); err != nil {
		t.Fatal(err)
	}
	database.Close()
	stacksDir := filepath.Join(server, "stacks")
	writeFiles(t, stacksDir, map[string]string{"other/data/secret": "other stack"})
	if err := os.Symlink("other", filepath.Join(stacksDir, "web")); err != nil {
		t.Fatal(err)
	}
	agentData := t.TempDir()
	writeAgentCert(t, agentData, "agent-1")
	binds := func(context.Context, string) ([]string, error) {
		return []string{filepath.Join(stacksDir, "web", "data")}, nil
	}
	res, err := adoptStackData(context.Background(), server, agentData, filepath.Join(agentData, "stacks"), os.Getuid(), os.Getgid(), binds)
	if err != nil || len(res.adopted) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := readFile(t, filepath.Join(stacksDir, "other", "data", "secret")); got != "other stack" {
		t.Errorf("other stack's data %q", got)
	}
}
