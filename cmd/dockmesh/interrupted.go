package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

const (
	interruptedNoticePrefix = "stacks.interrupted-redeploy:"
	// leftoverNoticePrefix is for swaps that could not be resolved. It
	// stays open until a later look at the stack finds none.
	leftoverNoticePrefix = "stacks.interrupted-redeploy-failed:"
)

// interruptedInterval is how often all hosts are looked at again: for
// stacks that were busy, and after a crash of Docker alone.
const interruptedInterval = time.Minute

// reportInterrupted writes an audit entry per resolved container swap and
// keeps the stack's notices up to date. The stack's next successful deploy
// closes the one about resolved swaps.
func reportInterrupted(n *notices.Service, a *audit.Service) host.InterruptedHook {
	return func(ctx context.Context, hostID, hostName, stack string, swaps []compose.InterruptedSwap) {
		ctx = context.WithoutCancel(ctx)
		var done, failed []string
		for _, s := range swaps {
			if s.Error != "" {
				failed = append(failed, s.Container+" ("+s.Error+")")
			} else {
				done = append(done, s.Container)
			}
			if s.Outcome == "" {
				continue
			}
			details := map[string]string{"host": hostID, "service": s.Service, "container": s.Container, "outcome": s.Outcome}
			if s.Error != "" {
				details["error"] = s.Error
			}
			a.Write(ctx, "", audit.ActionRedeployResolved, stack, details)
		}
		in := notices.RaiseInput{
			Audience: notices.Admins(),
			Title:    i18n.Msg("notice.redeploy_cut.title", stack, hostName),
			Link:     "/stacks/" + stack,
		}
		if len(done) > 0 {
			in.Key, in.Severity = interruptedNoticeKey(hostID, stack), notices.SevInfo
			in.Body = i18n.Msg("notice.redeploy_cut.body", notices.Bullets(done))
			if err := n.Raise(ctx, in); err != nil {
				slog.Warn("interrupted redeploy notice", "stack", stack, "err", err)
			}
		}
		in.Key, in.Severity = leftoverNoticePrefix+hostID+"/"+stack, notices.SevWarning
		in.Body = i18n.Msg("notice.redeploy_cut.body_failed", notices.Bullets(failed))
		if err := setLeftoverNotice(ctx, n, len(failed) > 0, in); err != nil {
			slog.Warn("interrupted redeploy notice", "stack", stack, "err", err)
		}
	}
}

// setLeftoverNotice raises the notice again when its list changed, which
// Raise alone doesn't do for an open notice.
func setLeftoverNotice(ctx context.Context, n *notices.Service, active bool, in notices.RaiseInput) error {
	if active {
		if same, err := n.OpenWithBody(ctx, in.Key, in.Body); err != nil || same {
			return err
		}
	}
	if err := n.Resolve(ctx, in.Key); err != nil || !active {
		return err
	}
	return n.Raise(ctx, in)
}

func interruptedNoticeKey(hostID, stack string) string {
	return interruptedNoticePrefix + hostID + "/" + stack
}

// resolveInterrupted cleans up after redeploys that a crash of the server,
// the agent or Docker cut short on host id.
func resolveInterrupted(ctx context.Context, reg *host.Registry, locks *stacklock.Locks, deployments *stacks.DeploymentStore, id string) {
	err := reg.ResolveInterrupted(ctx, id, lockInterrupted(ctx, locks, deployments, id))
	if err != nil && !errors.Is(err, host.ErrNoDocker) && !errors.Is(err, host.ErrAgentOffline) {
		slog.Warn("look for interrupted redeploys", "host", id, "err", err)
	}
}

// lockInterrupted locks a stack for resolveInterrupted unless it isn't
// host id's to clean up.
func lockInterrupted(ctx context.Context, locks *stacklock.Locks, deployments *stacks.DeploymentStore, id string) func(stack string) (func(), error) {
	return func(stack string) (func(), error) {
		release, err := locks.TryLock(stacklock.HostKey(id, stack), stacklock.OpDeploy)
		if err != nil {
			return nil, err
		}
		// The server and an agent can share one Docker daemon, where the
		// other side may be in the middle of this very redeploy.
		d, err := deployments.Get(ctx, stack)
		switch {
		case err != nil:
		case d == nil || d.HostID != id:
			err = errors.New("the stack is not deployed on this host")
		case d.Status == stacks.DeploymentDeletePending:
			err = errors.New("the stack is being deleted")
		}
		if err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}

// watchInterrupted runs resolve for every host at once and then at each
// interval.
func watchInterrupted(ctx context.Context, interval time.Duration, hosts func() []string, resolve func(ctx context.Context, id string)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		for _, id := range hosts() {
			resolve(ctx, id)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
