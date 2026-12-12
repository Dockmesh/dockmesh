package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dockmesh/dockmesh/internal/api/middleware"
	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/clientip"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/layout"
	"github.com/dockmesh/dockmesh/internal/notify"
	"github.com/dockmesh/dockmesh/internal/pki"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/setup"
	"github.com/dockmesh/dockmesh/internal/stacksdir"
	"github.com/google/uuid"
)

// SetupStatus returns the wizard's "are we still in setup mode" answer.
// Called by the wizard shell on every page load so it can redirect the
// operator to the dashboard once setup is complete.
func (h *Handlers) SetupStatus(w http.ResponseWriter, r *http.Request) {
	if h.SetupState == nil {
		writeJSON(w, http.StatusOK, setup.Status{Active: false})
		return
	}
	writeJSON(w, http.StatusOK, h.SetupState.SnapshotStatus(middleware.SetupToken(r)))
}

// SetupCode checks a setup code. A right one opens the setup session,
// which takes over from any earlier one, and sets its cookie.
func (h *Handlers) SetupCode(w http.ResponseWriter, r *http.Request) {
	if h.SetupState == nil || !h.SetupState.Active() {
		writeError(w, http.StatusGone, "setup mode is no longer active")
		return
	}
	// The only write that answers before a setup session: keep it small.
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	token, err := h.SetupState.Codes().Redeem(clientip.LimitKey(clientip.IP(r)), req.Code)
	var re *setup.RedeemError
	switch {
	case errors.As(err, &re):
		writeSetupCodeError(w, re)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is set whenever the request came over TLS, directly or through a trusted proxy
		Name:     middleware.SetupCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   clientip.Secure(r),
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func writeSetupCodeError(w http.ResponseWriter, re *setup.RedeemError) {
	body := map[string]any{"code_state": re.State}
	status := http.StatusUnauthorized
	switch {
	case re.RateLimited:
		status = http.StatusTooManyRequests
		secs := int(re.RetryAfter.Round(time.Second).Seconds())
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		body["error"] = "too many wrong setup codes from this address"
		body["retry_after_secs"] = secs
	case re.State == setup.CodeNone:
		status = http.StatusConflict
		body["error"] = "no setup code has been created"
	case re.State == setup.CodeExpired:
		status = http.StatusGone
		body["error"] = "the setup code has expired"
	case re.State == setup.CodeLocked:
		status = http.StatusLocked
		body["error"] = "the setup code is locked after too many wrong attempts"
	default:
		body["error"] = "wrong setup code"
		body["attempts_left"] = re.AttemptsLeft
	}
	writeJSON(w, status, body)
}

// SetupPreflight runs the host-fact + Docker-health checks the
// wizard's first page renders, for a setup session.
func (h *Handlers) SetupPreflight(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	pf := setup.CollectPreflight(r.Context(), h.Docker)
	writeJSON(w, http.StatusOK, pf)
}

// SetupServerInfo feeds the wizard's top-bar (version · os · ip · docker).
// The wizard polls this every ~10s so uptime stays live while the
// operator is configuring. Lightweight on purpose.
func (h *Handlers) SetupServerInfo(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	startedAt := time.Now()
	if h.SetupState != nil {
		startedAt = h.SetupState.StartedAt()
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	si := setup.CollectServerInfo(r.Context(), wizardServerVersion(), h.Docker, host, startedAt)
	if h.SetupState != nil {
		if leaf := h.SetupState.TLSLeaf(); leaf != nil {
			si.TLSFingerprint = pki.Fingerprint(leaf.Raw)
		}
		si.Fresh = h.SetupState.Fresh()
	}
	writeJSON(w, http.StatusOK, si)
}

// SetupDisks lists the mounted filesystems for the data dir step:
// mountpoint, type and space only, never directory contents.
func (h *Handlers) SetupDisks(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	disks, err := setup.ListDisks()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disks": disks})
}

// SetupValidateDataDir is the live-validate Step 2 endpoint. Body:
// `{ "path": "/data" }`. Returns the DataDirCheck struct verbatim.
func (h *Handlers) SetupValidateDataDir(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	writeJSON(w, http.StatusOK, setup.CheckDataDir(req.Path))
}

// SetupValidateUser checks an existing-or-new system user choice.
// Body: `{ "mode": "existing" | "create", "username": "dockmesh" }`.
func (h *Handlers) SetupValidateUser(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		Mode     string `json:"mode"`
		Username string `json:"username"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	switch req.Mode {
	case "existing":
		writeJSON(w, http.StatusOK, setup.CheckSystemUser(req.Username))
	case "create":
		writeJSON(w, http.StatusOK, setup.CheckNewUser(req.Username))
	default:
		writeError(w, http.StatusBadRequest, "mode must be 'existing' or 'create'")
	}
}

// SetupTestURL is Step 5's "Test connection" button — issues a GET
// against the supplied URL with a 5s timeout and reports back.
func (h *Handlers) SetupTestURL(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		URL          string `json:"url"`
		ExpectHealth bool   `json:"expect_health"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	writeJSON(w, http.StatusOK, setup.CheckURL(r.Context(), req.URL, req.ExpectHealth, localPort(r), h.SetupState.TLSLeaf()))
}

// SetupCommit kicks off the install. Returns 200 with a run_id; the
// real progress comes via /setup/stream/{run_id}. Decoupled so the
// frontend can subscribe to the stream BEFORE the runner finishes —
// the alternative (commit returns when done) would block the HTTP
// connection for several seconds and lose intermediate events.
func (h *Handlers) SetupCommit(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var in setup.CommitInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := in.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.SetupCommit_ == nil {
		writeError(w, http.StatusServiceUnavailable, "install runner not wired")
		return
	}
	if !h.SetupState.TryBeginCommit(middleware.SetupToken(r)) {
		writeError(w, http.StatusConflict, "an install is already running, or setup has finished or expired")
		return
	}
	// An account may have been created since boot, e.g. with the CLI.
	if !h.setupStillFree(w, r) {
		return
	}

	h.startSetupRun(w, r, func(ctx context.Context, runner *setup.Runner) bool {
		runner.Run(ctx, in, h.SetupCommit_)
		done, err := runner.Done()
		// An account created meanwhile ends setup just like a finished install.
		return done && (err == nil || errors.Is(err, auth.ErrAlreadySetUp))
	}, nil)
}

// startSetupRun runs an install or restore on a runner the wizard follows
// on the stream, detached from the request so it outlives the POST, ends
// the install slot with the outcome run reports, and answers 202 with the
// run and extra.
func (h *Handlers) startSetupRun(w http.ResponseWriter, r *http.Request, run func(context.Context, *setup.Runner) bool, extra map[string]any) {
	runner := setup.NewRunner()
	runID := uuid.NewString()
	h.setupRuns.Store(runID, runner)
	ctx := context.WithoutCancel(r.Context())
	go func() {
		h.SetupState.EndCommit(run(ctx, runner))
		// Late subscribers can still read the history for a while.
		time.AfterFunc(10*time.Minute, func() { h.setupRuns.Delete(runID) })
	}()
	body := map[string]any{"run_id": runID, "stream_url": "/api/v1/setup/stream/" + runID}
	for k, v := range extra {
		body[k] = v
	}
	writeJSON(w, http.StatusAccepted, body)
}

// localPort is the port of the listener that accepted r, 0 if unknown.
func localPort(r *http.Request) uint16 {
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return 0
	}
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return 0
	}
	return ap.Port()
}

// setupWritable answers 410 once setup is over and 401 without a setup
// session that may still write. SetupGate refuses the same requests; this
// keeps each handler safe on its own.
func (h *Handlers) setupWritable(w http.ResponseWriter, r *http.Request) bool {
	if h.SetupState == nil || !h.SetupState.Active() {
		writeError(w, http.StatusGone, "setup mode is no longer active")
		return false
	}
	if h.SetupState.Codes().Session(middleware.SetupToken(r)) != setup.SessionWrite {
		writeError(w, http.StatusUnauthorized, "setup code required")
		return false
	}
	return true
}

// SetupStream is the Server-Sent-Events endpoint Step 7's terminal
// reads from. Each install step from the runner becomes one SSE
// `event: line` frame. Closes the connection when the runner finishes.
func (h *Handlers) SetupStream(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimPrefix(r.URL.Path, "/api/v1/setup/stream/")
	v, ok := h.setupRuns.Load(runID)
	if !ok {
		writeError(w, http.StatusNotFound, "run not found or already evicted")
		return
	}
	runner := v.(*setup.Runner)

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported on this transport")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable nginx buffering if proxied
	w.WriteHeader(http.StatusOK)

	// Replay the events that already happened (in case the wizard
	// subscribed late) then stream new ones as they arrive.
	ch, history := runner.Subscribe()
	for _, ev := range history {
		writeSSE(w, ev)
	}
	flusher.Flush()

	// Keepalive pings so reverse proxies don't drop idle SSE conns.
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				// Runner finished — emit the "done" sentinel so the
				// client knows to stop reconnecting.
				_, _ = fmt.Fprintf(w, "event: end\ndata: {}\n\n")
				flusher.Flush()
				return
			}
			writeSSE(w, ev)
			flusher.Flush()
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func writeSSE(w http.ResponseWriter, ev setup.Event) {
	b, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "event: line\ndata: %s\n\n", b)
}

// wizardServerVersion is the version string shown in the top-bar.
// Pulled from the same source as `dockmesh --version` — see version
// package — but we keep it indirect so the wizard handler doesn't
// need a dep on cmd/dockmesh.
func wizardServerVersion() string {
	return setupVersionFromGlobal
}

// setupVersionFromGlobal is set by main on init so the wizard top-bar
// shows the same version `dockmesh --version` reports. Avoids a
// circular import — main can reach into handlers, not the other way.
var setupVersionFromGlobal string

// SetSetupVersionString lets main register the version string at boot.
// Idempotent; called once before the HTTP server starts.
func SetSetupVersionString(v string) { setupVersionFromGlobal = v }

// SetupValidateStacksDir checks a stacks dir for the data dir step with
// the rules root's setup-apply applies, as the service account. Body:
// `{ "data_dir": "/var/lib/dockmesh", "path": "/srv/stacks" }`.
func (h *Handlers) SetupValidateStacksDir(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		DataDir string `json:"data_dir"`
		Path    string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := setup.CheckDataDirPath(req.DataDir); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	account := layout.ServiceGroup
	if u, err := user.Current(); err == nil {
		account = u.Username
	}
	rules := stacksdir.ServerRules(req.DataDir, os.Getuid(), account, stacksdir.DockerRoots(r.Context(), ""))
	writeJSON(w, http.StatusOK, stacksdir.Check(req.Path, rules).StacksDirCheck)
}

// SetupCheckPorts reports whether the service can listen on the web and
// the agent port. Body: `{ "web_port": 8080, "agent_port": 8443 }`.
func (h *Handlers) SetupCheckPorts(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		WebPort   int `json:"web_port"`
		AgentPort int `json:"agent_port"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	own := []int{int(localPort(r)), ownAgentPort()}
	writeJSON(w, http.StatusOK, map[string]setup.PortCheck{
		"web":   setup.CheckPort(req.WebPort, own...),
		"agent": setup.CheckPort(req.AgentPort, own...),
	})
}

// ownAgentPort is the port this process's agent listener uses.
func ownAgentPort() int {
	listen := os.Getenv("DOCKMESH_AGENT_LISTEN")
	if listen == "" {
		listen = setup.AgentListen
	}
	_, p, err := net.SplitHostPort(listen)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(p)
	return n
}

// SetupCheckCert checks an own certificate and key as the service
// account. Body: `{ "cert_file": "…", "key_file": "…", "host": "…" }`.
func (h *Handlers) SetupCheckCert(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		CertFile string `json:"cert_file"`
		KeyFile  string `json:"key_file"`
		Host     string `json:"host"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if !filepath.IsAbs(req.CertFile) || !filepath.IsAbs(req.KeyFile) {
		writeError(w, http.StatusBadRequest, "cert_file and key_file must be absolute paths")
		return
	}
	var ancestors func(string) error
	if layout.RootUpdaterInstalled() {
		ancestors = setup.RootOwnedAncestors
	}
	writeJSON(w, http.StatusOK, setup.CheckCertPair(req.CertFile, req.KeyFile, req.Host, time.Now(), ancestors))
}

// proxyPullTimeout bounds the Caddy image pull of the proxy check.
const proxyPullTimeout = 3 * time.Minute

// SetupCheckProxy runs the reverse proxy step's checks: ports 80 and 443
// free, the Caddy image pulled, and for TLS mode caddy whether the base
// URL's name resolves to an address of this server. Body:
// `{ "host": "dm.example.org", "pull": true }`, host only with TLS mode
// caddy.
func (h *Handlers) SetupCheckProxy(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	var req struct {
		Host string `json:"host"`
		Pull bool   `json:"pull"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	res := setupProxyCheck{Image: proxy.DefaultProxyImage}
	busy, err := proxy.BusyPorts()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res.BusyPorts = busy
	if req.Host != "" {
		if len(req.Host) > 253 || proxy.CheckRouteHost(req.Host) != nil {
			writeError(w, http.StatusBadRequest, "host is not a name Caddy can serve")
			return
		}
		res.DNS = setup.CheckDNS(r.Context(), req.Host)
	}
	switch {
	case !req.Pull:
	case h.Docker == nil:
		res.PullError = "Docker is not reachable"
	default:
		ctx, cancel := context.WithTimeout(r.Context(), proxyPullTimeout)
		defer cancel()
		if err := proxy.PullDefaultImage(ctx, h.Docker); err != nil {
			res.PullError = err.Error()
		} else {
			res.Pulled = true
		}
	}
	writeJSON(w, http.StatusOK, res)
}

type setupProxyCheck struct {
	BusyPorts []int           `json:"busy_ports"`
	Image     string          `json:"image"`
	Pulled    bool            `json:"pulled"`
	PullError string          `json:"pull_error,omitempty"`
	DNS       *setup.DNSCheck `json:"dns,omitempty"`
}

// SetupTestNotification sends a test message to a channel the wizard has
// not stored yet. Body: `{ "type": "ntfy", "config": { … } }`.
func (h *Handlers) SetupTestNotification(w http.ResponseWriter, r *http.Request) {
	if !h.setupWritable(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var in notify.ChannelInput
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := cleanChannelConfig(&in); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Checked here too, so a bad config is a 400, not a failed send.
	if err := notify.CheckChannel(in.Type, in.Config); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := notify.SendTest(ctx, setupNotifyClient, setupDialer.DialContext, in.Type, in.Config, setupTestNotification()); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func setupTestNotification() notify.Notification {
	return notify.Notification{
		Title: i18n.T(i18n.Default, "notify.test_title"),
		Body:  i18n.T(i18n.Default, "notify.test_body"),
		Localize: func(lang string) (string, string) {
			return i18n.T(lang, "notify.test_title"), i18n.T(lang, "notify.test_body")
		},
		Level: notify.LevelInfo,
		Time:  time.Now(),
	}
}

// setupDialer and setupNotifyClient dial for the wizard's Send test. Before
// an admin exists it refuses link-local targets such as cloud metadata
// services; LAN and loopback stay allowed for a self-hosted ntfy or Gotify.
var setupDialer = &net.Dialer{Timeout: 5 * time.Second, Control: refuseLinkLocal}

var setupNotifyClient = &http.Client{
	Timeout:   15 * time.Second,
	Transport: &http.Transport{DialContext: setupDialer.DialContext},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

func refuseLinkLocal(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return err
	}
	ip = ip.Unmap()
	if ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() || metadataAddrs[ip] || nat64.Contains(ip) {
		return fmt.Errorf("%s is a link-local or metadata address", ip)
	}
	return nil
}

// metadataAddrs are cloud metadata services outside the link-local ranges.
var metadataAddrs = map[netip.Addr]bool{
	netip.MustParseAddr("fd00:ec2::254"):   true,
	netip.MustParseAddr("100.100.100.200"): true,
	netip.MustParseAddr("168.63.129.16"):   true,
}

// nat64 maps IPv4 addresses, link-local ones too, into IPv6.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")
