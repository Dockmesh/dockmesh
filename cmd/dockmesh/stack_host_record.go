package main

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

const hostRecordedNoticePrefix = "stacks.host-recorded:"

const (
	hostlessNoticeKey = "stacks.hostless"
	// hostlessNoticeMax caps the stacks named in the notice; the Stacks
	// page lists all of them.
	hostlessNoticeMax = 20
)

// hostRecordRetry is how often the stacks still waiting are looked at
// again, for a Docker daemon that came up after the server.
const hostRecordRetry = 5 * time.Minute

// stackHostRecorder records the host of the stacks that had none at the
// upgrade, from the Dockmesh containers they run.
type stackHostRecorder struct {
	deployments *stacks.DeploymentStore
	stacks      *stacks.Manager
	hosts       func(ctx context.Context) ([]host.Info, error)
	containers  func(ctx context.Context, hostID string) ([]container.Summary, error)
	audit       *audit.Service
	notices     *notices.Service
	started     time.Time

	mu      sync.Mutex
	again   atomic.Bool
	waiting atomic.Bool
}

func newStackHostRecorder(ds *stacks.DeploymentStore, mgr *stacks.Manager, reg *host.Registry, a *audit.Service, n *notices.Service) *stackHostRecorder {
	return &stackHostRecorder{
		deployments: ds,
		stacks:      mgr,
		hosts:       reg.List,
		containers: func(ctx context.Context, hostID string) ([]container.Summary, error) {
			h, err := reg.Pick(hostID)
			if err != nil {
				return nil, err
			}
			return h.ListContainers(ctx, true)
		},
		audit:   a,
		notices: n,
		started: time.Now(),
	}
}

// run looks at every host and decides what it can. It reports whether
// stacks are still waiting. Calls while one runs are folded into one more
// pass of that run, so an agent that reconnects in a loop can't pile up
// listings of every host.
func (r *stackHostRecorder) run(ctx context.Context) bool {
	r.again.Store(true)
	ctx = context.WithoutCancel(ctx)
	// A call that came after the last pass but before the unlock found the
	// lock taken: the check after the unlock runs its pass.
	for r.again.Load() {
		if !r.mu.TryLock() {
			return true
		}
		for r.again.Swap(false) {
			r.waiting.Store(r.pass(ctx))
		}
		r.mu.Unlock()
	}
	return r.waiting.Load()
}

func (r *stackHostRecorder) pass(ctx context.Context) bool {
	defer func() {
		if err := r.syncNotice(ctx); err != nil {
			slog.Warn("stacks without a host notice", "err", err)
		}
	}()
	pending, err := r.deployments.UnrecordedHosts(ctx)
	if err != nil {
		slog.Warn("stacks without a host", "err", err)
		return true
	}
	if len(pending) == 0 {
		return false
	}
	listing, err := r.list(ctx)
	if err != nil {
		slog.Warn("stacks without a host: list hosts", "err", err)
		return true
	}
	recorded, err := r.deployments.RecordUnrecordedHosts(ctx, r.stacks, listing)
	for _, rec := range recorded {
		r.report(ctx, rec)
	}
	if err != nil {
		slog.Warn("stacks without a host", "err", err)
		return true
	}
	pending, err = r.deployments.UnrecordedHosts(ctx)
	return err != nil || len(pending) > 0
}

// list lists the containers of the server and of every agent that can run
// stacks. A pending, revoked or removed agent runs none.
func (r *stackHostRecorder) list(ctx context.Context) (stacks.HostListing, error) {
	hosts, err := r.hosts(ctx)
	if err != nil {
		return stacks.HostListing{}, err
	}
	l := stacks.HostListing{Complete: true}
	for _, h := range hosts {
		if h.Kind != "local" && h.Status != "online" && h.Status != "offline" {
			continue
		}
		cs, err := r.containers(ctx, h.ID)
		if err != nil {
			slog.Debug("stacks without a host: list containers", "host", h.ID, "err", err)
			l.Complete = false
			l.Unlisted = append(l.Unlisted, h.ID)
			continue
		}
		for _, c := range cs {
			l.Containers = append(l.Containers, stacks.ContainerInfo{Labels: c.Labels, HostID: h.ID, Running: c.State == container.StateRunning})
		}
	}
	return l, nil
}

func (r *stackHostRecorder) report(ctx context.Context, rec stacks.RecordedHost) {
	name := r.hostName(ctx, rec.HostID)
	slog.Info("recorded the host of a stack from its containers", "stack", rec.Stack, "host", rec.HostID)
	r.audit.Write(ctx, "", audit.ActionStackHostRecorded, rec.Stack, map[string]any{
		"host_id":    rec.HostID,
		"host_name":  name,
		"containers": rec.Containers,
	})
	if err := r.notices.Raise(ctx, notices.RaiseInput{
		Key:      hostRecordedNoticePrefix + rec.Stack,
		Audience: notices.Admins(),
		Severity: notices.SevInfo,
		Title:    i18n.Msg("notice.host_recorded.title", rec.Stack, name),
		Body:     i18n.Msg("notice.host_recorded.body", rec.Stack, name),
		Link:     "/stacks/" + rec.Stack,
	}); err != nil {
		slog.Warn("host recorded notice", "stack", rec.Stack, "err", err)
	}
}

func (r *stackHostRecorder) hostName(ctx context.Context, id string) string {
	return r.hostNames(ctx, []string{id})
}

// hostNames joins the names of the hosts ids, an id where the name is
// unknown.
func (r *stackHostRecorder) hostNames(ctx context.Context, ids []string) string {
	names := map[string]string{}
	if hosts, err := r.hosts(ctx); err == nil {
		for _, h := range hosts {
			if h.Name != "" {
				names[h.ID] = h.Name
			}
		}
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, cmp.Or(names[id], id))
	}
	return strings.Join(out, ", ")
}

// syncNotice keeps the admin notice listing the stacks from before the
// upgrade that still have no host in step with that list, and closes it
// once the list is empty. A stack that waits for a host that could not be
// listed counts only once the recorder has looked for a retry interval,
// so agents that connect right after the start don't make the notice
// flicker.
func (r *stackHostRecorder) syncNotice(ctx context.Context) error {
	list, err := r.deployments.HostlessStacks(ctx, r.stacks)
	if err != nil {
		return err
	}
	if time.Since(r.started) < hostRecordRetry {
		list = slices.DeleteFunc(list, func(h stacks.HostlessStack) bool { return h.Reason == stacks.HostlessListingFailed })
	}
	if len(list) == 0 {
		return r.notices.Resolve(ctx, hostlessNoticeKey)
	}
	items := make([]i18n.Text, 0, min(len(list), hostlessNoticeMax+1))
	for i, h := range list {
		if i == hostlessNoticeMax {
			items = append(items, i18n.Msg("notice.and_more", len(list)-i))
			break
		}
		hosts := r.hostNames(ctx, h.Hosts)
		switch h.Reason {
		case stacks.HostlessSeveralHosts:
			items = append(items, i18n.Msg("notice.stacks_hostless.several", h.Stack, hosts))
		case stacks.HostlessDeployedElsewhere:
			items = append(items, i18n.Msg("notice.stacks_hostless.elsewhere", h.Stack, hosts))
		case stacks.HostlessListingFailed:
			items = append(items, i18n.Msg("notice.stacks_hostless.unlisted", h.Stack, hosts))
		default:
			items = append(items, i18n.Msg("notice.stacks_hostless.none", h.Stack))
		}
	}
	body := i18n.Msg("notice.stacks_hostless.body", notices.Bullets(items))
	same, err := r.notices.OpenWithBody(ctx, hostlessNoticeKey, body)
	if err != nil || same {
		return err
	}
	// Raise leaves an open notice as it is, so a changed list replaces it.
	if err := r.notices.Resolve(ctx, hostlessNoticeKey); err != nil {
		return err
	}
	return r.notices.Raise(ctx, notices.RaiseInput{
		Key:      hostlessNoticeKey,
		Audience: notices.Admins(),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.stacks_hostless.title", strconv.Itoa(len(list))),
		Body:     body,
		Link:     "/stacks?hostless=1",
	})
}

// retry runs the recorder until no stack waits any more.
func (r *stackHostRecorder) retry(ctx context.Context, every time.Duration) {
	if !r.run(ctx) {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !r.run(ctx) {
				return
			}
		}
	}
}
