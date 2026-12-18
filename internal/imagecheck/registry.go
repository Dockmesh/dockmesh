// Package imagecheck reads the digest a registry publishes for an image
// tag. Lookups use HEAD requests, which Docker Hub does not count against
// its pull limit; the image index is fetched only when a multi-arch
// image changed and the platform's own digest decides.
package imagecheck

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/distribution/reference"
	"github.com/moby/moby/api/types/registry"
	godigest "github.com/opencontainers/go-digest"
)

const (
	mediaOCIIndex     = "application/vnd.oci.image.index.v1+json"
	mediaDockerList   = "application/vnd.docker.distribution.manifest.list.v2+json"
	mediaOCIManifest  = "application/vnd.oci.image.manifest.v1+json"
	mediaDockerSchema = "application/vnd.docker.distribution.manifest.v2+json"

	// perRegistry bounds parallel requests to one registry.
	perRegistry = 3
	// maxIndexBytes bounds an image index read from a registry.
	maxIndexBytes = 4 << 20
	// tokenBytes bounds a token answer.
	tokenBytes = 64 << 10
	// tagPage, maxTagPages and maxTagsBytes bound a tag list: enough for
	// a tag per build for years.
	tagPage      = 1000
	maxTagPages  = 20
	maxTagsBytes = 2 << 20
	// MaxTags bounds the tags kept of one repository; longer tags than
	// Docker allows are dropped.
	MaxTags   = 10000
	maxTagLen = 128
)

var acceptManifests = strings.Join([]string{mediaOCIIndex, mediaDockerList, mediaOCIManifest, mediaDockerSchema}, ", ")

var (
	// ErrUnreachable: the registry could not be contacted at all (DNS,
	// connection, TLS). Hosts that can reach it may look it up instead.
	ErrUnreachable = errors.New("the registry could not be reached")
	// ErrRateLimited: the registry answered 429 recently; no request is
	// sent until its back-off ends.
	ErrRateLimited = errors.New("the registry's rate limit was reached")
	ErrDenied      = errors.New("the registry refused the credentials")
	ErrNotFound    = errors.New("the registry has no such image or tag")
	ErrTimeout     = errors.New("the registry did not answer in time")
)

// Manifest is what a registry publishes for a tag.
type Manifest struct {
	Digest    string
	MediaType string
}

// IsIndex reports whether the manifest is a multi-platform index.
func (m Manifest) IsIndex() bool {
	return m.MediaType == mediaOCIIndex || m.MediaType == mediaDockerList
}

// Client talks to registries directly with the credentials of each
// lookup. It is safe for concurrent use.
type Client struct {
	http *http.Client
	now  func() time.Time
	// jitter is the most a request waits before it starts, so checks
	// of many images don't hit a registry at the same instant.
	jitter time.Duration
	// scheme is "https" except in tests.
	scheme string

	mu      sync.Mutex
	slots   map[string]chan struct{}
	backoff map[string]backoff
	indexes map[string]map[string]string
}

type backoff struct {
	until time.Time
	wait  time.Duration
}

// NewClient returns a client that only speaks HTTPS with verified
// certificates. Image references come from what hosts report, so it
// never connects to loopback or link-local addresses (the server's own
// services, cloud metadata) and never follows a redirect to another host
// or to plain HTTP. A registry it refuses counts as unreachable and is
// looked up by the host's daemon instead.
func NewClient() *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: refuseLocal}
	tr.DialContext = dialer.DialContext
	tr.Proxy = nil
	return &Client{
		http:    &http.Client{Timeout: 30 * time.Second, Transport: tr, CheckRedirect: sameHostHTTPS},
		now:     time.Now,
		jitter:  time.Second,
		scheme:  "https",
		slots:   map[string]chan struct{}{},
		backoff: map[string]backoff{},
		indexes: map[string]map[string]string{},
	}
}

var errLocalAddress = errors.New("refused: loopback or link-local address")

func refuseLocal(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return &net.OpError{Op: "dial", Net: "tcp", Err: errLocalAddress}
	}
	return nil
}

func sameHostHTTPS(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	first := via[0].URL
	if req.URL.Scheme != first.Scheme || !strings.EqualFold(req.URL.Host, first.Host) {
		return errors.New("refused a redirect to another host")
	}
	return nil
}

// target is where an image reference lives in the registry API.
type target struct {
	host string // registry API host
	repo string
	tag  string
}

func parseRef(ref string) (target, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return target{}, fmt.Errorf("invalid image reference: %w", err)
	}
	if _, pinned := named.(reference.Canonical); pinned {
		return target{}, errors.New("image reference carries a digest")
	}
	tagged, ok := reference.TagNameOnly(named).(reference.Tagged)
	if !ok {
		return target{}, errors.New("image reference has no tag")
	}
	host := reference.Domain(named)
	// Docker reads an uppercase first segment as a registry host while
	// the credential lookup reads it as a Docker Hub namespace; such a
	// reference must not get Docker Hub's credentials sent elsewhere.
	if host != strings.ToLower(host) {
		return target{}, errors.New("invalid image reference: registry host with uppercase letters")
	}
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	return target{host: host, repo: reference.Path(named), tag: tagged.Tag()}, nil
}

// Head reads the digest and media type the registry publishes for ref's
// tag. auth is an X-Registry-Auth blob, "" for anonymous access.
func (c *Client) Head(ctx context.Context, ref, auth string) (Manifest, error) {
	t, err := parseRef(ref)
	if err != nil {
		return Manifest{}, err
	}
	resp, err := c.do(ctx, t, http.MethodHead, "manifests/"+t.tag, auth)
	if err != nil {
		return Manifest{}, err
	}
	resp.Body.Close()
	m := Manifest{Digest: resp.Header.Get("Docker-Content-Digest"), MediaType: mediaType(resp.Header.Get("Content-Type"))}
	if m.Digest == "" {
		return Manifest{}, errors.New("the registry sent no digest")
	}
	return m, nil
}

// Platforms maps each platform of index digest of ref ("linux/arm/v7")
// to its manifest digest. Content-addressed, so each index is fetched
// once per client.
func (c *Client) Platforms(ctx context.Context, ref, digest, auth string) (map[string]string, error) {
	t, err := parseRef(ref)
	if err != nil {
		return nil, err
	}
	if _, err := godigest.Parse(digest); err != nil {
		return nil, fmt.Errorf("invalid digest: %w", err)
	}
	key := t.host + "/" + t.repo + "@" + digest
	c.mu.Lock()
	cached, ok := c.indexes[key]
	c.mu.Unlock()
	if ok {
		return cached, nil
	}
	resp, err := c.do(ctx, t, http.MethodGet, "manifests/"+digest, auth)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if !(Manifest{MediaType: mediaType(resp.Header.Get("Content-Type"))}).IsIndex() {
		return nil, nil
	}
	var idx struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform *struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
				Variant      string `json:"variant"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxIndexBytes)).Decode(&idx); err != nil {
		return nil, fmt.Errorf("read image index: %w", err)
	}
	out := map[string]string{}
	for _, m := range idx.Manifests {
		if m.Platform == nil || m.Platform.OS == "unknown" || m.Platform.OS == "" {
			continue
		}
		p := PlatformKey(m.Platform.OS, m.Platform.Architecture, m.Platform.Variant)
		if _, dup := out[p]; !dup {
			out[p] = m.Digest
		}
	}
	c.mu.Lock()
	if len(c.indexes) > 4096 {
		clear(c.indexes)
	}
	c.indexes[key] = out
	c.mu.Unlock()
	return out, nil
}

// Tags lists the tags of ref's repository, at most maxTagPages pages.
// Listing tags is no pull, so Docker Hub doesn't count it.
func (c *Client) Tags(ctx context.Context, ref, auth string) ([]string, error) {
	t, err := parseRef(ref)
	if err != nil {
		return nil, err
	}
	var out []string
	path := "tags/list?n=" + strconv.Itoa(tagPage)
	for range maxTagPages {
		resp, err := c.do(ctx, t, http.MethodGet, path, auth)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tags []string `json:"tags"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, maxTagsBytes)).Decode(&page)
		next := nextTagPage(resp.Header.Get("Link"), t.repo)
		drain(resp)
		if err != nil {
			return nil, fmt.Errorf("read tag list: %w", err)
		}
		for _, tag := range page.Tags {
			if tag != "" && len(tag) <= maxTagLen && len(out) < MaxTags {
				out = append(out, tag)
			}
		}
		if next == "" || len(out) >= MaxTags {
			break
		}
		path = next
	}
	return out, nil
}

// nextTagPage reads the path of the next page from a Link header such as
// `</v2/library/nginx/tags/list?last=1.27&n=1000>; rel="next"`. Only a
// link to the same repository's tag list on the same host is followed.
func nextTagPage(link, repo string) string {
	var target string
	for _, l := range strings.Split(link, ",") {
		t, params, ok := strings.Cut(l, ";")
		p := strings.ReplaceAll(params, " ", "")
		if ok && (strings.Contains(p, `rel="next"`) || strings.Contains(p, "rel=next")) {
			target = t
			break
		}
	}
	if target == "" {
		return ""
	}
	target = strings.TrimSpace(target)
	if !strings.HasPrefix(target, "<") || !strings.HasSuffix(target, ">") {
		return ""
	}
	u, err := url.Parse(target[1 : len(target)-1])
	if err != nil || u.Scheme != "" || u.Host != "" || u.Path != "/v2/"+repo+"/tags/list" {
		return ""
	}
	return "tags/list?" + u.Query().Encode()
}

// PlatformKey is "os/arch[/variant]" with the variants registries leave
// out filled in, so an index entry and a daemon's platform compare equal.
func PlatformKey(os, arch, variant string) string {
	os, arch, variant = strings.ToLower(os), strings.ToLower(arch), strings.ToLower(variant)
	switch {
	case arch == "arm64" && variant == "":
		variant = "v8"
	case arch == "arm" && variant == "":
		variant = "v7"
	}
	if variant == "" {
		return os + "/" + arch
	}
	return os + "/" + arch + "/" + variant
}

// do sends one request below the repository's API path, answering a
// token challenge once.
func (c *Client) do(ctx context.Context, t target, method, path, auth string) (*http.Response, error) {
	if err := c.acquire(ctx, t.host); err != nil {
		return nil, err
	}
	defer c.release(t.host)
	creds := decodeAuth(auth)
	u := c.scheme + "://" + t.host + "/v2/" + t.repo + "/" + path
	resp, err := c.send(ctx, method, u, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("WWW-Authenticate")
		drain(resp)
		header, terr := c.authorize(ctx, challenge, t, creds)
		if terr != nil {
			return nil, terr
		}
		resp, err = c.send(ctx, method, u, header)
		if err != nil {
			return nil, err
		}
	}
	if err := c.check(t.host, resp); err != nil {
		drain(resp)
		return nil, err
	}
	return resp, nil
}

func (c *Client) send(ctx context.Context, method, u, authorization string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", acceptManifests)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, classifyTransport(ctx, err)
	}
	return resp, nil
}

// check maps an answer's status to an error and starts a back-off on 429.
func (c *Client) check(host string, resp *http.Response) error {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		c.limit(host, retryAfter(resp.Header.Get("Retry-After"), c.now()))
		return ErrRateLimited
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrDenied
	case resp.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case resp.StatusCode >= 300:
		return fmt.Errorf("the registry answered %d", resp.StatusCode)
	}
	c.mu.Lock()
	delete(c.backoff, host)
	c.mu.Unlock()
	return nil
}

// limit blocks host until the registry's Retry-After, or a back-off that
// doubles from five minutes up to an hour when it names none.
func (c *Client) limit(host string, after time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.backoff[host]
	switch {
	case after > 0:
		b.wait = after
	case b.wait == 0:
		b.wait = 5 * time.Minute
	default:
		b.wait = min(2*b.wait, time.Hour)
	}
	b.until = c.now().Add(b.wait)
	c.backoff[host] = b
}

func (c *Client) acquire(ctx context.Context, host string) error {
	c.mu.Lock()
	if b := c.backoff[host]; c.now().Before(b.until) {
		c.mu.Unlock()
		return ErrRateLimited
	}
	slot, ok := c.slots[host]
	if !ok {
		slot = make(chan struct{}, perRegistry)
		c.slots[host] = slot
	}
	c.mu.Unlock()
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if c.jitter > 0 {
		select {
		case <-time.After(rand.N(c.jitter)): //nolint:gosec // spreading requests, not a secret
		case <-ctx.Done():
			<-slot
			return ctx.Err()
		}
	}
	return nil
}

func (c *Client) release(host string) {
	c.mu.Lock()
	slot := c.slots[host]
	c.mu.Unlock()
	<-slot
}

type credentials struct {
	user, pass, token string
}

// decodeAuth reads an X-Registry-Auth blob; a malformed one means
// anonymous access.
func decodeAuth(blob string) credentials {
	if blob == "" {
		return credentials{}
	}
	raw, err := base64.URLEncoding.DecodeString(blob)
	if err != nil {
		if raw, err = base64.StdEncoding.DecodeString(blob); err != nil {
			return credentials{}
		}
	}
	var a registry.AuthConfig
	if json.Unmarshal(raw, &a) != nil {
		return credentials{}
	}
	if a.Username == "" && a.Auth != "" {
		if dec, err := base64.StdEncoding.DecodeString(a.Auth); err == nil {
			a.Username, a.Password, _ = strings.Cut(string(dec), ":")
		}
	}
	return credentials{user: a.Username, pass: a.Password, token: a.IdentityToken}
}

// authorize answers a WWW-Authenticate challenge: Basic sends the
// credentials, Bearer trades them for a token scoped to pulling t.repo.
func (c *Client) authorize(ctx context.Context, challenge string, t target, creds credentials) (string, error) {
	scheme, params := parseChallenge(challenge)
	switch scheme {
	case "basic":
		if creds.user == "" {
			return "", ErrDenied
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(creds.user+":"+creds.pass)), nil
	case "bearer":
	default:
		return "", ErrDenied
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Host == "" || (realm.Scheme != "https" && realm.Scheme != c.scheme) {
		return "", errors.New("the registry sent an invalid token realm")
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+t.repo+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	if creds.user != "" {
		req.SetBasicAuth(creds.user, creds.pass)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", classifyTransport(ctx, err)
	}
	defer drain(resp)
	if err := c.check(t.host, resp); err != nil {
		return "", err
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, tokenBytes)).Decode(&tok); err != nil {
		return "", errors.New("the registry sent an unreadable token")
	}
	if tok.Token == "" {
		tok.Token = tok.AccessToken
	}
	if tok.Token == "" {
		return "", ErrDenied
	}
	return "Bearer " + tok.Token, nil
}

// parseChallenge splits `Bearer realm="…",service="…"`.
func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for rest != "" {
		var kv string
		rest = strings.TrimLeft(rest, " ,")
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = rest[eq+1:]
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				break
			}
			kv, rest = rest[1:end+1], rest[end+2:]
		} else {
			kv, rest, _ = strings.Cut(rest, ",")
		}
		params[key] = kv
	}
	return strings.ToLower(scheme), params
}

func retryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s > 0 {
		return min(time.Duration(s)*time.Second, 6*time.Hour)
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return min(t.Sub(now), 6*time.Hour)
	}
	return 0
}

func mediaType(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return strings.TrimSpace(mt)
}

// classifyTransport names a failed request: a connection that never
// reached the registry is ErrUnreachable, so a host may try instead.
func classifyTransport(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var dnsErr *net.DNSError
	var opErr *net.OpError
	var certErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	switch {
	case errors.As(err, &dnsErr), errors.As(err, &opErr), errors.As(err, &certErr), errors.As(err, &recordErr):
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	case strings.Contains(err.Error(), "server gave HTTP response to HTTPS client"),
		strings.Contains(err.Error(), "certificate"):
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return err
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// Reason is a short, user-facing reason for a failed lookup; registry
// error texts can carry internal addresses.
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrUnreachable):
		return ErrUnreachable.Error()
	case errors.Is(err, ErrRateLimited):
		return ErrRateLimited.Error()
	case errors.Is(err, ErrDenied):
		return ErrDenied.Error()
	case errors.Is(err, ErrNotFound):
		return ErrNotFound.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return ErrTimeout.Error()
	}
	return "the registry lookup failed"
}
