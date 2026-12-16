package main

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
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
	// leftoverNoticePrefix is for swaps that ended with an error. A deploy
	// doesn't close it, only a look that finds no failed or skipped swap,
	// or the stack leaving the host.
	leftoverNoticePrefix = "stacks.interrupted-redeploy-failed:"
)

// interruptedInterval is how often all hosts are looked at again: for
// stacks that were busy, and after a crash of Docker alone.
const interruptedInterval = time.Minute

// reportInterrupted writes one audit entry for the container swaps that
// were resolved and keeps the stack's notices up to date. The stack's next
// successful deploy closes the one about resolved swaps.
func reportInterrupted(n *notices.Service, a *audit.Service) host.InterruptedHook {
	return func(ctx context.Context, hostID, hostName, stack string, swaps []compose.InterruptedSwap) {
		ctx = context.WithoutCancel(ctx)
		var done, failed []string
		byOutcome := map[string][]string{}
		skipped := false
		for _, s := range swaps {
			if s.Outcome == compose.SwapSkipped {
				skipped = true
				continue
			}
			if s.Error != "" {
				failed = append(failed, s.Container+" ("+s.Error+")")
			} else {
				done = append(done, s.Container)
			}
			if s.Outcome != "" {
				byOutcome[s.Outcome] = append(byOutcome[s.Outcome], s.Container)
			}
		}
		if len(byOutcome) > 0 {
			details := map[string]any{"host": hostID}
			for outcome, containers := range byOutcome {
				details[outcome] = containers
			}
			if len(failed) > 0 {
				details["errors"] = failed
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
		if len(failed) == 0 && skipped {
			return
		}
		in.Key, in.Severity = leftoverNoticeKey(hostID, stack), notices.SevWarning
		in.Body = i18n.Msg("notice.redeploy_cut.body_failed", notices.Bullets(failed))
		if err := setLeftoverNotice(ctx, n, len(failed) > 0, in); err != nil {
			slog.Warn("interrupted redeploy notice", "stack", stack, "err", err)
		}
	}
}

// setLeftoverNotice closes the notice, or raises it again when its list
// changed, which Raise alone doesn't do for an open one.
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

func leftoverNoticeKey(hostID, stack string) string {
	return leftoverNoticePrefix + hostID + "/" + stack
}

// interruptedSweep cleans up after redeploys that a crash of the server,
// an agent or Docker cut short.
type interruptedSweep struct {
	hosts       *host.Registry
	locks       *stacklock.Locks
	deployments *stacks.DeploymentStore
	notices     *notices.Service
	running     sync.Map // host IDs being looked at
}

func (s *interruptedSweep) run(ctx context.Context, id string) {
	if _, busy := s.running.LoadOrStore(id, true); busy {
		return
	}
	defer s.running.Delete(id)
	open, err := s.openNotices(ctx, id)
	if err == nil {
		err = s.hosts.ResolveInterrupted(ctx, id, open, s.lock(ctx, id))
	}
	if err != nil {
		slog.Debug("look for interrupted redeploys", "host", id, "err", err)
	}
}

// openNotices returns the stacks on host id with an open warning about a
// failed swap, and closes the notices of stacks that are gone from the
// host.
func (s *interruptedSweep) openNotices(ctx context.Context, id string) ([]string, error) {
	list, err := s.notices.Open(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range list {
		stack, failed := strings.CutPrefix(n.Key, leftoverNoticeKey(id, ""))
		if !failed {
			var ok bool
			if stack, ok = strings.CutPrefix(n.Key, interruptedNoticeKey(id, "")); !ok {
				continue
			}
		}
		d, err := s.deployments.Get(ctx, stack)
		if err != nil {
			return nil, err
		}
		if d == nil || d.HostID != id {
			if err := s.notices.Resolve(ctx, n.Key); err != nil {
				return nil, err
			}
		} else if failed {
			out = append(out, stack)
		}
	}
	return out, nil
}

// lock locks a stack unless it isn't host id's to clean up.
func (s *interruptedSweep) lock(ctx context.Context, id string) func(stack string) (func(), error) {
	return func(stack string) (func(), error) {
		// Before taking the lock too: a pending delete gives up on a busy
		// stack until the agent connects again.
		if err := s.owned(ctx, id, stack); err != nil {
			return nil, err
		}
		release, err := s.locks.TryLock(stacklock.HostKey(id, stack), stacklock.OpCleanup)
		if err != nil {
			return nil, err
		}
		if err := s.owned(ctx, id, stack); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
}

// owned refuses a stack that is recorded elsewhere or being deleted. The
// server and an agent can share one Docker daemon, where the other side
// may be in the middle of this very redeploy.
func (s *interruptedSweep) owned(ctx context.Context, id, stack string) error {
	d, err := s.deployments.Get(ctx, stack)
	switch {
	case err != nil:
		return err
	case d == nil || d.HostID != id:
		return errors.New("the stack is not deployed on this host")
	case d.Status == stacks.DeploymentDeletePending:
		return errors.New("the stack is being deleted")
	}
	return nil
}

// watchInterrupted looks at all hosts right away and then at each interval.
func watchInterrupted(ctx context.Context, interval time.Duration, hosts func() []string, look func(ctx context.Context, id string)) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		for _, id := range hosts() {
			go look(ctx, id)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
