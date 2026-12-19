package proxy

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testPKI is a private CA with an intermediate that issues site
// certificates.
type testPKI struct {
	t        *testing.T
	root     *x509.Certificate
	rootKey  crypto.Signer
	inter    *x509.Certificate
	interKey crypto.Signer
	serial   int64
	rootPool *x509.CertPool
	rootPEM  string
	interPEM string
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func certPEMOf(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}

func keyPEMOf(t *testing.T, k crypto.Signer) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func (p *testPKI) sign(tmpl *x509.Certificate, pub crypto.PublicKey, parent *x509.Certificate, key crypto.Signer) *x509.Certificate {
	p.t.Helper()
	p.serial++
	tmpl.SerialNumber = big.NewInt(p.serial)
	if parent == nil {
		parent = tmpl
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, key)
	if err != nil {
		p.t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		p.t.Fatal(err)
	}
	return c
}

func newTestPKI(t *testing.T) *testPKI {
	t.Helper()
	p := &testPKI{t: t, rootKey: newKey(t), interKey: newKey(t)}
	now := time.Now()
	ca := func(cn string) *x509.Certificate {
		return &x509.Certificate{Subject: pkix.Name{CommonName: cn}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(10 * 365 * 24 * time.Hour),
			IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	}
	p.root = p.sign(ca("Lab Root CA"), p.rootKey.Public(), nil, p.rootKey)
	p.inter = p.sign(ca("Lab Issuing CA"), p.interKey.Public(), p.root, p.rootKey)
	p.rootPool = x509.NewCertPool()
	p.rootPool.AddCert(p.root)
	p.rootPEM, p.interPEM = certPEMOf(p.root), certPEMOf(p.inter)
	return p
}

// leaf issues a site certificate from the intermediate; it returns the
// certificate PEM followed by the intermediate, and the key PEM.
func (p *testPKI) leaf(names []string, notBefore, notAfter time.Time) (string, string) {
	p.t.Helper()
	k := newKey(p.t)
	c := p.sign(&x509.Certificate{Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: notBefore, NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, k.Public(), p.inter, p.interKey)
	return certPEMOf(c) + p.interPEM, keyPEMOf(p.t, k)
}

func (p *testPKI) valid(names ...string) (string, string) {
	return p.leaf(names, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
}

func certService(t *testing.T) (*Service, *testPKI) {
	t.Helper()
	s, _ := dnsService(t)
	pki := newTestPKI(t)
	s.testCertRoots = pki.rootPool
	return s, pki
}

func TestCheckOwnCert(t *testing.T) {
	pki := newTestPKI(t)
	now := time.Now()
	cert, key := pki.valid("app.example.com", "*.example.com")
	leafOnly := cert[:strings.Index(cert, pki.interPEM)]
	_, otherKey := pki.valid("other.example.com")
	expired, expiredKey := pki.leaf([]string{"old.example.com"}, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	future, futureKey := pki.leaf([]string{"new.example.com"}, now.Add(24*time.Hour), now.Add(48*time.Hour))

	selfKey := newKey(t)
	self := pki.sign(&x509.Certificate{Subject: pkix.Name{CommonName: "nas.home"}, DNSNames: []string{"nas.home"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, selfKey.Public(), nil, selfKey)

	noSANKey := newKey(t)
	noSAN := pki.sign(&x509.Certificate{Subject: pkix.Name{CommonName: "cn-only.example.com"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, noSANKey.Public(), pki.inter, pki.interKey)

	clientKey := newKey(t)
	client := pki.sign(&x509.Certificate{Subject: pkix.Name{CommonName: "client"}, DNSNames: []string{"client.example.com"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, clientKey.Public(), pki.inter, pki.interKey)

	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	weakCert := pki.sign(&x509.Certificate{Subject: pkix.Name{CommonName: "weak"}, DNSNames: []string{"weak.example.com"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, weak.Public(), pki.inter, pki.interKey)
	rsa1 := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(weak)}))

	encrypted := "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,00\n\nAAAA\n-----END RSA PRIVATE KEY-----\n"

	tests := []struct {
		name     string
		cert     string
		key      string
		roots    *x509.CertPool
		field    string
		contains string
	}{
		{name: "chain to a trusted root", cert: cert, key: key, roots: pki.rootPool},
		{name: "private CA with its root in the upload", cert: cert + pki.rootPEM, key: key},
		{name: "self-signed", cert: certPEMOf(self), key: keyPEMOf(t, selfKey)},
		{name: "key of another certificate", cert: cert, key: otherKey, roots: pki.rootPool, field: "private_key", contains: "doesn't belong"},
		{name: "expired", cert: expired, key: expiredKey, roots: pki.rootPool, field: "certificate", contains: "expired on"},
		{name: "not yet valid", cert: future, key: futureKey, roots: pki.rootPool, field: "certificate", contains: "valid only from"},
		{name: "intermediate missing", cert: leafOnly, key: key, roots: pki.rootPool, field: "certificate", contains: "chain is incomplete"},
		{name: "private CA without its root", cert: cert, key: key, field: "certificate", contains: "chain is incomplete"},
		{name: "no DNS names", cert: certPEMOf(noSAN) + pki.interPEM, key: keyPEMOf(t, noSANKey), roots: pki.rootPool, field: "certificate", contains: "no DNS names"},
		{name: "client certificate", cert: certPEMOf(client) + pki.interPEM, key: keyPEMOf(t, clientKey), roots: pki.rootPool, field: "certificate", contains: "doesn't check out"},
		{name: "weak RSA key", cert: certPEMOf(weakCert) + pki.interPEM, key: rsa1, roots: pki.rootPool, field: "private_key", contains: "2048"},
		{name: "encrypted key", cert: cert, key: encrypted, roots: pki.rootPool, field: "private_key", contains: "passphrase"},
		{name: "key pasted as certificate", cert: cert + key, key: key, roots: pki.rootPool, field: "certificate", contains: "only certificates"},
		{name: "two keys", cert: cert, key: key + key, roots: pki.rootPool, field: "private_key", contains: "exactly one"},
		{name: "text after the chain", cert: cert + "garbage", key: key, roots: pki.rootPool, field: "certificate", contains: "text after"},
		{name: "no certificate", cert: "hello", key: key, roots: pki.rootPool, field: "certificate", contains: "no PEM certificate"},
		{name: "too long", cert: cert + strings.Repeat(" ", maxCertPEM), key: key, roots: pki.rootPool, field: "certificate", contains: "too long"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := checkOwnCert(tc.cert, tc.key, tc.roots, now)
			if tc.field == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				if !strings.HasPrefix(string(p.keyPEM), "-----BEGIN PRIVATE KEY-----") {
					t.Fatalf("stored key is not PKCS #8: %s", p.keyPEM)
				}
				return
			}
			var ie *DNSInputError
			if !errors.As(err, &ie) || ie.Field != tc.field || !strings.Contains(ie.Msg, tc.contains) {
				t.Fatalf("err = %v, want %s: …%s…", err, tc.field, tc.contains)
			}
		})
	}
}

func TestOwnCertKeyIsWriteOnly(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	cert, key := pki.valid("app.example.com")
	if s.certsOn.Load() || len(s.proxyBindsFor(DefaultProxyImage)) != 3 {
		t.Fatal("certificate mount before any upload")
	}
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "bought", Certificate: cert, PrivateKey: key}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if c.KeyChangedBy != "alice" || c.Chain != 1 || c.Issuer != "Lab Issuing CA" || !slices.Equal(c.Domains, []string{"app.example.com"}) || len(c.Fingerprint) != 64 {
		t.Fatalf("created = %+v", c)
	}
	keyBody := strings.Split(key, "\n")[1]
	list, err := s.ListOwnCerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(list)
	if bytes.Contains(raw, []byte(keyBody)) || bytes.Contains(raw, []byte("PRIVATE KEY")) {
		t.Fatalf("list shows the key: %s", raw)
	}
	var sealed []byte
	if err := s.db.QueryRow(`SELECT private_key FROM proxy_certificates`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte(keyBody)) || bytes.Contains(sealed, []byte("PRIVATE KEY")) {
		t.Fatal("the key is stored in clear text")
	}

	// Every image mounts the secret files while certificates exist; the
	// official one has no DNS modules.
	if !s.certsOn.Load() {
		t.Fatal("certsOn not set")
	}
	if binds := s.proxyBindsFor(DefaultProxyImage); len(binds) != 4 || binds[3] != s.secretsDir()+":"+SecretsMountDir+":ro,Z" {
		t.Fatalf("binds = %v", binds)
	}
	certFile, keyFile := ownCertFiles(c.ID, []byte(cert))
	for name, want := range map[string]string{certFile: cert, keyFile: key} {
		b, err := os.ReadFile(filepath.Join(s.secretsDir(), name))
		if err != nil || strings.TrimSpace(string(b)) != strings.TrimSpace(want) {
			t.Fatalf("%s = %q, %v", name, b, err)
		}
	}
	for _, path := range []string{s.secretsDir(), filepath.Join(s.secretsDir(), keyFile)} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s is %v, readable by others", path, info.Mode().Perm())
		}
	}

	// A renewal with the same key keeps who set the key.
	renewed, _ := pki.leaf([]string{"app.example.com"}, time.Now().Add(-time.Minute), time.Now().Add(200*24*time.Hour))
	if _, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "bought", Certificate: renewed}, "bob"); err == nil {
		t.Fatal("certificate of another key accepted without its key")
	}
	if _, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "bought", PrivateKey: key}, "bob"); err == nil {
		t.Fatal("key without its certificate accepted")
	}
	renamed, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "bought 2026"}, "bob")
	if err != nil || renamed.KeyChangedBy != "alice" || renamed.Fingerprint != c.Fingerprint {
		t.Fatalf("rename = %+v, %v", renamed, err)
	}
	cert2, key2 := pki.valid("app.example.com")
	replaced, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "bought 2026", Certificate: cert2, PrivateKey: key2}, "bob")
	if err != nil || replaced.KeyChangedBy != "bob" || replaced.Fingerprint == c.Fingerprint {
		t.Fatalf("replace = %+v, %v", replaced, err)
	}
	if _, err := os.Stat(filepath.Join(s.secretsDir(), keyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("files of the replaced certificate left: %v", err)
	}
	certFile, keyFile = ownCertFiles(c.ID, []byte(cert2))
	if b, _ := os.ReadFile(filepath.Join(s.secretsDir(), keyFile)); strings.TrimSpace(string(b)) != strings.TrimSpace(key2) {
		t.Fatalf("key file after replace = %q", b)
	}

	if _, err := s.DeleteOwnCert(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{certFile, keyFile} {
		if _, err := os.Stat(filepath.Join(s.secretsDir(), name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s after delete: %v", name, err)
		}
	}
	if s.certsOn.Load() || len(s.proxyBindsFor(DefaultProxyImage)) != 3 {
		t.Fatal("certificate mount after the last one was deleted")
	}
}

func TestOwnCertRenewalKeepsKey(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	k := newKey(t)
	issue := func(days int) string {
		c := pki.sign(&x509.Certificate{Subject: pkix.Name{CommonName: "app.example.com"}, DNSNames: []string{"app.example.com"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Duration(days) * 24 * time.Hour),
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, k.Public(), pki.inter, pki.interKey)
		return certPEMOf(c) + pki.interPEM
	}
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "app", Certificate: issue(20), PrivateKey: keyPEMOf(t, k)}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "app", Certificate: issue(200)}, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if r.KeyChangedBy != "alice" || !r.NotAfter.After(c.NotAfter) {
		t.Fatalf("renewed = %+v", r)
	}
}

func TestRouteOwnCertMode(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	cert, key := pki.valid("app.example.com", "www.app.example.com")
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "app", Certificate: cert, PrivateKey: key}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	wild, wildKey := pki.valid("*.example.org")
	w, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "wild", Certificate: wild, PrivateKey: wildKey}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	own := func(host string, id int64, www bool) RouteSpec {
		o := &SiteOptions{HTTPS: HTTPSOptions{Certificate: id}}
		o.Routing.WWWRedirect = www
		return RouteSpec{Host: host, Upstream: "10.0.0.2:80", TLSMode: "own", Options: o}
	}
	var oe *OptionError
	for name, spec := range map[string]RouteSpec{
		"no certificate":         {Host: "app.example.com", Upstream: "10.0.0.2:80", TLSMode: "own"},
		"unknown certificate":    own("app.example.com", 999, false),
		"host not covered":       own("api.example.com", c.ID, false),
		"wildcard one level":     own("a.b.example.org", w.ID, false),
		"certificate on HTTP-01": {Host: "x.example.com", Upstream: "10.0.0.2:80", TLSMode: "auto", Options: &SiteOptions{HTTPS: HTTPSOptions{Certificate: c.ID}}},
	} {
		if _, err := s.CreateRoute(ctx, spec); !errors.As(err, &oe) || oe.Field != "https.certificate" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.CreateRoute(ctx, own("app.example.com", c.ID, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRoute(ctx, own("shop.example.org", w.ID, true)); !errors.As(err, &oe) {
		t.Fatalf("www name not covered: %v", err)
	}
	if _, err := s.CreateRoute(ctx, own("shop.example.org", w.ID, false)); err != nil {
		t.Fatal(err)
	}

	narrow, narrowKey := pki.valid("app.example.com")
	if _, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "app", Certificate: narrow, PrivateKey: narrowKey}, "bob"); err == nil ||
		!strings.Contains(err.Error(), "www.app.example.com") {
		t.Fatalf("replacement not covering a site: %v", err)
	}
	if _, err := s.DeleteOwnCert(ctx, c.ID); !errors.Is(err, ErrOwnCertInUse) || !strings.Contains(err.Error(), "app.example.com") {
		t.Fatalf("delete of a used certificate = %v", err)
	}
	if _, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "app", Certificate: cert, PrivateKey: key}, "alice"); !errors.Is(err, ErrOwnCertName) {
		t.Fatalf("duplicate name: %v", err)
	}
	list, err := s.ListOwnCerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range list {
		want := map[string][]string{"app": {"app.example.com"}, "wild": {"shop.example.org"}}[x.Name]
		if !slices.Equal(x.UsedBy, want) {
			t.Errorf("%s used by %v", x.Name, x.UsedBy)
		}
	}
}

func TestOwnCertConfig(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	cert, key := pki.valid("app.example.com", "www.app.example.com")
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "app", Certificate: cert, PrivateKey: key}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	unused, unusedKey := pki.valid("*.example.com")
	u, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "unused", Certificate: unused, PrivateKey: unusedKey}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	o := &SiteOptions{HTTPS: HTTPSOptions{Certificate: c.ID}}
	o.Routing.WWWRedirect = true
	for _, spec := range []RouteSpec{
		{Host: "app.example.com", Upstream: "10.0.0.2:80", TLSMode: "own", Options: o},
		{Host: "blog.example.com", Upstream: "10.0.0.3:80", TLSMode: "auto"},
	} {
		if _, err := s.CreateRoute(ctx, spec); err != nil {
			t.Fatal(err)
		}
	}
	routes, err := s.listRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg, blocked := s.configFor(routes)
	if len(blocked) != 0 {
		t.Fatalf("blocked = %v", blocked)
	}
	raw, _ := json.Marshal(cfg)
	if bytes.Contains(raw, []byte("PRIVATE KEY")) || bytes.Contains(raw, []byte(strings.Split(key, "\n")[1])) {
		t.Fatalf("config holds the key: %s", raw)
	}
	certFile, keyFile := ownCertFiles(c.ID, []byte(cert))
	want := []caddyCertFile{{Certificate: SecretsMountDir + "/" + certFile, Key: SecretsMountDir + "/" + keyFile, Format: "pem", Tags: []string{certTag(c.ID)}}}
	if tls := cfg.Apps.TLS; tls == nil || tls.Certificates == nil || len(tls.Certificates.LoadFiles) != 1 ||
		!slices.Equal(tls.Certificates.LoadFiles[0].Tags, want[0].Tags) || tls.Certificates.LoadFiles[0].Key != want[0].Key {
		t.Fatalf("load_files = %+v (want only %d, not the unused %d)", cfg.Apps.TLS, c.ID, u.ID)
	}
	for _, p := range cfg.Apps.TLS.Automation.Policies {
		if slices.Contains(p.Subjects, "app.example.com") || slices.Contains(p.Subjects, "www.app.example.com") {
			t.Fatalf("ACME policy for a site with an uploaded certificate: %+v", p)
		}
	}
	srv := cfg.Apps.HTTP.Servers[serverHTTPS]
	if srv.AutoHTTPS == nil || !srv.AutoHTTPS.IgnoreLoadedCertificates ||
		!slices.Equal(srv.AutoHTTPS.SkipCertificates, []string{"app.example.com", "www.app.example.com"}) {
		t.Fatalf("automatic_https = %+v", srv.AutoHTTPS)
	}
	if len(srv.TLSPolicies) != 2 || srv.TLSPolicies[1].Match != nil ||
		!slices.Equal(srv.TLSPolicies[0].Match.SNI, []string{"app.example.com", "www.app.example.com"}) ||
		!slices.Equal(srv.TLSPolicies[0].CertificateSelection.AnyTag, []string{certTag(c.ID)}) {
		t.Fatalf("connection policies = %+v", srv.TLSPolicies)
	}

	// A site whose certificate can't be read is left out, not served with
	// an ACME certificate.
	s.certs.Store(&ownCertSet{})
	if _, blocked := s.configFor(routes); !slices.Equal(blocked, []string{"app.example.com"}) {
		t.Fatalf("blocked without certificate = %v", blocked)
	}

	// Without uploaded-certificate sites the server keeps its old shape.
	none := []Route{routes[1]}
	cfg, _ = s.configFor(none)
	if srv := cfg.Apps.HTTP.Servers[serverHTTPS]; srv.AutoHTTPS != nil || srv.TLSPolicies != nil || cfg.Apps.TLS.Certificates != nil {
		t.Fatalf("config without own certificates changed: %+v", cfg.Apps)
	}
}

func TestLoadSecretsTwiceWithCerts(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	st := memSettings{}
	s.SetSettings(st)
	cert, key := pki.valid("app.example.com")
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "app", Certificate: cert, PrivateKey: key}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := ownCertFiles(c.ID, []byte(cert))
	if err := os.Remove(filepath.Join(s.secretsDir(), keyFile)); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var out strings.Builder
		rows, err := s.db.Query(`SELECT ` + ownCertColumns + ` FROM proxy_certificates`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanOwnCert(rows)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(r.OwnCert)
			out.Write(b)
			out.Write(r.sealed)
		}
		return out.String()
	}
	before := snapshot()
	for range 2 {
		next := NewService(s.db, nil, false)
		next.SetSettings(st)
		next.SetSecrets(s.secrets)
		next.SetAdminSocketDir(filepath.Dir(s.adminSocketDir))
		if err := next.LoadSecrets(ctx); err != nil {
			t.Fatal(err)
		}
		if !next.certsOn.Load() || (*next.certSnapshot())[c.ID] == nil {
			t.Fatal("certificates not loaded")
		}
		if next.currentImage() != DefaultProxyImage {
			t.Fatalf("an uploaded certificate changed the image to %q", next.currentImage())
		}
		for _, name := range []string{certFile, keyFile} {
			if _, err := os.Stat(filepath.Join(s.secretsDir(), name)); err != nil {
				t.Fatalf("%s not written at start: %v", name, err)
			}
		}
	}
	if after := snapshot(); after != before {
		t.Fatal("starting changed the stored certificates")
	}
}

func TestCertExpiryNotice(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	n := &fakeNotices{open: map[string]string{}}
	s.SetNotices(n)
	soon, soonKey := pki.leaf([]string{"app.example.com"}, time.Now().Add(-time.Hour), time.Now().Add(10*24*time.Hour))
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "app", Certificate: soon, PrivateKey: soonKey}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if n.open[certExpiryKey(c.ID)] != "notice.proxy_cert_expiry.title" {
		t.Fatalf("notices = %v", n.open)
	}
	past := time.Now().Add(-time.Hour)
	s.setCertExpiryNotice(ctx, c.ID, c.Name, &past)
	if n.open[certExpiryKey(c.ID)] != "notice.proxy_cert_expired.title" {
		t.Fatalf("notices for an expired certificate = %v", n.open)
	}
	later, laterKey := pki.valid("app.example.com")
	if _, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "app", Certificate: later, PrivateKey: laterKey}, "alice"); err != nil {
		t.Fatal(err)
	}
	if len(n.open) != 0 {
		t.Fatalf("notices after the renewal = %v", n.open)
	}
	if _, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "app", Certificate: soon, PrivateKey: soonKey}, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteOwnCert(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if len(n.open) != 0 {
		t.Fatalf("notices after delete = %v", n.open)
	}
}

// Caddy picks freely among certificates of an exact name, so a site with
// another mode must not share an exact name with an uploaded certificate
// in use.
func TestOwnCertExactNameOverlap(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	both, bothKey := pki.valid("a.example.com", "b.example.com")
	c, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "both", Certificate: both, PrivateKey: bothKey}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "b.example.com", Upstream: "10.0.0.3:80", TLSMode: "auto"}); err != nil {
		t.Fatal(err)
	}
	own := RouteSpec{Host: "a.example.com", Upstream: "10.0.0.2:80", TLSMode: "own", Options: &SiteOptions{HTTPS: HTTPSOptions{Certificate: c.ID}}}
	var oe *OptionError
	if _, err := s.CreateRoute(ctx, own); !errors.As(err, &oe) || !strings.Contains(err.Error(), "b.example.com") {
		t.Fatalf("certificate naming an ACME site: %v", err)
	}
	routes, err := s.listRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRoute(ctx, routes[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRoute(ctx, own); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "b.example.com", Upstream: "10.0.0.3:80", TLSMode: "internal"}); !errors.As(err, &oe) || oe.Field != "tls_mode" {
		t.Fatalf("internal-CA site named by a used certificate: %v", err)
	}
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "c.example.com", Upstream: "10.0.0.4:80", TLSMode: "auto"}); err != nil {
		t.Fatal(err)
	}
	wider, widerKey := pki.valid("a.example.com", "c.example.com")
	if _, err := s.UpdateOwnCert(ctx, c.ID, OwnCertInput{Name: "both", Certificate: wider, PrivateKey: widerKey}, "bob"); err == nil ||
		!strings.Contains(err.Error(), "c.example.com") {
		t.Fatalf("replacement naming an ACME site: %v", err)
	}
}

// A stored certificate that can't be read leaves out only its sites and
// can still be deleted.
func TestOwnCertUnreadableRow(t *testing.T) {
	ctx := context.Background()
	s, pki := certService(t)
	good, goodKey := pki.valid("good.example.com")
	g, err := s.CreateOwnCert(ctx, OwnCertInput{Name: "good", Certificate: good, PrivateKey: goodKey}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := s.sealKey([]byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.db.Exec(`INSERT INTO proxy_certificates (name, certificate, private_key) VALUES ('broken', 'not a certificate', ?)`, sealed)
	if err != nil {
		t.Fatal(err)
	}
	bad, _ := res.LastInsertId()
	if err := s.LoadSecrets(ctx); err != nil {
		t.Fatalf("one unreadable certificate stopped the others: %v", err)
	}
	if set := *s.certSnapshot(); set[g.ID] == nil || set[bad] != nil {
		t.Fatalf("loaded = %v", set)
	}
	list, err := s.ListOwnCerts(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %v, %v", list, err)
	}
	var oe *OptionError
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "good.example.com", Upstream: "10.0.0.2:80", TLSMode: "own",
		Options: &SiteOptions{HTTPS: HTTPSOptions{Certificate: bad}}}); !errors.As(err, &oe) {
		t.Fatalf("site with the unreadable certificate: %v", err)
	}
	if _, err := s.DeleteOwnCert(ctx, bad); err != nil {
		t.Fatalf("delete of the unreadable certificate: %v", err)
	}
}

// Sites saved at the same moment can still end up sharing an exact name
// with a used certificate; the config then leaves the other site out.
func TestOwnCertOverlapBlockedAtBuild(t *testing.T) {
	pki := newTestPKI(t)
	cert, _ := pki.valid("a.example.com", "b.example.com")
	certs, err := parseCertificates(cert)
	if err != nil {
		t.Fatal(err)
	}
	own := Route{ID: 1, Host: "a.example.com", Upstream: "10.0.0.2:80", TLSMode: "own", Enabled: true}
	own.Options.HTTPS.Certificate = 7
	auto := Route{ID: 2, Host: "b.example.com", Upstream: "10.0.0.3:80", TLSMode: "auto", Enabled: true}
	other := Route{ID: 3, Host: "c.example.com", Upstream: "10.0.0.4:80", TLSMode: "auto", Enabled: true}
	g := Settings{certs: &ownCertSet{7: &loadedCert{leaf: certs[0], certPEM: []byte(cert)}}}
	if _, blocked := buildConfig([]Route{own, auto, other}, g); !slices.Equal(blocked, []string{"b.example.com"}) {
		t.Fatalf("blocked = %v", blocked)
	}
	own.Enabled = false
	if _, blocked := buildConfig([]Route{own, auto, other}, g); len(blocked) != 0 {
		t.Fatalf("blocked with the own site off = %v", blocked)
	}
}

// A replacement that only changes the chain gets new file names too.
func TestOwnCertFilesFollowTheChain(t *testing.T) {
	pki := newTestPKI(t)
	cert, _ := pki.valid("a.example.com")
	leafOnly := cert[:strings.Index(cert, pki.interPEM)]
	a, _ := ownCertFiles(1, []byte(leafOnly))
	b, _ := ownCertFiles(1, []byte(cert))
	if a == b {
		t.Fatalf("same file name %s for a different chain", a)
	}
}
