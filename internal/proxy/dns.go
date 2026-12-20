package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DNSField is one input of a DNS provider form. Secret fields are
// write-only: they are stored sealed, handed to Caddy as files and never
// returned.
type DNSField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Help     string `json:"help"`
	Secret   bool   `json:"secret"`
	Required bool   `json:"required"`
	// Multiline marks a value pasted as a whole file (a service account
	// key).
	Multiline bool `json:"multiline,omitempty"`
	// Method is the sign-in method the field belongs to, for providers
	// with more than one; empty means every method.
	Method string `json:"method,omitempty"`
	// path makes Caddy get the secret file's path instead of its
	// contents, for modules that read a file themselves.
	path bool
}

// DNSMethod is one way to sign in to a provider.
type DNSMethod struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// Guide says which least-privilege credential to create.
	Guide string `json:"token_help"`
}

// DNSProviderKind is a DNS provider Dockmesh's Caddy image has a module
// for. Key is the Caddy module name under dns.providers.
type DNSProviderKind struct {
	Key    string     `json:"key"`
	Label  string     `json:"label"`
	Fields []DNSField `json:"fields"`
	// Guide says which least-privilege credential to create.
	Guide string `json:"token_help"`
	// Methods lists the sign-in methods, the default first; each has a
	// required setting that tells a stored provider's method apart.
	Methods []DNSMethod `json:"methods,omitempty"`
}

// DNSProviderKinds is the catalog of guided providers, in display order.
var DNSProviderKinds = []DNSProviderKind{
	{Key: "cloudflare", Label: "Cloudflare",
		Guide: "Create an API token (My Profile › API Tokens) with Zone › DNS › Edit and Zone › Zone › Read, limited to the zone under Zone Resources.",
		Fields: []DNSField{
			{Key: "api_token", Label: "API token", Help: "Token with DNS edit rights on the zone.", Secret: true, Required: true},
			{Key: "zone_token", Label: "Zone token (optional)", Help: "Only when the API token can't read zones: a second token with Zone › Zone › Read.", Secret: true},
		}},
	{Key: "googleclouddns", Label: "Google Cloud DNS",
		Guide: "Create a service account with a custom role holding dns.changes.create, dns.changes.get, dns.managedZones.list, dns.resourceRecordSets.* on the project, and paste its JSON key.",
		Fields: []DNSField{
			{Key: "gcp_project", Label: "Project ID", Help: "The Google Cloud project that holds the zone.", Required: true},
			{Key: "gcp_application_default", Label: "Service account key (JSON)", Help: "The JSON key file of the service account.", Secret: true, Required: true, Multiline: true, path: true},
		}},
	{Key: "route53", Label: "Amazon Route 53",
		Guide: "Create an IAM user whose policy allows route53:ListResourceRecordSets, route53:ChangeResourceRecordSets and route53:GetChange on the hosted zone, and route53:ListHostedZonesByName.",
		Fields: []DNSField{
			{Key: "access_key_id", Label: "Access key ID", Help: "The IAM user's access key ID.", Required: true},
			{Key: "secret_access_key", Label: "Secret access key", Help: "The IAM user's secret access key.", Secret: true, Required: true},
			{Key: "region", Label: "Region (optional)", Help: "AWS region for the API, us-east-1 if empty."},
			{Key: "hosted_zone_id", Label: "Hosted zone ID (optional)", Help: "Set it when the policy can't list hosted zones."},
		}},
	{Key: "hetzner", Label: "Hetzner",
		Guide: "Create an API token with Read & Write in the Hetzner Console project that holds the DNS zone.",
		Fields: []DNSField{
			{Key: "api_token", Label: "API token", Help: "Hetzner Console API token of the project with the zone.", Secret: true, Required: true},
		}},
	{Key: "ovh", Label: "OVHcloud",
		Guide: "Create a service account and an IAM policy that allows it only the DNS zone (see the reverse proxy docs).",
		Methods: []DNSMethod{
			{Key: ovhOAuth2, Label: "Service account (OAuth2)",
				Guide: "Create a service account (Identity and Access Management › Service accounts) and an IAM policy for it with the resource domain/zone of your zone and the actions dnsZone:apiovh:record/get, dnsZone:apiovh:record/create, dnsZone:apiovh:record/delete and dnsZone:apiovh:refresh."},
			{Key: ovhAppKey, Label: "Application key (existing accounts)",
				Guide: "For an existing application: a consumer key whose access rules allow GET, POST and DELETE on /domain/zone/<your zone>/* only. New setups should use a service account."},
		},
		Fields: []DNSField{
			{Key: "endpoint", Label: "Endpoint", Help: "ovh-eu, ovh-ca or ovh-us.", Required: true},
			{Key: "client_id", Label: "Client ID", Help: "The service account's client ID.", Required: true, Method: ovhOAuth2},
			{Key: "client_secret", Label: "Client secret", Help: "The service account's client secret.", Secret: true, Required: true, Method: ovhOAuth2},
			{Key: "application_key", Label: "Application key", Help: "The application key of your OVH application.", Required: true, Method: ovhAppKey},
			{Key: "application_secret", Label: "Application secret", Help: "The application secret.", Secret: true, Required: true, Method: ovhAppKey},
			{Key: "consumer_key", Label: "Consumer key", Help: "The consumer key limited to the zone.", Secret: true, Required: true, Method: ovhAppKey},
		}},
	{Key: customDNS, Label: "Other provider (custom image)",
		Guide: "Build a Caddy image with xcaddy and the provider's caddy-dns module, set it under Caddy › Custom image, and enter the module's settings. Give the credential only the rights on the zone the challenge needs.",
		Fields: []DNSField{
			{Key: "module", Label: "Module", Help: "The module's name under dns.providers, e.g. porkbun for dns.providers.porkbun.", Required: true},
			{Key: "settings", Label: "Settings (JSON)", Help: `The module's settings as a JSON object, without "name" and without credentials. Write {secret} where the secret below goes, e.g. {"api_key": "{secret}", "api_secret_key": "{secret_2}"}.`, Required: true, Multiline: true},
			{Key: "secret", Label: "Secret (optional)", Help: "Stored encrypted and handed to Caddy as a file in place of {secret}.", Secret: true},
			{Key: "secret_2", Label: "Second secret (optional)", Help: "In place of {secret_2}.", Secret: true},
			{Key: "secret_3", Label: "Third secret (optional)", Help: "In place of {secret_3}.", Secret: true},
		}},
	{Key: "duckdns", Label: "DuckDNS",
		Guide: "Copy the token shown on duckdns.org after signing in. DuckDNS tokens always cover every subdomain of the account.",
		Fields: []DNSField{
			{Key: "api_token", Label: "Token", Help: "The 36-character account token.", Secret: true, Required: true},
			{Key: "override_domain", Label: "Override domain (optional)", Help: "Only when the challenge must go to another DuckDNS name (CNAME delegation)."},
		}},
}

const (
	ovhOAuth2 = "oauth2"
	ovhAppKey = "application_key"
)

// method returns the sign-in method of a provider with these settings:
// the one whose non-secret field is set, else the default.
func (k DNSProviderKind) method(cfg map[string]string) string {
	if len(k.Methods) == 0 {
		return ""
	}
	for _, f := range k.Fields {
		if f.Method != "" && !f.Secret && cfg[f.Key] != "" {
			return f.Method
		}
	}
	return k.Methods[0].Key
}

// inMethod reports whether field f is used by the sign-in method m.
func (f DNSField) inMethod(m string) bool { return f.Method == "" || f.Method == m }

// customDNS is the provider kind for DNS modules without a guided form;
// its module name and settings are config values.
const customDNS = "custom"

func dnsKind(key string) (DNSProviderKind, bool) {
	for _, k := range DNSProviderKinds {
		if k.Key == key {
			return k, true
		}
	}
	return DNSProviderKind{}, false
}

// DNSProvider is a stored DNS account, without its secret values.
type DNSProvider struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
	// Method is the sign-in method, for providers with more than one.
	Method string            `json:"method,omitempty"`
	Config map[string]string `json:"config"`
	// SecretsSet lists the secret fields that have a stored value.
	SecretsSet []string `json:"secrets_set"`
	// Zone is the DNS zone the account is meant for; Test connection
	// checks it is reachable and warns about access beyond it.
	Zone            string     `json:"zone"`
	Wildcards       []string   `json:"wildcards"`
	Resolvers       []string   `json:"resolvers"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	SecretChangedBy string     `json:"secret_changed_by"`
	SecretChangedAt time.Time  `json:"secret_changed_at"`
	// UsedBy are the hosts of routes that get their certificate through
	// this account.
	UsedBy    []string  `json:"used_by"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// ImageChange is set when creating the provider moved the proxy to
	// the image with the DNS modules.
	ImageChange *VersionChange `json:"-"`
}

// DNSProviderInput creates or changes a DNS account. On a change an
// empty secret field keeps the stored value.
type DNSProviderInput struct {
	Name      string            `json:"name"`
	Provider  string            `json:"provider"`
	Config    map[string]string `json:"config"`
	Secrets   map[string]string `json:"secrets"`
	Zone      string            `json:"zone"`
	Wildcards []string          `json:"wildcards"`
	Resolvers []string          `json:"resolvers"`
	ExpiresAt *time.Time        `json:"expires_at"`
}

var (
	ErrDNSProviderNotFound = errors.New("DNS provider not found")
	ErrDNSProviderInUse    = errors.New("DNS provider is used by routes")
	ErrDNSProviderName     = errors.New("a DNS provider with this name exists")
	ErrSecretsUnavailable  = errors.New("the secrets store is not available, so DNS credentials can't be stored")
	// ErrDNSNeedsImage means the proxy would have to leave the Caddy
	// image with the DNS modules while DNS-01 is in use.
	ErrDNSNeedsImage = errors.New("DNS-01 is in use, which needs the Dockmesh Caddy image with the DNS modules")
)

// DNSInputError is an invalid field of a DNS provider input.
type DNSInputError struct {
	Field string
	Msg   string
}

func (e *DNSInputError) Error() string { return e.Field + ": " + e.Msg }

func dnsErr(field, format string, args ...any) error {
	return &DNSInputError{Field: field, Msg: fmt.Sprintf(format, args...)}
}

var (
	// dnsSecretRe keeps quotes, braces and spaces out of tokens: a module
	// that refuses a token quotes it in its error, so the token must not
	// fail its format check there.
	dnsSecretRe = regexp.MustCompile(`^[A-Za-z0-9._~+/=:@-]+$`)
	// dnsTokenFormats are the formats caddy-dns/cloudflare accepts.
	dnsTokenFormats = map[string]*regexp.Regexp{
		"cloudflare.api_token":  regexp.MustCompile(`^(cf(ut|at)_[A-Za-z0-9_-]{32,256}|[A-Za-z0-9_-]{35,50})$`),
		"cloudflare.zone_token": regexp.MustCompile(`^(cf(ut|at)_[A-Za-z0-9_-]{32,256}|[A-Za-z0-9_-]{35,50})$`),
	}
	dnsNameRe  = regexp.MustCompile(`^[\pL\pN][\pL\pN _.()-]{0,63}$`)
	dnsValueRe = regexp.MustCompile(`^[A-Za-z0-9._:/@+=-]*$`)
)

const (
	maxDNSWildcards = 20
	maxDNSResolvers = 4
	maxDNSSecret    = 16 << 10
)

// normalize trims the input and drops fields the provider doesn't have.
func (in *DNSProviderInput) normalize() {
	in.Name = strings.TrimSpace(in.Name)
	in.Zone = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(in.Zone), "."))
	for k, v := range in.Config {
		in.Config[k] = strings.TrimSpace(v)
	}
	for k, v := range in.Secrets {
		in.Secrets[k] = strings.TrimSpace(v)
	}
	for i, w := range in.Wildcards {
		in.Wildcards[i] = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(w), "."))
	}
	for i, r := range in.Resolvers {
		in.Resolvers[i] = strings.TrimSpace(r)
	}
	if in.ExpiresAt != nil {
		t := in.ExpiresAt.UTC().Truncate(24 * time.Hour)
		in.ExpiresAt = &t
	}
}

// validate checks the input; stored are the secret fields that already
// have a value (nil for a new provider).
func (in *DNSProviderInput) validate(stored map[string]bool) error {
	if !dnsNameRe.MatchString(in.Name) {
		return dnsErr("name", "1-64 letters, digits, spaces and . _ - ( )")
	}
	kind, ok := dnsKind(in.Provider)
	if !ok {
		return dnsErr("provider", "unknown provider %q", in.Provider)
	}
	method := kind.method(in.Config)
	known := map[string]DNSField{}
	for _, f := range kind.Fields {
		known[f.Key] = f
	}
	for k, v := range in.Config {
		f, ok := known[k]
		if !ok || f.Secret {
			return dnsErr("config."+k, "not a setting of %s", kind.Label)
		}
		if v != "" && !f.inMethod(method) {
			return dnsErr("config."+k, "not used by the sign-in method %s", method)
		}
		if kind.Key == customDNS && k == "settings" {
			continue
		}
		// Placeholders would let the field read files or the environment
		// of the proxy container.
		if !dnsValueRe.MatchString(v) || len(v) > 256 {
			return dnsErr("config."+k, "only letters, digits and . _ : / @ + = - are allowed")
		}
	}
	for k, v := range in.Secrets {
		f, ok := known[k]
		if !ok || !f.Secret {
			return dnsErr("secrets."+k, "not a secret of %s", kind.Label)
		}
		if v != "" && !f.inMethod(method) {
			return dnsErr("secrets."+k, "not used by the sign-in method %s", method)
		}
		if len(v) > maxDNSSecret {
			return dnsErr("secrets."+k, "too long")
		}
		if !f.Multiline && v != "" && !dnsSecretRe.MatchString(v) {
			return dnsErr("secrets."+k, "must be one word without spaces or quotes")
		}
		if re := dnsTokenFormats[kind.Key+"."+k]; re != nil && v != "" && !re.MatchString(v) {
			return dnsErr("secrets."+k, "doesn't look like a %s token", kind.Label)
		}
		if f.Multiline && v != "" {
			key, err := serviceAccountKey(v)
			if err != nil {
				return dnsErr("secrets."+k, "%v", err)
			}
			in.Secrets[k] = key
		}
	}
	if kind.Key == customDNS {
		if err := in.validateCustom(stored); err != nil {
			return err
		}
	}
	if ep := in.Config["endpoint"]; kind.Key == "ovh" && ep != "" && ovhAPIs[ep] == "" {
		return dnsErr("config.endpoint", "must be ovh-eu, ovh-ca or ovh-us")
	}
	for _, f := range kind.Fields {
		if !f.Required || !f.inMethod(method) {
			continue
		}
		if f.Secret {
			if in.Secrets[f.Key] == "" && !stored[f.Key] {
				return dnsErr("secrets."+f.Key, "required")
			}
		} else if in.Config[f.Key] == "" {
			return dnsErr("config."+f.Key, "required")
		}
	}
	if in.Zone != "" {
		if err := checkRouteHost(in.Zone); err != nil || strings.HasPrefix(in.Zone, "*.") || net.ParseIP(in.Zone) != nil {
			return dnsErr("zone", "must be a domain like example.com")
		}
	}
	if len(in.Wildcards) > maxDNSWildcards {
		return dnsErr("wildcards", "at most %d", maxDNSWildcards)
	}
	seen := map[string]bool{}
	for _, w := range in.Wildcards {
		if !strings.HasPrefix(w, "*.") || strings.Count(w, "*") != 1 || checkRouteHost(w) != nil || strings.Count(w, ".") < 2 {
			return dnsErr("wildcards", "%q must look like *.example.com", w)
		}
		if seen[w] {
			return dnsErr("wildcards", "%q is listed twice", w)
		}
		seen[w] = true
	}
	if len(in.Resolvers) > maxDNSResolvers {
		return dnsErr("resolvers", "at most %d", maxDNSResolvers)
	}
	for _, r := range in.Resolvers {
		if !validResolver(r) {
			return dnsErr("resolvers", "%q must be an IP address with an optional port", r)
		}
	}
	return nil
}

func validResolver(r string) bool {
	if _, err := netip.ParseAddr(r); err == nil {
		return true
	}
	ap, err := netip.ParseAddrPort(r)
	return err == nil && ap.Port() != 0
}

// dnsIssuer is what the Caddy config needs of a provider.
type dnsIssuer struct {
	id int64
	// secretsSet is when the secret values were set, part of the file
	// names.
	secretsSet time.Time
	provider   string
	config     map[string]string
	secrets    []string
	wildcards  []string
	resolvers  []string
}

// dnsSet are the stored providers by ID, as the config builder sees them.
type dnsSet struct {
	byID map[int64]dnsIssuer
	ids  []int64
}

// only returns the provider id without its wildcards, for the preview of
// one site.
func (d *dnsSet) only(id int64) *dnsSet {
	out := &dnsSet{byID: map[int64]dnsIssuer{}}
	if d == nil {
		return out
	}
	if p, ok := d.byID[id]; ok {
		p.wildcards = nil
		// Settings of the provider are for those who manage DNS
		// credentials; the preview only names it.
		p.config = map[string]string{}
		out.byID[id], out.ids = p, []int64{id}
	}
	return out
}

// SecretsMountDir is where the proxy container sees the secret files.
const SecretsMountDir = "/run/secrets/dockmesh"

// dnsSecretFile names a secret file after the time its values were set
// too: a new token then changes the config, and Caddy only reads the
// files again when the config changes.
func dnsSecretFile(id int64, key string, set time.Time) string {
	return "dns-" + strconv.FormatInt(id, 10) + "-" + strconv.FormatInt(set.UnixNano(), 36) + "-" + key
}

// caddyProvider is the provider object of an ACME DNS challenge. Secret
// values are {file.…} placeholders Caddy resolves when it loads the
// module, so they are never part of the config the admin API returns.
func (d dnsIssuer) caddyProvider() map[string]any {
	if d.provider == customDNS {
		return d.customProvider()
	}
	kind, _ := dnsKind(d.provider)
	p := map[string]any{"name": d.provider}
	for _, f := range kind.Fields {
		switch {
		case !f.Secret:
			if v := d.config[f.Key]; v != "" {
				p[f.Key] = v
			}
		case !slices.Contains(d.secrets, f.Key):
		case f.path:
			p[f.Key] = SecretsMountDir + "/" + dnsSecretFile(d.id, f.Key, d.secretsSet)
		default:
			p[f.Key] = "{file." + SecretsMountDir + "/" + dnsSecretFile(d.id, f.Key, d.secretsSet) + "}"
		}
	}
	return p
}

func (d dnsIssuer) acmeIssuer(g Settings) caddyIssuer {
	iss := g.acmeIssuer()
	iss.Challenges = &caddyChallenges{DNS: &caddyDNSChallenge{Provider: d.caddyProvider(), Resolvers: d.resolvers}}
	return iss
}

// DNSProviderList is the API answer of the provider list.
type DNSProviderList struct {
	Providers []DNSProvider     `json:"providers"`
	Kinds     []DNSProviderKind `json:"kinds"`
}

const dnsColumns = `id, name, provider, config, secret, zone, wildcards, resolvers, expires_at, secret_changed_by, secret_changed_at, created_at, updated_at`

type dnsRow struct {
	DNSProvider
	sealed []byte
}

func scanDNS(sc interface{ Scan(...any) error }) (*dnsRow, error) {
	var r dnsRow
	var cfg, wild, res string
	var exp sql.NullTime
	if err := sc.Scan(&r.ID, &r.Name, &r.Provider, &cfg, &r.sealed, &r.Zone, &wild, &res, &exp,
		&r.SecretChangedBy, &r.SecretChangedAt, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
	}
	r.Config = map[string]string{}
	if err := json.Unmarshal([]byte(cfg), &r.Config); err != nil {
		return nil, fmt.Errorf("DNS provider %d config: %w", r.ID, err)
	}
	if err := json.Unmarshal([]byte(wild), &r.Wildcards); err != nil {
		return nil, fmt.Errorf("DNS provider %d wildcards: %w", r.ID, err)
	}
	if err := json.Unmarshal([]byte(res), &r.Resolvers); err != nil {
		return nil, fmt.Errorf("DNS provider %d resolvers: %w", r.ID, err)
	}
	if exp.Valid {
		t := exp.Time.UTC()
		r.ExpiresAt = &t
	}
	r.Wildcards = orEmpty(r.Wildcards)
	r.Resolvers = orEmpty(r.Resolvers)
	return &r, nil
}

func (s *Service) dnsRows(ctx context.Context) ([]*dnsRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+dnsColumns+` FROM proxy_dns_providers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*dnsRow
	for rows.Next() {
		r, err := scanDNS(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) dnsRow(ctx context.Context, id int64) (*dnsRow, error) {
	r, err := scanDNS(s.db.QueryRowContext(ctx, `SELECT `+dnsColumns+` FROM proxy_dns_providers WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDNSProviderNotFound
	}
	return r, err
}

// openSecrets returns the stored secret values of a row.
func (s *Service) openSecrets(r *dnsRow) (map[string]string, error) {
	if s.secrets == nil {
		return nil, ErrSecretsUnavailable
	}
	plain, err := s.secrets.Decrypt(r.sealed)
	if err != nil {
		return nil, fmt.Errorf("DNS provider %q: %w", r.Name, err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(plain, &m); err != nil {
		return nil, fmt.Errorf("DNS provider %q secrets: %w", r.Name, err)
	}
	return m, nil
}

func (s *Service) sealSecrets(m map[string]string) ([]byte, error) {
	if s.secrets == nil {
		return nil, ErrSecretsUnavailable
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return s.secrets.Encrypt(raw)
}

// routeDNSUsers maps provider IDs to the hosts of the routes using them.
func (s *Service) routeDNSUsers(ctx context.Context) (map[int64][]string, error) {
	routes, err := s.listRoutes(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64][]string{}
	for _, r := range routes {
		if r.TLSMode == "dns" && r.Options.HTTPS.DNSProvider != 0 {
			out[r.Options.HTTPS.DNSProvider] = append(out[r.Options.HTTPS.DNSProvider], r.Host)
		}
	}
	return out, nil
}

func (r *dnsRow) public(secretKeys map[string]string, used []string) DNSProvider {
	p := r.DNSProvider
	p.SecretsSet = []string{}
	for k, v := range secretKeys {
		if v != "" {
			p.SecretsSet = append(p.SecretsSet, k)
		}
	}
	sort.Strings(p.SecretsSet)
	p.UsedBy = orEmpty(used)
	if kind, ok := dnsKind(p.Provider); ok {
		p.Method = kind.method(p.Config)
	}
	return p
}

// ListDNSProviders returns the stored providers and the catalog.
func (s *Service) ListDNSProviders(ctx context.Context) (*DNSProviderList, error) {
	rows, err := s.dnsRows(ctx)
	if err != nil {
		return nil, err
	}
	users, err := s.routeDNSUsers(ctx)
	if err != nil {
		return nil, err
	}
	out := &DNSProviderList{Providers: []DNSProvider{}, Kinds: DNSProviderKinds}
	for _, r := range rows {
		// Unreadable secrets are listed as unset; Replace stores new ones.
		sec, _ := s.openSecrets(r)
		out.Providers = append(out.Providers, r.public(sec, users[r.ID]))
	}
	return out, nil
}

// dnsProviderExists reports whether id names a stored provider.
func (s *Service) dnsProviderExists(ctx context.Context, id int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proxy_dns_providers WHERE id = ?`, id).Scan(&n)
	return n > 0, err
}

func (s *Service) loadDNSSet(ctx context.Context) (*dnsSet, error) {
	rows, err := s.dnsRows(ctx)
	if err != nil {
		return nil, err
	}
	set := &dnsSet{byID: map[int64]dnsIssuer{}}
	for _, r := range rows {
		sec, err := s.openSecrets(r)
		if err != nil {
			return nil, err
		}
		d := dnsIssuer{id: r.ID, secretsSet: r.SecretChangedAt, provider: r.Provider, config: r.Config, wildcards: r.Wildcards, resolvers: r.Resolvers}
		for k, v := range sec {
			if v != "" {
				d.secrets = append(d.secrets, k)
			}
		}
		sort.Strings(d.secrets)
		set.byID[r.ID] = d
		set.ids = append(set.ids, r.ID)
	}
	return set, nil
}

// refreshSecrets reloads the DNS providers and certificates the config is
// built from, writes their secret files and removes stale ones.
func (s *Service) refreshSecrets(ctx context.Context) error {
	rows, err := s.dnsRows(ctx)
	if err != nil {
		return err
	}
	certRows, err := s.ownCertRows(ctx)
	if err != nil {
		return err
	}
	files := map[string][]byte{}
	var values []string
	for _, r := range rows {
		sec, err := s.openSecrets(r)
		if err != nil {
			return err
		}
		for k, v := range sec {
			if v != "" {
				files[dnsSecretFile(r.ID, k, r.SecretChangedAt)] = []byte(v)
				values = append(values, v)
			}
		}
	}
	certs := ownCertSet{}
	for _, r := range certRows {
		if r.leaf == nil {
			continue
		}
		key, err := s.openKey(r.sealed)
		if err != nil {
			slog.Warn("proxy: key of an uploaded certificate can't be opened; sites using it are left out", "certificate", r.Name, "err", err)
			continue
		}
		certFile, keyFile := ownCertFiles(r.ID, []byte(r.certPEM))
		files[certFile], files[keyFile] = []byte(r.certPEM), key
		certs[r.ID] = &loadedCert{leaf: r.leaf, certPEM: []byte(r.certPEM)}
	}
	dirUsed := len(files) > 0 || s.secretsDirExists()
	if dirUsed {
		if err := s.writeSecretFiles(files); err != nil {
			return err
		}
	}
	set, err := s.loadDNSSet(ctx)
	if err != nil {
		return err
	}
	// The files of replaced values go only once no config can be built
	// from the old snapshot: builders hold mu from reading the snapshot
	// until Caddy loaded their config.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dns.Store(set)
	s.dnsValues.Store(&values)
	s.dnsOn.Store(len(rows) > 0)
	s.certs.Store(&certs)
	s.certsOn.Store(len(certs) > 0)
	if dirUsed {
		return s.pruneSecretFiles(files)
	}
	return nil
}

func (s *Service) dnsSnapshot() *dnsSet {
	return s.dns.Load()
}

// CreateDNSProvider stores a new DNS account. The first one switches
// DNS-01 on: the proxy moves to the Caddy image with the DNS modules and
// gets the secret files mounted.
func (s *Service) CreateDNSProvider(ctx context.Context, in DNSProviderInput, actor string) (*DNSProvider, error) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	in.normalize()
	if err := in.validate(nil); err != nil {
		return nil, err
	}
	if err := s.checkWildcardsFree(ctx, 0, in.Wildcards); err != nil {
		return nil, err
	}
	if in.Provider == customDNS && !s.imageOverride.Load() {
		return nil, ErrDNSNeedsCustomImage
	}
	var taken int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM proxy_dns_providers WHERE name = ?`, in.Name).Scan(&taken); err != nil {
		return nil, err
	}
	if taken > 0 {
		return nil, ErrDNSProviderName
	}
	sealed, err := s.sealSecrets(nonEmpty(in.Secrets))
	if err != nil {
		return nil, err
	}
	// After the input checks, so a refused input leaves the proxy on its
	// image. The module check needs the switched image.
	switched, err := s.ensureDNSImage(ctx)
	if err != nil {
		return nil, err
	}
	kind, _ := dnsKind(in.Provider)
	if err := s.checkDNSModules(ctx, kind, in.Config); err != nil {
		return nil, err
	}
	cfg, wild, res := dnsJSON(in)
	now := time.Now().UTC()
	resRow, err := s.db.ExecContext(ctx, `INSERT INTO proxy_dns_providers
		(name, provider, config, secret, zone, wildcards, resolvers, expires_at, secret_changed_by, secret_changed_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.Name, in.Provider, cfg, sealed, in.Zone, wild, res, nullTime(in.ExpiresAt), actor, now, now, now)
	if err != nil {
		if isUniqueErr(err) {
			return nil, ErrDNSProviderName
		}
		return nil, err
	}
	id, err := resRow.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := s.applySecrets(ctx); err != nil {
		if _, dErr := s.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM proxy_dns_providers WHERE id = ?`, id); dErr != nil {
			return nil, errors.Join(err, dErr)
		}
		return nil, errors.Join(err, s.applySecrets(context.WithoutCancel(ctx)))
	}
	s.checkDNSExpiry(ctx)
	p, err := s.getDNSProvider(ctx, id)
	if p != nil {
		p.ImageChange = switched
	}
	return p, err
}

// UpdateDNSProvider changes a DNS account. Secret fields left empty keep
// their stored value.
func (s *Service) UpdateDNSProvider(ctx context.Context, id int64, in DNSProviderInput, actor string) (*DNSProvider, error) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	cur, err := s.dnsRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.Provider == "" {
		in.Provider = cur.Provider
	}
	if in.Provider != cur.Provider {
		return nil, dnsErr("provider", "can't be changed; add a new DNS provider instead")
	}
	stored, err := s.openSecrets(cur)
	if err != nil && len(in.Secrets) == 0 {
		return nil, err
	}
	in.normalize()
	have := map[string]bool{}
	for k, v := range stored {
		have[k] = v != ""
	}
	if err := in.validate(have); err != nil {
		return nil, err
	}
	if err := s.checkWildcardsFree(ctx, id, in.Wildcards); err != nil {
		return nil, err
	}
	// The stored secrets of a custom provider go wherever its module and
	// settings send them, so changing those needs the secrets again.
	if in.Provider == customDNS && (in.Config["module"] != cur.Config["module"] || in.Config["settings"] != cur.Config["settings"]) {
		for _, k := range customSecrets {
			if have[k] && in.Secrets[k] == "" {
				return nil, dnsErr("secrets."+k, "enter it again when the module or settings change")
			}
		}
	}
	merged := map[string]string{}
	for k, v := range stored {
		merged[k] = v
	}
	changed := false
	for k, v := range in.Secrets {
		if v != "" && merged[k] != v {
			merged[k] = v
			changed = true
		}
	}
	kind, _ := dnsKind(in.Provider)
	method := kind.method(in.Config)
	for k := range merged {
		if f, ok := kindField(kind, k); !ok || !f.Secret || !f.inMethod(method) {
			if merged[k] != "" {
				changed = true
			}
			delete(merged, k)
		}
	}
	if err := s.checkDNSModules(ctx, kind, in.Config); err != nil {
		return nil, err
	}
	sealed, err := s.sealSecrets(nonEmpty(merged))
	if err != nil {
		return nil, err
	}
	cfg, wild, res := dnsJSON(in)
	now := time.Now().UTC()
	changedBy, changedAt := cur.SecretChangedBy, cur.SecretChangedAt
	if changed {
		changedBy, changedAt = actor, now
	}
	_, err = s.db.ExecContext(ctx, `UPDATE proxy_dns_providers SET name = ?, config = ?, secret = ?, zone = ?, wildcards = ?,
		resolvers = ?, expires_at = ?, secret_changed_by = ?, secret_changed_at = ?, updated_at = ? WHERE id = ?`,
		in.Name, cfg, sealed, in.Zone, wild, res, nullTime(in.ExpiresAt), changedBy, changedAt, now, id)
	if err != nil {
		if isUniqueErr(err) {
			return nil, ErrDNSProviderName
		}
		return nil, err
	}
	if err := s.applySecrets(ctx); err != nil {
		bg := context.WithoutCancel(ctx)
		_, rbErr := s.db.ExecContext(bg, `UPDATE proxy_dns_providers SET name = ?, config = ?, secret = ?, zone = ?, wildcards = ?,
			resolvers = ?, expires_at = ?, secret_changed_by = ?, secret_changed_at = ?, updated_at = ? WHERE id = ?`,
			cur.Name, dnsJSONString(cur.Config), cur.sealed, cur.Zone, dnsJSONString(cur.Wildcards), dnsJSONString(cur.Resolvers),
			nullTime(cur.ExpiresAt), cur.SecretChangedBy, cur.SecretChangedAt, cur.UpdatedAt, id)
		return nil, errors.Join(err, rbErr, s.applySecrets(bg))
	}
	s.checkDNSExpiry(ctx)
	return s.getDNSProvider(ctx, id)
}

// DeleteDNSProvider removes a DNS account that no route uses.
func (s *Service) DeleteDNSProvider(ctx context.Context, id int64) (*DNSProvider, error) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	p, err := s.getDNSProvider(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(p.UsedBy) > 0 {
		return p, fmt.Errorf("%w: %s", ErrDNSProviderInUse, strings.Join(p.UsedBy, ", "))
	}
	cur, err := s.dnsRow(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM proxy_dns_providers WHERE id = ?`, id); err != nil {
		return nil, err
	}
	if err := s.applySecrets(ctx); err != nil {
		bg := context.WithoutCancel(ctx)
		_, rbErr := s.db.ExecContext(bg, `INSERT INTO proxy_dns_providers (id, name, provider, config, secret, zone, wildcards, resolvers,
			expires_at, secret_changed_by, secret_changed_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			cur.ID, cur.Name, cur.Provider, dnsJSONString(cur.Config), cur.sealed, cur.Zone, dnsJSONString(cur.Wildcards), dnsJSONString(cur.Resolvers),
			nullTime(cur.ExpiresAt), cur.SecretChangedBy, cur.SecretChangedAt, cur.CreatedAt, cur.UpdatedAt)
		return nil, errors.Join(err, rbErr, s.applySecrets(bg))
	}
	s.setDNSExpiryNotice(ctx, id, p.Name, nil)
	return p, nil
}

func (s *Service) getDNSProvider(ctx context.Context, id int64) (*DNSProvider, error) {
	r, err := s.dnsRow(ctx, id)
	if err != nil {
		return nil, err
	}
	users, err := s.routeDNSUsers(ctx)
	if err != nil {
		return nil, err
	}
	sec, _ := s.openSecrets(r)
	p := r.public(sec, users[id])
	return &p, nil
}

// applySecrets writes the secret files and pushes the config built with
// the stored DNS providers and certificates. The proxy container is
// created again when its mount of the secret files changes: a custom image
// mounts them while DNS-01 is on, every image while certificates exist.
func (s *Service) applySecrets(ctx context.Context) error {
	certsWereOn := s.certsOn.Load()
	if err := s.refreshSecrets(ctx); err != nil {
		return err
	}
	if s.Enabled() && (s.imageOverride.Load() || certsWereOn != s.certsOn.Load()) {
		if err := s.EnableProxy(ctx); err != nil {
			return err
		}
	}
	return s.syncSettings(ctx)
}

// checkWildcardsFree refuses a wildcard another provider already has.
func (s *Service) checkWildcardsFree(ctx context.Context, id int64, wildcards []string) error {
	if len(wildcards) == 0 {
		return nil
	}
	rows, err := s.dnsRows(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.ID == id {
			continue
		}
		for _, w := range r.Wildcards {
			if slices.Contains(wildcards, w) {
				return dnsErr("wildcards", "%s is already managed by %q", w, r.Name)
			}
		}
	}
	return nil
}

func kindField(k DNSProviderKind, key string) (DNSField, bool) {
	for _, f := range k.Fields {
		if f.Key == key {
			return f, true
		}
	}
	return DNSField{}, false
}

func nonEmpty(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

func dnsJSON(in DNSProviderInput) (cfg, wild, res string) {
	return dnsJSONString(nonEmpty(in.Config)), dnsJSONString(orEmpty(in.Wildcards)), dnsJSONString(orEmpty(in.Resolvers))
}

func dnsJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

func isUniqueErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// serviceAccountKey returns a Google service account key file rewritten to
// the fields a service account key has, with Google's token endpoint. The
// Google client reads every credential type from such a file, and others
// (external accounts) make Caddy fetch URLs or read files of its choosing.
func serviceAccountKey(raw string) (string, error) {
	var k struct {
		Type         string `json:"type"`
		ProjectID    string `json:"project_id"`
		PrivateKeyID string `json:"private_key_id"`
		PrivateKey   string `json:"private_key"`
		ClientEmail  string `json:"client_email"`
		ClientID     string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(raw), &k); err != nil {
		return "", errors.New("must be the JSON key file of a service account")
	}
	if k.Type != "service_account" || k.ClientEmail == "" || k.PrivateKey == "" {
		return "", errors.New("must be a service account key (type service_account with client_email and private_key)")
	}
	if b, _ := pem.Decode([]byte(k.PrivateKey)); b == nil {
		return "", errors.New("the key file's private_key is not a PEM key")
	}
	out, err := json.Marshal(map[string]string{ //nolint:gosec // G101: field names of the key file, values come from it
		"type": k.Type, "project_id": k.ProjectID, "private_key_id": k.PrivateKeyID, "private_key": k.PrivateKey,
		"client_email": k.ClientEmail, "client_id": k.ClientID, "token_uri": "https://oauth2.googleapis.com/token",
	})
	return string(out), err
}

// redactDNS removes every stored DNS credential from text.
func (s *Service) redactDNS(text string) string {
	if v := s.dnsValues.Load(); v != nil {
		for _, secret := range *v {
			if len(secret) >= 4 {
				text = strings.ReplaceAll(text, secret, "REDACTED")
			}
		}
	}
	return text
}
