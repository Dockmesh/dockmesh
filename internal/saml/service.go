// Package saml implements a SAML 2.0 Service Provider for SSO login
// (§2.4, sibling of internal/oidc). Multiple IdPs are supported in
// parallel; each row in saml_providers holds one IdP's metadata + the
// attribute mapping we use to provision local users.
//
// The XML signing/canonicalization heavy-lifting is delegated to
// crewjam/saml — rolling our own here would be a security footgun.
// We instantiate a saml.ServiceProvider per login on demand from the
// stored IdP metadata; one process-wide SP keypair is shared across
// providers so admins only register Dockmesh with their IdP once.
package saml

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/rbac"

	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

var (
	ErrProviderNotFound = errors.New("saml provider not found")
	ErrInvalidMetadata  = errors.New("invalid SAML metadata XML")
	ErrInvalidAssertion = errors.New("invalid SAML assertion")
	ErrLoginFailed      = errors.New("SSO login failed")
	ErrBusy             = errors.New("too many SAML sign-ins at once")
	ErrEmailRequired    = errors.New("provider did not return an email attribute")
	ErrNameIDFormat     = errors.New("nameid_format must be persistent, unspecified or emailAddress")
	errNoSigningCert    = errors.New("metadata has no signing cert")
	ErrRequestUsed      = errors.New("this SAML response was already used or its sign-in request expired; sign in again")
)

// NameID formats an account can be keyed by. Transient changes on every
// login; emailAddress changes when the user's email does.
const (
	NameIDPersistent  = "urn:oasis:names:tc:SAML:2.0:nameid-format:persistent"
	NameIDUnspecified = "urn:oasis:names:tc:SAML:1.1:nameid-format:unspecified"
	NameIDEmail       = "urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
)

func checkNameIDFormat(f string) (string, error) {
	switch f {
	case "":
		return NameIDPersistent, nil
	case NameIDPersistent, NameIDUnspecified, NameIDEmail:
		return f, nil
	}
	return "", ErrNameIDFormat
}

// GroupMapping is one row of saml_provider_group_mappings.
type GroupMapping struct {
	GroupValue string     `json:"group"`
	RoleName   string     `json:"role"`
	Scope      rbac.Scope `json:"scope"`
}

// GroupRules converts the mappings for rbac.IdPAssignments and grant checks.
func GroupRules(ms []GroupMapping) []rbac.GroupRule {
	out := make([]rbac.GroupRule, 0, len(ms))
	for _, m := range ms {
		out = append(out, rbac.GroupRule{Group: m.GroupValue, Role: m.RoleName, Scope: m.Scope})
	}
	return out
}

// Provider is the public view of a SAML provider config. Raw metadata
// XML stays in the row but is omitted from list responses; the modal
// fetches it via GetProvider when editing.
type Provider struct {
	ID                int64          `json:"id"`
	Slug              string         `json:"slug"`
	DisplayName       string         `json:"display_name"`
	EntityID          string         `json:"entity_id"`
	SSOURL            string         `json:"sso_url"`
	SLOURL            string         `json:"slo_url,omitempty"`
	IdPMetadataXML    string         `json:"idp_metadata_xml,omitempty"`
	IdPCertPEM        string         `json:"idp_cert_pem,omitempty"`
	NameIDFormat      string         `json:"nameid_format"`
	SubjectAttribute  string         `json:"subject_attribute"`
	UsernameAttribute string         `json:"username_attribute"`
	EmailAttribute    string         `json:"email_attribute"`
	GroupsAttribute   string         `json:"groups_attribute"`
	GroupsDelimited   bool           `json:"groups_delimited"`
	DefaultRole       string         `json:"default_role"`
	GroupMappings     []GroupMapping `json:"group_mappings"`
	Enabled           bool           `json:"enabled"`
	IsDefault         bool           `json:"is_default"`
	LastTestedAt      *time.Time     `json:"last_tested_at,omitempty"`
	LastTestOK        *bool          `json:"last_test_ok,omitempty"`
	LastTestError     string         `json:"last_test_error,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`

	AllowEmailLink bool `json:"allow_email_link"`

	IdPMetadataURL    string     `json:"idp_metadata_url,omitempty"`
	MetadataFetchedAt *time.Time `json:"metadata_fetched_at,omitempty"`
	MetadataError     string     `json:"metadata_error,omitempty"`
	SPEntityID        string     `json:"sp_entity_id,omitempty"`
	SigningCertPEM    string     `json:"signing_cert_pem,omitempty"`
	EncryptionCertPEM string     `json:"encryption_cert_pem,omitempty"`
	encryptionKey     string
}

// ProviderInput is the create/update payload. For the pointer fields nil
// keeps the stored value on update and an empty string clears it.
type ProviderInput struct {
	Slug              string         `json:"slug"`
	DisplayName       string         `json:"display_name"`
	IdPMetadataXML    string         `json:"idp_metadata_xml"`
	IdPMetadataURL    string         `json:"idp_metadata_url"`
	SPEntityID        *string        `json:"sp_entity_id,omitempty"`
	SigningCertPEM    *string        `json:"signing_cert_pem,omitempty"`
	EncryptionCertPEM *string        `json:"encryption_cert_pem,omitempty"`
	NameIDFormat      string         `json:"nameid_format"`
	SubjectAttribute  string         `json:"subject_attribute"`
	UsernameAttribute string         `json:"username_attribute"`
	EmailAttribute    string         `json:"email_attribute"`
	GroupsAttribute   string         `json:"groups_attribute"`
	GroupsDelimited   *bool          `json:"groups_delimited,omitempty"`
	DefaultRole       string         `json:"default_role"`
	GroupMappings     []GroupMapping `json:"group_mappings,omitempty"`
	Enabled           bool           `json:"enabled"`
	IsDefault         bool           `json:"is_default,omitempty"`

	AllowEmailLink bool `json:"allow_email_link"`
}

// PublicProvider is what the unauthenticated login page sees.
type PublicProvider struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

type Service struct {
	db      *sql.DB
	auth    *auth.Service
	secrets *secrets.Service
	baseURL func() string

	mu  sync.Mutex
	key *rsa.PrivateKey
	crt *x509.Certificate

	reqMu    sync.Mutex
	requests map[string]time.Time // AuthnRequest ID -> expiry
	reqSwept time.Time

	// metadataClient replaces the guarded fetch client in tests.
	metadataClient *http.Client
}

func NewService(db *sql.DB, authSvc *auth.Service, secretsSvc *secrets.Service, baseURL string) *Service {
	return &Service{db: db, auth: authSvc, secrets: secretsSvc, baseURL: func() string { return baseURL }}
}

// SetBaseURL makes the service read its public base URL from fn on every
// use, so a Base URL changed in settings applies without a restart.
func (s *Service) SetBaseURL(fn func() string) { s.baseURL = fn }

// ListProviders returns every configured provider, including
// disabled ones. Metadata XML and IdP cert are intentionally stripped
// from list responses — they're large and the modal re-fetches via
// GetProvider when an admin opens an existing row.
func (s *Service) ListProviders(ctx context.Context) ([]Provider, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, slug, display_name, entity_id, sso_url, slo_url,
		       nameid_format, subject_attribute, username_attribute, email_attribute, groups_attribute, groups_delimited, default_role,
		       enabled, is_default, last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at, idp_metadata_url, metadata_fetched_at, metadata_error,
		       sp_entity_id, signing_cert_pem, encryption_cert_pem, encryption_key
		FROM saml_providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Provider{}
	for rows.Next() {
		p, err := scanListRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.loadGroupMappings(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	links, err := s.auth.EmailLinkingByID(ctx, "saml")
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].AllowEmailLink = links[out[i].ID]
	}
	return out, nil
}

// ListEnabledPublic feeds the login-page button row. Excludes
// metadata + attribute mapping — the page just needs slug+label.
func (s *Service) ListEnabledPublic(ctx context.Context) ([]PublicProvider, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT slug, display_name FROM saml_providers WHERE enabled = 1 ORDER BY display_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PublicProvider{}
	for rows.Next() {
		var p PublicProvider
		if err := rows.Scan(&p.Slug, &p.DisplayName); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) GetProvider(ctx context.Context, id int64) (*Provider, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slug, display_name, entity_id, sso_url, slo_url,
		       idp_metadata_xml, idp_cert_pem,
		       nameid_format, subject_attribute, username_attribute, email_attribute, groups_attribute, groups_delimited, default_role,
		       enabled, is_default, last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at, idp_metadata_url, metadata_fetched_at, metadata_error,
		       sp_entity_id, signing_cert_pem, encryption_cert_pem, encryption_key
		FROM saml_providers WHERE id = ?`, id)
	p, err := scanFullRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProviderNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadGroupMappings(ctx, p); err != nil {
		return nil, err
	}
	links, err := s.auth.EmailLinkingByID(ctx, "saml")
	if err != nil {
		return nil, err
	}
	p.AllowEmailLink = links[p.ID]
	return p, nil
}

func (s *Service) getProviderBySlug(ctx context.Context, slug string) (*Provider, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slug, display_name, entity_id, sso_url, slo_url,
		       idp_metadata_xml, idp_cert_pem,
		       nameid_format, subject_attribute, username_attribute, email_attribute, groups_attribute, groups_delimited, default_role,
		       enabled, is_default, last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at, idp_metadata_url, metadata_fetched_at, metadata_error,
		       sp_entity_id, signing_cert_pem, encryption_cert_pem, encryption_key
		FROM saml_providers WHERE slug = ? AND enabled = 1`, slug)
	p, err := scanFullRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProviderNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadGroupMappings(ctx, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *Service) CreateProvider(ctx context.Context, in ProviderInput) (*Provider, error) {
	if in.Slug == "" || (in.IdPMetadataXML == "" && in.IdPMetadataURL == "") {
		return nil, errors.New("slug and idp_metadata_xml or idp_metadata_url required")
	}
	opts, err := s.resolveOptions(ctx, &in, nil)
	if err != nil {
		return nil, err
	}
	meta, err := parseIdPMetadata(in.IdPMetadataXML)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidMetadata, err)
	}
	if meta.CertPEM == "" && opts.signingCert == "" {
		return nil, fmt.Errorf("%w: %w", ErrInvalidMetadata, errNoSigningCert)
	}
	if in.NameIDFormat, err = checkNameIDFormat(in.NameIDFormat); err != nil {
		return nil, err
	}
	if in.UsernameAttribute == "" {
		in.UsernameAttribute = "NameID"
	}
	if in.EmailAttribute == "" {
		in.EmailAttribute = "email"
	}
	if in.GroupsAttribute == "" {
		in.GroupsAttribute = "groups"
	}
	if in.DefaultRole == "" {
		in.DefaultRole = "viewer"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	// Accounts still carrying this slug belong to an earlier provider.
	if _, err := auth.UnlinkProvider(ctx, tx, "saml", in.Slug); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO saml_providers
			(slug, display_name, entity_id, sso_url, slo_url,
			 idp_metadata_xml, idp_cert_pem,
			 nameid_format, subject_attribute, username_attribute, email_attribute, groups_attribute, groups_delimited, default_role,
			 enabled, is_default,
			 idp_metadata_url, metadata_fetched_at, metadata_error,
			 sp_entity_id, signing_cert_pem, encryption_cert_pem, encryption_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, in.Slug, in.DisplayName, meta.EntityID, meta.SSOURL, nullable(meta.SLOURL),
		in.IdPMetadataXML, meta.CertPEM,
		in.NameIDFormat, in.SubjectAttribute, in.UsernameAttribute, in.EmailAttribute, in.GroupsAttribute, in.GroupsDelimited != nil && *in.GroupsDelimited, in.DefaultRole,
		boolInt(in.Enabled), boolInt(in.IsDefault),
		opts.metadataURL, opts.fetchedAt, opts.fetchError,
		opts.spEntityID, opts.signingCert, opts.encCert, opts.encKey)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("a provider with that slug already exists")
		}
		return nil, fmt.Errorf("insert saml provider: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := setGroupMappings(ctx, tx, id, in.GroupMappings); err != nil {
		return nil, err
	}
	if err := auth.SetEmailLinking(ctx, tx, "saml", id, in.AllowEmailLink); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetProvider(ctx, id)
}

// UpdateProvider saves the provider. Metadata of another IdP entity means
// the stored subjects name other users, so the provider's accounts are
// unlinked; the count is returned.
func (s *Service) UpdateProvider(ctx context.Context, id int64, in ProviderInput) (*Provider, int64, error) {
	var err error
	if in.NameIDFormat, err = checkNameIDFormat(in.NameIDFormat); err != nil {
		return nil, 0, err
	}
	var unlinked int64
	cur, err := s.GetProvider(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	opts, err := s.resolveOptions(ctx, &in, cur)
	if err != nil {
		return nil, 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	// Re-parse metadata only if the body supplied a non-empty value; an
	// empty string means "keep the stored XML" so admins can tweak
	// attribute mappings without re-pasting the whole blob.
	if in.IdPMetadataXML != "" {
		meta, err := parseIdPMetadata(in.IdPMetadataXML)
		if err != nil {
			return nil, 0, fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
		}
		if meta.CertPEM == "" && opts.signingCert == "" {
			return nil, 0, fmt.Errorf("%w: %w", ErrInvalidMetadata, errNoSigningCert)
		}
		var slug, oldEntity string
		if err := tx.QueryRowContext(ctx, `SELECT slug, entity_id FROM saml_providers WHERE id = ?`, id).
			Scan(&slug, &oldEntity); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, 0, ErrProviderNotFound
			}
			return nil, 0, err
		}
		if oldEntity != meta.EntityID {
			if unlinked, err = auth.UnlinkProvider(ctx, tx, "saml", slug); err != nil {
				return nil, 0, err
			}
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE saml_providers SET
				display_name = ?, entity_id = ?, sso_url = ?, slo_url = ?,
				idp_metadata_xml = ?, idp_cert_pem = ?,
				nameid_format = ?, subject_attribute = ?, username_attribute = ?, email_attribute = ?,
				groups_attribute = ?, groups_delimited = COALESCE(?, groups_delimited), default_role = ?,
				enabled = ?, is_default = ?,
				idp_metadata_url = ?, metadata_fetched_at = ?, metadata_error = ?,
				sp_entity_id = ?, signing_cert_pem = ?, encryption_cert_pem = ?, encryption_key = ?,
				updated_at = CURRENT_TIMESTAMP
			WHERE id = ?`,
			in.DisplayName, meta.EntityID, meta.SSOURL, nullable(meta.SLOURL),
			in.IdPMetadataXML, meta.CertPEM,
			in.NameIDFormat, in.SubjectAttribute, in.UsernameAttribute, in.EmailAttribute,
			in.GroupsAttribute, in.GroupsDelimited, in.DefaultRole,
			boolInt(in.Enabled), boolInt(in.IsDefault),
			opts.metadataURL, opts.fetchedAt, opts.fetchError,
			opts.spEntityID, opts.signingCert, opts.encCert, opts.encKey, id)
		if err != nil {
			return nil, 0, err
		}
	} else {
		_, err := tx.ExecContext(ctx, `
			UPDATE saml_providers SET
				display_name = ?, nameid_format = ?, subject_attribute = ?, username_attribute = ?,
				email_attribute = ?, groups_attribute = ?, groups_delimited = COALESCE(?, groups_delimited),
				default_role = ?, enabled = ?, is_default = ?,
				sp_entity_id = ?, signing_cert_pem = ?, encryption_cert_pem = ?, encryption_key = ?,
				updated_at = CURRENT_TIMESTAMP
			WHERE id = ?`,
			in.DisplayName, in.NameIDFormat, in.SubjectAttribute, in.UsernameAttribute,
			in.EmailAttribute, in.GroupsAttribute, in.GroupsDelimited,
			in.DefaultRole, boolInt(in.Enabled), boolInt(in.IsDefault),
			opts.spEntityID, opts.signingCert, opts.encCert, opts.encKey, id)
		if err != nil {
			return nil, 0, err
		}
	}
	// One transaction with the provider itself: new sign-in settings must
	// never meet the mappings they replace.
	if in.GroupMappings != nil {
		if err := setGroupMappings(ctx, tx, id, in.GroupMappings); err != nil {
			return nil, 0, err
		}
	}
	if err := auth.SetEmailLinking(ctx, tx, "saml", id, in.AllowEmailLink); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	p, err := s.GetProvider(ctx, id)
	return p, unlinked, err
}

// DeleteProvider removes the provider and unlinks its accounts, so a new
// provider that reuses the slug cannot sign into them. It returns how many
// accounts were unlinked.
func (s *Service) DeleteProvider(ctx context.Context, id int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var slug string
	if err := tx.QueryRowContext(ctx, `SELECT slug FROM saml_providers WHERE id = ?`, id).Scan(&slug); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	n, err := auth.UnlinkProvider(ctx, tx, "saml", slug)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM saml_providers WHERE id = ?`, id); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

func setGroupMappings(ctx context.Context, tx *sql.Tx, providerID int64, mappings []GroupMapping) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM saml_provider_group_mappings WHERE provider_id = ?`, providerID); err != nil {
		return err
	}
	for _, m := range mappings {
		m.GroupValue = strings.TrimSpace(m.GroupValue)
		if m.GroupValue == "" || m.RoleName == "" {
			continue
		}
		sc := m.Scope
		if sc.Type == "" {
			sc = rbac.Global
		}
		if err := sc.Validate(); err != nil {
			return fmt.Errorf("group %s: %w", m.GroupValue, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO saml_provider_group_mappings (provider_id, group_value, role_name, scope_type, scope_host, scope_value)
			 VALUES (?, ?, ?, ?, ?, ?)`, providerID, m.GroupValue, m.RoleName, sc.Type, sc.Host, sc.Value); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) loadGroupMappings(ctx context.Context, p *Provider) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_value, role_name, scope_type, scope_host, scope_value FROM saml_provider_group_mappings
		  WHERE provider_id = ? ORDER BY group_value`, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	p.GroupMappings = []GroupMapping{}
	for rows.Next() {
		var m GroupMapping
		if err := rows.Scan(&m.GroupValue, &m.RoleName, &m.Scope.Type, &m.Scope.Host, &m.Scope.Value); err != nil {
			return err
		}
		p.GroupMappings = append(p.GroupMappings, m)
	}
	return rows.Err()
}

// RecordProviderTest persists the result of a metadata-parse smoke test.
func (s *Service) RecordProviderTest(ctx context.Context, providerID int64, ok bool, errMsg string) error {
	okInt := 0
	if ok {
		okInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE saml_providers SET last_tested_at = CURRENT_TIMESTAMP,
		                            last_test_ok = ?, last_test_error = ?
		   WHERE id = ?`, okInt, nullable(errMsg), providerID)
	return err
}

// TestMetadata re-parses the stored metadata XML and reports what we
// extracted. Used by the "Test" button in the provider modal so admins
// don't only discover a malformed paste at the first real login.
type TestReport struct {
	EntityID string `json:"entity_id"`
	SSOURL   string `json:"sso_url"`
	SLOURL   string `json:"slo_url,omitempty"`
	HasCert  bool   `json:"has_cert"`
}

func (s *Service) TestMetadata(xml string, pinnedCert bool) (*TestReport, error) {
	meta, err := parseIdPMetadata(xml)
	if err != nil {
		return nil, err
	}
	if meta.CertPEM == "" && !pinnedCert {
		return nil, errNoSigningCert
	}
	return &TestReport{
		EntityID: meta.EntityID,
		SSOURL:   meta.SSOURL,
		SLOURL:   meta.SLOURL,
		HasCert:  meta.CertPEM != "",
	}, nil
}

// -----------------------------------------------------------------------------
// SP keypair — generated lazily on first use, persisted in DB
// -----------------------------------------------------------------------------

func (s *Service) ensureSPKey(ctx context.Context) (*rsa.PrivateKey, *x509.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != nil && s.crt != nil {
		return s.key, s.crt, nil
	}
	var keyPEM, certPEM string
	err := s.db.QueryRowContext(ctx,
		`SELECT key_pem, cert_pem FROM saml_sp_keys WHERE id = 1`).
		Scan(&keyPEM, &certPEM)
	if errors.Is(err, sql.ErrNoRows) {
		k, c, kp, cp, gerr := generateSPKey()
		if gerr != nil {
			return nil, nil, gerr
		}
		if _, ierr := s.db.ExecContext(ctx,
			`INSERT INTO saml_sp_keys (id, key_pem, cert_pem) VALUES (1, ?, ?)`,
			kp, cp); ierr != nil {
			return nil, nil, ierr
		}
		s.key, s.crt = k, c
		return k, c, nil
	}
	if err != nil {
		return nil, nil, err
	}
	k, c, err := parseSPKey(keyPEM, certPEM)
	if err != nil {
		return nil, nil, err
	}
	s.key, s.crt = k, c
	return k, c, nil
}

func generateSPKey() (*rsa.PrivateKey, *x509.Certificate, string, string, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, "", "", err
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "dockmesh-saml-sp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, "", "", err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, "", "", err
	}
	keyPEM := string(pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv),
	}))
	certPEM := string(pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: der,
	}))
	return priv, cert, keyPEM, certPEM, nil
}

func parseSPKey(keyPEM, certPEM string) (*rsa.PrivateKey, *x509.Certificate, error) {
	kb, _ := pem.Decode([]byte(keyPEM))
	if kb == nil {
		return nil, nil, errors.New("invalid SP key PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil, err
	}
	cb, _ := pem.Decode([]byte(certPEM))
	if cb == nil {
		return nil, nil, errors.New("invalid SP cert PEM")
	}
	crt, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return key, crt, nil
}

// -----------------------------------------------------------------------------
// Scan helpers
// -----------------------------------------------------------------------------

type scanner interface{ Scan(dest ...any) error }

func scanListRow(r scanner) (*Provider, error) {
	var p Provider
	var slo, lastTestErr sql.NullString
	var enabled, isDefault int
	var delimited sql.NullBool
	var lastTestedAt, fetchedAt sql.NullTime
	var lastTestOK sql.NullInt64
	if err := r.Scan(
		&p.ID, &p.Slug, &p.DisplayName, &p.EntityID, &p.SSOURL, &slo,
		&p.NameIDFormat, &p.SubjectAttribute, &p.UsernameAttribute, &p.EmailAttribute, &p.GroupsAttribute, &delimited, &p.DefaultRole,
		&enabled, &isDefault, &lastTestedAt, &lastTestOK, &lastTestErr,
		&p.CreatedAt, &p.UpdatedAt,
		&p.IdPMetadataURL, &fetchedAt, &p.MetadataError,
		&p.SPEntityID, &p.SigningCertPEM, &p.EncryptionCertPEM, &p.encryptionKey,
	); err != nil {
		return nil, err
	}
	if fetchedAt.Valid {
		t := fetchedAt.Time
		p.MetadataFetchedAt = &t
	}
	if slo.Valid {
		p.SLOURL = slo.String
	}
	p.Enabled = enabled == 1
	p.GroupsDelimited = delimited.Bool
	p.IsDefault = isDefault == 1
	if lastTestedAt.Valid {
		t := lastTestedAt.Time
		p.LastTestedAt = &t
	}
	if lastTestOK.Valid {
		ok := lastTestOK.Int64 == 1
		p.LastTestOK = &ok
	}
	if lastTestErr.Valid {
		p.LastTestError = lastTestErr.String
	}
	p.GroupMappings = []GroupMapping{}
	return &p, nil
}

func scanFullRow(r scanner) (*Provider, error) {
	var p Provider
	var slo, lastTestErr sql.NullString
	var enabled, isDefault int
	var delimited sql.NullBool
	var lastTestedAt, fetchedAt sql.NullTime
	var lastTestOK sql.NullInt64
	if err := r.Scan(
		&p.ID, &p.Slug, &p.DisplayName, &p.EntityID, &p.SSOURL, &slo,
		&p.IdPMetadataXML, &p.IdPCertPEM,
		&p.NameIDFormat, &p.SubjectAttribute, &p.UsernameAttribute, &p.EmailAttribute, &p.GroupsAttribute, &delimited, &p.DefaultRole,
		&enabled, &isDefault, &lastTestedAt, &lastTestOK, &lastTestErr,
		&p.CreatedAt, &p.UpdatedAt,
		&p.IdPMetadataURL, &fetchedAt, &p.MetadataError,
		&p.SPEntityID, &p.SigningCertPEM, &p.EncryptionCertPEM, &p.encryptionKey,
	); err != nil {
		return nil, err
	}
	if fetchedAt.Valid {
		t := fetchedAt.Time
		p.MetadataFetchedAt = &t
	}
	if slo.Valid {
		p.SLOURL = slo.String
	}
	p.Enabled = enabled == 1
	p.GroupsDelimited = delimited.Bool
	p.IsDefault = isDefault == 1
	if lastTestedAt.Valid {
		t := lastTestedAt.Time
		p.LastTestedAt = &t
	}
	if lastTestOK.Valid {
		ok := lastTestOK.Int64 == 1
		p.LastTestOK = &ok
	}
	if lastTestErr.Valid {
		p.LastTestError = lastTestErr.String
	}
	p.GroupMappings = []GroupMapping{}
	return &p, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// keep these imports used so the package still builds when the
// caller deploys without enabling at-rest encryption.
var _ = base64.StdEncoding
var _ secrets.Service
