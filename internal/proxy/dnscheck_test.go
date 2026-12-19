package proxy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeAPI serves handlers by path and points the provider URL at itself.
func fakeAPI(t *testing.T, target *string, routes map[string]http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	old := *target
	*target = srv.URL
	t.Cleanup(func() { *target = old; srv.Close() })
}

func bearer(token string, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, `{"success":false,"errors":[{"message":"Invalid API Token"}]}`, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(body))
	}
}

func TestDNSTestCloudflare(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		token     string
		zone      string
		canTokens bool
		wantOK    bool
		wantMsg   string
		wantWarn  []string
	}{
		{"scoped token", "good", "example.com", false, true, "can see example.com", nil},
		{"token reads tokens and more zones", "good", "example.com", true, true, "", []string{"read API tokens", "reaches 3 zones"}},
		{"zone not visible", "good", "other.com", false, false, "can't see the zone other.com", nil},
		{"wrong token", "bad", "example.com", false, false, "401", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			zones := `{"result":[{"name":"example.com"}],"result_info":{"total_count":1}}`
			if tt.canTokens {
				zones = `{"result":[{"name":"example.com"},{"name":"a.com"},{"name":"b.com"}],"result_info":{"total_count":3}}`
			}
			routes := map[string]http.HandlerFunc{
				"/user/tokens/verify": bearer(cfTok("good"), `{"result":{"id":"abc123","status":"active"}}`),
				"/zones":              bearer(cfTok("good"), zones),
			}
			if tt.canTokens {
				routes["/user/tokens/abc123"] = bearer(cfTok("good"), `{"result":{}}`)
			}
			fakeAPI(t, &cloudflareAPI, routes)
			s, _ := dnsService(t)
			in := cloudflareInput(tt.token)
			in.Zone = tt.zone
			res, err := s.TestDNSProvider(ctx, 0, in)
			if err != nil {
				t.Fatal(err)
			}
			if res.OK != tt.wantOK || !strings.Contains(res.Message, tt.wantMsg) || len(res.Warnings) != len(tt.wantWarn) {
				t.Fatalf("result = %+v", res)
			}
			for i, w := range tt.wantWarn {
				if !strings.Contains(res.Warnings[i], w) {
					t.Errorf("warning %d = %q, want %q", i, res.Warnings[i], w)
				}
			}
			if strings.Contains(res.Message, tt.token+"x") {
				t.Fatal("message shows the token")
			}
		})
	}
}

// A stored provider is tested with its stored token when none is typed.
func TestDNSTestUsesStoredSecret(t *testing.T) {
	ctx := context.Background()
	fakeAPI(t, &hetznerAPI, map[string]http.HandlerFunc{
		"/zones": bearer("stored-token", `{"zones":[{"name":"example.com"}]}`),
	})
	s, _ := dnsService(t)
	p, err := s.CreateDNSProvider(ctx, DNSProviderInput{Name: "h", Provider: "hetzner", Secrets: map[string]string{"api_token": "stored-token"}}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.TestDNSProvider(ctx, p.ID, DNSProviderInput{Zone: "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("result = %+v", res)
	}
	res, err = s.TestDNSProvider(ctx, p.ID, DNSProviderInput{Zone: "missing.com"})
	if err != nil || res.OK {
		t.Fatalf("missing zone: %+v, %v", res, err)
	}
}

func TestDNSTestRedactsSecrets(t *testing.T) {
	ctx := context.Background()
	fakeAPI(t, &hetznerAPI, map[string]http.HandlerFunc{
		"/zones": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "token "+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")+" is unknown", http.StatusUnauthorized)
		},
	})
	s, _ := dnsService(t)
	res, err := s.TestDNSProvider(ctx, 0, DNSProviderInput{Provider: "hetzner", Secrets: map[string]string{"api_token": "leaky-token-123"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || strings.Contains(res.Message, "leaky-token-123") || !strings.Contains(res.Message, "REDACTED") {
		t.Fatalf("result = %+v", res)
	}
}

func TestDNSTestOVHRules(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/time":
			_, _ = w.Write([]byte("1700000000"))
		case "/auth/currentCredential":
			if r.Header.Get("X-Ovh-Consumer") != "ck" || !strings.HasPrefix(r.Header.Get("X-Ovh-Signature"), "$1$") {
				http.Error(w, "unsigned", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"status":"validated","rules":[{"method":"GET","path":"/domain/zone/example.com/*"},{"method":"GET","path":"/me"}]}`))
		case "/domain/zone/example.com":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := ovhAPIs["ovh-eu"]
	ovhAPIs["ovh-eu"] = srv.URL
	defer func() { ovhAPIs["ovh-eu"] = old }()
	s, _ := dnsService(t)
	res, err := s.TestDNSProvider(ctx, 0, DNSProviderInput{Provider: "ovh", Zone: "example.com",
		Config:  map[string]string{"endpoint": "ovh-eu", "application_key": "ak"},
		Secrets: map[string]string{"application_secret": "as", "consumer_key": "ck"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "GET /me") {
		t.Fatalf("result = %+v", res)
	}
}

func TestDNSTestDuckDNS(t *testing.T) {
	ctx := context.Background()
	var got string
	fakeAPI(t, &duckdnsAPI, map[string]http.HandlerFunc{
		"/update": func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.RawQuery
			if r.URL.Query().Get("token") == "00000000-0000-4000-8000-000000000000" {
				_, _ = w.Write([]byte("OK"))
				return
			}
			_, _ = w.Write([]byte("KO"))
		},
	})
	s, _ := dnsService(t)
	in := DNSProviderInput{Provider: "duckdns", Zone: "myhome.duckdns.org", Secrets: map[string]string{"api_token": "00000000-0000-4000-8000-000000000000"}}
	res, err := s.TestDNSProvider(ctx, 0, in)
	if err != nil || !res.OK {
		t.Fatalf("result = %+v, %v", res, err)
	}
	// Only the TXT record is touched, never the address.
	if !strings.Contains(got, "clear=true") || !strings.Contains(got, "domains=myhome") || strings.Contains(got, "ip=") {
		t.Fatalf("query = %s", got)
	}
	in.Zone = ""
	if res, _ := s.TestDNSProvider(ctx, 0, in); res.OK {
		t.Fatalf("test without a name = %+v", res)
	}
}

func TestDNSTestGoogle(t *testing.T) {
	ctx := context.Background()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyFile, _ := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "dns@proj.iam.gserviceaccount.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":    "https://attacker.example.com/token",
	})
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil || r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || strings.Count(r.Form.Get("assertion"), ".") != 2 {
			http.Error(w, "bad grant", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"at-1"}`))
	}))
	defer tokenSrv.Close()
	oldTok := googleToken
	googleToken = tokenSrv.URL
	defer func() { googleToken = oldTok }()
	fakeAPI(t, &googleDNSAPI, map[string]http.HandlerFunc{
		"/projects/proj/managedZones": bearer("at-1", `{"managedZones":[{"dnsName":"example.com."}]}`),
	})
	s, _ := dnsService(t)
	res, err := s.TestDNSProvider(ctx, 0, DNSProviderInput{Provider: "googleclouddns", Zone: "example.com",
		Config: map[string]string{"gcp_project": "proj"}, Secrets: map[string]string{"gcp_application_default": string(keyFile)}})
	if err != nil || !res.OK {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

func TestDNSTestRoute53(t *testing.T) {
	ctx := context.Background()
	fakeAPI(t, &route53API, map[string]http.HandlerFunc{
		"/2013-04-01/hostedzonesbyname": func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKID/") || !strings.Contains(auth, "/us-east-1/route53/aws4_request") || r.Header.Get("X-Amz-Date") == "" {
				http.Error(w, "<ErrorResponse><Error><Message>bad signature</Message></Error></ErrorResponse>", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`<ListHostedZonesByNameResponse><HostedZones><HostedZone><Name>example.com.</Name></HostedZone></HostedZones></ListHostedZonesByNameResponse>`))
		},
	})
	s, _ := dnsService(t)
	in := DNSProviderInput{Provider: "route53", Zone: "example.com", Config: map[string]string{"access_key_id": "AKID"}, Secrets: map[string]string{"secret_access_key": "sk"}}
	if res, err := s.TestDNSProvider(ctx, 0, in); err != nil || !res.OK {
		t.Fatalf("result = %+v, %v", res, err)
	}
	in.Zone = "other.com"
	if res, _ := s.TestDNSProvider(ctx, 0, in); res.OK {
		t.Fatalf("missing zone = %+v", res)
	}
}

// Vectors get-vanilla and get-vanilla-query-order-key-case of AWS's
// Signature Version 4 test suite.
func TestSignAWSKnownVectors(t *testing.T) {
	for _, tc := range []struct{ url, sig string }{
		{"https://example.amazonaws.com/", "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{"https://example.amazonaws.com/?Param2=value2&Param1=value1", "b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500"},
	} {
		req, _ := http.NewRequest(http.MethodGet, tc.url, nil)
		signAWS(req, "AKIDEXAMPLE", "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "us-east-1", "service", time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC))
		want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=" + tc.sig
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("%s: authorization = %s", tc.url, got)
		}
	}
}
