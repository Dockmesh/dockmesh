package proxy

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
)

// OwnCert is an uploaded certificate without its private key, which is
// never returned.
type OwnCert struct {
	ID      int64    `json:"id"`
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
	Subject string   `json:"subject"`
	Issuer  string   `json:"issuer"`
	// Chain is the number of certificates uploaded after the site's own.
	Chain        int       `json:"chain"`
	SelfSigned   bool      `json:"self_signed"`
	NotBefore    time.Time `json:"not_before"`
	NotAfter     time.Time `json:"not_after"`
	Fingerprint  string    `json:"fingerprint"`
	KeyChangedBy string    `json:"key_changed_by"`
	KeyChangedAt time.Time `json:"key_changed_at"`
	// UsedBy are the hosts of the routes served with this certificate.
	UsedBy    []string  `json:"used_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// MountChanged is set when storing it made the proxy container mount
	// the certificate files.
	MountChanged bool `json:"-"`
}

// OwnCertInput uploads a certificate or replaces one. On a change an empty
// Certificate keeps the stored one, and an empty PrivateKey keeps the
// stored key, which must then match the certificate.
type OwnCertInput struct {
	Name        string `json:"name"`
	Certificate string `json:"certificate"`
	PrivateKey  string `json:"private_key"`
}

var (
	ErrOwnCertNotFound = errors.New("certificate not found")
	ErrOwnCertInUse    = errors.New("certificate is used by routes")
	ErrOwnCertName     = errors.New("a certificate with this name exists")
)

const (
	maxCertPEM    = 64 << 10
	maxKeyPEM     = 16 << 10
	maxCertChain  = 10
	minRSAKeyBits = 2048
	maxRSAKeyBits = 8192
	// certExpiryWarn is how long before a certificate's expiry admins are
	// told, as for DNS tokens.
	certExpiryWarn = dnsExpiryWarn
)

func certErr(field, format string, args ...any) error {
	return &DNSInputError{Field: field, Msg: fmt.Sprintf(format, args...)}
}

// ownCertFiles names the files of a certificate after the hash of its PEM
// chain too: a replacement then changes the config, and Caddy only reads
// the files again when the config changes. A new key always comes with a
// new certificate.
func ownCertFiles(id int64, certPEM []byte) (cert, key string) {
	sum := sha256.Sum256(certPEM)
	n := strconv.FormatInt(id, 10) + "-" + hex.EncodeToString(sum[:8])
	return "cert-" + n + ".pem", "cert-" + n + ".key"
}

// parsedCert is an uploaded certificate with its key, checked.
type parsedCert struct {
	leaf    *x509.Certificate
	chain   []*x509.Certificate
	certPEM []byte
	keyPEM  []byte
}

// parseCertificates reads the PEM certificates of an upload, the site's
// own first.
func parseCertificates(s string) ([]*x509.Certificate, error) {
	if len(s) > maxCertPEM {
		return nil, certErr("certificate", "too long")
	}
	var out []*x509.Certificate
	rest := []byte(s)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return nil, certErr("certificate", "holds a %s block; only certificates go here, the private key has its own field", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, certErr("certificate", "certificate %d can't be read: %v", len(out)+1, err)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, certErr("certificate", "no PEM certificate found (-----BEGIN CERTIFICATE-----)")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, certErr("certificate", "has text after the last certificate")
	}
	if len(out) > maxCertChain {
		return nil, certErr("certificate", "at most %d certificates", maxCertChain)
	}
	return out, nil
}

// parsePrivateKey reads one unencrypted PEM private key and returns it
// encoded as PKCS #8, the form written for Caddy.
func parsePrivateKey(s string) (crypto.Signer, []byte, error) {
	if len(s) > maxKeyPEM {
		return nil, nil, certErr("private_key", "too long")
	}
	b, rest := pem.Decode([]byte(s))
	if b == nil {
		return nil, nil, certErr("private_key", "no PEM private key found (-----BEGIN PRIVATE KEY-----)")
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, nil, certErr("private_key", "must be exactly one private key")
	}
	if b.Type == "ENCRYPTED PRIVATE KEY" || strings.Contains(b.Headers["Proc-Type"], "ENCRYPTED") {
		return nil, nil, certErr("private_key", "is protected by a passphrase; remove it first, e.g. openssl pkey -in key.pem -out key-plain.pem")
	}
	var key any
	var err error
	switch b.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(b.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(b.Bytes)
	default:
		return nil, nil, certErr("private_key", "a %s block is not a private key", b.Type)
	}
	if err != nil {
		return nil, nil, certErr("private_key", "can't be read: %v", err)
	}
	var signer crypto.Signer
	switch k := key.(type) {
	case *rsa.PrivateKey:
		if k.N.BitLen() < minRSAKeyBits || k.N.BitLen() > maxRSAKeyBits {
			return nil, nil, certErr("private_key", "RSA keys need %d to %d bits", minRSAKeyBits, maxRSAKeyBits)
		}
		signer = k
	case *ecdsa.PrivateKey:
		signer = k
	case ed25519.PrivateKey:
		signer = k
	default:
		return nil, nil, certErr("private_key", "unsupported key type %T", key)
	}
	der, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		return nil, nil, certErr("private_key", "can't be stored: %v", err)
	}
	return signer, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// checkOwnCert checks an upload: the key belongs to the certificate, the
// certificate names DNS names, is valid now and its chain leads to a
// trusted root, either one of this system or a CA root in the upload.
func checkOwnCert(certPEM, keyPEM string, roots *x509.CertPool, now time.Time) (*parsedCert, error) {
	certs, err := parseCertificates(certPEM)
	if err != nil {
		return nil, err
	}
	signer, keyOut, err := parsePrivateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	leaf := certs[0]
	pub, ok := leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !pub.Equal(signer.Public()) {
		return nil, certErr("private_key", "doesn't belong to the certificate; the site's own certificate must come first")
	}
	if len(leaf.DNSNames) == 0 {
		return nil, certErr("certificate", "names no DNS names (subject alternative names); browsers don't accept the common name alone")
	}
	if now.After(leaf.NotAfter) {
		return nil, certErr("certificate", "expired on %s", leaf.NotAfter.UTC().Format("2006-01-02"))
	}
	if now.Before(leaf.NotBefore) {
		return nil, certErr("certificate", "is valid only from %s", leaf.NotBefore.UTC().Format("2006-01-02 15:04 MST"))
	}
	if err := verifyChain(leaf, certs[1:], roots, now); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, c := range certs {
		if err := pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}); err != nil {
			return nil, err
		}
	}
	return &parsedCert{leaf: leaf, chain: certs[1:], certPEM: buf.Bytes(), keyPEM: keyOut}, nil
}

func selfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil
}

func verifyChain(leaf *x509.Certificate, chain []*x509.Certificate, roots *x509.CertPool, now time.Time) error {
	pool := x509.NewCertPool()
	if roots != nil {
		pool = roots.Clone()
	}
	inter := x509.NewCertPool()
	for _, c := range chain {
		if selfSigned(c) {
			pool.AddCert(c)
		} else {
			inter.AddCert(c)
		}
	}
	if selfSigned(leaf) {
		pool.AddCert(leaf)
	}
	_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, CurrentTime: now,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	var unknown x509.UnknownAuthorityError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &unknown):
		return certErr("certificate", "the chain is incomplete: nothing leads from %q to a trusted root. Add the intermediate certificates after the certificate, and for a private CA its root certificate",
			issuerName(unknown.Cert))
	default:
		return certErr("certificate", "the chain doesn't check out: %v", err)
	}
}

func issuerName(c *x509.Certificate) string {
	if c == nil {
		return ""
	}
	if c.Issuer.CommonName != "" {
		return c.Issuer.CommonName
	}
	return c.Issuer.String()
}

// covers reports whether the certificate is valid for every host.
func (p *parsedCert) covers(hosts ...string) error {
	for _, h := range hosts {
		if err := p.leaf.VerifyHostname(h); err != nil {
			return fmt.Errorf("the certificate doesn't cover %s (it names %s)", h, strings.Join(p.leaf.DNSNames, ", "))
		}
	}
	return nil
}

func ownCertRoots() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil {
		slog.Warn("proxy: system root certificates unavailable; uploaded chains must end in their root", "err", err)
		return x509.NewCertPool()
	}
	return pool
}

const ownCertColumns = `id, name, certificate, private_key, key_changed_by, key_changed_at, created_at, updated_at`

type ownCertRow struct {
	OwnCert
	certPEM string
	sealed  []byte
	// leaf is nil when the stored certificate can't be read; such a row
	// is listed and can be deleted, its sites are left out.
	leaf *x509.Certificate
}

func scanOwnCert(sc interface{ Scan(...any) error }) (*ownCertRow, error) {
	var r ownCertRow
	if err := sc.Scan(&r.ID, &r.Name, &r.certPEM, &r.sealed, &r.KeyChangedBy, &r.KeyChangedAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
	}
	r.Domains, r.UsedBy = []string{}, []string{}
	certs, err := parseCertificates(r.certPEM)
	if err != nil {
		slog.Warn("proxy: stored certificate can't be read; sites using it are left out", "certificate", r.Name, "err", err)
		return &r, nil
	}
	r.leaf = certs[0]
	sum := sha256.Sum256(r.leaf.Raw)
	r.Domains = r.leaf.DNSNames
	r.Subject = r.leaf.Subject.CommonName
	r.Issuer = issuerName(r.leaf)
	r.Chain = len(certs) - 1
	r.SelfSigned = selfSigned(r.leaf)
	r.NotBefore, r.NotAfter = r.leaf.NotBefore.UTC(), r.leaf.NotAfter.UTC()
	r.Fingerprint = hex.EncodeToString(sum[:])
	return &r, nil
}

func (s *Service) ownCertRows(ctx context.Context) ([]*ownCertRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+ownCertColumns+` FROM proxy_certificates ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ownCertRow
	for rows.Next() {
		r, err := scanOwnCert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) ownCertRow(ctx context.Context, id int64) (*ownCertRow, error) {
	r, err := scanOwnCert(s.db.QueryRowContext(ctx, `SELECT `+ownCertColumns+` FROM proxy_certificates WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOwnCertNotFound
	}
	return r, err
}

// routeCertUsers maps certificate IDs to the routes served with them.
func (s *Service) routeCertUsers(ctx context.Context) (map[int64][]Route, error) {
	routes, err := s.listRoutes(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64][]Route{}
	for _, r := range routes {
		if r.TLSMode == "own" && r.Options.HTTPS.Certificate != 0 {
			out[r.Options.HTTPS.Certificate] = append(out[r.Options.HTTPS.Certificate], r)
		}
	}
	return out, nil
}

// certHosts are the names a route serves with its certificate.
func certHosts(r Route) []string {
	hosts := []string{r.Host}
	if r.Options.Routing.WWWRedirect {
		hosts = append(hosts, "www."+r.Host)
	}
	return hosts
}

// ListOwnCerts returns the uploaded certificates.
func (s *Service) ListOwnCerts(ctx context.Context) ([]OwnCert, error) {
	rows, err := s.ownCertRows(ctx)
	if err != nil {
		return nil, err
	}
	users, err := s.routeCertUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := []OwnCert{}
	for _, r := range rows {
		c := r.OwnCert
		c.UsedBy = hostsOf(users[r.ID])
		out = append(out, c)
	}
	return out, nil
}

func (s *Service) getOwnCert(ctx context.Context, id int64) (*OwnCert, error) {
	r, err := s.ownCertRow(ctx, id)
	if err != nil {
		return nil, err
	}
	users, err := s.routeCertUsers(ctx)
	if err != nil {
		return nil, err
	}
	c := r.OwnCert
	c.UsedBy = hostsOf(users[id])
	return &c, nil
}

// checkRouteCert checks that certificate id exists and covers the route's
// names.
func (s *Service) checkRouteCert(ctx context.Context, r Route) error {
	row, err := s.ownCertRow(ctx, r.Options.HTTPS.Certificate)
	if errors.Is(err, ErrOwnCertNotFound) {
		return optErr("https.certificate", "no certificate %d", r.Options.HTTPS.Certificate)
	}
	if err != nil {
		return err
	}
	if row.leaf == nil {
		return optErr("https.certificate", "certificate %q can't be read; replace it", row.Name)
	}
	if err := (&parsedCert{leaf: row.leaf}).covers(certHosts(r)...); err != nil {
		return optErr("https.certificate", "%v", err)
	}
	return s.checkCertNamesFree(ctx, r.ID, row.leaf)
}

// checkCertNamesFree refuses a certificate naming exactly the host of a
// site that gets its certificate another way: Caddy picks among the
// certificates of an exact name freely, so that site could be served the
// uploaded one. except is the route being saved.
func (s *Service) checkCertNamesFree(ctx context.Context, except int64, leaf *x509.Certificate) error {
	routes, err := s.listRoutes(ctx)
	if err != nil {
		return err
	}
	for _, o := range routes {
		if o.ID == except || o.TLSMode == "own" || o.TLSMode == "none" {
			continue
		}
		for _, h := range certHosts(o) {
			if namesExactly(leaf, h) {
				return optErr("https.certificate", "the certificate names %s, which is a site with its own certificate; set that site to Own certificate too or upload a certificate without that name", h)
			}
		}
	}
	return nil
}

// checkHostNotUploaded refuses a site in an ACME or internal mode whose
// name an uploaded certificate in use names exactly (see
// checkCertNamesFree).
func (s *Service) checkHostNotUploaded(ctx context.Context, r Route) error {
	if r.TLSMode == "own" || r.TLSMode == "none" {
		return nil
	}
	users, err := s.routeCertUsers(ctx)
	if err != nil {
		return err
	}
	for id, rs := range users {
		if len(rs) == 1 && rs[0].ID == r.ID {
			continue
		}
		row, err := s.ownCertRow(ctx, id)
		if err != nil || row.leaf == nil {
			continue
		}
		for _, h := range certHosts(r) {
			if namesExactly(row.leaf, h) {
				return optErr("tls_mode", "%s is named by the uploaded certificate %q, which sites use; choose Own certificate for this site", h, row.Name)
			}
		}
	}
	return nil
}

func namesExactly(leaf *x509.Certificate, host string) bool {
	for _, n := range leaf.DNSNames {
		if strings.EqualFold(n, host) {
			return true
		}
	}
	return false
}

func normalizeCertInput(in *OwnCertInput) {
	in.Name = strings.TrimSpace(in.Name)
	in.Certificate = strings.TrimSpace(in.Certificate)
	in.PrivateKey = strings.TrimSpace(in.PrivateKey)
}

func checkCertName(name string) error {
	if !dnsNameRe.MatchString(name) {
		return certErr("name", "1-64 letters, digits, spaces and . _ - ( )")
	}
	return nil
}

func (s *Service) certRoots() *x509.CertPool {
	if s.testCertRoots != nil {
		return s.testCertRoots
	}
	return ownCertRoots()
}

// CreateOwnCert stores an uploaded certificate and its key. The first one
// makes the proxy container mount the certificate files, which recreates
// it once.
func (s *Service) CreateOwnCert(ctx context.Context, in OwnCertInput, actor string) (*OwnCert, error) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	normalizeCertInput(&in)
	if err := checkCertName(in.Name); err != nil {
		return nil, err
	}
	if in.Certificate == "" {
		return nil, certErr("certificate", "required")
	}
	if in.PrivateKey == "" {
		return nil, certErr("private_key", "required")
	}
	p, err := checkOwnCert(in.Certificate, in.PrivateKey, s.certRoots(), time.Now())
	if err != nil {
		return nil, err
	}
	sealed, err := s.sealKey(p.keyPEM)
	if err != nil {
		return nil, err
	}
	wasOn := s.certsOn.Load()
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `INSERT INTO proxy_certificates
		(name, certificate, private_key, key_changed_by, key_changed_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.Name, string(p.certPEM), sealed, actor, now, now, now)
	if err != nil {
		if isUniqueErr(err) {
			return nil, ErrOwnCertName
		}
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := s.applySecrets(ctx); err != nil {
		bg := context.WithoutCancel(ctx)
		if _, dErr := s.db.ExecContext(bg, `DELETE FROM proxy_certificates WHERE id = ?`, id); dErr != nil {
			return nil, errors.Join(err, dErr)
		}
		return nil, errors.Join(err, s.applySecrets(bg))
	}
	s.checkCertExpiry(ctx)
	c, err := s.getOwnCert(ctx, id)
	if c != nil {
		c.MountChanged = !wasOn && s.Enabled()
	}
	return c, err
}

// UpdateOwnCert renames a certificate or replaces it, e.g. by its renewal.
// The new certificate must cover every route using it.
func (s *Service) UpdateOwnCert(ctx context.Context, id int64, in OwnCertInput, actor string) (*OwnCert, error) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	cur, err := s.ownCertRow(ctx, id)
	if err != nil {
		return nil, err
	}
	normalizeCertInput(&in)
	if err := checkCertName(in.Name); err != nil {
		return nil, err
	}
	certPEM, sealed := cur.certPEM, cur.sealed
	keyBy, keyAt := cur.KeyChangedBy, cur.KeyChangedAt
	now := time.Now().UTC()
	if in.Certificate != "" || in.PrivateKey != "" {
		if in.Certificate == "" {
			return nil, certErr("certificate", "a new private key needs its certificate")
		}
		key := in.PrivateKey
		if key == "" {
			plain, err := s.openKey(cur.sealed)
			if err != nil {
				return nil, err
			}
			key = string(plain)
		}
		p, err := checkOwnCert(in.Certificate, key, s.certRoots(), time.Now())
		if err != nil {
			return nil, err
		}
		users, err := s.routeCertUsers(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range users[id] {
			if err := p.covers(certHosts(r)...); err != nil {
				return nil, certErr("certificate", "%v, which uses it", err)
			}
		}
		if len(users[id]) > 0 {
			if err := s.checkCertNamesFree(ctx, 0, p.leaf); err != nil {
				return nil, certErr("certificate", "%v", err)
			}
		}
		certPEM = string(p.certPEM)
		if in.PrivateKey != "" {
			if sealed, err = s.sealKey(p.keyPEM); err != nil {
				return nil, err
			}
			keyBy, keyAt = actor, now
		}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE proxy_certificates SET name = ?, certificate = ?, private_key = ?, key_changed_by = ?,
		key_changed_at = ?, updated_at = ? WHERE id = ?`, in.Name, certPEM, sealed, keyBy, keyAt, now, id)
	if err != nil {
		if isUniqueErr(err) {
			return nil, ErrOwnCertName
		}
		return nil, err
	}
	if err := s.applySecrets(ctx); err != nil {
		bg := context.WithoutCancel(ctx)
		_, rbErr := s.db.ExecContext(bg, `UPDATE proxy_certificates SET name = ?, certificate = ?, private_key = ?, key_changed_by = ?,
			key_changed_at = ?, updated_at = ? WHERE id = ?`, cur.Name, cur.certPEM, cur.sealed, cur.KeyChangedBy, cur.KeyChangedAt, cur.UpdatedAt, id)
		return nil, errors.Join(err, rbErr, s.applySecrets(bg))
	}
	s.checkCertExpiry(ctx)
	return s.getOwnCert(ctx, id)
}

// DeleteOwnCert removes a certificate no route uses. The last one takes
// the certificate files off the proxy container again.
func (s *Service) DeleteOwnCert(ctx context.Context, id int64) (*OwnCert, error) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	cur, err := s.ownCertRow(ctx, id)
	if err != nil {
		return nil, err
	}
	users, err := s.routeCertUsers(ctx)
	if err != nil {
		return nil, err
	}
	c := cur.OwnCert
	c.UsedBy = hostsOf(users[id])
	if len(c.UsedBy) > 0 {
		return &c, fmt.Errorf("%w: %s", ErrOwnCertInUse, strings.Join(c.UsedBy, ", "))
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM proxy_certificates WHERE id = ?`, id); err != nil {
		return nil, err
	}
	if err := s.applySecrets(ctx); err != nil {
		bg := context.WithoutCancel(ctx)
		_, rbErr := s.db.ExecContext(bg, `INSERT INTO proxy_certificates (id, name, certificate, private_key, key_changed_by, key_changed_at,
			created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			cur.ID, cur.Name, cur.certPEM, cur.sealed, cur.KeyChangedBy, cur.KeyChangedAt, cur.CreatedAt, cur.UpdatedAt)
		return nil, errors.Join(err, rbErr, s.applySecrets(bg))
	}
	s.setCertExpiryNotice(ctx, id, c.Name, nil)
	return &c, nil
}

func (s *Service) sealKey(key []byte) ([]byte, error) {
	if s.secrets == nil {
		return nil, ErrSecretsUnavailable
	}
	return s.secrets.Encrypt(key)
}

func (s *Service) openKey(sealed []byte) ([]byte, error) {
	if s.secrets == nil {
		return nil, ErrSecretsUnavailable
	}
	return s.secrets.Decrypt(sealed)
}

// ownCertSet are the uploaded certificates by ID, as the config builder
// sees them.
type ownCertSet map[int64]*loadedCert

type loadedCert struct {
	leaf    *x509.Certificate
	certPEM []byte
}

// only returns the set with id alone, for the preview of one site.
func (c *ownCertSet) only(id int64) *ownCertSet {
	out := ownCertSet{}
	if c != nil && (*c)[id] != nil {
		out[id] = (*c)[id]
	}
	return &out
}

func (s *Service) certSnapshot() *ownCertSet {
	return s.certs.Load()
}

func certTag(id int64) string { return "dockmesh-cert-" + strconv.FormatInt(id, 10) }

func certExpiryKey(id int64) string { return "proxy.cert-expiry." + strconv.FormatInt(id, 10) }

// checkCertExpiry raises a notice for every certificate that expires
// within certExpiryWarn or has expired, and resolves it for the others.
func (s *Service) checkCertExpiry(ctx context.Context) {
	if s.notices == nil {
		return
	}
	rows, err := s.ownCertRows(ctx)
	if err != nil {
		slog.Warn("proxy: reading certificates for the expiry check failed", "err", err)
		return
	}
	for _, r := range rows {
		if r.leaf == nil {
			continue
		}
		t := r.NotAfter
		s.setCertExpiryNotice(ctx, r.ID, r.Name, &t)
	}
}

func (s *Service) setCertExpiryNotice(ctx context.Context, id int64, name string, notAfter *time.Time) {
	if s.notices == nil {
		return
	}
	active := notAfter != nil && time.Until(*notAfter) < certExpiryWarn
	in := notices.RaiseInput{Key: certExpiryKey(id), Audience: notices.WithPermission("proxy.certs.manage"), Severity: notices.SevWarning,
		Link: "/proxy?tab=certificates"}
	if active {
		date := notAfter.UTC().Format("2006-01-02")
		if time.Now().After(*notAfter) {
			in.Severity = notices.SevCritical
			in.Title = i18n.Msg("notice.proxy_cert_expired.title", name)
			in.Body = i18n.Msg("notice.proxy_cert_expired.body", name, date)
		} else {
			in.Title = i18n.Msg("notice.proxy_cert_expiry.title", name)
			in.Body = i18n.Msg("notice.proxy_cert_expiry.body", name, date)
		}
	}
	if err := s.notices.Set(context.WithoutCancel(ctx), active, in); err != nil {
		slog.Warn("proxy: certificate expiry notice", "certificate", name, "err", err)
	}
}
