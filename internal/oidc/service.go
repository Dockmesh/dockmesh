// Package oidc implements an OpenID Connect relying-party for SSO login
// (concept §2.4). Supports:
//   - Standard OIDC discovery via /.well-known/openid-configuration
//   - Authorization Code flow with PKCE (S256)
//   - JIT user provisioning with group→role mapping
//   - Multiple providers configured in parallel
//
// Works out of the box against Azure AD, Google, Okta, Auth0, Keycloak,
// Authentik, Dex, GitLab, Zitadel — anything spec-compliant.
package oidc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/dockmesh/dockmesh/internal/rbac"

	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/secrets"

	goidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var (
	ErrProviderNotFound = errors.New("oidc provider not found")
	ErrProviderDisabled = errors.New("oidc provider disabled")
	ErrInvalidState     = errors.New("invalid state")
	ErrEmailRequired    = errors.New("provider did not return an email claim")
)

// Provider is the public view of an OIDC provider config. Secrets are
// never returned to the API.
// GroupMapping is one row in oidc_provider_group_mappings — maps a
// group value emitted by the IdP to a Dockmesh role at SSO login time.
type GroupMapping struct {
	GroupValue string     `json:"group_value"`
	RoleName   string     `json:"role_name"`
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

type Provider struct {
	ID            int64          `json:"id"`
	Slug          string         `json:"slug"`
	DisplayName   string         `json:"display_name"`
	IssuerURL     string         `json:"issuer_url"`
	ClientID      string         `json:"client_id"`
	Scopes        string         `json:"scopes"`
	GroupClaim    string         `json:"group_claim,omitempty"`
	GroupMappings []GroupMapping `json:"group_mappings"`
	DefaultRole   string         `json:"default_role"`
	Enabled       bool           `json:"enabled"`
	IsDefault     bool           `json:"is_default"`
	LastTestedAt  *time.Time     `json:"last_tested_at,omitempty"`
	LastTestOK    *bool          `json:"last_test_ok,omitempty"`
	LastTestError string         `json:"last_test_error,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`

	AllowEmailLink bool `json:"allow_email_link"`
}

// ProviderInput is what a caller sends on create/update.
type ProviderInput struct {
	Slug          string         `json:"slug"`
	DisplayName   string         `json:"display_name"`
	IssuerURL     string         `json:"issuer_url"`
	ClientID      string         `json:"client_id"`
	ClientSecret  string         `json:"client_secret"`
	Scopes        string         `json:"scopes"`
	GroupClaim    string         `json:"group_claim"`
	GroupMappings []GroupMapping `json:"group_mappings,omitempty"`
	DefaultRole   string         `json:"default_role"`
	Enabled       bool           `json:"enabled"`
	IsDefault     bool           `json:"is_default,omitempty"`

	AllowEmailLink bool `json:"allow_email_link"`
}

// Service holds the DB + secrets service and caches discovered provider
// configurations (go-oidc hits the issuer's /.well-known/ on New).
type Service struct {
	db      *sql.DB
	auth    *auth.Service
	secrets *secrets.Service
	baseURL func() string

	mu    sync.Mutex
	cache map[int64]*cachedProvider
}

type cachedProvider struct {
	provider  *goidc.Provider
	config    *Provider
	verifier  *goidc.IDTokenVerifier
	fetchedAt time.Time
}

func NewService(db *sql.DB, authSvc *auth.Service, secretsSvc *secrets.Service, baseURL string) *Service {
	return &Service{
		db:      db,
		auth:    authSvc,
		secrets: secretsSvc,
		baseURL: func() string { return baseURL },
		cache:   make(map[int64]*cachedProvider),
	}
}

// -----------------------------------------------------------------------------
// Provider CRUD
// -----------------------------------------------------------------------------

func (s *Service) ListProviders(ctx context.Context) ([]Provider, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, slug, display_name, issuer_url, client_id, scopes,
		       group_claim, default_role,
		       enabled, is_default, last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at
		FROM oidc_providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Provider{}
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Enrich each provider with its group-mapping rows. Cheap enough at
	// the scale OIDC providers run at (single-digit per install).
	for i := range out {
		if err := s.loadGroupMappings(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	links, err := s.auth.EmailLinkingByID(ctx, "oidc")
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].AllowEmailLink = links[out[i].ID]
	}
	return out, nil
}

// ListEnabledPublic returns only the fields the login page needs (no
// secrets, no config URLs). Used by the unauthenticated login page.
type PublicProvider struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

func (s *Service) ListEnabledPublic(ctx context.Context) ([]PublicProvider, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT slug, display_name FROM oidc_providers WHERE enabled = 1 ORDER BY display_name`)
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

func (s *Service) CreateProvider(ctx context.Context, in ProviderInput) (*Provider, error) {
	if in.Slug == "" || in.IssuerURL == "" || in.ClientID == "" || in.ClientSecret == "" {
		return nil, errors.New("slug, issuer_url, client_id, client_secret required")
	}
	in.Scopes = strings.Join(splitScopes(in.Scopes), " ")
	if in.Scopes == "" {
		in.Scopes = "openid profile email"
	}
	if in.DefaultRole == "" {
		in.DefaultRole = "viewer"
	}
	enc, err := s.encryptSecret(in.ClientSecret)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	// Accounts still carrying this slug belong to an earlier provider.
	if _, err := auth.UnlinkProvider(ctx, tx, "oidc", in.Slug); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO oidc_providers
			(slug, display_name, issuer_url, client_id, client_secret, scopes,
			 group_claim, default_role, enabled)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, in.Slug, in.DisplayName, in.IssuerURL, in.ClientID, enc, in.Scopes,
		nullable(in.GroupClaim),
		in.DefaultRole, boolInt(in.Enabled))
	if err != nil {
		return nil, fmt.Errorf("insert provider: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := setGroupMappings(ctx, tx, id, in.GroupMappings); err != nil {
		return nil, err
	}
	if err := auth.SetEmailLinking(ctx, tx, "oidc", id, in.AllowEmailLink); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.getProvider(ctx, id)
}

// UpdateProvider saves the provider. A subject is unique only within its
// issuer, so a new issuer unlinks the provider's accounts; the count is
// returned.
func (s *Service) UpdateProvider(ctx context.Context, id int64, in ProviderInput) (*Provider, int64, error) {
	in.Scopes = strings.Join(splitScopes(in.Scopes), " ")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var slug, oldIssuer string
	if err := tx.QueryRowContext(ctx, `SELECT slug, issuer_url FROM oidc_providers WHERE id = ?`, id).
		Scan(&slug, &oldIssuer); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, ErrProviderNotFound
		}
		return nil, 0, err
	}
	// Secret stays unchanged if empty on update.
	if in.ClientSecret == "" {
		_, err = tx.ExecContext(ctx, `
			UPDATE oidc_providers SET
				display_name = ?, issuer_url = ?, client_id = ?, scopes = ?,
				group_claim = ?,
				default_role = ?, enabled = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ?`,
			in.DisplayName, in.IssuerURL, in.ClientID, in.Scopes,
			nullable(in.GroupClaim),
			in.DefaultRole, boolInt(in.Enabled), id)
	} else {
		var enc string
		if enc, err = s.encryptSecret(in.ClientSecret); err != nil {
			return nil, 0, err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE oidc_providers SET
				display_name = ?, issuer_url = ?, client_id = ?, client_secret = ?,
				scopes = ?, group_claim = ?,
				default_role = ?, enabled = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ?`,
			in.DisplayName, in.IssuerURL, in.ClientID, enc, in.Scopes,
			nullable(in.GroupClaim),
			in.DefaultRole, boolInt(in.Enabled), id)
	}
	if err != nil {
		return nil, 0, err
	}
	var unlinked int64
	if IssuerKey(oldIssuer) != IssuerKey(in.IssuerURL) {
		if unlinked, err = auth.UnlinkProvider(ctx, tx, "oidc", slug); err != nil {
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
	if err := auth.SetEmailLinking(ctx, tx, "oidc", id, in.AllowEmailLink); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	// Invalidate cache
	s.mu.Lock()
	delete(s.cache, id)
	s.mu.Unlock()
	p, err := s.getProvider(ctx, id)
	return p, unlinked, err
}

// DeleteProvider removes the provider and unlinks its accounts, so a new
// provider that reuses the slug cannot sign into them. It returns how many
// accounts were unlinked.
func (s *Service) DeleteProvider(ctx context.Context, id int64) (int64, error) {
	defer func() {
		s.mu.Lock()
		delete(s.cache, id)
		s.mu.Unlock()
	}()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var slug string
	if err := tx.QueryRowContext(ctx, `SELECT slug FROM oidc_providers WHERE id = ?`, id).Scan(&slug); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	n, err := auth.UnlinkProvider(ctx, tx, "oidc", slug)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oidc_providers WHERE id = ?`, id); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// IssuerKey compares issuers the way an admin means them: a trailing slash
// or a different case in scheme and host is the same issuer.
func IssuerKey(issuer string) string {
	s := strings.TrimRight(strings.TrimSpace(issuer), "/")
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return s
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

// DiscoveryReport is what TestDiscovery returns on success.
type DiscoveryReport struct {
	Issuer                string
	AuthorizationEndpoint string
	TokenEndpoint         string
	UserinfoEndpoint      string
}

// TestDiscovery fetches /.well-known/openid-configuration from the given
// issuer and verifies the `issuer` claim matches. Called by the UI's
// "Test connection" button so admins don't configure a bad URL and only
// find out at the first real login. The goidc library already does the
// issuer-URL-equality check internally, so any mismatch (localhost vs
// public URL, trailing slash, …) surfaces as a clear error here.
func (s *Service) TestDiscovery(ctx context.Context, issuer string) (*DiscoveryReport, error) {
	p, err := goidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, err
	}
	var meta struct {
		Issuer                string `json:"issuer"`
		AuthorizationEndpoint string `json:"authorization_endpoint"`
		TokenEndpoint         string `json:"token_endpoint"`
		UserinfoEndpoint      string `json:"userinfo_endpoint"`
	}
	if err := p.Claims(&meta); err != nil {
		return nil, fmt.Errorf("read discovery metadata: %w", err)
	}
	return &DiscoveryReport{
		Issuer:                meta.Issuer,
		AuthorizationEndpoint: meta.AuthorizationEndpoint,
		TokenEndpoint:         meta.TokenEndpoint,
		UserinfoEndpoint:      meta.UserinfoEndpoint,
	}, nil
}

// ReloadAll flushes the entire provider cache so the next login
// re-discovers every issuer. Useful after changing provider config
// at the IdP side without touching the Dockmesh row.
func (s *Service) ReloadAll() {
	s.mu.Lock()
	s.cache = make(map[int64]*cachedProvider)
	s.mu.Unlock()
}

// GetProvider is the public wrapper around getProvider.
func (s *Service) GetProvider(ctx context.Context, id int64) (*Provider, error) {
	return s.getProvider(ctx, id)
}

func (s *Service) getProvider(ctx context.Context, id int64) (*Provider, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slug, display_name, issuer_url, client_id, scopes,
		       group_claim, default_role,
		       enabled, is_default, last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at
		FROM oidc_providers WHERE id = ?`, id)
	p, err := scanProvider(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProviderNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadGroupMappings(ctx, p); err != nil {
		return nil, err
	}
	links, err := s.auth.EmailLinkingByID(ctx, "oidc")
	if err != nil {
		return nil, err
	}
	p.AllowEmailLink = links[p.ID]
	return p, nil
}

func (s *Service) getProviderBySlug(ctx context.Context, slug string) (int64, string, string, string, string, error) {
	var id int64
	var issuer, clientID, clientSecret, scopes string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, issuer_url, client_id, client_secret, scopes
		FROM oidc_providers WHERE slug = ? AND enabled = 1`, slug).
		Scan(&id, &issuer, &clientID, &clientSecret, &scopes)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", "", "", "", ErrProviderNotFound
	}
	if err != nil {
		return 0, "", "", "", "", err
	}
	plain, err := s.decryptSecret(clientSecret)
	if err != nil {
		return 0, "", "", "", "", fmt.Errorf("decrypt client_secret: %w", err)
	}
	return id, issuer, clientID, plain, scopes, nil
}

// -----------------------------------------------------------------------------
// Login flow
// -----------------------------------------------------------------------------

// StartLogin builds the redirect URL to the provider's authorization
// endpoint and returns the URL + the pending state the caller should
// persist in a short-lived cookie.
type Pending struct {
	Slug     string `json:"slug"`
	Verifier string `json:"v"` // PKCE code_verifier
	State    string `json:"st"`
	Nonce    string `json:"n"`
}

func (s *Service) StartLogin(ctx context.Context, slug string) (string, *Pending, error) {
	id, issuer, clientID, clientSecret, scopes, err := s.getProviderBySlug(ctx, slug)
	if err != nil {
		return "", nil, err
	}

	cached, err := s.ensureProvider(ctx, id, issuer, clientID)
	if err != nil {
		return "", nil, err
	}

	verifier := oauth2.GenerateVerifier()
	state := randomToken(24)
	nonce := randomToken(16)

	cfg := oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     cached.provider.Endpoint(),
		RedirectURL:  s.redirectURL(slug),
		Scopes:       splitScopes(scopes),
	}
	authURL := cfg.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		goidc.Nonce(nonce),
	)
	return authURL, &Pending{Slug: slug, Verifier: verifier, State: state, Nonce: nonce}, nil
}

// HandleCallback exchanges the code, verifies the id_token, finds or
// creates the local user (JIT) and returns a Dockmesh session.
func (s *Service) HandleCallback(ctx context.Context, pending *Pending, code, state, userAgent, ip string) (*auth.LoginResult, error) {
	if pending == nil || state != pending.State {
		return nil, ErrInvalidState
	}

	id, issuer, clientID, clientSecret, scopes, err := s.getProviderBySlug(ctx, pending.Slug)
	if err != nil {
		return nil, err
	}
	cached, err := s.ensureProvider(ctx, id, issuer, clientID)
	if err != nil {
		return nil, err
	}

	cfg := oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     cached.provider.Endpoint(),
		RedirectURL:  s.redirectURL(pending.Slug),
		Scopes:       splitScopes(scopes),
	}
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(pending.Verifier))
	if err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}
	rawID, ok := token.Extra("id_token").(string)
	if !ok {
		return nil, errors.New("provider did not return id_token")
	}
	idToken, err := cached.verifier.Verify(ctx, rawID)
	if err != nil {
		return nil, fmt.Errorf("verify id_token: %w", err)
	}
	if idToken.Nonce != pending.Nonce {
		return nil, errors.New("id_token nonce mismatch")
	}

	// Decode all claims as a generic map — we pick what we need.
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, fmt.Errorf("decode claims: %w", err)
	}

	// JIT provision / look up user.
	user, err := s.jitProvision(ctx, cached.config, idToken.Subject, claims)
	if err != nil {
		return nil, err
	}

	// Reuse the normal session flow.
	return s.auth.StartSessionForSSO(ctx, *user, userAgent, ip)
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

// discoveryTimeout bounds the discovery request, during which other OIDC
// sign-ins wait.
const discoveryTimeout = 15 * time.Second

var errProviderChanged = errors.New("the provider was changed during the sign-in; sign in again")

func (s *Service) ensureProvider(ctx context.Context, id int64, issuer, clientID string) (*cachedProvider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.cache[id]; ok && time.Since(c.fetchedAt) < 30*time.Minute {
		return c, nil
	}
	// Loaded before discovery, which the issuer can hold open: mappings
	// saved meanwhile belong to other sign-in settings.
	cfg, err := s.getProvider(ctx, id)
	if err != nil {
		return nil, err
	}
	if cfg.IssuerURL != issuer || cfg.ClientID != clientID {
		return nil, errProviderChanged
	}
	discoverCtx, cancel := context.WithTimeout(ctx, discoveryTimeout)
	defer cancel()
	p, err := goidc.NewProvider(discoverCtx, issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	s.cache[id] = &cachedProvider{
		provider:  p,
		config:    cfg,
		verifier:  p.Verifier(&goidc.Config{ClientID: clientID}),
		fetchedAt: time.Now(),
	}
	return s.cache[id], nil
}

func (s *Service) jitProvision(ctx context.Context, cfg *Provider, subject string, claims map[string]any) (*auth.User, error) {
	if cfg == nil {
		return nil, errors.New("provider config missing")
	}
	email := strClaim(claims, "email")
	if email == "" {
		return nil, ErrEmailRequired
	}
	name := strClaim(claims, "preferred_username")
	if name == "" {
		name = strClaim(claims, "name")
	}
	if name == "" {
		name = strings.Split(email, "@")[0]
	}

	var groups []string
	if cfg.GroupClaim != "" {
		groups = extractGroups(claims, cfg.GroupClaim)
	}
	assignments := rbac.IdPAssignments("OIDC "+cfg.DisplayName, groups, GroupRules(cfg.GroupMappings), cfg.DefaultRole, nil)

	return s.auth.ProvisionSSOUser(ctx, auth.SSOIdentity{
		Kind: "oidc", Provider: cfg.Slug, Subject: subject,
		Email: email, EmailVerified: auth.ClaimTrue(claims, "email_verified"),
		Username: name, Assignments: assignments,
	})
}

// SetBaseURL makes the service read its public base URL from fn on every
// use, so a Base URL changed in settings applies without a restart.
func (s *Service) SetBaseURL(fn func() string) { s.baseURL = fn }

func (s *Service) redirectURL(slug string) string {
	base := strings.TrimRight(s.baseURL(), "/")
	if base == "" {
		base = "http://localhost:8080"
	}
	return base + "/api/v1/auth/oidc/" + slug + "/callback"
}

func (s *Service) encryptSecret(plain string) (string, error) {
	if s.secrets == nil || !s.secrets.Enabled() {
		return plain, nil
	}
	ct, err := s.secrets.Encrypt([]byte(plain))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Service) decryptSecret(stored string) (string, error) {
	if s.secrets == nil || !s.secrets.Enabled() {
		return stored, nil
	}
	ct, err := base64.StdEncoding.DecodeString(stored)
	if err != nil {
		// Might be legacy plaintext.
		return stored, nil
	}
	pt, err := s.secrets.Decrypt(ct)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// -----------------------------------------------------------------------------
// Utility funcs
// -----------------------------------------------------------------------------

// splitScopes accepts scopes separated by spaces, as OAuth 2.0 writes
// them, or by commas.
func splitScopes(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func strClaim(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func extractGroups(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok {
		return nil
	}
	switch x := v.(type) {
	case []any:
		var out []string
		for _, it := range x {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return x
	case string:
		return []string{x}
	}
	return nil
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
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

// scanProvider handles both *sql.Row and *sql.Rows via the Scanner interface.
type scanner interface {
	Scan(dest ...any) error
}

func scanProvider(r scanner) (*Provider, error) {
	var p Provider
	var groupClaim, lastTestErr sql.NullString
	var enabled, isDefault int
	var lastTestedAt sql.NullTime
	var lastTestOK sql.NullInt64
	if err := r.Scan(
		&p.ID, &p.Slug, &p.DisplayName, &p.IssuerURL, &p.ClientID, &p.Scopes,
		&groupClaim, &p.DefaultRole,
		&enabled, &isDefault, &lastTestedAt, &lastTestOK, &lastTestErr,
		&p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if groupClaim.Valid {
		p.GroupClaim = groupClaim.String
	}
	p.Enabled = enabled == 1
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

// loadGroupMappings reads the per-provider mapping rows into the
// provider struct. Called after scanProvider for paths that need
// the full set (mostly Admin UI surfaces).
func (s *Service) loadGroupMappings(ctx context.Context, p *Provider) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_value, role_name, scope_type, scope_host, scope_value FROM oidc_provider_group_mappings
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

// setGroupMappings replaces the full mapping list for a provider.
// Used by UpdateProvider when the request body carries GroupMappings.
func setGroupMappings(ctx context.Context, tx *sql.Tx, providerID int64, mappings []GroupMapping) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM oidc_provider_group_mappings WHERE provider_id = ?`, providerID); err != nil {
		return err
	}
	for _, m := range mappings {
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
			`INSERT OR IGNORE INTO oidc_provider_group_mappings (provider_id, group_value, role_name, scope_type, scope_host, scope_value)
			 VALUES (?, ?, ?, ?, ?, ?)`, providerID, m.GroupValue, m.RoleName, sc.Type, sc.Host, sc.Value); err != nil {
			return err
		}
	}
	return nil
}

// RecordProviderTest persists the result of a discovery-probe test
// for the given provider. Called from POST /oidc/providers/{id}/test.
func (s *Service) RecordProviderTest(ctx context.Context, providerID int64, ok bool, errMsg string) error {
	okInt := 0
	if ok {
		okInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE oidc_providers SET last_tested_at = CURRENT_TIMESTAMP,
		                           last_test_ok = ?, last_test_error = ?
		   WHERE id = ?`, okInt, nullable(errMsg), providerID)
	return err
}

// Avoid unused-import complaint if json is only referenced indirectly later.
var _ = json.Marshal
