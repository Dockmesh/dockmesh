package proxy

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// dnsHTTP sends the requests of Test connection.
type dnsHTTP interface {
	Do(*http.Request) (*http.Response, error)
}

// DNSTestResult is the outcome of Test connection. Warnings are shown in
// yellow: the credential works but can do more than it needs to.
type DNSTestResult struct {
	OK       bool     `json:"ok"`
	Message  string   `json:"message"`
	Warnings []string `json:"warnings"`
}

// The provider APIs Test connection talks to; tests point them at a fake.
var (
	cloudflareAPI = "https://api.cloudflare.com/client/v4"
	hetznerAPI    = "https://api.hetzner.cloud/v1"
	duckdnsAPI    = "https://www.duckdns.org"
	route53API    = "https://route53.amazonaws.com"
	googleDNSAPI  = "https://dns.googleapis.com/dns/v1"
	googleToken   = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: an endpoint URL, not a credential
	ovhAPIs       = map[string]string{
		"ovh-eu": "https://api.eu.ovhcloud.com/1.0",
		"ovh-ca": "https://api.ca.ovhcloud.com/1.0",
		"ovh-us": "https://api.us.ovhcloud.com/1.0",
	}
	ovhTokens = map[string]string{
		"ovh-eu": "https://auth.eu.ovhcloud.com/oauth2/token",
		"ovh-ca": "https://auth.ca.ovhcloud.com/oauth2/token",
		"ovh-us": "https://auth.us.ovhcloud.com/oauth2/token",
	}
)

const dnsTestTimeout = 20 * time.Second

// TestDNSProvider checks that the credentials of in reach the provider's
// API and, with a zone, that zone. With id, secret fields left empty are
// taken from the stored provider.
func (s *Service) TestDNSProvider(ctx context.Context, id int64, in DNSProviderInput) (*DNSTestResult, error) {
	have := map[string]bool{}
	merged := map[string]string{}
	if id > 0 {
		cur, err := s.dnsRow(ctx, id)
		if err != nil {
			return nil, err
		}
		if in.Provider == "" {
			in.Provider = cur.Provider
		}
		if in.Provider != cur.Provider {
			return nil, dnsErr("provider", "can't be changed")
		}
		stored, err := s.openSecrets(cur)
		if err != nil {
			return nil, err
		}
		for k, v := range stored {
			merged[k], have[k] = v, v != ""
		}
	}
	if in.Name == "" {
		in.Name = "test"
	}
	in.normalize()
	if err := in.validate(have); err != nil {
		return nil, err
	}
	for k, v := range in.Secrets {
		if v != "" {
			merged[k] = v
		}
	}
	client := s.testHTTP
	if client == nil {
		// A redirect would carry tokens in custom headers or the query
		// to wherever it points.
		client = &http.Client{Timeout: dnsTestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	ctx, cancel := context.WithTimeout(ctx, dnsTestTimeout)
	defer cancel()
	t := &dnsTester{http: client, cfg: in.Config, sec: merged, zone: in.Zone}
	var res *DNSTestResult
	var err error
	switch in.Provider {
	case "cloudflare":
		res, err = t.cloudflare(ctx)
	case "hetzner":
		res, err = t.hetzner(ctx)
	case "duckdns":
		res, err = t.duckdns(ctx)
	case "route53":
		res, err = t.route53(ctx)
	case "googleclouddns":
		res, err = t.google(ctx)
	case "ovh":
		res, err = t.ovh(ctx)
	case customDNS:
		res = s.testCustom(ctx, in)
	default:
		return nil, dnsErr("provider", "unknown provider %q", in.Provider)
	}
	if err != nil {
		res = &DNSTestResult{Message: t.redact(err.Error())}
	}
	if res.Warnings == nil {
		res.Warnings = []string{}
	}
	return res, nil
}

type dnsTester struct {
	http dnsHTTP
	cfg  map[string]string
	sec  map[string]string
	zone string
}

// redact removes every secret value from a message that may quote a
// request or a provider's answer.
func (t *dnsTester) redact(msg string) string {
	for _, v := range t.sec {
		if len(v) >= 4 {
			msg = strings.ReplaceAll(msg, v, "REDACTED")
			msg = strings.ReplaceAll(msg, url.QueryEscape(v), "REDACTED")
		}
	}
	return msg
}

// call sends req and decodes a JSON answer into out. A non-2xx answer is
// an error carrying the status and the start of the body.
func (t *dnsTester) call(req *http.Request, out any) (int, error) {
	resp, err := t.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", req.URL.Host, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return resp.StatusCode, fmt.Errorf("%s answered %d: %s", req.URL.Host, resp.StatusCode, snippet)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s: unexpected answer", req.URL.Host)
		}
	}
	return resp.StatusCode, nil
}

func newGet(ctx context.Context, u string) (*http.Request, error) {
	return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
}

func (t *dnsTester) cloudflare(ctx context.Context) (*DNSTestResult, error) {
	bearer := func(u string) (*http.Request, error) {
		req, err := newGet(ctx, u)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+t.sec["api_token"])
		}
		return req, err
	}
	req, err := bearer(cloudflareAPI + "/user/tokens/verify")
	if err != nil {
		return nil, err
	}
	var verify struct {
		Result struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"result"`
	}
	if _, err := t.call(req, &verify); err != nil {
		return nil, err
	}
	if verify.Result.Status != "active" {
		return &DNSTestResult{Message: "Cloudflare says the token is " + verify.Result.Status}, nil
	}
	res := &DNSTestResult{OK: true, Message: "The token is active."}
	if verify.Result.ID != "" && hexID(verify.Result.ID) {
		req, err := bearer(cloudflareAPI + "/user/tokens/" + verify.Result.ID)
		if err != nil {
			return nil, err
		}
		if code, err := t.call(req, nil); err == nil && code == http.StatusOK {
			res.Warnings = append(res.Warnings, "The token can read API tokens, so it has more rights than DNS editing. Create one with only Zone › DNS › Edit and Zone › Zone › Read.")
		}
	}
	req, err = bearer(cloudflareAPI + "/zones?per_page=50")
	if err != nil {
		return nil, err
	}
	var zones struct {
		Result []struct {
			Name string `json:"name"`
		} `json:"result"`
		Info struct {
			Total int `json:"total_count"`
		} `json:"result_info"`
	}
	if _, err := t.call(req, &zones); err != nil {
		if t.sec["zone_token"] == "" {
			res.Warnings = append(res.Warnings, "The token can't list zones; Caddy needs Zone › Zone › Read or a zone token.")
		}
		return res, nil
	}
	names := make([]string, 0, len(zones.Result))
	for _, z := range zones.Result {
		names = append(names, z.Name)
	}
	total := max(zones.Info.Total, len(names))
	if t.zone != "" && !slices.Contains(names, t.zone) {
		return &DNSTestResult{Message: "The token can't see the zone " + t.zone + "."}, nil
	}
	if t.zone != "" && total > 1 {
		res.Warnings = append(res.Warnings, fmt.Sprintf("The token reaches %d zones. Limit it to %s under Zone Resources.", total, t.zone))
	}
	if t.zone != "" {
		res.Message = "The token is active and can see " + t.zone + "."
	}
	return res, nil
}

func hexID(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && len(s) <= 64
}

func (t *dnsTester) hetzner(ctx context.Context) (*DNSTestResult, error) {
	u := hetznerAPI + "/zones"
	if t.zone != "" {
		u += "?name=" + url.QueryEscape(t.zone)
	}
	req, err := newGet(ctx, u)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+t.sec["api_token"])
	var zones struct {
		Zones []struct {
			Name string `json:"name"`
		} `json:"zones"`
	}
	if _, err := t.call(req, &zones); err != nil {
		return nil, err
	}
	if t.zone == "" {
		return &DNSTestResult{OK: true, Message: "The token works."}, nil
	}
	for _, z := range zones.Zones {
		if z.Name == t.zone {
			return &DNSTestResult{OK: true, Message: "The token works and can see " + t.zone + "."}, nil
		}
	}
	return &DNSTestResult{Message: "The token's project has no zone " + t.zone + "."}, nil
}

// duckdns sets an empty TXT record, which only the ACME challenge uses.
func (t *dnsTester) duckdns(ctx context.Context) (*DNSTestResult, error) {
	sub := strings.TrimSuffix(t.zone, ".duckdns.org")
	if t.zone == "" || sub == t.zone || strings.Contains(sub, ".") {
		return &DNSTestResult{Message: "Enter your DuckDNS name as the zone (name.duckdns.org) to test the token."}, nil
	}
	q := url.Values{"domains": {sub}, "token": {t.sec["api_token"]}, "txt": {""}, "clear": {"true"}}
	req, err := newGet(ctx, duckdnsAPI+"/update?"+q.Encode())
	if err != nil {
		return nil, err
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("www.duckdns.org: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	if strings.TrimSpace(string(body)) != "OK" {
		return &DNSTestResult{Message: "DuckDNS refused the token for " + t.zone + "."}, nil
	}
	return &DNSTestResult{OK: true, Message: "The token works for " + t.zone + ".",
		Warnings: []string{"DuckDNS tokens can change every name of the account; there is no narrower token."}}, nil
}

func (t *dnsTester) route53(ctx context.Context) (*DNSTestResult, error) {
	u := route53API + "/2013-04-01/hostedzonesbyname?maxitems=1"
	if t.zone != "" {
		u += "&dnsname=" + url.QueryEscape(t.zone)
	}
	if id := t.cfg["hosted_zone_id"]; id != "" {
		u = route53API + "/2013-04-01/hostedzone/" + url.PathEscape(strings.TrimPrefix(id, "/hostedzone/")) + "/rrset?maxitems=1"
	}
	req, err := newGet(ctx, u)
	if err != nil {
		return nil, err
	}
	signAWS(req, t.cfg["access_key_id"], t.sec["secret_access_key"], "us-east-1", "route53", time.Now().UTC())
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("route53.amazonaws.com: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return &DNSTestResult{Message: "Route 53 answered " + strconv.Itoa(resp.StatusCode) + ": " + t.redact(awsError(body))}, nil
	}
	if t.zone != "" && t.cfg["hosted_zone_id"] == "" && !strings.Contains(string(body), "<Name>"+t.zone+".</Name>") {
		return &DNSTestResult{Message: "The key works, but there is no hosted zone " + t.zone + "."}, nil
	}
	return &DNSTestResult{OK: true, Message: "The access key works."}, nil
}

func awsError(body []byte) string {
	s := string(body)
	if i := strings.Index(s, "<Message>"); i >= 0 {
		if j := strings.Index(s[i:], "</Message>"); j > 0 {
			return s[i+len("<Message>") : i+j]
		}
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// signAWS adds an AWS Signature Version 4 to a GET request without body.
func signAWS(req *http.Request, keyID, secret, region, service string, now time.Time) {
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	emptyHash := hex.EncodeToString(sha256Sum(nil))
	q := req.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var cq []string
	for _, k := range keys {
		for _, v := range q[k] {
			cq = append(cq, awsEscape(k)+"="+awsEscape(v))
		}
	}
	canonical := strings.Join([]string{
		http.MethodGet, req.URL.EscapedPath(), strings.Join(cq, "&"),
		"host:" + req.URL.Host + "\nx-amz-date:" + amzDate + "\n",
		"host;x-amz-date", emptyHash,
	}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sha256Sum([]byte(canonical)))
	k := hmacSum([]byte("AWS4"+secret), day)
	k = hmacSum(k, region)
	k = hmacSum(k, service)
	k = hmacSum(k, "aws4_request")
	sig := hex.EncodeToString(hmacSum(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+keyID+"/"+scope+", SignedHeaders=host;x-amz-date, Signature="+sig)
}

func awsEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func sha256Sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

func hmacSum(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// google signs in as the service account and lists the project's zones.
// The token endpoint is Google's own, whatever the key file names.
func (t *dnsTester) google(ctx context.Context) (*DNSTestResult, error) {
	var key struct {
		Email      string `json:"client_email"`
		PrivateKey string `json:"private_key"`
	}
	if err := json.Unmarshal([]byte(t.sec["gcp_application_default"]), &key); err != nil || key.Email == "" || key.PrivateKey == "" {
		return nil, errors.New("the key file has no client_email or private_key; download a JSON key of the service account")
	}
	block, _ := pem.Decode([]byte(key.PrivateKey))
	if block == nil {
		return nil, errors.New("the key file's private_key is not a PEM key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok {
		return nil, errors.New("the key file's private_key is not an RSA key")
	}
	now := time.Now().Unix()
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iss": key.Email, "scope": "https://www.googleapis.com/auth/ndev.clouddns.readwrite",
		"aud": "https://oauth2.googleapis.com/token", "iat": now, "exp": now + 600,
	})
	if err != nil {
		return nil, err
	}
	signing := header + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(nil, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return nil, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signing + "." + enc.EncodeToString(sig)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleToken, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if _, err := t.call(req, &tok); err != nil {
		return nil, err
	}
	req, err = newGet(ctx, googleDNSAPI+"/projects/"+url.PathEscape(t.cfg["gcp_project"])+"/managedZones")
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	var zones struct {
		ManagedZones []struct {
			DNSName string `json:"dnsName"`
		} `json:"managedZones"`
	}
	if _, err := t.call(req, &zones); err != nil {
		return nil, err
	}
	if t.zone == "" {
		return &DNSTestResult{OK: true, Message: "The service account works."}, nil
	}
	for _, z := range zones.ManagedZones {
		if strings.TrimSuffix(z.DNSName, ".") == t.zone {
			return &DNSTestResult{OK: true, Message: "The service account works and can see " + t.zone + "."}, nil
		}
	}
	return &DNSTestResult{Message: "The project has no managed zone " + t.zone + "."}, nil
}

// ovh signs in with the service account and looks for the zone. The
// application key method signs requests with SHA-1 over the secret, which
// Dockmesh doesn't compute, so for it only the endpoint is checked.
func (t *dnsTester) ovh(ctx context.Context) (*DNSTestResult, error) {
	kind, _ := dnsKind("ovh")
	api := ovhAPIs[t.cfg["endpoint"]]
	if kind.method(t.cfg) != ovhOAuth2 {
		req, err := newGet(ctx, api+"/auth/time")
		if err != nil {
			return nil, err
		}
		var ts int64
		if _, err := t.call(req, &ts); err != nil {
			return nil, err
		}
		return &DNSTestResult{Message: "The OVHcloud endpoint answers. An application key can't be tested from Dockmesh; Caddy reports a wrong key under Activity when it requests the certificate. A service account can be tested."}, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "scope": {"all"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ovhTokens[t.cfg["endpoint"]], strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(t.cfg["client_id"]), url.QueryEscape(t.sec["client_secret"]))
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if code, err := t.call(req, &tok); err != nil {
		if code == http.StatusBadRequest || code == http.StatusUnauthorized {
			return &DNSTestResult{Message: "OVHcloud refused the client ID or secret."}, nil
		}
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, errors.New("OVHcloud returned no access token")
	}
	bearer := func(u string) (*http.Request, error) {
		req, err := newGet(ctx, u)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
		}
		return req, err
	}
	res := &DNSTestResult{OK: true, Message: "The service account works."}
	if t.zone != "" {
		req, err := bearer(api + "/domain/zone/" + url.PathEscape(t.zone))
		if err != nil {
			return nil, err
		}
		if code, err := t.call(req, nil); err != nil {
			if code == http.StatusForbidden || code == http.StatusNotFound {
				return &DNSTestResult{Message: "The service account can't see the zone " + t.zone + "; check that its IAM policy names the zone."}, nil
			}
			return nil, err
		}
		res.Message = "The service account works and can see " + t.zone + "."
		req, err = bearer(api + "/domain/zone")
		if err != nil {
			return nil, err
		}
		var zones []string
		if _, err := t.call(req, &zones); err == nil && len(zones) > 1 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("The service account reaches %d zones. Limit its IAM policy to %s.", len(zones), t.zone))
		}
	}
	req, err = bearer(api + "/me")
	if err != nil {
		return nil, err
	}
	if code, err := t.call(req, nil); err == nil && code == http.StatusOK {
		res.Warnings = append(res.Warnings, "The service account can read your OVHcloud account, so it has more rights than DNS editing. Limit its IAM policy to the zone's DNS actions.")
	}
	return res, nil
}

// testCustom can't talk to an unknown provider's API; it checks that the
// running proxy has the module.
func (s *Service) testCustom(ctx context.Context, in DNSProviderInput) *DNSTestResult {
	if !s.imageOverride.Load() {
		return &DNSTestResult{Message: ErrDNSNeedsCustomImage.Error()}
	}
	mods, err := s.proxyModules(ctx)
	switch {
	case errors.Is(err, errModulesUnknown):
		return &DNSTestResult{Message: "The proxy isn't running, so its modules can't be checked. Credentials of other providers can't be tested from Dockmesh."}
	case err != nil:
		return &DNSTestResult{Message: err.Error()}
	}
	if _, ok := mods["dns.providers."+in.Config["module"]]; !ok {
		return &DNSTestResult{Message: "The proxy image has no module dns.providers." + in.Config["module"] + "; build the image with it."}
	}
	return &DNSTestResult{OK: true, Message: "The proxy image has dns.providers." + in.Config["module"] + ". Credentials of other providers can't be tested from Dockmesh; Caddy reports a wrong one under Activity when it requests the certificate."}
}
