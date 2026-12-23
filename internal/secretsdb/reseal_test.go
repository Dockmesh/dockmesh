package secretsdb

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
	"io/fs"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/globalenv"
	"github.com/dockmesh/dockmesh/internal/ldapauth"
	"github.com/dockmesh/dockmesh/internal/oauth2auth"
	"github.com/dockmesh/dockmesh/internal/oidc"
	"github.com/dockmesh/dockmesh/internal/registries"
	"github.com/dockmesh/dockmesh/internal/saml"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmobjects"
)

// rotateEnv is an install with one secret of every kind, stored through the
// services that own them.
type rotateEnv struct {
	t         *testing.T
	keyPath   string
	db        *sql.DB
	sec       *secrets.Service
	stacks    *stacks.Manager
	samlKey   string
	stacksDir string
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func newRotateEnv(t *testing.T) *rotateEnv {
	t.Helper()
	dir := t.TempDir()
	e := &rotateEnv{t: t, keyPath: filepath.Join(dir, "key"), stacksDir: filepath.Join(dir, "stacks")}
	e.db = must(dbtest.Open(filepath.Join(dir, "test.db")))(t)
	t.Cleanup(func() { e.db.Close() })
	e.sec = must(secrets.New(e.keyPath, true))(t)
	e.stacks = must(stacks.NewManager(e.stacksDir, e.sec))(t)
	t.Cleanup(func() { e.stacks.Close() })
	for _, name := range []string{"app", "web"} {
		must(e.stacks.Create(name, "services: {}\n", "TOKEN="+name))(t)
	}

	ctx := context.Background()
	must(targets.NewTargetStore(e.db, e.sec).Create(ctx, targets.TargetInput{Name: "s3", Type: "s3",
		Config: map[string]any{"endpoint": "e", "bucket": "b", "access_key": "a", "secret_key": "s3-secret"}}))(t)
	jobTarget := must(targets.SealConfig(e.sec, map[string]any{"host": "h", "password": "job-secret"}))(t)
	must(e.db.Exec(`INSERT INTO backup_jobs (name, target_type, target_config, sources) VALUES ('j', 'sftp', ?, '[]')`, jobTarget))(t)
	must(globalenv.NewStore(e.db, e.sec).Create(ctx, globalenv.VarInput{Key: "TOKEN", Value: "env-secret", Encrypted: true}))(t)
	must(globalenv.NewStore(e.db, e.sec).Create(ctx, globalenv.VarInput{Key: "PLAIN", Value: "p"}))(t)
	must(registries.New(e.db, e.sec).Create(ctx, registries.Input{Name: "r", URL: "registry.example.com", Username: "u", Password: "registry-secret"}))(t)
	dnsSecret := must(e.sec.Encrypt([]byte(`{"api_token":"dns-secret"}`)))(t)
	must(e.db.Exec(`INSERT INTO proxy_dns_providers (name, provider, secret) VALUES ('cf', 'cloudflare', ?)`, dnsSecret))(t)
	certKey := must(e.sec.Encrypt([]byte("cert-key-secret")))(t)
	must(e.db.Exec(`INSERT INTO proxy_certificates (name, certificate, private_key) VALUES ('c', '', ?)`, certKey))(t)
	namingKey := must(e.sec.SealString("naming-key-secret"))(t)
	must(e.db.Exec(`INSERT INTO settings (key, value) VALUES ('swarm_secret_naming_key', ?)`, namingKey))(t)
	must(e.db.Exec(`INSERT INTO clusters (id, name, origin_host) VALUES ('c1', 'c1', 'local')`))(t)
	must(swarmobjects.NewStore(e.db, e.sec).Create(ctx, "c1", swarmobjects.KindSecret, "tok", "", []byte("swarm-secret")))(t)

	authSvc := auth.NewService(e.db, []byte(strings.Repeat("k", 32)))
	must(oidc.NewService(e.db, authSvc, e.sec, "").CreateProvider(ctx, oidc.ProviderInput{Slug: "oidc", DisplayName: "o", IssuerURL: "https://idp.example.com", ClientID: "c", ClientSecret: "oidc-secret"}))(t)
	must(oauth2auth.NewService(e.db, authSvc, e.sec, "").CreateProvider(ctx, oauth2auth.ProviderInput{Slug: "oauth2", DisplayName: "o", AuthorizationURL: "https://idp.example.com/a",
		TokenURL: "https://idp.example.com/t", UserinfoURL: "https://idp.example.com/u", ClientID: "c", ClientSecret: "oauth2-secret"}))(t)
	must(ldapauth.NewService(e.db, authSvc, e.sec).CreateProvider(ctx, ldapauth.ProviderInput{Slug: "ldap", DisplayName: "l", Host: "ldap.example.com", Port: 636, TLSMode: "tls",
		BindDN: "cn=svc", BindPassword: "ldap-secret", UserSearchBase: "dc=example", UserSearchFilter: "(uid=%s)"}))(t)
	cert, key := certAndKey(t)
	e.samlKey = key
	pemBoth := cert + key
	must(saml.NewService(e.db, authSvc, e.sec, "").CreateProvider(ctx, saml.ProviderInput{Slug: "saml", DisplayName: "s", IdPMetadataXML: idpMetadata(cert), EncryptionCertPEM: &pemBoth}))(t)

	git := gitsource.New(e.db, e.sec, e.stacks, filepath.Join(dir, "git"), nil)
	must(git.Configure(ctx, "app", gitsource.Input{RepoURL: "https://git.example.com/app.git", AuthKind: "http", Username: "u", Password: "git-secret", WebhookSecret: "webhook-secret-1234"}))(t)
	must(git.Configure(ctx, "web", gitsource.Input{RepoURL: "git@git.example.com:web.git", AuthKind: "ssh", SSHKey: "ssh-secret"}))(t)
	return e
}

func certAndKey(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key := must(rsa.GenerateKey(rand.Reader, 2048))(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "t"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der := must(x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key))(t)
	pkcs8 := must(x509.MarshalPKCS8PrivateKey(key))(t)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
}

func idpMetadata(certPEM string) string {
	block, _ := pem.Decode([]byte(certPEM))
	return fmt.Sprintf(`<EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example.com"><IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><KeyDescriptor use="signing"><KeyInfo xmlns="http://www.w3.org/2000/09/xmldsig#"><X509Data><X509Certificate>%s</X509Certificate></X509Data></KeyInfo></KeyDescriptor><SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.example.com/sso"/></IDPSSODescriptor></EntityDescriptor>`,
		base64.StdEncoding.EncodeToString(block.Bytes))
}

// want is every secret newRotateEnv stored.
func (e *rotateEnv) want() []string {
	return []string{"env-secret", "git-secret", "webhook-secret-1234", "job-secret", "ldap-secret", "oauth2-secret", "oidc-secret",
		"registry-secret", "s3-secret", "ssh-secret", e.samlKey, `{"api_token":"dns-secret"}`, "cert-key-secret", "naming-key-secret", base64.StdEncoding.EncodeToString([]byte("swarm-secret")), "TOKEN=app", "TOKEN=web"}
}

var base64Run = regexp.MustCompile(`[A-Za-z0-9+/]{40,}={0,2}`)

// openAll looks for ciphertexts in every column of every table and in the
// stack directories, knowing nothing about who stored them, and returns the
// secrets sec opens and the places of those it doesn't.
func (e *rotateEnv) openAll(sec *secrets.Service) (opened, closed []string) {
	e.t.Helper()
	try := func(where string, value []byte) {
		cts := [][]byte{value}
		for _, m := range base64Run.FindAll(value, -1) {
			if ct, err := base64.StdEncoding.DecodeString(string(m)); err == nil {
				cts = append(cts, ct)
			}
		}
		for _, ct := range cts {
			if !secrets.IsCiphertext(ct) {
				continue
			}
			plain, err := sec.Decrypt(ct)
			if err != nil {
				closed = append(closed, where)
				continue
			}
			opened = append(opened, string(plain))
		}
	}
	cols := must(e.db.Query(`SELECT m.name, c.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table'`))(e.t)
	type col struct{ table, column string }
	var all []col
	for cols.Next() {
		var c col
		if err := cols.Scan(&c.table, &c.column); err != nil {
			e.t.Fatal(err)
		}
		all = append(all, c)
	}
	cols.Close()
	for _, c := range all {
		rows := must(e.db.Query(fmt.Sprintf(`SELECT CAST(%q AS BLOB) FROM %q WHERE %q IS NOT NULL`, c.column, c.table, c.column)))(e.t)
		for rows.Next() {
			var v []byte
			if err := rows.Scan(&v); err != nil {
				e.t.Fatal(err)
			}
			try(c.table+"."+c.column, v)
		}
		rows.Close()
	}
	for _, name := range []string{"app", "web"} {
		try(name+"/.env.age", must(os.ReadFile(filepath.Join(e.stacksDir, name, ".env.age")))(e.t))
	}
	slices.Sort(opened)
	return opened, closed
}

func (e *rotateEnv) wantOpen(sec *secrets.Service) {
	e.t.Helper()
	opened, closed := e.openAll(sec)
	want := slices.Sorted(slices.Values(e.want()))
	if !slices.Equal(opened, want) || len(closed) != 0 {
		e.t.Fatalf("opened %q, can't open %q; want %q", opened, closed, want)
	}
}

// currentKeyOnly is the key file without the history.
func (e *rotateEnv) currentKeyOnly() *secrets.Service {
	e.t.Helper()
	path := filepath.Join(e.t.TempDir(), "key")
	if err := os.WriteFile(path, must(os.ReadFile(e.keyPath))(e.t), 0o400); err != nil {
		e.t.Fatal(err)
	}
	return must(secrets.New(path, true))(e.t)
}

func TestRotateLeavesNothingUnderThePreviousKey(t *testing.T) {
	e := newRotateEnv(t)
	before := e.currentKeyOnly()
	e.wantOpen(before)

	res, err := Rotate(context.Background(), e.sec, e.stacks, e.db)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(e.want()) - 2; res.Stacks != 2 || res.Secrets != want || len(res.Left) != 0 {
		t.Fatalf("result = %+v, want 2 stacks and %d secrets", res, want)
	}
	e.wantOpen(e.currentKeyOnly())
	e.wantOpen(e.sec)
	if opened, _ := e.openAll(before); len(opened) != 0 {
		t.Errorf("the previous key still opens %q", opened)
	}

	// The services read their secrets with the new key alone.
	ctx := context.Background()
	now := e.currentKeyOnly()
	if a, err := registries.New(e.db, now).PlaintextAuth(ctx, 1); err != nil || a.Password != "registry-secret" {
		t.Errorf("registry login = %+v, %v", a, err)
	}
	list := must(targets.NewTargetStore(e.db, now).List(ctx))(t)
	if cfg := list[0].Config.(map[string]any); cfg["secret_key"] != "s3-secret" || cfg["bucket"] != "b" {
		t.Errorf("backup target = %+v", cfg)
	}
	var plain string
	if err := e.db.QueryRow(`SELECT value FROM global_env WHERE key = 'PLAIN'`).Scan(&plain); err != nil || plain != "p" {
		t.Errorf("plain variable = %q, %v", plain, err)
	}
}

// Installs that rotated with an earlier version have secrets under keys
// from the history.
func TestRotatePicksUpKeysFromTheHistory(t *testing.T) {
	e := newRotateEnv(t)
	next := must(e.sec.RotateInMemory())(t)
	if err := e.sec.PrepareRotation(next); err != nil {
		t.Fatal(err)
	}
	must(e.sec.AdoptAndPersist(next))(t)
	if _, closed := e.openAll(e.currentKeyOnly()); len(closed) != len(e.want()) {
		t.Fatalf("setup: only %d secrets under the earlier key", len(closed))
	}
	restarted := must(secrets.New(e.keyPath, true))(t)
	must(Rotate(context.Background(), restarted, e.stacks, e.db))(t)
	e.wantOpen(e.currentKeyOnly())
}

func TestRotateFailureKeepsThePreviousKey(t *testing.T) {
	tests := []struct {
		name            string
		breakIt, repair func(*rotateEnv)
		want            string
		rolledBack      []string
	}{
		{
			name: "database kind",
			breakIt: func(e *rotateEnv) {
				must(e.db.Exec(`CREATE TRIGGER no BEFORE UPDATE ON stack_git_sources WHEN NEW.webhook_secret IS NOT OLD.webhook_secret BEGIN SELECT RAISE(ABORT, 'disk full'); END`))(e.t)
			},
			repair:     func(e *rotateEnv) { must(e.db.Exec(`DROP TRIGGER no`))(e.t) },
			want:       "Git credentials and webhook secrets",
			rolledBack: []string{"stack_git_sources.password_encrypted", "stack_git_sources.ssh_key_encrypted", "stack_git_sources.webhook_secret"},
		},
		{
			name: "stack file",
			breakIt: func(e *rotateEnv) {
				if os.Geteuid() == 0 {
					e.t.Skip("root writes everywhere")
				}
				if err := os.Chmod(filepath.Join(e.stacksDir, "web"), 0o500); err != nil {
					e.t.Fatal(err)
				}
			},
			repair: func(e *rotateEnv) {
				if err := os.Chmod(filepath.Join(e.stacksDir, "web"), 0o700); err != nil {
					e.t.Fatal(err)
				}
			},
			want:       "stack .env files",
			rolledBack: []string{"app/.env.age", "web/.env.age"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRotateEnv(t)
			tt.breakIt(e)
			recipient := e.sec.PublicRecipient()
			if _, err := Rotate(context.Background(), e.sec, e.stacks, e.db); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if e.sec.PublicRecipient() != recipient || e.currentKeyOnly().PublicRecipient() != recipient {
				t.Fatal("the key changed although the rotation failed")
			}
			e.wantOpen(e.sec)
			e.wantOpen(must(secrets.New(e.keyPath, true))(t))
			_, closed := e.openAll(e.currentKeyOnly())
			for _, place := range tt.rolledBack {
				if slices.Contains(closed, place) {
					t.Errorf("%s was changed although its kind failed", place)
				}
			}

			tt.repair(e)
			must(Rotate(context.Background(), e.sec, e.stacks, e.db))(t)
			e.wantOpen(e.currentKeyOnly())
		})
	}
}

// saveBetween stores a registry with the previous key after the first pass,
// like a request that arrives during the rotation.
type saveBetween struct {
	*rotateEnv
	old   *secrets.Service
	calls int
}

func (s *saveBetween) ReencryptAllBetween(oldSvc, newSvc *secrets.Service) (int, []string, error) {
	if s.calls++; s.calls == 2 {
		ct := must(s.old.Encrypt([]byte("late-secret")))(s.t)
		must(s.db.Exec(`INSERT INTO registries (name, url, password_encrypted) VALUES ('late', 'late.example.com', ?)`, ct))(s.t)
	}
	return s.stacks.ReencryptAllBetween(oldSvc, newSvc)
}

func TestRotateCatchesSecretsSavedMeanwhile(t *testing.T) {
	e := newRotateEnv(t)
	must(Rotate(context.Background(), e.sec, &saveBetween{rotateEnv: e, old: e.currentKeyOnly()}, e.db))(t)
	opened, closed := e.openAll(e.currentKeyOnly())
	if len(closed) != 0 || !slices.Contains(opened, "late-secret") {
		t.Fatalf("opened %q, can't open %q", opened, closed)
	}
}

func TestRotateReportsUnreadableSecrets(t *testing.T) {
	e := newRotateEnv(t)
	foreign := must(secrets.New(filepath.Join(t.TempDir(), "other"), true))(t)
	ct := must(foreign.Encrypt([]byte("x")))(t)
	must(e.db.Exec(`UPDATE registries SET password_encrypted = ?`, ct))(t)
	if err := os.WriteFile(filepath.Join(e.stacksDir, "web", ".env.age"), ct, 0o600); err != nil {
		t.Fatal(err)
	}
	res := must(Rotate(context.Background(), e.sec, e.stacks, e.db))(t)
	if want := []string{"stack web (.env.age)", "registry passwords (password_encrypted, row 1)"}; !slices.Equal(res.Left, want) {
		t.Fatalf("left = %q, want %q", res.Left, want)
	}
	if opened, _ := e.openAll(e.currentKeyOnly()); len(opened) != len(e.want())-2 {
		t.Errorf("opened %q", opened)
	}
}

// Values stored while encryption was off stay as they are.
func TestResealValueKeepsPlaintext(t *testing.T) {
	a := must(secrets.New(filepath.Join(t.TempDir(), "a"), true))(t)
	b := must(a.RotateInMemory())(t)
	for _, v := range []string{"", "secret", "age:secret", "c2VjcmV0", "age:c2VjcmV0", "-----BEGIN PRIVATE KEY-----\nx"} {
		if out, err := resealValue([]byte(v), a, b); err != nil || string(out) != v {
			t.Errorf("resealValue(%q) = %q, %v", v, out, err)
		}
	}
}

// A package that starts to encrypt with the secrets key needs an entry in
// kinds and a secret in newRotateEnv.
func TestRotateKnowsEveryPackage(t *testing.T) {
	known := map[string]bool{
		"backup/targets": true, "gitsource": true, "globalenv": true, "ldapauth": true, "oauth2auth": true,
		"oidc": true, "proxy": true, "registries": true, "saml": true, "stacks": true,
		"secrets": true, "secretsdb": true,
		"api/handlers": true, // the Swarm secret naming key in settings
		"swarmobjects": true,
		"backup":       true, // archives; they keep their key
	}
	call := regexp.MustCompile(`\.(Encrypt|SealString)\(`)
	found := map[string]bool{}
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, err := os.ReadFile(path)
		if err == nil && call.Match(b) {
			found[filepath.ToSlash(strings.TrimPrefix(filepath.Dir(path), ".."+string(filepath.Separator)))] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(found, known) {
		t.Fatalf("packages that encrypt with the secrets key: %v, known: %v; add the new column to kinds", slices.Sorted(maps.Keys(found)), slices.Sorted(maps.Keys(known)))
	}
}

// The CLI can rotate beside a running server that doesn't know its key.
func TestRotateTakesOverKeysOfAnotherProcess(t *testing.T) {
	tests := []struct {
		name string
		fail bool
	}{
		{"after a successful rotation", false},
		{"after a failed rotation", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newRotateEnv(t)
			server := e.sec
			cli := must(secrets.New(e.keyPath, true))(t)
			if tt.fail {
				must(e.db.Exec(`CREATE TRIGGER no BEFORE UPDATE ON registries BEGIN SELECT RAISE(ABORT, 'no'); END`))(t)
			}
			if _, err := Rotate(context.Background(), cli, e.stacks, e.db); (err != nil) != tt.fail {
				t.Fatalf("CLI rotation: %v", err)
			}
			if tt.fail {
				// The server's own rotation fails too, then works.
				if _, err := Rotate(context.Background(), server, e.stacks, e.db); err == nil {
					t.Fatal("rotation succeeded")
				}
				e.wantOpen(must(secrets.New(e.keyPath, true))(t))
				must(e.db.Exec(`DROP TRIGGER no`))(t)
			}
			if res := must(Rotate(context.Background(), server, e.stacks, e.db))(t); len(res.Left) != 0 {
				t.Fatalf("left = %q", res.Left)
			}
			e.wantOpen(e.currentKeyOnly())
			e.wantOpen(must(secrets.New(e.keyPath, true))(t))
		})
	}
}

func TestRotateIsExclusive(t *testing.T) {
	e := newRotateEnv(t)
	unlock := must(must(secrets.New(e.keyPath, true))(t).LockRotation())(t)
	if _, err := Rotate(context.Background(), e.sec, e.stacks, e.db); !errors.Is(err, secrets.ErrRotationRunning) {
		t.Fatalf("err = %v", err)
	}
	unlock()
	must(Rotate(context.Background(), e.sec, e.stacks, e.db))(t)
}

// A plain variable is literal text, whatever it looks like.
func TestRotateLeavesPlainVariablesAlone(t *testing.T) {
	e := newRotateEnv(t)
	looksSealed := must(e.sec.SealString("x"))(t)
	must(e.db.Exec(`UPDATE global_env SET value = ? WHERE key = 'PLAIN'`, looksSealed))(t)
	must(Rotate(context.Background(), e.sec, e.stacks, e.db))(t)
	var got string
	if err := e.db.QueryRow(`SELECT value FROM global_env WHERE key = 'PLAIN'`).Scan(&got); err != nil || got != looksSealed {
		t.Fatalf("plain variable changed: %v", err)
	}
}

// Deploys and backups read .env files while the server rotates.
func TestRotateNeverShowsHalfWrittenEnv(t *testing.T) {
	e := newRotateEnv(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 3 {
			if _, err := Rotate(context.Background(), e.sec, e.stacks, e.db); err != nil {
				t.Errorf("rotate: %v", err)
			}
		}
	}()
	for {
		if d, err := e.stacks.Get("app"); err != nil || d.Env != "TOKEN=app" {
			t.Fatalf("env = %+v, %v", d, err)
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

// A rotation that was killed leaves its temp file behind. Backups take it
// along, so its name must pass the restore's path check, and the next
// rotation clears it.
func TestRotateTempFile(t *testing.T) {
	e := newRotateEnv(t)
	name := strings.ReplaceAll(stackfiles.EnvTempPattern, "*", "123")
	if strings.Contains(name, "..") || !stackfiles.Skip(name) {
		t.Fatalf("temp file %q would break a restore or be sent to agents", name)
	}
	stale := filepath.Join(e.stacksDir, "app", name)
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	must(Rotate(context.Background(), e.sec, e.stacks, e.db))(t)
	if left := must(filepath.Glob(filepath.Join(e.stacksDir, "*", ".*tmp*")))(t); len(left) != 0 {
		t.Fatalf("left behind: %q", left)
	}
}
