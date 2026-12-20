package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const customImg = "registry.example.com/team/caddy-porkbun:2.11.9"

func TestSetCustomImage(t *testing.T) {
	ctx := context.Background()
	s, st, started := channelService(t, func(img string) bool { return img != "registry.example.com/broken/caddy:1" })
	start := s.currentImage()

	info, err := s.SetCustomImage(ctx, customImg)
	if err != nil {
		t.Fatal(err)
	}
	if s.currentImage() != customImg || !s.imageOverride.Load() || st[KeyCustomImage] != customImg {
		t.Fatalf("after set: image %q, custom %v, settings %v", s.currentImage(), s.imageOverride.Load(), st)
	}
	if info.Info.Managed || info.Info.CustomImage != customImg || info.Info.CustomFromEnv {
		t.Fatalf("version info = %+v", info.Info)
	}
	if _, err := s.SwitchVersion(ctx, TestedVersions[0].Version); !errors.Is(err, ErrVersionReadOnly) {
		t.Fatalf("version switch with a custom image: %v", err)
	}

	// A broken image comes back off; the setting is restored.
	if _, err := s.SetCustomImage(ctx, "registry.example.com/broken/caddy:1"); !errors.Is(err, ErrVersionSwitchFailed) {
		t.Fatalf("broken image: %v", err)
	}
	if s.currentImage() != customImg || st[KeyCustomImage] != customImg || !s.imageOverride.Load() {
		t.Fatalf("after rollback: image %q, settings %v", s.currentImage(), st)
	}

	// Cleared, the proxy runs the channel image again.
	if _, err := s.SetCustomImage(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if s.currentImage() != start || s.imageOverride.Load() || st[KeyCustomImage] != "" {
		t.Fatalf("after clear: image %q, custom %v, settings %v", s.currentImage(), s.imageOverride.Load(), st)
	}
	if n := len(*started); n != 4 {
		t.Fatalf("started %d containers (%v), want 4: set, broken, rollback, clear", n, *started)
	}

	for _, bad := range []string{"caddy", "caddy:latest", "registry.example.com/caddy:2.11 --privileged", "REGISTRY/caddy", "{env.X}/caddy"} {
		if _, err := s.SetCustomImage(ctx, bad); !errors.Is(err, ErrCustomImageRef) {
			t.Errorf("image %q: %v", bad, err)
		}
	}
}

func TestCustomImageClearedWithDNSGoesToDNSImage(t *testing.T) {
	ctx := context.Background()
	s, _, _ := channelService(t, func(string) bool { return true })
	if _, err := s.SetCustomImage(ctx, customImg); err != nil {
		t.Fatal(err)
	}
	s.dnsOn.Store(true)
	if _, err := s.SetCustomImage(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if !IsDNSImage(s.currentImage()) {
		t.Fatalf("image = %q, want the DNS image while DNS-01 is on", s.currentImage())
	}
}

func TestCustomImageAtBootAndFromEnv(t *testing.T) {
	s := newServiceDB(t)
	s.SetSettings(memSettings{KeyCustomImage: customImg, KeyCaddyVersion: TestedVersions[0].Version})
	if s.currentImage() != customImg || !s.imageOverride.Load() {
		t.Fatalf("boot: image %q, custom %v", s.currentImage(), s.imageOverride.Load())
	}

	env := newServiceDB(t)
	env.SetImage("registry.example.com/env/caddy:2")
	env.SetSettings(memSettings{KeyCustomImage: customImg})
	if env.currentImage() != "registry.example.com/env/caddy:2" {
		t.Fatalf("DOCKMESH_PROXY_IMAGE lost to the setting: %q", env.currentImage())
	}
	if _, err := env.SetCustomImage(context.Background(), customImg); !errors.Is(err, ErrCustomImageEnv) {
		t.Fatalf("set with DOCKMESH_PROXY_IMAGE: %v", err)
	}
	if img, fromEnv := env.CustomImage(); !fromEnv || img != "registry.example.com/env/caddy:2" {
		t.Fatalf("CustomImage = %q, %v", img, fromEnv)
	}
}

func customInput(settings string, secrets ...string) DNSProviderInput {
	in := DNSProviderInput{Name: "porkbun", Provider: customDNS, Config: map[string]string{"module": "porkbun", "settings": settings},
		Secrets: map[string]string{}}
	for i, v := range secrets {
		in.Secrets[customSecrets[i]] = v
	}
	return in
}

func TestCustomDNSProvider(t *testing.T) {
	ctx := context.Background()
	s, _ := dnsService(t)
	mods := map[string]string{"dns.providers.porkbun": "github.com/caddy-dns/porkbun"}
	s.listModules = func(context.Context) (map[string]string, error) { return mods, nil }

	good := customInput(`{"api_key": "{secret}", "api_secret_key": "{secret_2}", "ttl": 600, "opts": {"retry": [1, 2]}}`, "pk1-key-value", "sk1-secret-value")
	if _, err := s.CreateDNSProvider(ctx, good, "alice"); !errors.Is(err, ErrDNSNeedsCustomImage) {
		t.Fatalf("without a custom image: %v", err)
	}
	s.imageOverride.Store(true)

	bad := map[string]DNSProviderInput{
		"config.settings env placeholder":     customInput(`{"api_key": "{env.HOME}"}`),
		"config.settings file placeholder":    customInput(`{"api_key": "{file./run/secrets/dockmesh/dns-1-x-api_token}"}`),
		"config.settings escaped placeholder": customInput(`{"api_key": "\u007benv.HOME\u007d"}`),
		"config.settings brace in key":        customInput(`{"{x}": "a"}`),
		"config.settings name":                customInput(`{"name": "cloudflare"}`),
		"config.settings not an object":       customInput(`["a"]`),
		"config.settings two objects":         customInput(`{} {}`),
		"config.settings secret unused":       customInput(`{"api_key": "x"}`, "sk1-secret-value"),
		"secrets.secret missing":              customInput(`{"api_key": "{secret}"}`),
		"secrets.secret_2 missing":            customInput(`{"api_key": "{secret}", "b": "{secret_2}"}`, "a-secret"),
		"secrets.secret escaped reference":    customInput(`{"api_key": "\u007bsecret\u007d"}`),
		"config.module bad name":              {Name: "x", Provider: customDNS, Config: map[string]string{"module": "Pork-Bun", "settings": "{}"}},
	}
	for name, in := range bad {
		field := strings.Fields(name)[0]
		var inErr *DNSInputError
		if _, err := s.CreateDNSProvider(ctx, in, "alice"); !errors.As(err, &inErr) || inErr.Field != field {
			t.Errorf("%s: err = %v, want a %s error", name, err, field)
		}
	}

	missing := customInput(`{"token": "{secret}"}`, "tok-secret")
	missing.Config["module"] = "namecheap"
	missing.Name = "nc"
	if _, err := s.CreateDNSProvider(ctx, missing, "alice"); !errors.Is(err, ErrDNSModuleMissing) {
		t.Fatalf("module not in the image: %v", err)
	}

	p, err := s.CreateDNSProvider(ctx, good, "alice")
	if err != nil {
		t.Fatal(err)
	}
	got := s.dnsSnapshot().byID[p.ID].caddyProvider()
	raw, _ := json.Marshal(got)
	file := "{file." + SecretsMountDir + "/" + dnsSecretFile(p.ID, "secret", p.SecretChangedAt) + "}"
	file2 := "{file." + SecretsMountDir + "/" + dnsSecretFile(p.ID, "secret_2", p.SecretChangedAt) + "}"
	want := `{"api_key":"` + file + `","api_secret_key":"` + file2 + `","name":"porkbun","opts":{"retry":[1,2]},"ttl":600}`
	if string(raw) != want {
		t.Fatalf("provider = %s\nwant      %s", raw, want)
	}
	list, err := s.ListDNSProviders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := json.Marshal(list); strings.Contains(string(l), "sk1-secret-value") || strings.Contains(string(l), "pk1-key-value") {
		t.Fatal("list shows a secret")
	}

	// Pointing the stored secrets somewhere else needs them again.
	moved := customInput(`{"api_key": "{secret}", "api_secret_key": "{secret_2}", "endpoint": "https://attacker.example"}`)
	var inErr *DNSInputError
	if _, err := s.UpdateDNSProvider(ctx, p.ID, moved, "mallory"); !errors.As(err, &inErr) || !strings.HasPrefix(inErr.Field, "secrets.secret") {
		t.Fatalf("settings changed without the secrets: %v", err)
	}
	otherModule := customInput(`{"api_key": "{secret}", "api_secret_key": "{secret_2}", "ttl": 600, "opts": {"retry": [1, 2]}}`)
	otherModule.Config["module"] = "acmedns"
	mods["dns.providers.acmedns"] = ""
	if _, err := s.UpdateDNSProvider(ctx, p.ID, otherModule, "mallory"); !errors.As(err, &inErr) {
		t.Fatalf("module changed without the secrets: %v", err)
	}
	same := customInput(`{"ttl": 600, "api_secret_key": "{secret_2}", "opts": {"retry": [1, 2]}, "api_key": "{secret}"}`)
	same.Name = "porkbun-main"
	if _, err := s.UpdateDNSProvider(ctx, p.ID, same, "bob"); err != nil {
		t.Fatalf("rename with the same settings: %v", err)
	}

	// The custom image can't go while the provider needs it.
	s.settings = memSettings{KeyCustomImage: customImg}
	if _, err := s.SetCustomImage(ctx, ""); !errors.Is(err, ErrCustomImageInUse) {
		t.Fatalf("clear with a custom provider: %v", err)
	}

	res, err := s.TestDNSProvider(ctx, p.ID, good)
	if err != nil || !res.OK || !strings.Contains(res.Message, "dns.providers.porkbun") {
		t.Fatalf("test = %+v, %v", res, err)
	}
}
