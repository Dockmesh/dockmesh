package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/alerts"
	"github.com/dockmesh/dockmesh/internal/apitokens"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/auth"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/backup/targets"
	"github.com/dockmesh/dockmesh/internal/changelog"
	"github.com/dockmesh/dockmesh/internal/clientip"
	"github.com/dockmesh/dockmesh/internal/clusters"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/config"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/gitsource"
	"github.com/dockmesh/dockmesh/internal/globalenv"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/hosttags"
	"github.com/dockmesh/dockmesh/internal/invites"
	"github.com/dockmesh/dockmesh/internal/ldapauth"
	"github.com/dockmesh/dockmesh/internal/metrics"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/notify"
	"github.com/dockmesh/dockmesh/internal/oauth2auth"
	"github.com/dockmesh/dockmesh/internal/oidc"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/proxyimage"
	"github.com/dockmesh/dockmesh/internal/ratelimit"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/registries"
	"github.com/dockmesh/dockmesh/internal/saml"
	"github.com/dockmesh/dockmesh/internal/scanner"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/selfupdate"
	"github.com/dockmesh/dockmesh/internal/settings"
	"github.com/dockmesh/dockmesh/internal/setup"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmobjects"
	"github.com/dockmesh/dockmesh/internal/templates"
	"github.com/dockmesh/dockmesh/internal/updater"
	"github.com/dockmesh/dockmesh/internal/userprefs"
)

type Handlers struct {
	gitCreateMu sync.Mutex

	DB            *sql.DB
	Auth          *auth.Service
	Audit         *audit.Service
	Docker        *docker.Client // may be nil if the daemon was unreachable at startup
	Stacks        *stacks.Manager
	Deployments   *stacks.DeploymentStore
	DeployHistory *stacks.HistoryStore
	DeployTracker *deploy.Tracker
	Unfinished    *stacks.UnfinishedStore
	Notifications *notifications.Service
	Notices       *notices.Service
	Dependencies  *stacks.DependencyStore
	Compose       *compose.Service
	LoginLimiter  *ratelimit.Limiter
	// mfaDisableLimiter caps wrong codes on DELETE /mfa per user.
	mfaDisableLimiter *ratelimit.Limiter
	mfaLimiter        *ratelimit.Limiter // per IP; per account in auth.Service
	ldapLimits        authLimits
	inviteLimits      authLimits
	refreshLimits     authLimits
	Scanner           scanner.Scanner
	ScanStore         *scanner.Store
	Proxy             *proxy.Service
	ProxyImages       *proxyimage.Updater
	Updater           *updater.Service
	StackLocks        *stacklock.Locks
	// swarmHolds maps a stack's cluster lock key to the cancel func of the
	// goroutine that holds it while Swarm rolls out (holdWhileRollingOut).
	swarmHolds sync.Map
	// objectLocks serialises the writes to the secrets and configs of the
	// cluster page, striped by a hash of cluster, kind and name.
	objectLocks [64]sync.Mutex
	// swarmChangesCache holds recent reads of GET swarm-changes by
	// "<cluster>/<stack>".
	swarmChangesCache  sync.Map
	swarmChangesFlight singleflight.Group
	// swarmChangesUncached reads the changes anew on every request.
	swarmChangesUncached bool
	// swarmNoGrace drops the wait for an update Swarm hasn't reported yet.
	swarmNoGrace bool
	// namingKeyMu keeps two first deploys from making two naming keys.
	namingKeyMu sync.Mutex
	// nodeRemovePoll, when set, replaces a node remove's poll interval
	// and shortens its waits to 50 and 30 polls.
	nodeRemovePoll time.Duration
	// joinPoll, when set, replaces the join wait's poll interval and
	// shortens the wait to 30 polls.
	joinPoll      time.Duration
	Operations    *operations.Service
	UpdateWatcher *updater.Watcher
	OIDC          *oidc.Service
	SAML          *saml.Service
	LDAP          *ldapauth.Service
	OAuth2        *oauth2auth.Service
	Metrics       *metrics.Collector
	Notify        *notify.Service
	Alerts        *alerts.Service
	Backups       *backup.Service
	BackupTargets *targets.TargetStore
	Secrets       *secrets.Service
	Migrations    *migration.Service
	Drains        *migration.DrainService
	Agents        *agents.Service
	Hosts         *host.Registry
	HostTags      *hosttags.Service
	Clusters      *clusters.Service
	// SwarmOps replaces Hosts for the Swarm executor's writes and reads.
	SwarmOps        swarmOps
	Roles           *rbac.Store
	Settings        *settings.Store
	GlobalEnv       *globalenv.Store
	SwarmObjects    *swarmobjects.Store
	APITokens       *apitokens.Service
	Registries      *registries.Service
	GitSource       *gitsource.Service
	Templates       *templates.Service
	Invites         *invites.Service
	AuditRetention  *audit.Retention
	AuditWebhook    *audit.Webhook
	AgentUpgrade    *agents.UpgradeController
	Prom            *metrics.PromMetrics
	SelfUpdate      *selfupdate.Checker
	UpdateInstaller *selfupdate.Installer
	UserPrefs       *userprefs.Store
	SetupState      *setup.State     // first-run wizard state; nil = setup never active
	SetupCommit_    setup.CommitFunc // wizard's commit-runner — wired by main; nil = wizard cannot commit
	// SetupRestoreFresh hands a wizard restore of a new install to
	// setup-apply; nil restores in place (an unfinished older install).
	SetupRestoreFresh setup.RestorePrepareFunc
	ssoCodes          ssoCodes
	// System restore: the live paths, a restart request after staging,
	// and the end-of-setup step for a restore from the wizard.
	RestoreConfig  *config.Config
	RequestRestart func()
	FinishSetup    func() error
	// PublicURLs resolves the base URL users reach the server at and
	// where it came from; SSO callbacks and invite links use it.
	PublicURLs func() agents.Endpoints
	setupRuns  sync.Map // runID → *setup.Runner; populated when SetupCommit fires

	// ClientIPs resolves client addresses behind trusted proxies; the
	// router mounts its middleware.
	ClientIPs        *clientip.Resolver
	proxyNotice      *proxyNotice
	webInstallNotice *webInstallNotice
	// webInstallLimiter bounds the legacy web-port installer per IP.
	webInstallLimiter *ratelimit.Limiter
	// releaseSections is the embedded changelog, parsed once.
	releaseSections []*changelog.Section
	// attentionRows replaces the container fan-out of GET /attention in tests.
	attentionRows func(ctx context.Context) []containerRow
	// attentionCertRoutes replaces the proxy certificate probe of GET /attention in tests.
	attentionCertRoutes func(ctx context.Context) ([]proxy.Route, error)
	// backupVolumeCheck replaces the volume lookup of backup job writes in tests.
	backupVolumeCheck func(ctx context.Context, hostID, name string) error
	// ownVolumeSets replaces how a host's own volumes are listed in tests.
	ownVolumeSets func(ctx context.Context, hostID string) (host.OwnVolumes, error)
	// clusterPlan replaces the placement lookup of cluster backup jobs in tests.
	clusterPlan func(ctx context.Context, in backup.JobInput) (*backup.ClusterPlan, error)
	// stopCheck replaces the service check of the stop option in tests.
	stopCheck func(ctx context.Context, in backup.JobInput) error
	// gitWebhookTrigger replaces GitSource.TriggerSync in tests.
	gitWebhookTrigger func(ctx context.Context, stackName string)
	// pendingDeleteRuns holds the hosts whose pending stack deletes are
	// being finished, so a reconnect does not run them twice.
	pendingDeleteRuns sync.Map
}

type Deps struct {
	DB             *sql.DB
	Auth           *auth.Service
	Audit          *audit.Service
	Docker         *docker.Client
	Stacks         *stacks.Manager
	Deployments    *stacks.DeploymentStore
	DeployHistory  *stacks.HistoryStore
	DeployTracker  *deploy.Tracker
	Unfinished     *stacks.UnfinishedStore
	Notifications  *notifications.Service
	Notices        *notices.Service
	Dependencies   *stacks.DependencyStore
	Compose        *compose.Service
	LoginLimiter   *ratelimit.Limiter
	Scanner        scanner.Scanner
	ScanStore      *scanner.Store
	Proxy          *proxy.Service
	ProxyImages    *proxyimage.Updater
	Updater        *updater.Service
	StackLocks     *stacklock.Locks
	Operations     *operations.Service
	UpdateWatcher  *updater.Watcher
	OIDC           *oidc.Service
	SAML           *saml.Service
	LDAP           *ldapauth.Service
	OAuth2         *oauth2auth.Service
	Metrics        *metrics.Collector
	Notify         *notify.Service
	Alerts         *alerts.Service
	Backups        *backup.Service
	BackupTargets  *targets.TargetStore
	Secrets        *secrets.Service
	Migrations     *migration.Service
	Drains         *migration.DrainService
	Agents         *agents.Service
	Hosts          *host.Registry
	HostTags       *hosttags.Service
	Clusters       *clusters.Service
	Roles          *rbac.Store
	Settings       *settings.Store
	GlobalEnv      *globalenv.Store
	SwarmObjects   *swarmobjects.Store
	APITokens      *apitokens.Service
	Registries     *registries.Service
	GitSource      *gitsource.Service
	Templates      *templates.Service
	Invites        *invites.Service
	AuditRetention *audit.Retention
	AuditWebhook   *audit.Webhook
	AgentUpgrade   *agents.UpgradeController
	Prom           *metrics.PromMetrics
	SelfUpdate     *selfupdate.Checker
	// UpdateInstaller is nil where the server cannot install updates itself.
	UpdateInstaller *selfupdate.Installer
	UserPrefs       *userprefs.Store
	// Changelog is CHANGELOG.md as embedded in the binary.
	Changelog         string
	SetupState        *setup.State
	SetupCommit_      setup.CommitFunc
	SetupRestoreFresh setup.RestorePrepareFunc
	RestoreConfig     *config.Config
	RequestRestart    func()
	FinishSetup       func() error
	PublicURLs        func() agents.Endpoints
}

func New(d Deps) *Handlers {
	h := &Handlers{
		DB:                d.DB,
		Auth:              d.Auth,
		Audit:             d.Audit,
		Docker:            d.Docker,
		Stacks:            d.Stacks,
		Deployments:       d.Deployments,
		DeployHistory:     d.DeployHistory,
		Unfinished:        d.Unfinished,
		DeployTracker:     d.DeployTracker,
		Notifications:     d.Notifications,
		Notices:           d.Notices,
		Dependencies:      d.Dependencies,
		Compose:           d.Compose,
		LoginLimiter:      d.LoginLimiter,
		Scanner:           d.Scanner,
		ScanStore:         d.ScanStore,
		Proxy:             d.Proxy,
		ProxyImages:       d.ProxyImages,
		Operations:        d.Operations,
		Updater:           d.Updater,
		StackLocks:        d.StackLocks,
		UpdateWatcher:     d.UpdateWatcher,
		OIDC:              d.OIDC,
		SAML:              d.SAML,
		LDAP:              d.LDAP,
		OAuth2:            d.OAuth2,
		Metrics:           d.Metrics,
		Notify:            d.Notify,
		Alerts:            d.Alerts,
		Backups:           d.Backups,
		BackupTargets:     d.BackupTargets,
		Secrets:           d.Secrets,
		Migrations:        d.Migrations,
		Drains:            d.Drains,
		Agents:            d.Agents,
		Hosts:             d.Hosts,
		HostTags:          d.HostTags,
		Clusters:          d.Clusters,
		Roles:             d.Roles,
		Settings:          d.Settings,
		GlobalEnv:         d.GlobalEnv,
		SwarmObjects:      d.SwarmObjects,
		APITokens:         d.APITokens,
		Registries:        d.Registries,
		GitSource:         d.GitSource,
		Templates:         d.Templates,
		Invites:           d.Invites,
		AuditRetention:    d.AuditRetention,
		AuditWebhook:      d.AuditWebhook,
		AgentUpgrade:      d.AgentUpgrade,
		Prom:              d.Prom,
		SelfUpdate:        d.SelfUpdate,
		UpdateInstaller:   d.UpdateInstaller,
		UserPrefs:         d.UserPrefs,
		SetupState:        d.SetupState,
		SetupCommit_:      d.SetupCommit_,
		SetupRestoreFresh: d.SetupRestoreFresh,
		RestoreConfig:     d.RestoreConfig,
		RequestRestart:    d.RequestRestart,
		FinishSetup:       d.FinishSetup,
		PublicURLs:        d.PublicURLs,

		mfaDisableLimiter: ratelimit.New(5, 15*time.Minute, 15*time.Minute),
		mfaLimiter:        ratelimit.New(20, 15*time.Minute, 15*time.Minute),
		ldapLimits:        newAuthLimits(loginIPMax, 10, loginIPWindow),
		inviteLimits:      newAuthLimits(10, 5, 15*time.Minute),
		refreshLimits:     newAuthLimits(300, 0, 5*time.Minute),
		proxyNotice:       &proxyNotice{notices: d.Notices},
		webInstallNotice:  newWebInstallNotice(d.Notices),
		webInstallLimiter: NewLoginLimiter(),
	}
	h.ClientIPs = clientip.New(func() string {
		if d.Settings == nil {
			return ""
		}
		return d.Settings.Get(settings.KeyTrustedProxies, "")
	})
	h.ClientIPs.OnUntrustedForward = h.proxyNotice.observe
	if d.Changelog != "" {
		sections, err := changelog.Parse(d.Changelog)
		if err != nil {
			slog.Warn("embedded changelog unreadable; what's new stays empty", "err", err)
		}
		h.releaseSections = sections
	}
	return h
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Warn("encode json", "err", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": errorCode(status, msg)})
}

// errorCode is the message's stable code, or a generic http_* one per status
// for messages that carry runtime detail; the UI shows those as sent.
func errorCode(status int, msg string) string {
	if c, ok := errorCodes[msg]; ok {
		return c
	}
	switch status {
	case http.StatusBadRequest:
		return "http_bad_request"
	case http.StatusUnauthorized:
		return "http_unauthorized"
	case http.StatusForbidden:
		return "http_forbidden"
	case http.StatusNotFound:
		return "http_not_found"
	case http.StatusConflict:
		return "http_conflict"
	case http.StatusRequestEntityTooLarge:
		return "http_too_large"
	case http.StatusUnprocessableEntity:
		return "http_unprocessable"
	case http.StatusTooManyRequests:
		return "http_too_many_requests"
	case http.StatusBadGateway:
		return "http_bad_gateway"
	case http.StatusServiceUnavailable:
		return "http_unavailable"
	case http.StatusGatewayTimeout:
		return "http_timeout"
	}
	if status >= 500 {
		return "http_internal"
	}
	return "http_error"
}

func decodeJSON(r *http.Request, dst any) error {
	// Permissive: unknown fields are silently ignored so forward-compat
	// clients (sending optional/future fields) don't get 400 "invalid body".
	// Individual handlers that need strict validation can still enforce it
	// on the decoded struct.
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}

// pickHost resolves the ?host=<id> query parameter against the host
// registry. Empty / missing / "local" returns the local docker daemon.
// Unknown / offline agents bubble up as ErrAgentOffline / ErrUnknownHost
// so the caller can return 503.
func (h *Handlers) pickHost(r *http.Request) (host.Host, error) {
	id := r.URL.Query().Get("host")
	if h.Hosts == nil {
		// Backwards compat: fall back to wrapping the docker.Client directly
		// so a server started without a registry still works.
		if h.Docker == nil {
			return nil, host.ErrNoDocker
		}
		return host.NewLocal(h.Docker), nil
	}
	return h.Hosts.Pick(id)
}
