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

func hostKeyLine(t *testing.T, hosts ...string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return knownhosts.Line(hosts, key)
}

func TestCarryKnownHosts(t *testing.T) {
	gitea := hostKeyLine(t, "[git.example.com]:2222")
	github := hostKeyLine(t, knownhosts.HashHostname("github.com"))
	other := hostKeyLine(t, "intranet.example.com")
	wildcard := hostKeyLine(t, "*.example.com")
	revoked := "@revoked " + hostKeyLine(t, "github.com")
	root := strings.Join([]string{"# root's file", gitea, github, other, wildcard, revoked, "garbage line"}, "\n")

	got := CarryKnownHosts([]byte(root), nil, []string{"[git.example.com]:2222", "github.com"})
	if strings.Join(got, "\n") != gitea+"\n"+github {
		t.Fatalf("carried %q", got)
	}

	// A host that already has an entry keeps it alone, even a new key.
	replaced := hostKeyLine(t, "github.com")
	got = CarryKnownHosts([]byte(root), []byte(replaced+"\n"), []string{"[git.example.com]:2222", "github.com"})
	if strings.Join(got, "\n") != gitea {
		t.Fatalf("carried over an existing entry: %q", got)
	}
	if got := CarryKnownHosts([]byte(root), []byte(gitea+"\n"+replaced), []string{"[git.example.com]:2222", "github.com"}); len(got) != 0 {
		t.Fatalf("second run carried %q", got)
	}
}
