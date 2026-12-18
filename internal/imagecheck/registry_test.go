package imagecheck

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRegistry serves one repository behind a token service that wants
// user/secret; methods records the authorized manifest requests.
type fakeRegistry struct {
	mu       sync.Mutex
	methods  []string
	status   int
	retry    string
	inflight atomic.Int32
	peak     atomic.Int32
	hold     chan struct{}
}

// idxDigest names the image index the fake registry publishes.
const idxDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

const indexBody = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[
 {"digest":"sha256:amd","platform":{"os":"linux","architecture":"amd64"}},
 {"digest":"sha256:arm","platform":{"os":"linux","architecture":"arm","variant":"v7"}},
 {"digest":"sha256:a64","platform":{"os":"linux","architecture":"arm64"}},
 {"digest":"sha256:att","platform":{"os":"unknown","architecture":"unknown"}}]}`

func (f *fakeRegistry) handler(srv **httptest.Server) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "user" || p != "secret" || r.URL.Query().Get("scope") != "repository:team/app:pull" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "tok"})
	})
	mux.HandleFunc("/v2/team/app/tags/list", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+(*srv).URL+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.methods = append(f.methods, r.Method+" tags "+r.URL.RawQuery)
		f.mu.Unlock()
		switch r.URL.Query().Get("last") {
		case "":
			w.Header().Set("Link", `</v2/team/app/tags/list?last=1.1&n=1000>; rel="next"`)
			_, _ = w.Write([]byte(`{"name":"team/app","tags":["1.0","1.1"]}`))
		case "1.1":
			w.Header().Set("Link", `<https://elsewhere.example/v2/team/app/tags/list?last=2.0>; rel="next"`)
			_, _ = w.Write([]byte(`{"name":"team/app","tags":["2.0"]}`))
		}
	})
	mux.HandleFunc("/v2/team/app/manifests/", func(w http.ResponseWriter, r *http.Request) {
		n := f.inflight.Add(1)
		defer f.inflight.Add(-1)
		for {
			p := f.peak.Load()
			if n <= p || f.peak.CompareAndSwap(p, n) {
				break
			}
		}
		if f.hold != nil {
			<-f.hold
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+(*srv).URL+`/token",service="fake"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.methods = append(f.methods, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/v2/team/app/manifests/"))
		status, retry := f.status, f.retry
		f.mu.Unlock()
		if status != 0 {
			if retry != "" {
				w.Header().Set("Retry-After", retry)
			}
			w.WriteHeader(status)
			return
		}
		ref := strings.TrimPrefix(r.URL.Path, "/v2/team/app/manifests/")
		w.Header().Set("Content-Type", mediaOCIIndex)
		w.Header().Set("Docker-Content-Digest", idxDigest)
		if r.Method == http.MethodGet && ref == idxDigest {
			_, _ = w.Write([]byte(indexBody))
		}
	})
	return mux
}

func newTestClient(t *testing.T, f *fakeRegistry) (*Client, string) {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(f.handler(&srv))
	t.Cleanup(srv.Close)
	c := NewClient()
	c.http = srv.Client()
	c.jitter = 0
	host := strings.TrimPrefix(srv.URL, "https://")
	return c, host + "/team/app:1"
}

func authBlob(pass string) string {
	b, _ := json.Marshal(map[string]string{"username": "user", "password": pass})
	return base64.URLEncoding.EncodeToString(b)
}

func TestHeadWithToken(t *testing.T) {
	f := &fakeRegistry{}
	c, ref := newTestClient(t, f)
	m, err := c.Head(context.Background(), ref, authBlob("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Digest != idxDigest || !m.IsIndex() {
		t.Errorf("manifest = %+v", m)
	}
	for _, x := range f.methods {
		if !strings.HasPrefix(x, "HEAD ") {
			t.Errorf("tag lookup sent %s, want HEAD only", x)
		}
	}
	if _, err := c.Head(context.Background(), ref, authBlob("wrong")); !errors.Is(err, ErrDenied) {
		t.Errorf("wrong password: %v", err)
	}
	if _, err := c.Head(context.Background(), ref, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("anonymous: %v", err)
	}
}

func TestPlatforms(t *testing.T) {
	f := &fakeRegistry{}
	c, ref := newTestClient(t, f)
	auth := authBlob("secret")
	for range 2 {
		got, err := c.Platforms(context.Background(), ref, idxDigest, auth)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"linux/amd64": "sha256:amd", "linux/arm/v7": "sha256:arm", "linux/arm64/v8": "sha256:a64"}
		if len(got) != len(want) {
			t.Fatalf("platforms = %v", got)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s = %s, want %s", k, got[k], v)
			}
		}
	}
	gets := 0
	for _, x := range f.methods {
		if x == "GET "+idxDigest {
			gets++
		}
	}
	if gets != 1 {
		t.Errorf("index fetched %d times, want once", gets)
	}
}

// Tags follows the registry's next-page links on the same repository
// and stops at a link to another host.
func TestTags(t *testing.T) {
	f := &fakeRegistry{}
	c, ref := newTestClient(t, f)
	got, err := c.Tags(context.Background(), ref, authBlob("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "1.0,1.1,2.0" {
		t.Errorf("tags = %v", got)
	}
	want := []string{"GET tags n=1000", "GET tags last=1.1&n=1000"}
	if strings.Join(f.methods, "|") != strings.Join(want, "|") {
		t.Errorf("requests = %v, want %v", f.methods, want)
	}
}

func TestNextTagPage(t *testing.T) {
	tests := []struct {
		link, want string
	}{
		{`</v2/team/app/tags/list?last=b&n=50>; rel="next"`, "tags/list?last=b&n=50"},
		{`</v2/team/app/tags/list?last=b>; rel=next`, "tags/list?last=b"},
		{`</v2/team/app/tags/list?last=b>; rel="prev"`, ""},
		{`</v2/team/app/tags/list?last=a>; rel="prev", </v2/team/app/tags/list?last=z>; rel="next"`, "tags/list?last=z"},
		{`</v2/other/tags/list?last=b>; rel="next"`, ""},
		{`</v2/team/app/manifests/x>; rel="next"`, ""},
		{`<https://evil.example/v2/team/app/tags/list?last=b>; rel="next"`, ""},
		{`<//evil.example/v2/team/app/tags/list?last=b>; rel="next"`, ""},
		{``, ""},
	}
	for _, tt := range tests {
		if got := nextTagPage(tt.link, "team/app"); got != tt.want {
			t.Errorf("nextTagPage(%q) = %q, want %q", tt.link, got, tt.want)
		}
	}
}

// A 429 blocks the registry for its Retry-After; nothing is sent until
// then, and a success ends the back-off.
func TestRateLimitBackoff(t *testing.T) {
	f := &fakeRegistry{status: http.StatusTooManyRequests, retry: "120"}
	c, ref := newTestClient(t, f)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	auth := authBlob("secret")
	if _, err := c.Head(context.Background(), ref, auth); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("first: %v", err)
	}
	sent := len(f.methods)
	for range 5 {
		if _, err := c.Head(context.Background(), ref, auth); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("blocked: %v", err)
		}
	}
	if len(f.methods) != sent {
		t.Errorf("%d requests sent while blocked", len(f.methods)-sent)
	}
	now = now.Add(2*time.Minute - time.Second)
	if _, err := c.Head(context.Background(), ref, auth); !errors.Is(err, ErrRateLimited) || len(f.methods) != sent {
		t.Fatalf("before Retry-After: %v", err)
	}
	now = now.Add(2 * time.Second)
	f.mu.Lock()
	f.status = 0
	f.mu.Unlock()
	if _, err := c.Head(context.Background(), ref, auth); err != nil {
		t.Fatalf("after back-off: %v", err)
	}
	if _, ok := c.backoff[strings.Split(ref, "/")[0]]; ok {
		t.Error("back-off kept after a success")
	}
}

func TestBackoffDoubles(t *testing.T) {
	c := NewClient()
	now := time.Now()
	c.now = func() time.Time { return now }
	for _, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		c.limit("r", 0)
		if got := c.backoff["r"].wait; got != want {
			t.Errorf("wait = %v, want %v", got, want)
		}
	}
}

func TestPerRegistryConcurrency(t *testing.T) {
	f := &fakeRegistry{hold: make(chan struct{})}
	c, ref := newTestClient(t, f)
	auth := authBlob("secret")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Head(context.Background(), ref, auth)
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(f.hold)
	wg.Wait()
	if p := f.peak.Load(); p > perRegistry {
		t.Errorf("%d parallel requests, limit %d", p, perRegistry)
	}
}

func TestUnreachable(t *testing.T) {
	c := NewClient()
	c.jitter = 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := c.Head(ctx, "127.0.0.1:1/app:1", "")
	if !errors.Is(err, ErrUnreachable) {
		t.Fatalf("closed port: %v", err)
	}
	if Reason(err) != ErrUnreachable.Error() {
		t.Errorf("reason = %q", Reason(err))
	}
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	if _, err := c.Head(ctx, strings.TrimPrefix(plain.URL, "http://")+"/app:1", ""); !errors.Is(err, ErrUnreachable) {
		t.Errorf("plain HTTP registry: %v", err)
	}
}

func TestParseRef(t *testing.T) {
	tests := []struct {
		ref, host, repo, tag string
	}{
		{"nginx", "registry-1.docker.io", "library/nginx", "latest"},
		{"nginx:1.27", "registry-1.docker.io", "library/nginx", "1.27"},
		{"ghcr.io/o/app:v1", "ghcr.io", "o/app", "v1"},
		{"lan:5000/app", "lan:5000", "app", "latest"},
	}
	for _, tt := range tests {
		got, err := parseRef(tt.ref)
		if err != nil {
			t.Fatalf("%s: %v", tt.ref, err)
		}
		if got != (target{tt.host, tt.repo, tt.tag}) {
			t.Errorf("%s = %+v", tt.ref, got)
		}
	}
	if _, err := parseRef("nginx@sha256:" + strings.Repeat("a", 64)); err == nil {
		t.Error("pinned reference accepted")
	}
}

func TestParseChallenge(t *testing.T) {
	scheme, p := parseChallenge(`Bearer realm="https://auth.docker.io/token",service="registry.docker.io",scope="repository:library/nginx:pull"`)
	if scheme != "bearer" || p["realm"] != "https://auth.docker.io/token" || p["service"] != "registry.docker.io" {
		t.Errorf("%s %v", scheme, p)
	}
}

// A token realm on plain HTTP would receive the credentials unencrypted.
func TestRefusesPlainTokenRealm(t *testing.T) {
	c := NewClient()
	_, err := c.authorize(context.Background(), `Bearer realm="http://evil.example/token"`, target{host: "r", repo: "a"}, credentials{user: "u", pass: "p"})
	if err == nil || errors.Is(err, ErrUnreachable) {
		t.Errorf("plain realm: %v", err)
	}
}

func TestDecodeAuth(t *testing.T) {
	b, _ := json.Marshal(map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("u:p:x"))})
	if got := decodeAuth(base64.URLEncoding.EncodeToString(b)); got.user != "u" || got.pass != "p:x" {
		t.Errorf("auth field: %+v", got)
	}
	if got := decodeAuth("!!"); got != (credentials{}) {
		t.Errorf("garbage: %+v", got)
	}
}

// Image references come from hosts: the client must not reach the
// server's own loopback services or cloud metadata, follow a redirect to
// another host, or send Docker Hub credentials to an uppercase "host".
func TestRefusesLocalAndForeignTargets(t *testing.T) {
	c := NewClient()
	c.jitter = 0
	local := httptest.NewServer(http.NotFoundHandler())
	defer local.Close()
	for _, ref := range []string{strings.TrimPrefix(local.URL, "http://") + "/app:1", "169.254.169.254/app:1", "[::1]:5000/app:1"} {
		_, err := c.Head(context.Background(), ref, "")
		if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), errLocalAddress.Error()) {
			t.Errorf("%s: %v", ref, err)
		}
	}
	if _, err := c.Head(context.Background(), "Myreg/app:1", authBlob("secret")); err == nil || errors.Is(err, ErrUnreachable) {
		t.Errorf("uppercase registry host: %v", err)
	}
	if _, err := c.Platforms(context.Background(), "nginx:1", "sha256:x/../../_catalog", ""); err == nil {
		t.Error("malformed digest accepted")
	}

	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect followed to %s", r.URL)
	}))
	defer other.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	rc := srv.Client()
	rc.CheckRedirect = sameHostHTTPS
	c.http = rc
	if _, err := c.Head(context.Background(), strings.TrimPrefix(srv.URL, "https://")+"/app:1", ""); err == nil {
		t.Error("redirect to another host was followed")
	}
}

// A registry can't make the server hold more than MaxTags tags, empty tags
// or tags longer than Docker allows.
func TestTagsBounded(t *testing.T) {
	page := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page++
		tags := []string{"", strings.Repeat("x", 200)}
		for i := range 900 {
			tags = append(tags, fmt.Sprintf("1.%d.%d", page, i))
		}
		w.Header().Set("Link", fmt.Sprintf(`</v2/team/app/tags/list?last=p%d>; rel="next"`, page))
		_ = json.NewEncoder(w).Encode(map[string]any{"tags": tags})
	}))
	t.Cleanup(srv.Close)
	c := NewClient()
	c.http = srv.Client()
	c.jitter = 0
	got, err := c.Tags(context.Background(), strings.TrimPrefix(srv.URL, "https://")+"/team/app:1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxTags {
		t.Errorf("kept %d tags, want %d", len(got), MaxTags)
	}
	for _, tag := range got {
		if tag == "" || len(tag) > maxTagLen {
			t.Fatalf("kept tag %q", tag)
		}
	}
	if page != 12 {
		t.Errorf("read %d pages, want to stop at the cap (12)", page)
	}
}
