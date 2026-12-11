// Package oauth2auth implements generic OAuth 2.0 (non-OIDC) SSO
// login (§2.4). Unlike OIDC, there's no discovery and no id_token —
// we exchange the code for an access token and call the configured
// userinfo URL to learn who the user is. Common targets are GitHub,
// Bitbucket, Gitea, and any well-behaved bespoke OAuth2 provider.
package oauth2auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/dockmesh/dockmesh/internal/rbac"

	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/secrets"

	"golang.org/x/oauth2"
)

var (
	ErrProviderNotFound = errors.New("oauth2 provider not found")
	ErrInvalidState     = errors.New("invalid state")
	ErrEmailRequired    = errors.New("provider did not return an email field")
)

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

type Provider struct {
	ID               int64          `json:"id"`
	Slug             string         `json:"slug"`
	DisplayName      string         `json:"display_name"`
	AuthorizationURL string         `json:"authorization_url"`
	TokenURL         string         `json:"token_url"`
	UserinfoURL      string         `json:"userinfo_url"`
	ClientID         string         `json:"client_id"`
	Scopes           string         `json:"scopes"`
	SubjectField     string         `json:"subject_field"`
	UsernameField    string         `json:"username_field"`
	EmailField       string         `json:"email_field"`
	GroupsField      string         `json:"groups_field"`
	DefaultRole      string         `json:"default_role"`
	GroupMappings    []GroupMapping `json:"group_mappings"`
	Enabled          bool           `json:"enabled"`
	IsDefault        bool           `json:"is_default"`
	LastTestedAt     *time.Time     `json:"last_tested_at,omitempty"`
	LastTestOK       *bool          `json:"last_test_ok,omitempty"`
	LastTestError    string         `json:"last_test_error,omitempty"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`

	AllowEmailLink bool `json:"allow_email_link"`
}

type ProviderInput struct {
	Slug             string         `json:"slug"`
	DisplayName      string         `json:"display_name"`
	AuthorizationURL string         `json:"authorization_url"`
	TokenURL         string         `json:"token_url"`
	UserinfoURL      string         `json:"userinfo_url"`
	ClientID         string         `json:"client_id"`
	ClientSecret     string         `json:"client_secret"`
	Scopes           string         `json:"scopes"`
	SubjectField     string         `json:"subject_field"`
	UsernameField    string         `json:"username_field"`
	EmailField       string         `json:"email_field"`
	GroupsField      string         `json:"groups_field"`
	DefaultRole      string         `json:"default_role"`
	GroupMappings    []GroupMapping `json:"group_mappings,omitempty"`
	Enabled          bool           `json:"enabled"`
	IsDefault        bool           `json:"is_default,omitempty"`

	AllowEmailLink bool `json:"allow_email_link"`
}

type PublicProvider struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

type Pending struct {
	Slug  string `json:"slug"`
	State string `json:"st"`
}

type Service struct {
	db      *sql.DB
	auth    *auth.Service
	secrets *secrets.Service
	baseURL func() string
	mu      sync.Mutex
}

func NewService(db *sql.DB, authSvc *auth.Service, secretsSvc *secrets.Service, baseURL string) *Service {
	return &Service{db: db, auth: authSvc, secrets: secretsSvc, baseURL: func() string { return baseURL }}
}

// -----------------------------------------------------------------------------
// CRUD
// -----------------------------------------------------------------------------

func (s *Service) ListProviders(ctx context.Context) ([]Provider, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, slug, display_name, authorization_url, token_url, userinfo_url,
		       client_id, scopes, subject_field, username_field, email_field, groups_field,
		       default_role, enabled, is_default,
		       last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at
		FROM oauth2_providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Provider{}
	for rows.Next() {
		p, err := scanRow(rows)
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
	links, err := s.auth.EmailLinkingByID(ctx, "oauth2")
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].AllowEmailLink = links[out[i].ID]
	}
	return out, nil
}

func (s *Service) ListEnabledPublic(ctx context.Context) ([]PublicProvider, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT slug, display_name FROM oauth2_providers WHERE enabled = 1 ORDER BY display_name`)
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
		SELECT id, slug, display_name, authorization_url, token_url, userinfo_url,
		       client_id, scopes, subject_field, username_field, email_field, groups_field,
		       default_role, enabled, is_default,
		       last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at
		FROM oauth2_providers WHERE id = ?`, id)
	p, err := scanRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProviderNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.loadGroupMappings(ctx, p); err != nil {
		return nil, err
	}
	links, err := s.auth.EmailLinkingByID(ctx, "oauth2")
	if err != nil {
		return nil, err
	}
	p.AllowEmailLink = links[p.ID]
	return p, nil
}

func (s *Service) getProviderInternalBySlug(ctx context.Context, slug string) (*Provider, string, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, slug, display_name, authorization_url, token_url, userinfo_url,
		       client_id, scopes, subject_field, username_field, email_field, groups_field,
		       default_role, enabled, is_default,
		       last_tested_at, last_test_ok, last_test_error,
		       created_at, updated_at,
		       client_secret
		FROM oauth2_providers WHERE slug = ? AND enabled = 1`, slug)
	var clientSecret string
	p := &Provider{}
	var lastTestErr sql.NullString
	var enabled, isDefault int
	var lastTestedAt sql.NullTime
	var lastTestOK sql.NullInt64
	if err := row.Scan(
		&p.ID, &p.Slug, &p.DisplayName, &p.AuthorizationURL, &p.TokenURL, &p.UserinfoURL,
		&p.ClientID, &p.Scopes, &p.SubjectField, &p.UsernameField, &p.EmailField, &p.GroupsField,
		&p.DefaultRole, &enabled, &isDefault,
		&lastTestedAt, &lastTestOK, &lastTestErr,
		&p.CreatedAt, &p.UpdatedAt, &clientSecret,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", ErrProviderNotFound
		}
		return nil, "", err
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
	if err := s.loadGroupMappings(ctx, p); err != nil {
		return nil, "", err
	}
	pw, derr := s.decryptSecret(clientSecret)
	if derr != nil {
		return nil, "", fmt.Errorf("decrypt client_secret: %w", derr)
	}
	return p, pw, nil
}

func (s *Service) CreateProvider(ctx context.Context, in ProviderInput) (*Provider, error) {
	if in.Slug == "" || in.AuthorizationURL == "" || in.TokenURL == "" || in.UserinfoURL == "" ||
		in.ClientID == "" || in.ClientSecret == "" {
		return nil, errors.New("slug, authorization_url, token_url, userinfo_url, client_id, client_secret required")
	}
	in = applyDefaults(in)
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
	if _, err := auth.UnlinkProvider(ctx, tx, "oauth2", in.Slug); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO oauth2_providers
			(slug, display_name, authorization_url, token_url, userinfo_url,
			 client_id, client_secret, scopes, subject_field,
			 username_field, email_field, groups_field,
			 default_role, enabled, is_default)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, in.Slug, in.DisplayName, in.AuthorizationURL, in.TokenURL, in.UserinfoURL,
		in.ClientID, enc, in.Scopes, in.SubjectField,
		in.UsernameField, in.EmailField, in.GroupsField,
		in.DefaultRole, boolInt(in.Enabled), boolInt(in.IsDefault))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("a provider with that slug already exists")
		}
		return nil, fmt.Errorf("insert oauth2 provider: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := setGroupMappings(ctx, tx, id, in.GroupMappings); err != nil {
		return nil, err
	}
	if err := auth.SetEmailLinking(ctx, tx, "oauth2", id, in.AllowEmailLink); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetProvider(ctx, id)
}

// UpdateProvider saves the provider. When the userinfo URL or the subject
// field changes, the stored subjects mean other users, so the provider's
// accounts are unlinked; the count is returned.
func (s *Service) UpdateProvider(ctx context.Context, id int64, in ProviderInput) (*Provider, int64, error) {
	in = applyDefaults(in)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	var slug, oldUserinfo, oldSubjectField string
	if err := tx.QueryRowContext(ctx, `SELECT slug, userinfo_url, subject_field FROM oauth2_providers WHERE id = ?`, id).
		Scan(&slug, &oldUserinfo, &oldSubjectField); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, ErrProviderNotFound
		}
		return nil, 0, err
	}
	if in.ClientSecret == "" {
		_, err = tx.ExecContext(ctx, `
			UPDATE oauth2_providers SET
				display_name = ?, authorization_url = ?, token_url = ?, userinfo_url = ?,
				client_id = ?, scopes = ?, subject_field = ?,
				username_field = ?, email_field = ?, groups_field = ?,
				default_role = ?, enabled = ?, is_default = ?,
				updated_at = CURRENT_TIMESTAMP
			WHERE id = ?`,
			in.DisplayName, in.AuthorizationURL, in.TokenURL, in.UserinfoURL,
			in.ClientID, in.Scopes, in.SubjectField,
			in.UsernameField, in.EmailField, in.GroupsField,
			in.DefaultRole, boolInt(in.Enabled), boolInt(in.IsDefault), id)
	} else {
		var enc string
		if enc, err = s.encryptSecret(in.ClientSecret); err != nil {
			return nil, 0, err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE oauth2_providers SET
				display_name = ?, authorization_url = ?, token_url = ?, userinfo_url = ?,
				client_id = ?, client_secret = ?, scopes = ?, subject_field = ?,
				username_field = ?, email_field = ?, groups_field = ?,
				default_role = ?, enabled = ?, is_default = ?,
				updated_at = CURRENT_TIMESTAMP
			WHERE id = ?`,
			in.DisplayName, in.AuthorizationURL, in.TokenURL, in.UserinfoURL,
			in.ClientID, enc, in.Scopes, in.SubjectField,
			in.UsernameField, in.EmailField, in.GroupsField,
			in.DefaultRole, boolInt(in.Enabled), boolInt(in.IsDefault), id)
	}
	if err != nil {
		return nil, 0, err
	}
	var unlinked int64
	if IdentityKey(oldUserinfo, oldSubjectField) != IdentityKey(in.UserinfoURL, in.SubjectField) {
		if unlinked, err = auth.UnlinkProvider(ctx, tx, "oauth2", slug); err != nil {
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
	if err := auth.SetEmailLinking(ctx, tx, "oauth2", id, in.AllowEmailLink); err != nil {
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
	if err := tx.QueryRowContext(ctx, `SELECT slug FROM oauth2_providers WHERE id = ?`, id).Scan(&slug); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	n, err := auth.UnlinkProvider(ctx, tx, "oauth2", slug)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth2_providers WHERE id = ?`, id); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// IdentityKey is what the provider's subjects are unique within: the
// userinfo endpoint and the field they are read from. Two instances can
// share a host, so the path counts too.
func IdentityKey(userinfoURL, subjectField string) string {
	endpoint := strings.TrimRight(strings.TrimSpace(userinfoURL), "/")
	if u, err := url.Parse(endpoint); err == nil && u.Host != "" {
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		endpoint = u.String()
	}
	return endpoint + "\n" + strings.TrimSpace(subjectField)
}

func setGroupMappings(ctx context.Context, tx *sql.Tx, providerID int64, mappings []GroupMapping) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM oauth2_provider_group_mappings WHERE provider_id = ?`, providerID); err != nil {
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
			`INSERT OR IGNORE INTO oauth2_provider_group_mappings (provider_id, group_value, role_name, scope_type, scope_host, scope_value)
			 VALUES (?, ?, ?, ?, ?, ?)`, providerID, m.GroupValue, m.RoleName, sc.Type, sc.Host, sc.Value); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) loadGroupMappings(ctx context.Context, p *Provider) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_value, role_name, scope_type, scope_host, scope_value FROM oauth2_provider_group_mappings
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

func (s *Service) RecordProviderTest(ctx context.Context, providerID int64, ok bool, errMsg string) error {
	okInt := 0
	if ok {
		okInt = 1
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE oauth2_providers SET last_tested_at = CURRENT_TIMESTAMP,
		                              last_test_ok = ?, last_test_error = ?
		   WHERE id = ?`, okInt, nullable(errMsg), providerID)
	return err
}

// TestConfig issues a GET against the userinfo URL with no auth. A
// 401/403 is the expected outcome ("auth is required" = the endpoint
// is alive). Hard failures (DNS, connection refused) bubble up so the
// admin sees what's broken.
func (s *Service) TestConfig(ctx context.Context, p *Provider) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.UserinfoURL, nil)
	if err != nil {
		return err
	}
	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Anything that isn't an outright transport error counts as
	// "the endpoint exists" — even 4xx/5xx pass the connectivity bar.
	return nil
}

// -----------------------------------------------------------------------------
// Login flow
// -----------------------------------------------------------------------------

func (s *Service) StartLogin(ctx context.Context, slug string) (string, *Pending, error) {
	p, clientSecret, err := s.getProviderInternalBySlug(ctx, slug)
	if err != nil {
		return "", nil, err
	}
	cfg := s.buildConfig(p, clientSecret)
	state := randomToken(24)
	authURL := cfg.AuthCodeURL(state)
	return authURL, &Pending{Slug: slug, State: state}, nil
}

// LoginResult is a completed OAuth2 sign-in. RekeyedUser is set when it
// moved an account from its legacy subject to the immutable one.
type LoginResult struct {
	*auth.LoginResult
	RekeyedUser string `json:"-"`
}

func (s *Service) HandleCallback(ctx context.Context, pending *Pending, code, state, userAgent, ip string) (*LoginResult, error) {
	if pending == nil || state != pending.State {
		return nil, ErrInvalidState
	}
	p, clientSecret, err := s.getProviderInternalBySlug(ctx, pending.Slug)
	if err != nil {
		return nil, err
	}
	cfg := s.buildConfig(p, clientSecret)
	tok, err := cfg.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("token exchange: %w", err)
	}
	claims, err := s.fetchUserinfo(ctx, p, tok)
	if err != nil {
		return nil, err
	}
	subject, subjectField, err := Subject(p.SubjectField, claims)
	if err != nil {
		return nil, err
	}
	email := stringClaim(claims, p.EmailField)
	if email == "" {
		return nil, ErrEmailRequired
	}
	name := stringClaim(claims, p.UsernameField)
	if name == "" {
		name = strings.Split(email, "@")[0]
	}

	legacy, legacyField := LegacySubject(p.UsernameField, claims)
	rekeyed, err := s.auth.RekeyLegacy(ctx, auth.LegacyLogin{
		Kind: "oauth2", Provider: p.Slug, Subject: subject,
		Legacy: legacy, SameSource: legacyField == subjectField && exactLegacy(claims[legacyField]), Email: email,
		EmailUnverified: claimFalse(claims, "email_verified"),
	})
	if err != nil {
		return nil, err
	}

	groups := stringSliceClaim(claims, p.GroupsField)
	assignments := rbac.IdPAssignments("OAuth2 "+p.DisplayName, groups, GroupRules(p.GroupMappings), p.DefaultRole, nil)

	// email_verified only speaks for the standard email field.
	user, err := s.jitProvision(ctx, p, subject, name, email, assignments, p.EmailField == "email" && auth.ClaimTrue(claims, "email_verified"))
	if err != nil {
		return nil, err
	}
	res, err := s.auth.StartSessionForSSO(ctx, *user, userAgent, ip)
	if err != nil {
		return nil, err
	}
	return &LoginResult{LoginResult: res, RekeyedUser: rekeyed}, nil
}

// Subject reads the immutable user id from userinfo: the configured field,
// or "sub", else "id". It also returns the field it came from.
func Subject(field string, claims map[string]any) (string, string, error) {
	field = strings.TrimSpace(field)
	if field != "" {
		if v := idClaim(claims, field); v != "" {
			return v, field, nil
		}
		return "", "", fmt.Errorf("userinfo has no %q field to identify the user", field)
	}
	for _, f := range []string{"sub", "id"} {
		if v := idClaim(claims, f); v != "" {
			return v, f, nil
		}
	}
	return "", "", errors.New(`userinfo has neither a "sub" nor an "id" field to identify the user; set the subject field`)
}

// LegacySubject is the key accounts were stored under before subjects
// became immutable: the username field, else "sub", formatted as then.
func LegacySubject(usernameField string, claims map[string]any) (string, string) {
	if v := stringClaim(claims, usernameField); v != "" {
		return v, usernameField
	}
	return stringClaim(claims, "sub"), "sub"
}

// idClaim formats a string or numeric id; JSON numbers keep their literal
// digits.
func idClaim(m map[string]any, key string) string {
	switch x := m[key].(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

func (s *Service) buildConfig(p *Provider, clientSecret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     p.ClientID,
		ClientSecret: clientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:  p.AuthorizationURL,
			TokenURL: p.TokenURL,
		},
		RedirectURL: s.redirectURL(p.Slug),
		Scopes:      splitScopes(p.Scopes),
	}
}

func (s *Service) fetchUserinfo(ctx context.Context, p *Provider, tok *oauth2.Token) (map[string]any, error) {
	cli := oauth2.NewClient(ctx, oauth2.StaticTokenSource(tok))
	cli.Timeout = 10 * time.Second
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.UserinfoURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("userinfo: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo: status %d", resp.StatusCode)
	}
	var out map[string]any
	dec := json.NewDecoder(resp.Body)
	// Large numeric ids would lose digits as float64.
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("decode userinfo: %w", err)
	}
	return out, nil
}

func (s *Service) jitProvision(ctx context.Context, p *Provider, subject, name, email string, assignments []rbac.Assignment, emailVerified bool) (*auth.User, error) {
	return s.auth.ProvisionSSOUser(ctx, auth.SSOIdentity{
		Kind: "oauth2", Provider: p.Slug, Subject: subject,
		Email: email, EmailVerified: emailVerified,
		Username: name, Assignments: assignments,
	})
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

// SetBaseURL makes the service read its public base URL from fn on every
// use, so a Base URL changed in settings applies without a restart.
func (s *Service) SetBaseURL(fn func() string) { s.baseURL = fn }

func (s *Service) redirectURL(slug string) string {
	base := strings.TrimRight(s.baseURL(), "/")
	if base == "" {
		base = "http://localhost:8080"
	}
	return base + "/api/v1/auth/oauth2/" + slug + "/callback"
}

func (s *Service) encryptSecret(plain string) (string, error) {
	if plain == "" || s.secrets == nil || !s.secrets.Enabled() {
		return plain, nil
	}
	ct, err := s.secrets.Encrypt([]byte(plain))
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Service) decryptSecret(stored string) (string, error) {
	if stored == "" || s.secrets == nil || !s.secrets.Enabled() {
		return stored, nil
	}
	ct, err := base64.StdEncoding.DecodeString(stored)
	if err != nil {
		return stored, nil
	}
	pt, err := s.secrets.Decrypt(ct)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func applyDefaults(in ProviderInput) ProviderInput {
	in.Scopes = strings.Join(splitScopes(in.Scopes), " ")
	if in.UsernameField == "" {
		in.UsernameField = "id"
	}
	if in.EmailField == "" {
		in.EmailField = "email"
	}
	if in.GroupsField == "" {
		in.GroupsField = "groups"
	}
	if in.DefaultRole == "" {
		in.DefaultRole = "viewer"
	}
	return in
}

// splitScopes accepts scopes separated by spaces, as OAuth 2.0 writes
// them, or by commas.
func splitScopes(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func stringClaim(m map[string]any, key string) string {
	if key == "" {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		// Formatted as the float64 it used to be decoded into.
		f, err := x.Float64()
		if err != nil {
			return x.String()
		}
		return fmt.Sprintf("%v", f)
	case float64:
		return fmt.Sprintf("%v", x)
	case int64:
		return fmt.Sprintf("%d", x)
	case int:
		return fmt.Sprintf("%d", x)
	}
	return ""
}

func stringSliceClaim(m map[string]any, key string) []string {
	if key == "" {
		return nil
	}
	v, ok := m[key]
	if !ok {
		return nil
	}
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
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

type scannerIface interface{ Scan(dest ...any) error }

func scanRow(r scannerIface) (*Provider, error) {
	var p Provider
	var lastTestErr sql.NullString
	var enabled, isDefault int
	var lastTestedAt sql.NullTime
	var lastTestOK sql.NullInt64
	if err := r.Scan(
		&p.ID, &p.Slug, &p.DisplayName, &p.AuthorizationURL, &p.TokenURL, &p.UserinfoURL,
		&p.ClientID, &p.Scopes, &p.SubjectField, &p.UsernameField, &p.EmailField, &p.GroupsField,
		&p.DefaultRole, &enabled, &isDefault,
		&lastTestedAt, &lastTestOK, &lastTestErr,
		&p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return nil, err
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

// claimFalse reports whether the IdP explicitly set a boolean claim to
// false; a missing claim says nothing.
func claimFalse(claims map[string]any, key string) bool {
	switch v := claims[key].(type) {
	case bool:
		return !v
	case string:
		return v == "false"
	}
	return false
}

// exactLegacy reports whether the legacy key of this claim named exactly
// one id. Numbers beyond 2^53 were stored rounded, so several ids share
// one legacy key.
func exactLegacy(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return true
	}
	i, err := n.Int64()
	return err == nil && i < 1<<53 && i > -(1<<53)
}
