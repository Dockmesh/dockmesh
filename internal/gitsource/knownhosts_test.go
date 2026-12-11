package gitsource

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sshauth "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestSSHHost(t *testing.T) {
	tests := []struct {
		url, want string
		ok        bool
	}{
		{"git@github.com:org/repo.git", "github.com", true},
		{"github.com:org/repo.git", "github.com", true},
		{"ssh://git@git.example.com/org/repo.git", "git.example.com", true},
		{"ssh://git@git.example.com:2222/org/repo.git", "[git.example.com]:2222", true},
		{"git+ssh://git.example.com:22/repo", "git.example.com", true},
		{"git@git.example.com:2222:org/repo.git", "[git.example.com]:2222", true},
		{"ssh://git@[::1]:2222/repo", "[::1]:2222", true},
		{"https://github.com/org/repo.git", "", false},
		{"/srv/git/repo", "", false},
	}
	for _, tt := range tests {
		got, ok := SSHHost(tt.url)
		if got != tt.want || ok != tt.ok {
			t.Errorf("SSHHost(%q) = %q %v, want %q %v", tt.url, got, ok, tt.want, tt.ok)
		}
	}
}

func TestCarryKnownHosts(t *testing.T) {
	pub := func() ssh.PublicKey {
		k, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		p, err := ssh.NewPublicKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	k1, k2, k3, k4 := pub(), pub(), pub(), pub()
	root := strings.Join([]string{
		"# root's file",
		knownhosts.Line([]string{"[git.example.com]:2222", "10.0.0.5", "intranet"}, k1),
		knownhosts.Line([]string{knownhosts.HashHostname("github.com")}, k2),
		knownhosts.Line([]string{"other.example.com"}, k3),
		knownhosts.Line([]string{"*.example.com"}, k4),
		knownhosts.Line([]string{"gitlab.example.com"}, k4),
		"@revoked * " + strings.TrimPrefix(knownhosts.Line([]string{"x"}, k4), "x "),
		"garbage line",
	}, "\n")
	hosts := []string{"[git.example.com]:2222", "github.com", "gitlab.example.com"}

	got := CarryKnownHosts([]byte(root), nil, hosts)
	if len(got) != 2 || got[0] != knownhosts.Line([]string{"[git.example.com]:2222"}, k1) {
		t.Fatalf("carried %q", got)
	}
	// Only the matched name is written, hashed again for a hashed entry.
	if strings.Contains(got[0], "10.0.0.5") || !strings.HasPrefix(got[1], "|1|") || strings.Contains(got[1], "github.com") {
		t.Fatalf("carried %q", got)
	}
	if name, hashed := matchHost(strings.Split(strings.Fields(got[1])[0], ","), "github.com"); name == "" || !hashed {
		t.Fatalf("rehashed entry does not match github.com: %q", got[1])
	}

	// A host that already has an entry keeps it alone, even a new key.
	replaced := knownhosts.Line([]string{"github.com"}, pub())
	got = CarryKnownHosts([]byte(root), []byte(replaced+"\n"), hosts)
	if len(got) != 1 || !strings.HasPrefix(got[0], "[git.example.com]:2222 ") {
		t.Fatalf("carried over an existing entry: %q", got)
	}
	if got := CarryKnownHosts([]byte(root), []byte(got[0]+"\n"+replaced), hosts); len(got) != 0 {
		t.Fatalf("second run carried %q", got)
	}
}

// A server with several host key types is asked for the type known_hosts
// lists, so a key of another type doesn't count as changed.
func TestSetKnownHostsOffersListedKeyType(t *testing.T) {
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecSigner, err := ssh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(ecSigner)
	cfg.AddHostKey(edSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _, _, _ = ssh.NewServerConn(c, cfg)
			}()
		}
	}()
	addr := ln.Addr().String()
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(known, []byte(knownhosts.Line([]string{knownhosts.Normalize(addr)}, edSigner.PublicKey())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSH_KNOWN_HOSTS", known)

	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(clientKey, "")
	if err != nil {
		t.Fatal(err)
	}
	pk, err := sshauth.NewPublicKeys("git", pem.EncodeToMemory(pemBlock), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := setKnownHosts(pk, "ssh://git@"+addr+"/repo.git"); err != nil {
		t.Fatal(err)
	}
	clientCfg, err := pk.ClientConfig()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ssh.Dial("tcp", addr, clientCfg)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	conn.Close()

	// A key of the listed type that differs is still refused.
	other, err := ssh.NewSignerFromKey(func() ed25519.PrivateKey { _, k, _ := ed25519.GenerateKey(rand.Reader); return k }())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(known, []byte(knownhosts.Line([]string{knownhosts.Normalize(addr)}, other.PublicKey())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setKnownHosts(pk, "ssh://git@"+addr+"/repo.git"); err != nil {
		t.Fatal(err)
	}
	if clientCfg, err = pk.ClientConfig(); err != nil {
		t.Fatal(err)
	}
	if conn, err := ssh.Dial("tcp", addr, clientCfg); err == nil {
		conn.Close()
		t.Fatal("changed host key accepted")
	}
}
