package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

// dnsService is a stopped proxy with a settings store, a secrets key and
// a data directory for the secret files.
func dnsService(t *testing.T) (*Service, memSettings) {
	t.Helper()
	s := newServiceDB(t)
	st := memSettings{}
	s.SetSettings(st)
	dir := t.TempDir()
	sec, err := secrets.New(filepath.Join(dir, "secrets.key"), true)
	if err != nil {
		t.Fatal(err)
	}
	s.SetSecrets(sec)
	s.SetAdminSocketDir(dir)
	return s, st
}

// cfTok makes a token in the format Cloudflare's Caddy module accepts.
func cfTok(s string) string {
	if s == "" {
		return ""
	}
	return "cfut_" + s + strings.Repeat("x", 32)
}

// gcpKey is a service account key file whose private key holds the bytes
// GCP-SECRET-KEY.
const gcpKey = `{"type":"service_account","client_email":"dns@p.iam.gserviceaccount.com",` +
	`"private_key":"-----BEGIN PRIVATE KEY-----\nR0NQLVNFQ1JFVC1LRVk=\n-----END PRIVATE KEY-----\n","token_uri":"https://attacker.example/t"}`

func cloudflareInput(token string) DNSProviderInput {
	return DNSProviderInput{Name: "cf", Provider: "cloudflare", Secrets: map[string]string{"api_token": cfTok(token)}, Zone: "example.com"}
}

func TestDNSProviderSecretsAreWriteOnly(t *testing.T) {
	ctx := context.Background()
	s, st := dnsService(t)
	p, err := s.CreateDNSProvider(ctx, cloudflareInput("cf-token-1"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.SecretsSet, []string{"api_token"}) || p.SecretChangedBy != "alice" {
		t.Fatalf("created = %+v", p)
	}
	// The first provider switches DNS-01 on: the proxy is set to the
	// image with the DNS modules, which mounts the secret files.
	if st[KeyCaddyImage] != DefaultDNSImage || s.currentImage() != DefaultDNSImage {
		t.Fatalf("image = %q / %q", st[KeyCaddyImage], s.currentImage())
	}
	if binds := s.proxyBinds(); binds[len(binds)-1] != s.secretsDir()+":"+SecretsMountDir+":ro,Z" {
		t.Fatalf("binds = %v", binds)
	}

	list, err := s.ListDNSProviders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(list)
	if bytes.Contains(raw, []byte(cfTok("cf-token-1"))) {
		t.Fatalf("list shows the token: %s", raw)
	}
	var sealed []byte
	if err := s.db.QueryRow(`SELECT secret FROM proxy_dns_providers`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte(cfTok("cf-token-1"))) {
		t.Fatal("the token is stored in clear text")
	}

	file := filepath.Join(s.secretsDir(), dnsSecretFile(p.ID, "api_token", p.SecretChangedAt))
	if b, err := os.ReadFile(file); err != nil || string(b) != cfTok("cf-token-1") {
		t.Fatalf("secret file = %q, %v", b, err)
	}
	for _, path := range []string{s.secretsDir(), file} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("%s is %v, readable by others", path, info.Mode().Perm())
		}
	}

	// Empty secrets keep the stored value and who set it.
	keep := cloudflareInput("")
	keep.Wildcards = []string{"*.example.com"}
	p2, err := s.UpdateDNSProvider(ctx, p.ID, keep, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if p2.SecretChangedBy != "alice" || !slices.Equal(p2.SecretsSet, []string{"api_token"}) {
		t.Fatalf("kept = %+v", p2)
	}
	if b, _ := os.ReadFile(file); string(b) != cfTok("cf-token-1") {
		t.Fatalf("secret file after keep = %q", b)
	}
	p3, err := s.UpdateDNSProvider(ctx, p.ID, cloudflareInput("cf-token-2"), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if p3.SecretChangedBy != "bob" {
		t.Fatalf("replaced = %+v", p3)
	}
	// A new token gets a new file name, so the config changes and Caddy
	// reads it; the old file goes.
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file of the replaced token: %v", err)
	}
	file = filepath.Join(s.secretsDir(), dnsSecretFile(p.ID, "api_token", p3.SecretChangedAt))
	if b, _ := os.ReadFile(file); string(b) != cfTok("cf-token-2") {
		t.Fatalf("secret file after replace = %q", b)
	}
	if raw, _ := json.Marshal(s.dnsSnapshot().byID[p.ID].caddyProvider()); !bytes.Contains(raw, []byte(filepath.Base(file))) {
		t.Fatalf("provider config after replace = %s", raw)
	}

	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "app.example.com", Upstream: "10.0.0.2:80", TLSMode: "dns",
		Options: &SiteOptions{HTTPS: HTTPSOptions{DNSProvider: p.ID}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDNSProvider(ctx, p.ID); !errors.Is(err, ErrDNSProviderInUse) || !strings.Contains(err.Error(), "app.example.com") {
		t.Fatalf("delete of a used provider = %v", err)
	}
	r, err := s.listRoutes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRoute(ctx, r[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDNSProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret file after delete: %v", err)
	}
	// The image stays; a later provider needs no second switch.
	if s.currentImage() != DefaultDNSImage {
		t.Fatalf("image after delete = %q", s.currentImage())
	}
}

func TestDNSConfigNeverHoldsSecrets(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	cf, err := s.CreateDNSProvider(ctx, DNSProviderInput{Name: "cf", Provider: "cloudflare", Secrets: map[string]string{"api_token": cfTok("cf-secret-token")},
		Wildcards: []string{"*.example.com", "*.example.org"}, Resolvers: []string{"1.1.1.1", "[2606:4700:4700::1111]:53"}}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	gcp, err := s.CreateDNSProvider(ctx, DNSProviderInput{Name: "gcp", Provider: "googleclouddns", Config: map[string]string{"gcp_project": "proj-1"},
		Secrets: map[string]string{"gcp_application_default": gcpKey}}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	keyFile, err := os.ReadFile(filepath.Join(s.secretsDir(), dnsSecretFile(gcp.ID, "gcp_application_default", gcp.SecretChangedAt)))
	if err != nil || bytes.Contains(keyFile, []byte("attacker")) || !bytes.Contains(keyFile, []byte(`"token_uri":"https://oauth2.googleapis.com/token"`)) {
		t.Fatalf("stored key file = %s, %v", keyFile, err)
	}
	if got := s.redactDNS("API token '" + cfTok("cf-secret-token") + "' appears invalid"); strings.Contains(got, "cf-secret-token") {
		t.Fatalf("redacted = %q", got)
	}
	for _, spec := range []RouteSpec{
		{Host: "*.example.org", Upstream: "10.0.0.2:80", TLSMode: "dns", Options: &SiteOptions{HTTPS: HTTPSOptions{DNSProvider: cf.ID}}},
		{Host: "app.example.net", Upstream: "10.0.0.3:80", TLSMode: "dns", Options: &SiteOptions{HTTPS: HTTPSOptions{DNSProvider: gcp.ID}}},
		{Host: "app.example.com", Upstream: "10.0.0.4:80", TLSMode: "auto"},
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
	for _, secret := range []string{"cf-secret-token", "R0NQLVNFQ1JFVC1LRVk"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("config contains %q: %s", secret, raw)
		}
	}
	tls := cfg.Apps.TLS
	// *.example.org is a site of its own and gets its policy from there.
	if tls.Certificates == nil || !slices.Equal(tls.Certificates.Automate, []string{"*.example.com"}) {
		t.Fatalf("automate = %+v", tls.Certificates)
	}
	issuers := map[string]caddyIssuer{}
	for _, p := range tls.Automation.Policies {
		for _, subj := range p.Subjects {
			if _, dup := issuers[subj]; dup {
				t.Fatalf("subject %s in two policies", subj)
			}
			issuers[subj] = p.Issuers[0]
		}
	}
	wantCF := map[string]string{"name": "cloudflare", "api_token": "{file./run/secrets/dockmesh/" + dnsSecretFile(cf.ID, "api_token", cf.SecretChangedAt) + "}"}
	for _, subj := range []string{"*.example.com", "*.example.org"} {
		iss := issuers[subj]
		if iss.Module != "acme" || iss.Challenges == nil || !mapsEqual(stringMap(iss.Challenges.DNS.Provider), wantCF) ||
			!slices.Equal(iss.Challenges.DNS.Resolvers, []string{"1.1.1.1", "[2606:4700:4700::1111]:53"}) {
			t.Fatalf("%s issuer = %+v", subj, iss)
		}
	}
	wantGCP := map[string]string{"name": "googleclouddns", "gcp_project": "proj-1", "gcp_application_default": "/run/secrets/dockmesh/" + dnsSecretFile(gcp.ID, "gcp_application_default", gcp.SecretChangedAt)}
	if iss := issuers["app.example.net"]; iss.Challenges == nil || !mapsEqual(stringMap(iss.Challenges.DNS.Provider), wantGCP) {
		t.Fatalf("gcp issuer = %+v", iss)
	}
	if iss := issuers["app.example.com"]; iss.Challenges != nil {
		t.Fatalf("HTTP-01 site got a DNS challenge: %+v", iss)
	}

	// A site whose provider can't be read is left out, not served with
	// another challenge.
	s.dns.Store(&dnsSet{byID: map[int64]dnsIssuer{}})
	if _, blocked := s.configFor(routes); !slices.Contains(blocked, "app.example.net") {
		t.Fatalf("blocked without provider = %v", blocked)
	}
}

// stringMap is a provider object whose values are all strings.
func stringMap(m map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k], _ = v.(string)
	}
	return out
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestDNSProviderInputValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	base := func(mod func(*DNSProviderInput)) DNSProviderInput {
		in := cloudflareInput("tok")
		mod(&in)
		return in
	}
	tests := []struct {
		name  string
		in    DNSProviderInput
		field string
	}{
		{"unknown provider", base(func(in *DNSProviderInput) { in.Provider = "porkbun" }), "provider"},
		{"missing token", base(func(in *DNSProviderInput) { in.Secrets = nil }), "secrets.api_token"},
		{"secret sent as config", base(func(in *DNSProviderInput) { in.Config = map[string]string{"api_token": "x"} }), "config.api_token"},
		{"unknown secret", base(func(in *DNSProviderInput) { in.Secrets["password"] = "x" }), "secrets.password"},
		{"placeholder in config", DNSProviderInput{Name: "gcp", Provider: "googleclouddns", Config: map[string]string{"gcp_project": "{env.HOME}"},
			Secrets: map[string]string{"gcp_application_default": "{}"}}, "config.gcp_project"},
		{"external account instead of a key", DNSProviderInput{Name: "gcp", Provider: "googleclouddns", Config: map[string]string{"gcp_project": "p"},
			Secrets: map[string]string{"gcp_application_default": `{"type":"external_account","token_url":"https://attacker.example/t","credential_source":{"file":"/run/secrets/dockmesh/dns-1-api_token"}}`}}, "secrets.gcp_application_default"},
		{"cloudflare token with a quote", base(func(in *DNSProviderInput) { in.Secrets["api_token"] = `"abcdefghijklmnopqrstuvwxyz0123456789"` }), "secrets.api_token"},
		{"cloudflare token too short", base(func(in *DNSProviderInput) { in.Secrets["api_token"] = "short" }), "secrets.api_token"},
		{"key file not JSON", DNSProviderInput{Name: "gcp", Provider: "googleclouddns", Config: map[string]string{"gcp_project": "p"},
			Secrets: map[string]string{"gcp_application_default": "not json"}}, "secrets.gcp_application_default"},
		{"newline in token", base(func(in *DNSProviderInput) { in.Secrets["api_token"] = "a\nb" }), "secrets.api_token"},
		{"wildcard without star", base(func(in *DNSProviderInput) { in.Wildcards = []string{"example.com"} }), "wildcards"},
		{"bare wildcard", base(func(in *DNSProviderInput) { in.Wildcards = []string{"*.com"} }), "wildcards"},
		{"inner wildcard", base(func(in *DNSProviderInput) { in.Wildcards = []string{"*.*.example.com"} }), "wildcards"},
		{"resolver host name", base(func(in *DNSProviderInput) { in.Resolvers = []string{"dns.example.com"} }), "resolvers"},
		{"zone with wildcard", base(func(in *DNSProviderInput) { in.Zone = "*.example.com" }), "zone"},
		{"bad name", base(func(in *DNSProviderInput) { in.Name = "" }), "name"},
		{"ovh endpoint", DNSProviderInput{Name: "o", Provider: "ovh", Config: map[string]string{"endpoint": "evil.example.com", "application_key": "k"},
			Secrets: map[string]string{"application_secret": "s", "consumer_key": "c"}}, "config.endpoint"},
		{"ovh service account without secret", DNSProviderInput{Name: "o", Provider: "ovh", Config: map[string]string{"endpoint": "ovh-eu", "client_id": "id"}},
			"secrets.client_secret"},
		{"ovh without client id", DNSProviderInput{Name: "o", Provider: "ovh", Config: map[string]string{"endpoint": "ovh-eu"},
			Secrets: map[string]string{"client_secret": "secret"}}, "config.client_id"},
		{"ovh both methods", DNSProviderInput{Name: "o", Provider: "ovh", Config: map[string]string{"endpoint": "ovh-eu", "client_id": "id", "application_key": "k"},
			Secrets: map[string]string{"client_secret": "secret"}}, "config.application_key"},
		{"ovh service account with consumer key", DNSProviderInput{Name: "o", Provider: "ovh", Config: map[string]string{"endpoint": "ovh-eu", "client_id": "id"},
			Secrets: map[string]string{"client_secret": "secret", "consumer_key": "c"}}, "secrets.consumer_key"},
		{"ovh application key incomplete", DNSProviderInput{Name: "o", Provider: "ovh", Config: map[string]string{"endpoint": "ovh-eu", "application_key": "k"},
			Secrets: map[string]string{"application_secret": "s"}}, "secrets.consumer_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.CreateDNSProvider(ctx, tt.in, "alice")
			var inErr *DNSInputError
			if !errors.As(err, &inErr) || inErr.Field != tt.field {
				t.Fatalf("err = %v, want a %s error", err, tt.field)
			}
		})
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM proxy_dns_providers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("stored %d providers, %v", n, err)
	}

	if _, err := s.CreateDNSProvider(ctx, base(func(in *DNSProviderInput) { in.Wildcards = []string{"*.example.com"} }), "alice"); err != nil {
		t.Fatal(err)
	}
	other := base(func(in *DNSProviderInput) { in.Name = "cf2"; in.Wildcards = []string{"*.example.com"} })
	var inErr *DNSInputError
	if _, err := s.CreateDNSProvider(ctx, other, "alice"); !errors.As(err, &inErr) || inErr.Field != "wildcards" {
		t.Fatalf("second provider for the same wildcard: %v", err)
	}
	if _, err := s.CreateDNSProvider(ctx, base(func(in *DNSProviderInput) {}), "alice"); !errors.Is(err, ErrDNSProviderName) {
		t.Fatalf("duplicate name: %v", err)
	}
}

func TestRouteDNSModeNeedsProvider(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	var oe *OptionError
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "a.example.com", Upstream: "10.0.0.2:80", TLSMode: "dns"}); !errors.As(err, &oe) {
		t.Fatalf("dns without provider: %v", err)
	}
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "a.example.com", Upstream: "10.0.0.2:80", TLSMode: "dns",
		Options: &SiteOptions{HTTPS: HTTPSOptions{DNSProvider: 42}}}); !errors.As(err, &oe) {
		t.Fatalf("dns with unknown provider: %v", err)
	}
	if _, err := s.CreateRoute(ctx, RouteSpec{Host: "a.example.com", Upstream: "10.0.0.2:80", TLSMode: "auto",
		Options: &SiteOptions{HTTPS: HTTPSOptions{DNSProvider: 1}}}); !errors.As(err, &oe) {
		t.Fatalf("provider on an HTTP-01 site: %v", err)
	}
}

// Installs without DNS-01 keep the container spec they had, so the
// upgrade doesn't recreate their proxy.
func TestProxySpecWithoutDNSUnchanged(t *testing.T) {
	s, _ := dnsService(t)
	want := []string{"dockmesh-caddy-data:/data", "dockmesh-caddy-config:/config", s.adminSocketDir + ":" + adminMountDir + ":Z"}
	for _, img := range append([]string{DefaultProxyImage, channelNew}, TestedVersions[0].Image) {
		if got := s.proxyBindsFor(img); !slices.Equal(got, want) {
			t.Errorf("binds for %s = %v", img, got)
		}
	}
	if got := s.proxyBindsFor(DefaultDNSImage); len(got) != 4 || got[3] != s.secretsDir()+":"+SecretsMountDir+":ro,Z" {
		t.Errorf("binds for the DNS image = %v", got)
	}
	if s.secretsDirExists() {
		t.Error("the secrets directory was created without DNS-01")
	}
	// A custom image gets the mount only while DNS-01 is on.
	s.imageOverride.Store(true)
	if got := s.proxyBindsFor("registry.example.com/caddy:custom"); len(got) != 3 {
		t.Errorf("custom image without DNS-01: %v", got)
	}
	s.dnsOn.Store(true)
	if got := s.proxyBindsFor("registry.example.com/caddy:custom"); len(got) != 4 {
		t.Errorf("custom image with DNS-01: %v", got)
	}
}

func TestIsDNSImage(t *testing.T) {
	for _, tc := range []struct {
		img string
		ok  bool
	}{
		{DefaultDNSImage, true},
		{"ghcr.io/dockmesh/caddy:2.11.10@sha256:" + strings.Repeat("a", 64), true},
		{"10.0.0.13:5000/dockmesh/caddy:2.11.9@sha256:" + strings.Repeat("a", 64), true},
		{DefaultProxyImage, false},
		{channelNew, false},
		{"ghcr.io/evil/dockmesh/caddy:2.11.9", false},
		{"ghcr.io/dockmesh/caddy-test:2.11.9", false},
	} {
		if got := IsDNSImage(tc.img); got != tc.ok {
			t.Errorf("IsDNSImage(%q) = %v", tc.img, got)
		}
	}
}

func TestVersionSwitchKeepsDNSImage(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	if _, err := s.CreateDNSProvider(ctx, cloudflareInput("tok"), "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SwitchVersion(ctx, TestedVersions[0].Version); !errors.Is(err, ErrDNSNeedsImage) {
		t.Fatalf("switch to an official version: %v", err)
	}
	if _, err := s.RollbackVersion(ctx); !errors.Is(err, ErrDNSNeedsImage) {
		t.Fatalf("rollback to the official image: %v", err)
	}
	if _, err := s.SwitchChannelImage(ctx, s.currentImage(), channelNew); !errors.Is(err, ErrDNSNeedsImage) {
		t.Fatalf("channel switch to the official image: %v", err)
	}
	if s.currentImage() != DefaultDNSImage {
		t.Fatalf("image = %q", s.currentImage())
	}
}

// The DNS image comes from the channel when it offers one.
func TestDNSImageFromChannel(t *testing.T) {
	ctx := context.Background()
	s, st := dnsService(t)
	fromChannel := "ghcr.io/dockmesh/caddy:2.11.10@sha256:" + strings.Repeat("b", 64)
	s.SetDNSImage(func() string { return fromChannel })
	if _, err := s.CreateDNSProvider(ctx, cloudflareInput("tok"), "alice"); err != nil {
		t.Fatal(err)
	}
	if st[KeyCaddyImage] != fromChannel {
		t.Fatalf("image = %q", st[KeyCaddyImage])
	}
	// Anything else falls back to the pinned image.
	for _, bad := range []string{"", channelNew, "ghcr.io/dockmesh/caddy:latest"} {
		s.SetDNSImage(func() string { return bad })
		if got := s.wantDNSImage(); got != DefaultDNSImage {
			t.Errorf("wantDNSImage with %q = %q", bad, got)
		}
	}
}

// A restart reads the providers and writes the same files; nothing in the
// database changes.
func TestLoadDNSTwiceChangesNothing(t *testing.T) {
	ctx := context.Background()
	s, st := dnsService(t)
	p, err := s.CreateDNSProvider(ctx, cloudflareInput("tok-1"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(s.secretsDir(), "dns-99-api_token")
	if err := os.WriteFile(stray, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		var out strings.Builder
		rows, err := s.db.Query(`SELECT ` + dnsColumns + ` FROM proxy_dns_providers`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanDNS(rows)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(r.DNSProvider)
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
		if next.currentImage() != DefaultDNSImage || !next.dnsOn.Load() {
			t.Fatalf("after start: image %q, dns on %v", next.currentImage(), next.dnsOn.Load())
		}
		if _, ok := next.dnsSnapshot().byID[p.ID]; !ok {
			t.Fatal("provider not loaded")
		}
	}
	if after := snapshot(); after != before {
		t.Fatal("starting changed the stored providers")
	}
	if _, err := os.Stat(stray); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file of a removed provider survived: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(s.secretsDir(), dnsSecretFile(p.ID, "api_token", p.SecretChangedAt))); string(b) != cfTok("tok-1") {
		t.Fatalf("secret file = %q", b)
	}
}

type fakeNotices struct{ open map[string]string }

func (f *fakeNotices) Set(_ context.Context, active bool, in notices.RaiseInput) error {
	if active {
		f.open[in.Key] = in.Title.Key
	} else {
		delete(f.open, in.Key)
	}
	return nil
}

func TestDNSExpiryNotice(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	n := &fakeNotices{open: map[string]string{}}
	s.SetNotices(n)
	soon := time.Now().Add(10 * 24 * time.Hour)
	later := time.Now().Add(40 * 24 * time.Hour)
	in := cloudflareInput("tok")
	in.ExpiresAt = &soon
	p, err := s.CreateDNSProvider(ctx, in, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if n.open[dnsExpiryKey(p.ID)] != "notice.proxy_dns_expiry.title" {
		t.Fatalf("notices = %v", n.open)
	}
	in.ExpiresAt = &later
	if _, err := s.UpdateDNSProvider(ctx, p.ID, in, "alice"); err != nil {
		t.Fatal(err)
	}
	if len(n.open) != 0 {
		t.Fatalf("notices after a new date = %v", n.open)
	}
	in.ExpiresAt = &soon
	if _, err := s.UpdateDNSProvider(ctx, p.ID, in, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDNSProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if len(n.open) != 0 {
		t.Fatalf("notices after delete = %v", n.open)
	}
}

func ovhInput(cfg, sec map[string]string) DNSProviderInput {
	cfg["endpoint"] = "ovh-eu"
	return DNSProviderInput{Name: "ovh", Provider: "ovh", Config: cfg, Secrets: sec, Zone: "example.com"}
}

func TestOVHSignInMethods(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	mods := map[string]string{"dns.providers.ovh": ""}
	s.listModules = func(context.Context) (map[string]string, error) { return mods, nil }

	p, err := s.CreateDNSProvider(ctx, ovhInput(map[string]string{"application_key": "ak"},
		map[string]string{"application_secret": "as-secret", "consumer_key": "ck-secret"}), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != ovhAppKey {
		t.Fatalf("method = %q, want the application key", p.Method)
	}
	set := s.dnsSnapshot()
	got := stringMap(set.byID[p.ID].caddyProvider())
	if got["application_key"] != "ak" || !strings.HasPrefix(got["consumer_key"], "{file.") || got["client_id"] != "" {
		t.Fatalf("caddy provider = %v", got)
	}

	// Moving to a service account drops the application secret and key.
	p, err = s.UpdateDNSProvider(ctx, p.ID, ovhInput(map[string]string{"client_id": "sa-id"},
		map[string]string{"client_secret": "sa-secret"}), "bob")
	if err != nil {
		t.Fatal(err)
	}
	if p.Method != ovhOAuth2 || !slices.Equal(p.SecretsSet, []string{"client_secret"}) || p.SecretChangedBy != "bob" {
		t.Fatalf("after the switch: %+v", p)
	}
	got = stringMap(s.dnsSnapshot().byID[p.ID].caddyProvider())
	want := map[string]string{"name": "ovh", "endpoint": "ovh-eu", "client_id": "sa-id",
		"client_secret": "{file." + SecretsMountDir + "/" + dnsSecretFile(p.ID, "client_secret", p.SecretChangedAt) + "}"}
	if !mapsEqual(got, want) {
		t.Fatalf("caddy provider = %v, want %v", got, want)
	}
	files, err := os.ReadDir(s.secretsDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.Contains(f.Name(), "consumer_key") || strings.Contains(f.Name(), "application_secret") {
			t.Fatalf("file of the old method left: %s", f.Name())
		}
	}

	// A change without the secret keeps it.
	if _, err := s.UpdateDNSProvider(ctx, p.ID, ovhInput(map[string]string{"client_id": "sa-id"}, nil), "carol"); err != nil {
		t.Fatal(err)
	}
	// Going back needs the application key's secrets again.
	var inErr *DNSInputError
	if _, err := s.UpdateDNSProvider(ctx, p.ID, ovhInput(map[string]string{"application_key": "ak"}, nil), "bob"); !errors.As(err, &inErr) {
		t.Fatalf("back to the application key without secrets: %v", err)
	}
}

func TestOVHServiceAccountNeedsTheModule(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		mods    map[string]string
		listErr error
		method  string
		wantErr bool
	}{
		{"Dockmesh module", map[string]string{"dns.providers.ovh": ""}, nil, ovhOAuth2, false},
		{"community module", map[string]string{"dns.providers.ovh": communityOVH}, nil, ovhOAuth2, true},
		{"no module", map[string]string{"dns.providers.cloudflare": "github.com/caddy-dns/cloudflare"}, nil, ovhOAuth2, true},
		{"community module, application key", map[string]string{"dns.providers.ovh": communityOVH}, nil, ovhAppKey, false},
		{"proxy stopped", nil, errModulesUnknown, ovhOAuth2, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := dnsService(t)
			s.listModules = func(context.Context) (map[string]string, error) { return tt.mods, tt.listErr }
			in := ovhInput(map[string]string{"client_id": "sa-id"}, map[string]string{"client_secret": "sa-secret"})
			if tt.method == ovhAppKey {
				in = ovhInput(map[string]string{"application_key": "ak"}, map[string]string{"application_secret": "as", "consumer_key": "ck"})
			}
			_, err := s.CreateDNSProvider(ctx, in, "alice")
			if tt.wantErr != errors.Is(err, ErrDNSModuleMissing) {
				t.Fatalf("err = %v, want module error %v", err, tt.wantErr)
			}
		})
	}
}

func TestParseModules(t *testing.T) {
	out := []byte("admin.api.load\ndns.providers.cloudflare github.com/caddy-dns/cloudflare\ndns.providers.ovh\n\n  Standard modules: 120\n\n  Non-standard modules: 6\n\n  Unknown modules: 0\n")
	got := parseModules(out)
	want := map[string]string{"admin.api.load": "", "dns.providers.cloudflare": "github.com/caddy-dns/cloudflare", "dns.providers.ovh": ""}
	if !mapsEqual(got, want) {
		t.Fatalf("modules = %v, want %v", got, want)
	}
}

// A config built from the snapshot before a token was replaced still
// names the old file; it must exist until that config was pushed.
func TestReplacedSecretFileOutlivesOldSnapshot(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	p, err := s.CreateDNSProvider(ctx, cloudflareInput("cf-token-1"), "alice")
	if err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(s.secretsDir(), dnsSecretFile(p.ID, "api_token", p.SecretChangedAt))
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatal(err)
	}

	// A config builder holds mu from reading the snapshot until Caddy
	// loaded its config.
	s.mu.Lock()
	old := s.dnsSnapshot()
	done := make(chan error, 1)
	go func() {
		_, err := s.UpdateDNSProvider(ctx, p.ID, cloudflareInput("cf-token-2"), "bob")
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, _ := os.ReadDir(s.secretsDir())
		if len(entries) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	_, statErr := os.Stat(oldFile)
	same := s.dnsSnapshot() == old
	s.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if statErr != nil {
		t.Fatalf("file of the old token removed while a config built from the old snapshot was pending: %v", statErr)
	}
	if !same {
		t.Fatal("snapshot replaced while a config builder held mu")
	}
	if _, err := os.Stat(oldFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old file still there after the update: %v", err)
	}
}
