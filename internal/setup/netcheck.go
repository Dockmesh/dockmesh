package setup

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/dockmesh/dockmesh/internal/webtls"
)

// PortCheck is the live check of one listener port.
type PortCheck struct {
	Port   int    `json:"port"`
	Status string `json:"status"` // "ok" | "fail"
	Issue  string `json:"issue,omitempty"`
}

// Port issues.
const (
	IssuePortInvalid    = "invalid"
	IssuePortBusy       = "busy"
	IssuePortNotAllowed = "not_allowed"
)

// CheckPort reports whether the account that runs it can listen on port:
// not while another program does, and not on a port below 1024 without
// the capability. Setup mode runs under the unit the new config keeps,
// so its answer holds after the restart. A port in own is one this setup
// mode listens on itself, which the new config takes over.
func CheckPort(port int, own ...int) PortCheck {
	c := PortCheck{Port: port, Status: "ok"}
	if port < 1 || port > 65535 {
		c.Status, c.Issue = "fail", IssuePortInvalid
		return c
	}
	for _, p := range own {
		if p == port {
			return c
		}
	}
	if issue := ListenIssue(":" + strconv.Itoa(port)); issue != "" {
		c.Status, c.Issue = "fail", issue
	}
	return c
}

// ListenIssue is why the account that runs it can't listen on addr,
// empty when it can or the reason is neither of the port issues.
func ListenIssue(addr string) string {
	l, err := net.Listen("tcp", addr)
	switch {
	case err == nil:
		_ = l.Close()
	case errors.Is(err, syscall.EADDRINUSE):
		return IssuePortBusy
	case errors.Is(err, fs.ErrPermission):
		return IssuePortNotAllowed
	}
	return ""
}

// CertCheck is the live check of an own certificate and key.
type CertCheck struct {
	Status   string    `json:"status"` // "ok" | "warn" | "fail"
	Issue    string    `json:"issue,omitempty"`
	File     string    `json:"file,omitempty"`
	NotAfter time.Time `json:"not_after,omitempty"`
	Days     int       `json:"days,omitempty"`
	// Dir is the directory an unsafe_dir issue is about.
	Dir     string `json:"dir,omitempty"`
	Message string `json:"message"`
}

// Certificate issues.
const (
	IssueCertUnreadable = "unreadable"
	IssueCertMissing    = "missing"
	IssueCertUnsafeDir  = "unsafe_dir"
	IssueCertInvalid    = "invalid"
	IssueCertMismatch   = "mismatch"
	IssueCertExpired    = "expired"
	IssueCertHostname   = "hostname"
	IssueCertExpiring   = "expiring"
)

// certWarnDays is how close to its end a certificate gets a warning.
const certWarnDays = 30

// CheckCertPair checks the certificate and key files as the account
// that runs it, which is the service account in setup mode: readable,
// a matching pair, not expired. A certificate that does not cover host or
// ends within 30 days is a warning. It reads nothing but the two files
// and reports only facts of the certificate.
//
// ancestors is RootOwnedAncestors where root's setup-apply commits the
// values, which refuses files below any other directory; nil skips that.
func CheckCertPair(certFile, keyFile, host string, now time.Time, ancestors func(string) error) CertCheck {
	if ancestors != nil {
		// Any other error is a path the account can't look at, which the
		// check of the file itself words better.
		var unsafe *UnsafeDirError
		if err := checkCertDirs(certFile, keyFile, ancestors); errors.As(err, &unsafe) {
			return CertCheck{Status: "fail", Issue: IssueCertUnsafeDir, Dir: unsafe.Dir, Message: err.Error()}
		}
	}
	for _, f := range []string{certFile, keyFile} {
		if c, ok := checkPEMFile(f); !ok {
			return c
		}
	}
	pair, err := webtls.LoadPair(certFile, keyFile)
	if err != nil {
		return CertCheck{Status: "fail", Issue: IssueCertMismatch, Message: "The key does not belong to this certificate."}
	}
	return checkLeaf(pair, host, now)
}

// CheckCertDirs refuses certificate files whose directories another
// account could change: root reads them for its health check.
func CheckCertDirs(certFile, keyFile string) error {
	return checkCertDirs(certFile, keyFile, RootOwnedAncestors)
}

func checkCertDirs(certFile, keyFile string, ancestors func(string) error) error {
	for _, f := range []string{certFile, keyFile} {
		if err := ancestors(filepath.Dir(f)); err != nil {
			return fmt.Errorf("certificate file %s: %w", f, err)
		}
	}
	return nil
}

func checkPEMFile(path string) (CertCheck, bool) {
	fail := func(issue, format string) (CertCheck, bool) {
		return CertCheck{Status: "fail", Issue: issue, File: path, Message: fmt.Sprintf(format, path)}, false
	}
	_, err := webtls.ReadPEM(path)
	switch {
	case err == nil:
		return CertCheck{}, true
	case errors.Is(err, fs.ErrPermission):
		return fail(IssueCertUnreadable, "The dockmesh user cannot read %s.")
	case errors.Is(err, fs.ErrNotExist):
		return fail(IssueCertMissing, "%s does not exist.")
	default:
		return fail(IssueCertInvalid, "%s is not a PEM file Dockmesh can read.")
	}
}

func checkLeaf(pair *tls.Certificate, host string, now time.Time) CertCheck {
	leaf := pair.Leaf
	c := CertCheck{Status: "ok", NotAfter: leaf.NotAfter.UTC(), Message: "The certificate and key match."}
	if now.After(leaf.NotAfter) {
		c.Status, c.Issue = "fail", IssueCertExpired
		c.Message = "This certificate expired on " + leaf.NotAfter.UTC().Format("2006-01-02") + "."
		return c
	}
	if host != "" && leaf.VerifyHostname(host) != nil {
		c.Status, c.Issue = "warn", IssueCertHostname
		c.Message = "The certificate does not cover " + host + ". Browsers will warn."
		return c
	}
	if left := leaf.NotAfter.Sub(now); left < certWarnDays*24*time.Hour {
		c.Status, c.Issue = "warn", IssueCertExpiring
		c.Days = int(left.Hours() / 24)
		c.Message = fmt.Sprintf("This certificate expires on %s (in %d days).", leaf.NotAfter.UTC().Format("2006-01-02"), c.Days)
	}
	return c
}

// CertExpired reports a certificate file whose first certificate has
// ended, for root's apply after the service read the pair itself.
func CertExpired(certFile string, now time.Time) (bool, time.Time, error) {
	leaf, err := webtls.ReadLeaf(certFile)
	if err != nil {
		return false, time.Time{}, err
	}
	return now.After(leaf.NotAfter), leaf.NotAfter, nil
}

// DNSCheck is whether a name resolves, and whether to an address of this
// host. Behind NAT a public name never resolves to a local address, so
// that part is only a hint.
type DNSCheck struct {
	Host      string   `json:"host"`
	Resolves  bool     `json:"resolves"`
	Addresses []string `json:"addresses,omitempty"`
	Local     bool     `json:"local"`
}

// CheckDNS resolves host and compares the answers with this host's
// interface addresses.
func CheckDNS(ctx context.Context, host string) *DNSCheck {
	c := &DNSCheck{Host: host}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil || len(addrs) == 0 {
		return c
	}
	c.Resolves = true
	c.Addresses = addrs
	local := map[string]bool{}
	if ifaces, err := net.InterfaceAddrs(); err == nil {
		for _, a := range ifaces {
			if ipn, ok := a.(*net.IPNet); ok {
				local[ipn.IP.String()] = true
			}
		}
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && local[ip.String()] {
			c.Local = true
		}
	}
	return c
}
