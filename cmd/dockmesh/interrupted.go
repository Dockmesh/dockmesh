package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/stacklock"
)

const interruptedNoticePrefix = "stacks.interrupted-redeploy:"

// dockerWatchInterval is how often watchInterrupted looks whether the
// local Docker daemon is back.
const dockerWatchInterval = 10 * time.Second

// reportInterrupted writes an audit entry per resolved container swap and
// raises one notice per stack; the stack's next successful deploy resolves
// it.
func reportInterrupted(n *notices.Service, a *audit.Service) host.InterruptedHook {
	return func(ctx context.Context, hostID, hostName, stack string, swaps []compose.InterruptedSwap) {
		ctx = context.WithoutCancel(ctx)
		var finished, undone, failed []string
		for _, s := range swaps {
			switch {
			case s.Error != "":
				failed = append(failed, s.Container+" ("+s.Error+")")
			case s.Outcome == compose.SwapFinished:
				finished = append(finished, s.Container)
			default:
				undone = append(undone, s.Container)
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
		body, severity := i18n.Msg("notice.redeploy_cut.body", notices.Bullets(append(finished, undone...))), notices.SevInfo
		if len(failed) > 0 {
			body, severity = i18n.Msg("notice.redeploy_cut.body_failed", notices.Bullets(failed)), notices.SevWarning
		}
		if err := n.Raise(ctx, notices.RaiseInput{
			Key:      interruptedNoticeKey(hostID, stack),
			Audience: notices.Admins(),
			Severity: severity,
			Title:    i18n.Msg("notice.redeploy_cut.title", stack, hostName),
			Body:     body,
			Link:     "/stacks/" + stack,
		}); err != nil {
			slog.Warn("interrupted redeploy notice", "stack", stack, "err", err)
		}
	}
}

func interruptedNoticeKey(hostID, stack string) string {
	return interruptedNoticePrefix + hostID + "/" + stack
}

// resolveInterrupted cleans up after redeploys that a crash of the server,
// the agent or Docker cut short on host id.
func resolveInterrupted(ctx context.Context, reg *host.Registry, locks *stacklock.Locks, id string) {
	err := reg.ResolveInterrupted(ctx, id, func(stack string) (func(), error) {
		return locks.TryLock(stacklock.HostKey(id, stack), stacklock.OpDeploy)
	})
	if err != nil {
		slog.Warn("look for interrupted redeploys", "host", id, "err", err)
	}
}

// watchInterrupted runs resolve at the start and each time the local
// Docker daemon is reachable again.
func watchInterrupted(ctx context.Context, connected func() bool, interval time.Duration, resolve func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	was := false
	for {
		now := connected()
		if now && !was {
			resolve()
		}
		was = now
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
