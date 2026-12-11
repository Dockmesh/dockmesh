package gitsource

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha1" // #nosec G505 -- the hashed known_hosts format is HMAC-SHA1
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	sshauth "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// KnownHostsFile holds the host keys of SSH git sources, written by root
// (`dockmesh system carry-known-hosts`) and readable by the service: the
// dockmesh account has no home with a known_hosts of its own.
const KnownHostsFile = "/etc/dockmesh/known_hosts"

// knownHostsFiles are the files SSH git sources check host keys against:
// SSH_KNOWN_HOSTS when set, else the account's own, the system's and
// KnownHostsFile, those that exist.
func knownHostsFiles() []string {
	if v := os.Getenv("SSH_KNOWN_HOSTS"); v != "" {
		return filepath.SplitList(v)
	}
	var candidates []string
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".ssh", "known_hosts"))
	}
	candidates = append(candidates, "/etc/ssh/ssh_known_hosts", KnownHostsFile)
	var out []string
	for _, f := range candidates {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			out = append(out, f)
		}
	}
	return out
}

var errNoKnownHosts = errors.New("no known_hosts file: add the git server's host key to " + KnownHostsFile + " or /etc/ssh/ssh_known_hosts, or set SSH_KNOWN_HOSTS")

// setKnownHosts makes pk check the host key of repoURL's server against
// knownHostsFiles and offer only the key types listed there for it, as
// go-git does for its default files: without that the server may pick a
// type the files don't hold and the key counts as changed.
func setKnownHosts(pk *sshauth.PublicKeys, repoURL string) error {
	files := knownHostsFiles()
	if len(files) == 0 {
		return errNoKnownHosts
	}
	db, err := sshauth.NewKnownHostsDb(files...)
	if err != nil {
		return err
	}
	pk.HostKeyCallback = db.HostKeyCallback()
	if hostPort, ok := sshHostPort(repoURL); ok {
		pk.HostKeyAlgorithms = db.HostKeyAlgorithms(hostPort)
	}
	return nil
}

// sshHostPort is host:port of the server in an SSH repo URL.
func sshHostPort(repoURL string) (string, bool) {
	if strings.Contains(repoURL, "://") {
		u, err := url.Parse(repoURL)
		if err != nil || u.Hostname() == "" {
			return "", false
		}
		port := u.Port()
		if port == "" {
			port = "22"
		}
		return net.JoinHostPort(u.Hostname(), port), true
	}
	at := strings.LastIndex(repoURL, "@")
	host, _, found := strings.Cut(repoURL[at+1:], ":")
	if !found || host == "" || strings.ContainsAny(host, "/ ") {
		return "", false
	}
	return net.JoinHostPort(host, "22"), true
}

// SSHHost returns the known_hosts name of the server in an SSH repo URL
// (ssh://[user@]host[:port]/path or [user@]host:path): host, or [host]:port
// for a port other than 22. ok is false for other URLs.
func SSHHost(repoURL string) (string, bool) {
	if strings.Contains(repoURL, "://") {
		if u, err := url.Parse(repoURL); err != nil || (u.Scheme != "ssh" && u.Scheme != "git+ssh") {
			return "", false
		}
	}
	hostPort, ok := sshHostPort(repoURL)
	if !ok {
		return "", false
	}
	return knownhosts.Normalize(hostPort), true
}

// CarryKnownHosts returns known_hosts lines for the hosts that a line of
// from names, one per host and key, naming only that host (hashed again
// when from hashed it), so the other names on a line are not carried.
// Hosts with an entry in existing already are left out, so a key someone
// replaced there is never brought back; keys from revokes are skipped.
func CarryKnownHosts(from, existing []byte, hosts []string) []string {
	var want []string
	for _, h := range hosts {
		if !hasHost(existing, h) {
			want = append(want, h)
		}
	}
	if len(want) == 0 {
		return nil
	}
	lines := knownHostsLines(from)
	revoked := map[string]bool{}
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "@revoked "); ok {
			if f := strings.Fields(rest); len(f) >= 3 {
				revoked[f[2]] = true
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, line := range lines {
		if strings.HasPrefix(line, "@") {
			continue
		}
		patterns, ok := linePatterns(line)
		if !ok {
			continue
		}
		f := strings.Fields(line)
		if revoked[f[2]] {
			continue
		}
		for _, h := range want {
			name, hashed := matchHost(patterns, h)
			if name == "" || seen[h+" "+f[2]] {
				continue
			}
			seen[h+" "+f[2]] = true
			if hashed {
				name = knownhosts.HashHostname(h)
			}
			out = append(out, name+" "+f[1]+" "+f[2])
		}
	}
	return out
}

// knownHostsLines are the lines of a known_hosts file without blanks and
// comments.
func knownHostsLines(file []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(file))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

func hasHost(file []byte, host string) bool {
	for _, line := range knownHostsLines(file) {
		if strings.HasPrefix(line, "@") {
			if _, rest, ok := strings.Cut(line, " "); ok {
				line = strings.TrimSpace(rest)
			}
		}
		if patterns, ok := linePatterns(line); ok {
			if name, _ := matchHost(patterns, host); name != "" {
				return true
			}
		}
	}
	return false
}

// linePatterns returns the host patterns of a known_hosts line whose key
// parses.
func linePatterns(line string) ([]string, bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return nil, false
	}
	key, err := base64.StdEncoding.DecodeString(fields[2])
	if err != nil {
		return nil, false
	}
	if _, err := ssh.ParsePublicKey(key); err != nil {
		return nil, false
	}
	return strings.Split(fields[0], ","), true
}

// matchHost returns the pattern that names host exactly, plainly or
// hashed, and whether it was hashed. Wildcards and negations are not
// carried: they may name more than the git server.
func matchHost(patterns []string, host string) (string, bool) {
	for _, p := range patterns {
		if p == host {
			return p, false
		}
		if strings.HasPrefix(p, "|1|") {
			parts := strings.Split(p[3:], "|")
			if len(parts) != 2 {
				continue
			}
			salt, err1 := base64.StdEncoding.DecodeString(parts[0])
			sum, err2 := base64.StdEncoding.DecodeString(parts[1])
			if err1 != nil || err2 != nil {
				continue
			}
			mac := hmac.New(sha1.New, salt)
			mac.Write([]byte(host))
			if hmac.Equal(mac.Sum(nil), sum) {
				return p, true
			}
		}
	}
	return "", false
}
