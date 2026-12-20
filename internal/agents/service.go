package agents

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/labtime"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/pki"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/tunnel"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// rpcTracer is the tracer every agent-RPC span is attached to. Pulled
// from the global provider so a no-op provider (tracing disabled) is a
// cheap passthrough.
var rpcTracer = otel.Tracer("dockmesh.agent")

// StatusRemoved is the status of a host whose agent ran `dockmesh-agent
// uninstall`. The row stays until an admin deletes the host; an agent
// that enrolls or connects again leaves the status.
const StatusRemoved = "removed"

// errNotActive: the host is pending or revoked, or the session's
// certificate is no longer the host's.
var errNotActive = errors.New("agent is not an active host with this certificate")

// Agent is the public-facing record returned to the UI.
//
// OnlineSince tracks the last status-transition into "online". Reset to
// nil when the agent goes offline/pending/revoked. Lets the UI render a
// real "up Xh" value rather than reusing the misleading enrollment-age
// for it.
type Agent struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Status          string     `json:"status"` // pending | online | offline | removed | revoked
	Version         string     `json:"version,omitempty"`
	OS              string     `json:"os,omitempty"`
	Arch            string     `json:"arch,omitempty"`
	Hostname        string     `json:"hostname,omitempty"`
	DockerVersion   string     `json:"docker_version,omitempty"`
	CertFingerprint string     `json:"cert_fingerprint,omitempty"`
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
	OnlineSince     *time.Time `json:"online_since,omitempty"`
	CertExpiresAt   *time.Time `json:"cert_expires_at,omitempty"`
	// ProtocolVersion and UpdateRecommended describe the live session
	// and are only set while the agent is online.
	ProtocolVersion   int  `json:"protocol_version,omitempty"`
	UpdateRecommended bool `json:"update_recommended,omitempty"`
	// Layout is the install layout the connected agent reports.
	Layout string `json:"layout,omitempty"`
	// RerunCommand converts a legacy agent to the managed layout; only
	// set for legacy agents and while an agent URL is configured.
	RerunCommand string `json:"rerun_command,omitempty"`
	// StacksDirs are the connected agent's stacks directories, the
	// current one first.
	StacksDirs []StacksDirInfo `json:"stacks_dirs,omitempty"`
	// DataDir and RunUser describe the connected agent: its data
	// directory and the account it runs as.
	DataDir string `json:"data_dir,omitempty"`
	RunUser string `json:"run_user,omitempty"`
	// NeedsSetup: the host is "Waiting for setup" and refuses deploys
	// until its stacks directory is confirmed.
	NeedsSetup bool `json:"needs_setup,omitempty"`
	// StacksDir is the last stacks directory asked for through the API.
	StacksDir *StacksDirState `json:"stacks_dir,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// CreateResult is what the admin sees right after creating an agent — the
// install command they have to run on the remote host. The plaintext token
// is shown exactly once.
type CreateResult struct {
	Agent          Agent     `json:"agent"`
	Token          string    `json:"token"`
	TokenExpiresAt time.Time `json:"token_expires_at"`
	EnrollURL      string    `json:"enroll_url"`
	AgentURL       string    `json:"agent_url"`
	CAFingerprint  string    `json:"ca_fingerprint"`
	InstallHint    string    `json:"install_hint"`
	BehindProxy    bool      `json:"behind_proxy,omitempty"`
}

var (
	ErrNotFound      = errors.New("agent not found")
	ErrNameTaken     = errors.New("agent name already exists")
	ErrInvalidToken  = errors.New("invalid enrollment token")
	ErrAlreadyOnline = errors.New("agent already connected")
	ErrCertReplaced  = errors.New("agent certificate was replaced")
)

// Service owns the agents table + the in-memory map of active connections.
type Service struct {
	db         *sql.DB
	pki        *pki.Manager
	urlMu      sync.RWMutex
	endpoints  Endpoints
	resolve    func() Endpoints
	reachMu    sync.Mutex
	listenerOn bool
	// lookup and dial replace the resolver and dialer of the reachability
	// check in tests.
	lookup  func(ctx context.Context, host string) ([]string, error)
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	notifs  *notifications.Service
	notices *notices.Service
	// layoutNoticeMu keeps concurrent hellos from replacing the legacy
	// layout notice at the same time.
	layoutNoticeMu sync.Mutex
	// metricsSink stores agent history; nil turns it off.
	metricsSink MetricsSink
	intakeMu    sync.Mutex
	intakes     map[string]*metricsIntake
	// historyDeletes tracks the background deletes of a removed agent's
	// metrics history.
	historyDeletes sync.WaitGroup
	enrollTTL      time.Duration
	now            func() time.Time
	// tunnel carries streams to containers on agent hosts; nil turns the
	// tunnel off.
	tunnel *tunnel.Server

	hooksMu   sync.Mutex
	onConnect []func(ctx context.Context, agentID string)

	mu        sync.RWMutex
	connected map[string]*ConnectedAgent // keyed by agent id

	statusLocks sync.Map // agent id → *sync.Mutex, see writeStatus
}

// statusRetryMax bounds the background retries of a status write.
const statusRetryMax = 10 * time.Minute

// SetNotifier wires in the bell-icon notification center so agent
// offline transitions emit an entry. Optional — nil disables.
func (s *Service) SetNotifier(n *notifications.Service) { s.notifs = n }

// OnConnect registers fn to run in its own goroutine each time an agent
// has connected and received its welcome.
func (s *Service) OnConnect(fn func(ctx context.Context, agentID string)) {
	s.hooksMu.Lock()
	defer s.hooksMu.Unlock()
	s.onConnect = append(s.onConnect, fn)
}

func (s *Service) runConnectHooks(ctx context.Context, agentID string) {
	s.hooksMu.Lock()
	hooks := append([]func(context.Context, string){}, s.onConnect...)
	s.hooksMu.Unlock()
	for _, fn := range hooks {
		go fn(ctx, agentID)
	}
}

// ConnectedAgent is held in memory while the agent's WS is open. HTTP
// handlers ask the remote agent to do things via Request() (one-shot
// request/response) or OpenStream() (long-lived multiplexed channel for
// logs / stats / exec).
type ConnectedAgent struct {
	ID       string
	Name     string
	Hello    HelloPayload
	JoinedAt time.Time
	// RemoteIP is the TCP peer of the session, compared with the Swarm's
	// node addresses only to warn.
	RemoteIP string
	// send is never closed: senders select on done instead, so a frame
	// sent after the session ended fails rather than panics.
	send      chan Frame
	done      chan struct{}
	closeOnce sync.Once
	closeConn func()
	// certFP and certNotAfter describe the client cert this session
	// authenticated with.
	certFP       string
	certNotAfter time.Time
	// renewing allows one renewal in flight, renewed one per session.
	renewing atomic.Bool
	renewed  atomic.Bool
	// removed is set once the agent reported its uninstall; the end of
	// the session then keeps the host's "removed" status.
	removed atomic.Bool
	// applying: a stacks directory request to this session is open.
	applying atomic.Bool
	// checking: a stacks directory check of this session is open.
	checking atomic.Bool

	pendingMu sync.Mutex
	pending   map[string]chan Frame

	streamsMu sync.Mutex
	streams   map[string]*Stream
}

var (
	ErrAgentGone     = errors.New("agent disconnected")
	ErrSendQueueFull = errors.New("agent send queue full")
)

// enqueueTimeout caps how long a sender waits for room in the outbound
// queue of a live but stalled connection.
var enqueueTimeout = 10 * time.Second

func newConnectedAgent(id, name string, closeConn func()) *ConnectedAgent {
	return &ConnectedAgent{
		ID:        id,
		Name:      name,
		JoinedAt:  time.Now(),
		send:      make(chan Frame, 32),
		done:      make(chan struct{}),
		closeConn: closeConn,
	}
}

// Done is closed once the session has ended.
func (c *ConnectedAgent) Done() <-chan struct{} { return c.done }

// shutdown ends the session: senders and waiters unblock and the socket
// closes, which makes the read loop return.
func (c *ConnectedAgent) shutdown() {
	c.closeOnce.Do(func() {
		close(c.done)
		if c.closeConn != nil {
			c.closeConn()
		}
	})
}

// UpdateRecommended is true for agents speaking an older protocol than
// this server; features they lack are skipped or fail with a clear error.
func (c *ConnectedAgent) UpdateRecommended() bool {
	return c.Hello.ProtocolVersion < ProtocolVersion
}

func (c *ConnectedAgent) Send(f Frame) {
	select {
	case <-c.done:
	case c.send <- f:
	default:
		// Drop on full — the agent will time out and reconnect.
	}
}

// enqueue queues f for the outbound pump. It fails once the session has
// ended, the context is done or the queue stayed full for enqueueTimeout.
func (c *ConnectedAgent) enqueue(ctx context.Context, f Frame) error {
	select {
	case <-c.done:
		return ErrAgentGone
	default:
	}
	t := time.NewTimer(enqueueTimeout)
	defer t.Stop()
	select {
	case c.send <- f:
		return nil
	case <-c.done:
		return ErrAgentGone
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return ErrSendQueueFull
	}
}

// requestTimeout bounds the wait for an agent's answer when the caller's
// context has no earlier deadline. Deploys and scale-ups pull images and
// exec_run carries backup pre-hooks such as database dumps, so they get
// far more room than plain reads. A stack delete may empty a large data
// directory through a helper container, which a cancel would stop half-way.
func requestTimeout(frameType string) time.Duration {
	switch frameType {
	case FrameReqContainerExecRun, FrameReqStackDelete:
		return 30 * time.Minute
	case FrameReqStackDeploy, FrameReqStackScale, FrameReqStackResolveInterrupted:
		return 15 * time.Minute
	case FrameReqAgentUpgrade:
		return 11 * time.Minute
	case FrameReqSwarmStackDeploy, FrameReqSwarmStackRemove, FrameReqSwarmStackAdopt, FrameReqSwarmServiceAction:
		return SwarmWriteWait
	case FrameReqSwarmNodeUpdate, FrameReqSwarmNetworkCreate, FrameReqSwarmNetworkRemove,
		FrameReqSwarmLeave, FrameReqSwarmNodeRemove, FrameReqSwarmJoinRotate, FrameReqSwarmObjectsGC,
		FrameReqSwarmObjectCreate, FrameReqSwarmObjectRemove, FrameReqSwarmServiceRefs:
		return time.Minute
	case FrameReqSwarmJoin:
		return SwarmJoinWait
	case FrameReqNetProbe:
		return 20 * time.Second
	case FrameReqStacksDirApply:
		return stacksDirApplyWait
	case FrameReqSwarmImagesCheck:
		return 3 * time.Minute
	case FrameReqContainerStop, FrameReqContainerRestart, FrameReqContainerRemove,
		FrameReqStackStop, FrameReqImageRemove, FrameReqImagePrune, FrameReqVolumePrune, FrameReqNetworkPrune,
		FrameReqStackCheckScale,
		FrameReqContainerFilesList, FrameReqContainerFilesWrite, FrameReqContainerFilesDelete:
		return 3 * time.Minute
	default:
		return 30 * time.Second
	}
}

// Request sends a request frame and blocks until a response with the
// matching ID arrives, the context is cancelled, the session ends or the
// per-type timeout passes. On cancel or timeout the agent is told to
// abandon the request. The frame's ID is overwritten with a fresh UUID.
func (c *ConnectedAgent) Request(ctx context.Context, f Frame) (*ResponseEnvelope, error) {
	ctx, span := rpcTracer.Start(ctx, "agent.rpc",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("frame.type", f.Type),
			attribute.String("agent.id", c.ID),
			attribute.String("agent.name", c.Name),
		))
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, requestTimeout(f.Type))
	defer cancel()

	id := uuid.NewString()
	f.ID = id

	ch := make(chan Frame, 1)
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pending = make(map[string]chan Frame)
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
	}()

	if err := c.enqueue(ctx, f); err != nil {
		span.SetStatus(codes.Error, err.Error())
		return nil, fmt.Errorf("agent request %q: %w", f.Type, err)
	}

	select {
	case resp := <-ch:
		var env ResponseEnvelope
		if err := json.Unmarshal(resp.Payload, &env); err != nil {
			span.SetStatus(codes.Error, "decode response")
			span.RecordError(err)
			return nil, fmt.Errorf("decode response: %w", err)
		}
		if !env.OK {
			span.SetStatus(codes.Error, env.Error)
			span.SetAttributes(attribute.String("agent.error", env.Error))
			return &env, fmt.Errorf("agent: %s", env.Error)
		}
		return &env, nil
	case <-c.done:
		span.SetStatus(codes.Error, ErrAgentGone.Error())
		return nil, fmt.Errorf("agent request %q: %w", f.Type, ErrAgentGone)
	case <-ctx.Done():
		c.cancelRemote(id)
		span.SetStatus(codes.Error, ctx.Err().Error())
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("agent request %q timed out: %w", f.Type, ctx.Err())
		}
		return nil, ctx.Err()
	}
}

// cancelRemote asks the agent to abandon request id. Best effort: with a
// full queue or an agent lacking the capability the request runs to the
// end and its late response is discarded.
func (c *ConnectedAgent) cancelRemote(id string) {
	if !c.Hello.Has(CapRequestCancel) {
		return
	}
	select {
	case <-c.done:
	case c.send <- Frame{Type: FrameReqCancel, ID: id}:
	default:
	}
}

// deliverResponse is called by server.go when a res frame arrives on the
// inbound stream. It hands the frame to whichever Request() goroutine is
// waiting for that ID. Frames with no matching pending request are
// dropped silently (e.g. late responses after timeout).
func (c *ConnectedAgent) deliverResponse(f Frame) {
	c.pendingMu.Lock()
	ch, ok := c.pending[f.ID]
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	select {
	case ch <- f:
	default:
	}
}

func NewService(db *sql.DB, p *pki.Manager, publicURL, agentURL string) *Service {
	return &Service{
		db:        db,
		pki:       p,
		endpoints: Endpoints{BaseURL: publicURL, AgentURL: agentURL},
		enrollTTL: DefaultEnrollTokenTTL,
		now:       time.Now,
		connected: make(map[string]*ConnectedAgent),
	}
}

// DefaultEnrollTokenTTL is how long an enrollment token stays valid when
// DOCKMESH_AGENT_ENROLL_TOKEN_TTL is not set.
const DefaultEnrollTokenTTL = time.Hour

// SetEnrollTokenTTL overrides the enrollment-token lifetime. Non-positive
// values keep the default.
func (s *Service) SetEnrollTokenTTL(d time.Duration) {
	if d > 0 {
		s.enrollTTL = d
	}
}

func (s *Service) PublicURL() string {
	s.urlMu.RLock()
	defer s.urlMu.RUnlock()
	return s.endpoints.BaseURL
}

func (s *Service) AgentURL() string {
	s.urlMu.RLock()
	defer s.urlMu.RUnlock()
	return s.endpoints.AgentURL
}

// CAFingerprint is the SHA-256 of the agents CA the installer pins.
func (s *Service) CAFingerprint() string { return s.pki.CAFingerprint() }

// CACertPEM is the agents CA certificate handed to the installer.
func (s *Service) CACertPEM() []byte { return s.pki.CACertPEM() }

// -----------------------------------------------------------------------------
// CRUD
// -----------------------------------------------------------------------------

// Create creates a host named name; see CreateWith.
func (s *Service) Create(ctx context.Context, name string) (*CreateResult, error) {
	if name == "" {
		return nil, errors.New("name required")
	}
	return s.CreateWith(ctx, CreateOptions{Name: name})
}

// RotateEnrollToken generates a fresh enrollment token for an existing
// agent, invalidating the previous one. The host keeps its ID, so stacks,
// tags and backup jobs bound to it survive a re-enroll; the old client
// cert stops working once the new enrollment replaces its fingerprint.
func (s *Service) RotateEnrollToken(ctx context.Context, id string) (*CreateResult, error) {
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	expires := s.now().Add(s.enrollTTL)
	res, err := s.db.ExecContext(ctx, `
		UPDATE agents
		   SET enrollment_token_hash = ?,
		       enrollment_token_expires_at = ?,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status != 'revoked'`, hashToken(token), sqliteTime(expires), id)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, ErrNotFound
	}
	a, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.createResult(a, token, expires), nil
}

// ReissueAllEnrollTokens gives every non-revoked agent a fresh
// enrollment token and drops its client cert, in one transaction. Used
// after a CA rotation, when every agent has to enroll again.
func (s *Service) ReissueAllEnrollTokens(ctx context.Context) ([]CreateResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM agents WHERE status != 'revoked' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	expires := s.now().Add(s.enrollTTL)
	tokens := make(map[string]string, len(ids))
	for _, id := range ids {
		token, err := newToken()
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE agents
			   SET enrollment_token_hash = ?,
			       enrollment_token_expires_at = ?,
			       cert_fingerprint = NULL,
			       pending_cert_fingerprint = NULL,
			       status = 'pending',
			       updated_at = CURRENT_TIMESTAMP
			 WHERE id = ?`, hashToken(token), sqliteTime(expires), id); err != nil {
			return nil, err
		}
		tokens[id] = token
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	if err := db.Sync(ctx, s.db); err != nil {
		slog.Warn("sync database log", "err", err)
	}

	out := make([]CreateResult, 0, len(ids))
	for _, id := range ids {
		a, err := s.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *s.createResult(a, tokens[id], expires))
	}
	return out, nil
}

func (s *Service) createResult(a *Agent, token string, expires time.Time) *CreateResult {
	return &CreateResult{
		Agent:          *a,
		Token:          token,
		TokenExpiresAt: expires.UTC(),
		EnrollURL:      s.EnrollURL(),
		AgentURL:       s.AgentURL(),
		CAFingerprint:  s.pki.CAFingerprint(),
		InstallHint:    s.InstallCommand(token),
	}
}

func (s *Service) List(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, status, version, os, arch, hostname, docker_version,
		       cert_fingerprint, last_seen_at, online_since, cert_expires_at, created_at, updated_at,
		       needs_setup, stacks_dir_path, stacks_dir_status, stacks_dir_error
		  FROM agents ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Agent{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		s.fillStatus(a)
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *Service) Get(ctx context.Context, id string) (*Agent, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, status, version, os, arch, hostname, docker_version,
		       cert_fingerprint, last_seen_at, online_since, cert_expires_at, created_at, updated_at,
		       needs_setup, stacks_dir_path, stacks_dir_status, stacks_dir_error
		  FROM agents WHERE id = ?`, id)
	a, err := scanAgent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	s.fillStatus(a)
	return a, nil
}

func (s *Service) Delete(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM agents WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	s.disconnect(id)
	s.deleteHistory(ctx, id)
	if s.notices != nil {
		if err := s.notices.Resolve(ctx, envMirrorNoticePrefix+id); err != nil {
			slog.Warn("resolve agent .env notice", "agent", id, "err", err)
		}
	}
	s.resolveManagerNotices(ctx, id)
	s.syncLegacyLayoutNotice(ctx)
	return nil
}

// fillStatus overlays the persisted "status" with the live in-memory state:
// if the agent is currently connected, its status is "online" regardless
// of what the DB says.
func (s *Service) fillStatus(a *Agent) {
	if a.Status == "revoked" {
		return
	}
	s.mu.RLock()
	ag, ok := s.connected[a.ID]
	s.mu.RUnlock()
	if ok {
		a.Status = "online"
		a.ProtocolVersion = ag.Hello.ProtocolVersion
		a.UpdateRecommended = ag.UpdateRecommended()
		a.Layout = ag.Hello.HelloLayout()
		if a.Layout == LayoutLegacy {
			a.RerunCommand = s.RerunCommand()
		}
		a.StacksDirs = ag.Hello.ReportedStacksDirs()
		a.DataDir = clip(ag.Hello.DataDir, maxStacksDirPath)
		a.RunUser = clip(ag.Hello.User, maxRunUser)
	} else if a.Status != "pending" && a.Status != StatusRemoved {
		a.Status = "offline"
	}
}

// -----------------------------------------------------------------------------
// Enrollment (token → cert exchange)
// -----------------------------------------------------------------------------

func (s *Service) Enroll(ctx context.Context, req EnrollRequest) (*EnrollResponse, error) {
	if req.Token == "" {
		return nil, ErrInvalidToken
	}
	tokenHash := hashToken(req.Token)
	now := sqliteTime(s.now())

	var id, name string
	var fromHost bool
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, name_from_host FROM agents
		 WHERE enrollment_token_hash = ?
		   AND enrollment_token_expires_at > ?
		   AND status != 'revoked'`,
		tokenHash, now).Scan(&id, &name, &fromHost)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}

	validity := labtime.Scale(ClientCertValidity)
	certPEM, keyPEM, fingerprint, err := s.pki.IssueClientCert(id, validity)
	if err != nil {
		return nil, err
	}

	// The token predicate makes the claim atomic: of two concurrent
	// enrollments with the same token only one UPDATE matches a row.
	res, err := s.db.ExecContext(ctx, `
		UPDATE agents
		   SET enrollment_token_hash = NULL,
		       enrollment_token_expires_at = NULL,
		       cert_fingerprint = ?,
		       pending_cert_fingerprint = NULL,
		       cert_expires_at = ?,
		       status = 'offline',
		       hostname = ?,
		       os = ?,
		       arch = ?,
		       version = ?,
		       docker_version = ?,
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?
		   AND enrollment_token_hash = ?
		   AND enrollment_token_expires_at > ?
		   AND status != 'revoked'`,
		fingerprint, sqliteTime(s.now().Add(validity)), req.Hostname, req.OS, req.Arch, req.Version, req.DockerVersion,
		id, tokenHash, now)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrInvalidToken
	}
	// The token is spent once the agent holds its certificate.
	if err := db.Sync(ctx, s.db); err != nil {
		slog.Warn("sync database log", "err", err)
	}
	// A re-enrolled host replaces its credential; a session still open
	// with the old cert must not outlive it or block the new agent.
	s.disconnect(id)
	if fromHost {
		name = s.nameFromHostname(ctx, id, name, req.Hostname)
	}

	return &EnrollResponse{
		AgentID:    id,
		AgentName:  name,
		ClientCert: string(certPEM),
		ClientKey:  string(keyPEM),
		CACert:     string(s.pki.CACertPEM()),
		AgentURL:   s.AgentURL(),
	}, nil
}

// LookupByFingerprint is what the WS handler uses to resolve "who is this
// connected client" once mTLS has authenticated the cert.
func (s *Service) LookupByFingerprint(ctx context.Context, fingerprint string) (*Agent, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, status, version, os, arch, hostname, docker_version,
		       cert_fingerprint, last_seen_at, online_since, cert_expires_at, created_at, updated_at,
		       needs_setup, stacks_dir_path, stacks_dir_status, stacks_dir_error
		  FROM agents WHERE cert_fingerprint = ? OR pending_cert_fingerprint = ?`, fingerprint, fingerprint)
	a, err := scanAgent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

// -----------------------------------------------------------------------------
// Connection lifecycle (called by server.go)
// -----------------------------------------------------------------------------

func (s *Service) markOnline(ctx context.Context, ag *ConnectedAgent, hello HelloPayload) error {
	s.mu.Lock()
	if _, exists := s.connected[ag.ID]; exists {
		s.mu.Unlock()
		return ErrAlreadyOnline
	}
	s.connected[ag.ID] = ag
	s.mu.Unlock()

	var prevLayout sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT layout FROM agents WHERE id = ?`, ag.ID).Scan(&prevLayout); err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.mu.Lock()
		if s.connected[ag.ID] == ag {
			delete(s.connected, ag.ID)
		}
		s.mu.Unlock()
		return err
	}
	write := func(ctx context.Context) error { return s.writeOnline(ctx, ag, hello) }
	err := s.writeStatus(ctx, ag, true, write)
	if db.IsBusy(err) {
		// Retrying here could outlast the agent's wait for its welcome:
		// accept the session and write the row later.
		slog.Warn("agent status write busy, retrying in the background", "agent", ag.Name)
		if err = s.checkCert(ctx, ag); err == nil {
			go s.retryStatus(context.WithoutCancel(ctx), ag, true, write)
			return nil
		}
	}
	if err != nil {
		// The caller doesn't defer markOffline on failure, so the entry
		// would otherwise refuse every later connection as a duplicate.
		s.mu.Lock()
		if s.connected[ag.ID] == ag {
			delete(s.connected, ag.ID)
		}
		s.mu.Unlock()
		return err
	}
	// Only a change re-lists the notice; the periodic sync covers the rest.
	if prevLayout.String != hello.HelloLayout() {
		s.syncLegacyLayoutNotice(ctx)
	}
	return nil
}

// writeOnline stores the hello of ag and marks its row online.
func (s *Service) writeOnline(ctx context.Context, ag *ConnectedAgent, hello HelloPayload) error {
	d := hello.Daemon
	// Set online_since on the transition; preserve a previous value if
	// the agent reconnected within a short window (briefly flapped) by
	// only setting it when currently NULL. The fingerprint is checked
	// again because a re-enroll can replace it while this session waits
	// for its hello; Enroll updates the row before it disconnects, so
	// either this UPDATE misses or Enroll sees the map entry.
	res, err := s.db.ExecContext(ctx, `
		UPDATE agents
		   SET status = 'online',
		       hostname = ?,
		       os = ?,
		       arch = ?,
		       version = ?,
		       docker_version = ?,
		       daemon_os = ?,
		       daemon_arch = ?,
		       swarm_node_id = ?,
		       swarm_node_state = ?,
		       swarm_role = ?,
		       swarm_cluster_id = ?,
		       layout = ?,
		       cert_fingerprint = ?,
		       pending_cert_fingerprint = CASE WHEN pending_cert_fingerprint = ? THEN NULL ELSE pending_cert_fingerprint END,
		       cert_expires_at = ?,
		       last_seen_at = CURRENT_TIMESTAMP,
		       online_since = COALESCE(online_since, CURRENT_TIMESTAMP),
		       updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?
		   AND status NOT IN ('revoked', 'pending')
		   AND (cert_fingerprint = ? OR pending_cert_fingerprint = ?)`,
		hello.Hostname, hello.OS, hello.Arch, hello.Version, hello.DockerVersion,
		d.osCol(), d.archCol(), d.swarmCol(func(s *SwarmState) string { return s.NodeID }),
		d.swarmCol(func(s *SwarmState) string { return s.NodeState }),
		d.swarmCol(func(s *SwarmState) string { return s.Role }),
		d.swarmCol(func(s *SwarmState) string { return s.ClusterID }),
		hello.HelloLayout(),
		ag.certFP, ag.certFP, sqliteTime(ag.certNotAfter),
		ag.ID, ag.certFP, ag.certFP)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrCertReplaced
	}
	return nil
}

// checkCert is the WHERE clause of writeOnline as a read, which the write
// lock doesn't hold up.
func (s *Service) checkCert(ctx context.Context, ag *ConnectedAgent) error {
	var ok bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM agents
		 WHERE id = ?
		   AND status NOT IN ('revoked', 'pending')
		   AND (cert_fingerprint = ? OR pending_cert_fingerprint = ?))`, ag.ID, ag.certFP, ag.certFP).Scan(&ok)
	if err == nil && !ok {
		err = ErrCertReplaced
	}
	return err
}

// lockStatus serializes the status writes of agent id; call the result to
// unlock.
func (s *Service) lockStatus(id string) func() {
	v, _ := s.statusLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// errStatusStale: the row belongs to a newer session or none.
var errStatusStale = errors.New("agent status superseded")

// writeStatus runs write for the session of ag, unless the registry says
// otherwise by then. Writes of one agent run one after the other, so a
// late offline write can't overwrite a newer session.
func (s *Service) writeStatus(ctx context.Context, ag *ConnectedAgent, online bool, write func(context.Context) error) error {
	defer s.lockStatus(ag.ID)()
	s.mu.RLock()
	cur := s.connected[ag.ID]
	s.mu.RUnlock()
	if (online && cur != ag) || (!online && cur != nil) {
		return errStatusStale
	}
	return write(ctx)
}

// retryStatus repeats a status write until the lock is free, for at most
// statusRetryMax. A session whose certificate was replaced meanwhile ends.
func (s *Service) retryStatus(ctx context.Context, ag *ConnectedAgent, online bool, write func(context.Context) error) {
	err := db.RetryBusy(ctx, statusRetryMax, func() error { return s.writeStatus(ctx, ag, online, write) })
	switch {
	case err == nil && online:
		s.syncLegacyLayoutNotice(ctx)
	case errors.Is(err, ErrCertReplaced):
		ag.shutdown()
	case err != nil && !errors.Is(err, errStatusStale):
		slog.Warn("agent status write", "agent", ag.Name, "online", online, "err", err)
	}
}

func (s *Service) markOffline(ag *ConnectedAgent) {
	s.mu.Lock()
	cur, ok := s.connected[ag.ID]
	if ok && cur == ag {
		delete(s.connected, ag.ID)
	}
	s.mu.Unlock()
	if ok && cur != ag {
		// A newer session of the same agent is already online.
		return
	}
	if ag.removed.Load() {
		return
	}
	// Clear online_since on offline so the next online transition starts
	// the uptime clock fresh. Compliance + UX both want this behaviour.
	write := func(ctx context.Context) error {
		_, err := s.db.ExecContext(ctx, `UPDATE agents SET status = 'offline', online_since = NULL, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND status IN ('online', 'offline')`, ag.ID)
		return err
	}
	if err := s.writeStatus(context.Background(), ag, false, write); db.IsBusy(err) {
		go s.retryStatus(context.Background(), ag, false, write)
	}
	if s.notifs != nil {
		_, _ = s.notifs.Emit(context.Background(), notifications.EmitInput{
			Kind:     notifications.KindAgentOffline,
			Severity: notifications.SevWarning,
			Title:    "Agent offline: " + ag.Name,
			Body:     "Heartbeat lost — checking again in a few seconds",
			Link:     "/hosts/" + ag.ID,
			Perm:     rbac.PermHostsView,
			HostID:   ag.ID,
		})
	}
}

func (s *Service) touchHeartbeat(ctx context.Context, id string) {
	_, _ = s.db.ExecContext(ctx, `UPDATE agents SET last_seen_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
}

// disconnect ends the live session of agent id, if any. The entry leaves
// the registry right away so a replacement session isn't refused as a
// duplicate while the old read loop winds down.
func (s *Service) disconnect(id string) {
	s.mu.Lock()
	ag := s.connected[id]
	delete(s.connected, id)
	s.mu.Unlock()
	if ag != nil {
		ag.shutdown()
	}
}

// Disconnect forcibly severs the active WebSocket connection (if any)
// for the given agent id. Called by the delete-agent handler so a
// revoked agent can't keep holding an authenticated session. Safe to
// call on ids that aren't currently connected.
func (s *Service) Disconnect(id string) {
	s.disconnect(id)
}

// Connected returns a snapshot of currently-connected agents (for status
// pages / metrics).
func (s *Service) Connected() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.connected))
	for id := range s.connected {
		out = append(out, id)
	}
	return out
}

// GetConnected returns the live ConnectedAgent struct for the given id
// or nil if the agent is not currently connected.
func (s *Service) GetConnected(id string) *ConnectedAgent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.connected[id]
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAgent(r rowScanner) (*Agent, error) {
	var a Agent
	var version, osName, arch, hostname, dockerVersion, fingerprint sql.NullString
	var lastSeen, onlineSince, certExpires sql.NullTime
	var sdPath, sdStatus, sdError sql.NullString
	if err := r.Scan(&a.ID, &a.Name, &a.Status, &version, &osName, &arch, &hostname,
		&dockerVersion, &fingerprint, &lastSeen, &onlineSince, &certExpires, &a.CreatedAt, &a.UpdatedAt,
		&a.NeedsSetup, &sdPath, &sdStatus, &sdError); err != nil {
		return nil, err
	}
	if sdPath.Valid {
		a.StacksDir = &StacksDirState{Path: sdPath.String, Status: sdStatus.String, Error: sdError.String}
	}
	if version.Valid {
		a.Version = version.String
	}
	if osName.Valid {
		a.OS = osName.String
	}
	if arch.Valid {
		a.Arch = arch.String
	}
	if hostname.Valid {
		a.Hostname = hostname.String
	}
	if dockerVersion.Valid {
		a.DockerVersion = dockerVersion.String
	}
	if fingerprint.Valid {
		a.CertFingerprint = fingerprint.String
	}
	if lastSeen.Valid {
		t := lastSeen.Time
		a.LastSeenAt = &t
	}
	if onlineSince.Valid {
		t := onlineSince.Time
		a.OnlineSince = &t
	}
	if certExpires.Valid {
		t := certExpires.Time
		a.CertExpiresAt = &t
	}
	return &a, nil
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sqliteTime renders t in the layout SQLite's CURRENT_TIMESTAMP and
// datetime() use, so stored expiry values compare correctly as text.
func sqliteTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05")
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// markUninstalled records that the agent of ag removed itself from its
// host. Only the session's own certificate may do that.
func (s *Service) markUninstalled(ctx context.Context, ag *ConnectedAgent) error {
	if err := s.setUninstalled(ctx, ag); err != nil {
		return err
	}
	s.resolveManagerNotices(ctx, ag.ID)
	s.syncLegacyLayoutNotice(ctx)
	return nil
}

func (s *Service) setUninstalled(ctx context.Context, ag *ConnectedAgent) error {
	defer s.lockStatus(ag.ID)()
	res, err := s.db.ExecContext(ctx, `
		UPDATE agents
		   SET status = ?, online_since = NULL, last_seen_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ?
		   AND status NOT IN ('revoked', 'pending')
		   AND (cert_fingerprint = ? OR pending_cert_fingerprint = ?)`,
		StatusRemoved, ag.ID, ag.certFP, ag.certFP)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errNotActive
	}
	ag.removed.Store(true)
	s.mu.Lock()
	if s.connected[ag.ID] == ag {
		delete(s.connected, ag.ID)
	}
	s.mu.Unlock()
	return nil
}
