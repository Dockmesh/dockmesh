package setup

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/user"
	"regexp"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Service user validation
// ---------------------------------------------------------------------------

// SystemUserCheck answers Step 3's "use existing" radio. Looks up the
// username in /etc/passwd and reports whether they exist + are in the
// docker group (or could be added).
type SystemUserCheck struct {
	Username      string `json:"username"`
	Exists        bool   `json:"exists"`
	UID           string `json:"uid,omitempty"`
	GID           string `json:"gid,omitempty"`
	HomeDir       string `json:"home_dir,omitempty"`
	InDockerGroup bool   `json:"in_docker_group"`
	Status        string `json:"status"` // "ok" | "warn" | "fail"
	Message       string `json:"message"`
}

// CheckSystemUser is the existing-user lookup. Done via the standard
// library os/user — Linux glibc + Go's passwd-parse fallback handle
// /etc/passwd + nsswitch. No CGO, no shelling out.
func CheckSystemUser(username string) SystemUserCheck {
	c := SystemUserCheck{Username: username}
	if !validUsername(username) {
		c.Status = "fail"
		c.Message = "invalid username — letters, digits, dot, dash, underscore only"
		return c
	}
	u, err := user.Lookup(username)
	if err != nil {
		c.Status = "fail"
		c.Message = "no system user '" + username + "' — create one or pick a different name"
		return c
	}
	c.Exists = true
	c.UID = u.Uid
	c.GID = u.Gid
	c.HomeDir = u.HomeDir
	c.InDockerGroup = userInGroup(u, "docker")
	if !c.InDockerGroup {
		c.Status = "warn"
		c.Message = "user exists but is not in the 'docker' group — add it yourself: sudo usermod -aG docker " + username
	} else {
		c.Status = "ok"
		c.Message = "user exists and already in 'docker' group"
	}
	return c
}

// CheckNewUser validates a "create new user" choice — the username
// must be available (no existing system user with that name) and pass
// the same shape rules.
func CheckNewUser(username string) SystemUserCheck {
	c := SystemUserCheck{Username: username}
	if !validUsername(username) {
		c.Status = "fail"
		c.Message = "invalid username — letters, digits, dot, dash, underscore only"
		return c
	}
	if _, err := user.Lookup(username); err == nil {
		c.Status = "fail"
		c.Exists = true
		c.Message = "user '" + username + "' already exists — switch to 'use existing user' or pick a different name"
		return c
	}
	c.Status = "ok"
	c.Message = "name is free — install will create the system user"
	return c
}

// userInGroup walks the supplementary groups of u and matches by name.
var validUsernameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]*[a-z0-9_$]?$`)

func validUsername(s string) bool {
	if len(s) < 1 || len(s) > 32 {
		return false
	}
	return validUsernameRe.MatchString(s)
}

func userInGroup(u *user.User, groupName string) bool {
	gids, err := u.GroupIds()
	if err != nil {
		return false
	}
	for _, gid := range gids {
		if g, err := user.LookupGroupId(gid); err == nil && g.Name == groupName {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Public-URL reachability test
// ---------------------------------------------------------------------------

// URLCheck answers Step 5's "Test connection" button. Issues a single
// GET against the URL the operator typed and reports whether a
// dockmesh-shaped response came back.
type URLCheck struct {
	URL       string `json:"url"`
	Reachable bool   `json:"reachable"`
	LatencyMs int64  `json:"latency_ms"`
	Status    string `json:"status"` // "ok" | "warn" | "fail"
	Issue     string `json:"issue,omitempty"`
	Message   string `json:"message"`
}

// IssueURLCertName: the URL leads to this server, but its certificate
// doesn't cover the URL's host.
const IssueURLCertName = "cert_name"

// maxTestRedirects bounds the redirect chain; every hop is dialled through
// the same guard.
const maxTestRedirects = 3

// CheckURL tests reachability of the supplied URL. Times out after 5s.
// `expectHealth` true means we look for the /api/v1/health JSON shape
// to confirm we hit a dockmesh server (not someone else's web).
// listenPort is the port this server answered the request on; together
// with 80 and 443 it is the only port allowed on this host's own private
// addresses.
// leaf is the certificate setup mode serves, signed by this server's own
// CA and trusted here next to the system's roots; nil for plain HTTP.
func CheckURL(ctx context.Context, rawURL string, expectHealth bool, listenPort uint16, leaf *x509.Certificate) URLCheck {
	return checkURL(ctx, rawURL, expectHealth, defaultURLGuard(listenPort), leaf)
}

func checkURL(ctx context.Context, rawURL string, expectHealth bool, guard urlGuard, leaf *x509.Certificate) URLCheck {
	c := URLCheck{URL: rawURL}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		c.Status = "fail"
		c.Message = "URL must start with http:// or https://"
		return c
	}
	target := strings.TrimRight(rawURL, "/")
	if expectHealth {
		target += "/api/v1/health"
	}
	start := time.Now()
	resp, err := getURL(ctx, target, guard, trustLeaf(leaf))
	var name x509.HostnameError
	if leaf != nil && errors.As(err, &name) && leaf.Equal(name.Certificate) {
		// Asked again under a name the certificate carries, so that the
		// handshake proves this server answers and not a copy of its
		// public certificate.
		if resp, err = getURL(ctx, target, guard, pinLeaf(leaf)); err == nil {
			c.Issue = IssueURLCertName
		}
	}
	c.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		c.Status = "fail"
		c.Message = humanizeNetErr(err)
		return c
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		c.Status, c.Issue = "warn", ""
		c.Message = fmt.Sprintf("got HTTP %d (server reachable but returned a non-2xx)", resp.StatusCode)
		return c
	}
	c.Reachable = true
	c.Status = "ok"
	c.Message = fmt.Sprintf("reached this server in %dms", c.LatencyMs)
	if c.Issue == IssueURLCertName {
		c.Status = "warn"
		c.Message += ", but its certificate doesn't cover the URL's host"
	}
	return c
}

// trustLeaf trusts the system's roots and leaf; nil keeps the defaults.
func trustLeaf(leaf *x509.Certificate) *tls.Config {
	if leaf == nil {
		return nil
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	roots.AddCert(leaf)
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
}

// pinLeaf trusts leaf alone, whatever name the server is reached by.
func pinLeaf(leaf *x509.Certificate) *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	switch {
	case len(leaf.DNSNames) > 0:
		cfg.ServerName = leaf.DNSNames[0]
	case len(leaf.IPAddresses) > 0:
		cfg.ServerName = leaf.IPAddresses[0].String()
	}
	return cfg
}

// getURL requests target through the guard.
func getURL(ctx context.Context, target string, guard urlGuard, tlsConf *tls.Config) (*http.Response, error) {
	httpCli := &http.Client{
		Timeout: 5 * time.Second,
		// Proxy stays nil: through a proxy the guard would only see the
		// proxy's address, not the target's.
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout: 3 * time.Second,
				Control: guard.control,
			}).DialContext,
			TLSClientConfig:     tlsConf,
			TLSHandshakeTimeout: 3 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxTestRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("%w: redirect to %s", errBlockedTarget, req.URL.Scheme)
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	return httpCli.Do(req)
}

func humanizeNetErr(err error) string {
	if errors.Is(err, errBlockedTarget) {
		return "not tested: the URL points to a loopback, link-local, metadata or other private address. " +
			"Only public addresses and this server's own address on its web port, 80 or 443 can be tested; you can still continue"
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "no such host"):
		return "DNS lookup failed — check the hostname"
	case strings.Contains(s, "connection refused"):
		return "connection refused — port not open or service not running"
	case strings.Contains(s, "i/o timeout"), strings.Contains(s, "deadline exceeded"):
		return "timed out — host unreachable from the server"
	case strings.Contains(s, "certificate"):
		return "TLS error — the server's certificate could not be verified"
	}
	return "could not connect to the URL"
}
