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

func knownHostsCallback() (ssh.HostKeyCallback, error) {
	files := knownHostsFiles()
	if len(files) == 0 {
		return nil, errNoKnownHosts
	}
	return sshauth.NewKnownHostsCallback(files...)
}

// SSHHost returns the known_hosts name of the server in an SSH repo URL
// (ssh://[user@]host[:port]/path or [user@]host:path): host, or [host]:port
// for a port other than 22. ok is false for other URLs.
func SSHHost(repoURL string) (string, bool) {
	if strings.Contains(repoURL, "://") {
		u, err := url.Parse(repoURL)
		if err != nil || (u.Scheme != "ssh" && u.Scheme != "git+ssh") || u.Hostname() == "" {
			return "", false
		}
		port := u.Port()
		if port == "" {
			port = "22"
		}
		return knownhosts.Normalize(net.JoinHostPort(u.Hostname(), port)), true
	}
	at := strings.LastIndex(repoURL, "@")
	rest := repoURL[at+1:]
	host, _, found := strings.Cut(rest, ":")
	if !found || host == "" || strings.ContainsAny(host, "/ ") {
		return "", false
	}
	return knownhosts.Normalize(host), true
}

// CarryKnownHosts returns the lines of from that name one of hosts and are
// needed: hosts that have an entry in existing already are left out, so a
// key someone replaced there is never brought back. Marker lines
// (@cert-authority, @revoked) are not carried.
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
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(from))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "@") {
			continue
		}
		patterns, ok := linePatterns(line)
		if !ok {
			continue
		}
		for _, h := range want {
			if matchesAny(patterns, h) {
				out = append(out, line)
				break
			}
		}
	}
	return out
}

func hasHost(file []byte, host string) bool {
	sc := bufio.NewScanner(bytes.NewReader(file))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "@") {
			if _, rest, ok := strings.Cut(line, " "); ok {
				line = strings.TrimSpace(rest)
			}
		}
		if patterns, ok := linePatterns(line); ok && matchesAny(patterns, host) {
			return true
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
	if _, err := ssh.ParsePublicKey(mustBase64(fields[2])); err != nil {
		return nil, false
	}
	return strings.Split(fields[0], ","), true
}

func mustBase64(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil
	}
	return b
}

// matchesAny reports whether one of patterns names host exactly, plainly
// or hashed. Wildcards and negations are not carried: they may name more
// than the git server.
func matchesAny(patterns []string, host string) bool {
	for _, p := range patterns {
		if p == host {
			return true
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
				return true
			}
		}
	}
	return false
}
