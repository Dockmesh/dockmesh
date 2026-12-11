package gitsource

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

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
