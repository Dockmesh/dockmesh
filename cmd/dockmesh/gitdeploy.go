package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/notifications"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type hostPicker interface {
	Pick(id string) (host.Host, error)
}

// gitDeployer runs the deploy after a git sync brought a new commit.
type gitDeployer struct {
	stacks      *stacks.Manager
	deployments *stacks.DeploymentStore
	history     *stacks.HistoryStore
	hosts       hostPicker
	globals     deploy.GlobalVars
	notifs      *notifications.Service
	notices     *notices.Service
	commit      func(ctx context.Context, stack string) string
	// clearPending drops the stack's pending commit once the deploy holds
	// the stack, since it deploys the stack's current files.
	clearPending func(ctx context.Context, stack string) error
	locks        *stacklock.Locks
	lockWait     time.Duration // gitDeployLockWait when zero
	isAdmin      func(userID string) bool
	// migrating reports an unfinished migration of the stack.
	migrating func(ctx context.Context, stack string) (bool, error)
}

// gitDeployLockWait is how long a git deploy waits for another operation on
// the stack to finish before its commit is stored as pending. The wait stays
// short because it eats into the webhook sync's time budget.
const gitDeployLockWait = 2 * time.Minute

// deploy runs on the stack's deployment host, or the host it was created
// for, with the same globals and default override as a manual deploy.
func (g *gitDeployer) deploy(ctx context.Context, stackName string) (any, error) {
	hostID, err := g.deployHost(ctx, stackName)
	if err != nil {
		return nil, err
	}
	wait := g.lockWait
	if wait == 0 {
		wait = gitDeployLockWait
	}
	lockCtx, cancel := context.WithTimeout(ctx, wait)
	release, err := g.locks.Lock(lockCtx, stacklock.HostKey(hostID, stackName), stacklock.OpGitDeploy)
	cancel()
	if err != nil {
		return nil, err
	}
	defer release()
	return g.deployLocked(ctx, stackName, hostID)
}

// deployNow deploys a pending commit, or returns the *stacklock.BusyError
// when the stack is still busy.
func (g *gitDeployer) deployNow(ctx context.Context, stackName string) (any, error) {
	hostID, err := g.deployHost(ctx, stackName)
	if err != nil {
		return nil, err
	}
	release, err := g.locks.TryLock(stacklock.HostKey(hostID, stackName), stacklock.OpGitDeploy)
	if err != nil {
		return nil, err
	}
	defer release()
	return g.deployLocked(ctx, stackName, hostID)
}

// stackSnapshot reads the files of a stack with those a deploy on hostID
// reads besides them. A host that can't be reached counts as one with the
// classic engine.
func stackSnapshot(ctx context.Context, sm *stacks.Manager, globals deploy.GlobalVars, hosts hostPicker, hostID, stack string) (*stacks.Snapshot, error) {
	snap, err := sm.Snapshot(stack) //nolint:contextcheck // reads files only
	if err != nil {
		return nil, err
	}
	if h, err := hosts.Pick(hostID); err == nil {
		ctx = host.WithEngine(ctx, h)
	}
	if err := deploy.AddReferencedFiles(ctx, globals, sm, snap, []byte(snap.Detail.Compose), snap.ActiveOverride, snap.OverrideFile); err != nil {
		return nil, err
	}
	return snap, nil
}

// changedStackFiles lists the files of a stack that differ from what was
// last confirmed, as the next deploy on hostID would.
func changedStackFiles(ctx context.Context, sm *stacks.Manager, globals deploy.GlobalVars, hosts hostPicker, hostID, stack string) ([]string, error) {
	snap, err := stackSnapshot(ctx, sm, globals, hosts, hostID, stack)
	if err != nil {
		return nil, err
	}
	return snap.Changed, nil
}

func (g *gitDeployer) deployLocked(ctx context.Context, stackName, hostID string) (any, error) {
	if g.migrating != nil {
		if active, err := g.migrating(ctx, stackName); err != nil {
			return nil, err
		} else if active {
			return nil, migration.ErrMigrationActive
		}
	}
	// A pending commit left behind would deploy again on this release.
	if g.clearPending != nil {
		if err := g.clearPending(ctx, stackName); err != nil {
			return nil, fmt.Errorf("clear pending git deploy: %w", err)
		}
	}
	// Files and host are read under the lock, so a rollback or deploy that
	// ran while this waited is not undone with a stale snapshot.
	if now, err := g.hostOf(ctx, stackName); err != nil {
		return nil, err
	} else if now != hostID {
		return nil, fmt.Errorf("stack %s moved to host %s while the deploy waited", stackName, now)
	}
	if err := g.stacks.CheckGitDeploy(ctx, stackName); err != nil {
		return nil, err
	}
	snap, err := stackSnapshot(ctx, g.stacks, g.globals, g.hosts, hostID, stackName)
	if err != nil {
		return nil, err
	}
	if len(snap.Changed) > 0 {
		return nil, g.stacks.HoldGitDeploy(ctx, stackName, snap.Changed)
	}
	detail := snap.Detail
	dir, err := g.stacks.Dir(stackName)
	if err != nil {
		return nil, err
	}
	gitSHA := ""
	if g.commit != nil {
		gitSHA = g.commit(ctx, stackName)
	}
	spec := deploy.Spec{}
	var res *compose.DeployResult
	start := time.Now()
	deployErr := func() error {
		target, err := g.hosts.Pick(hostID)
		if err != nil {
			return fmt.Errorf("host %s: %w", hostID, err)
		}
		if spec, err = deploy.ResolveSnapshot(deploy.WithSnapshotFiles(host.WithEngine(ctx, target), snap), g.globals, g.stacks, dir, snap, host.ResolvesStackPaths(target)); err != nil {
			return err
		}
		if err := g.checkOwnVolumes(deploy.WithSnapshotFiles(ctx, snap), target, stackName, spec); err != nil {
			return err
		}
		applied, err := host.NowApplied(deploy.WithSnapshotFiles(ctx, snap), target, stackName, spec.Compose, spec.Env)
		if err != nil {
			return err
		}
		// Force-pull so a new push under the same tag is picked up even
		// when compose.yaml did not change.
		if res, err = target.DeployStack(deploy.WithSnapshotFiles(compose.WithForcePull(ctx), snap), stackName, spec.Compose, spec.Env); err == nil {
			g.noticeNowApplied(ctx, stackName, applied)
		}
		return err
	}()
	durationMS := time.Since(start).Milliseconds()
	// A deploy that ran out of time is still recorded and reported.
	ctx = context.WithoutCancel(ctx)
	// A delete while the deploy ran must not leave a deployment row behind.
	if _, gerr := g.stacks.Get(stackName); deployErr == nil && gerr != nil && !errors.Is(gerr, stacks.ErrLinkHeld) {
		slog.Warn("git auto-deploy: stack deleted during the deploy", "stack", stackName)
		return nil, fmt.Errorf("stack %s was deleted during the deploy", stackName)
	}
	if deployErr == nil {
		if err := g.deployments.Set(ctx, stackName, hostID, "deployed"); err != nil {
			slog.Warn("git auto-deploy: set stack deployment", "stack", stackName, "host", hostID, "err", err)
		}
	}
	g.notify(ctx, stackName, hostID, gitSHA, res, deployErr)

	if g.history != nil {
		services := make([]stacks.DeployHistoryService, 0)
		if res != nil {
			for _, s := range res.Services {
				services = append(services, stacks.DeployHistoryService{Service: s.Name, Image: s.Image})
			}
		}
		errMsg := ""
		if deployErr != nil {
			errMsg = deployErr.Error()
		}
		if _, err := g.history.RecordGit(ctx, stackName, hostID, detail.Compose, spec.Override,
			services, deployErr == nil, durationMS, gitSHA, errMsg); err != nil {
			slog.Warn("git auto-deploy: record history failed", "stack", stackName, "err", err)
		}
	}
	if deployErr != nil {
		return nil, deployErr
	}
	return res, nil
}

// checkOwnVolumes lets a git deploy mount one of Dockmesh's own volumes only
// when an admin deployed the stack with it: nobody is there to be asked,
// and the files come from whoever can push to the repository.
func (g *gitDeployer) checkOwnVolumes(ctx context.Context, target host.Host, stackName string, spec deploy.Spec) error {
	own, added, err := host.OwnVolumesNotKept(ctx, target, stackName, spec.Compose, spec.Env)
	if err != nil {
		return fmt.Errorf("check the volumes of the stack: %w", err)
	}
	if len(own) == 0 {
		return nil
	}
	dep, err := g.deployments.Get(ctx, stackName)
	if err != nil {
		return fmt.Errorf("check the deployment of the stack: %w", err)
	}
	// The history and the containers of a deleted stack stay; its deployment
	// row doesn't, so a new stack under that name starts without approval.
	if len(added) == 0 && dep != nil && dep.HostID == target.ID() && g.history != nil && g.isAdmin != nil {
		by, err := g.history.LastDeployer(ctx, stackName, target.ID())
		if err != nil {
			return fmt.Errorf("check who deployed the stack: %w", err)
		}
		if by != "" && g.isAdmin(by) {
			return nil
		}
	}
	return fmt.Errorf("the stack mounts %s, which Dockmesh itself uses; an admin has to deploy it by hand once to allow that, or remove the mount", strings.Join(own, ", "))
}

// errNoHost stops an auto-deploy of a stack nobody chose a host for. The
// server is not a safe guess: the stack may have belonged to another host,
// and whoever controls its repository need not have rights here.
var errNoHost = errors.New("the stack has no host yet; deploy it once by hand to choose one")

// deployHost is hostOf, with a notification when the stack has no host.
func (g *gitDeployer) deployHost(ctx context.Context, stackName string) (string, error) {
	hostID, err := g.hostOf(ctx, stackName)
	if errors.Is(err, errNoHost) {
		g.notify(ctx, stackName, "", "", nil, err)
	}
	return hostID, err
}

func (g *gitDeployer) hostOf(ctx context.Context, stackName string) (string, error) {
	hostID, err := g.deployments.HostOf(ctx, stackName)
	if err != nil {
		return "", err
	}
	if hostID == "" {
		return "", errNoHost
	}
	return hostID, nil
}

func (g *gitDeployer) notify(ctx context.Context, stackName, hostID, gitSHA string, res *compose.DeployResult, deployErr error) {
	if g.notifs == nil {
		return
	}
	in := notifications.EmitInput{
		Link:      "/stacks/" + stackName,
		Perm:      rbac.PermStacksView,
		HostID:    hostID,
		StackName: stackName,
	}
	switch {
	case deployErr != nil:
		in.Kind, in.Severity = notifications.KindDeployFail, notifications.SevError
		in.Title = "Git auto-deploy failed: " + stackName
		in.Body = deployErr.Error()
	case res != nil:
		in.Kind, in.Severity = notifications.KindDeployOK, notifications.SevSuccess
		in.Title = "Git auto-deploy: " + stackName
		in.Body = "stack synced from git"
		if len(gitSHA) >= 7 {
			in.Body = "synced to " + gitSHA[:7] + " — " + countServicesString(len(res.Services))
		}
	default:
		return
	}
	_, _ = g.notifs.Emit(ctx, in)
}

// SettingsNowApplyNoticeKey is the notice a git deploy raises when it takes
// over containers of the classic engine and starts to apply settings.
func SettingsNowApplyNoticeKey(stack string) string { return "stacks.settings-now-apply:" + stack }

// noticeNowApplied tells the stack's deployers which settings a git deploy
// starts to apply; nobody is there to confirm them, so it goes ahead.
func (g *gitDeployer) noticeNowApplied(ctx context.Context, stack string, applied []compose.KeyWarning) {
	if len(applied) == 0 || g.notices == nil {
		return
	}
	items := make([]string, 0, len(applied))
	for _, w := range applied {
		items = append(items, strings.TrimPrefix(w.Service+": "+w.Key, ": "))
	}
	// An open notice keeps its text when raised again, so an older list is
	// resolved first.
	if err := g.notices.Resolve(ctx, SettingsNowApplyNoticeKey(stack)); err != nil {
		slog.Warn("git auto-deploy: resolve settings now apply notice", "stack", stack, "err", err)
	}
	if err := g.notices.Raise(ctx, notices.RaiseInput{
		Key:      SettingsNowApplyNoticeKey(stack),
		Audience: notices.WithPermission(string(rbac.PermStacksDeploy)),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.settings_now_apply.title", stack),
		Body:     i18n.Msg("notice.settings_now_apply.body", notices.Bullets(items)),
		Link:     "/stacks/" + stack,
	}); err != nil {
		slog.Warn("git auto-deploy: settings now apply notice", "stack", stack, "err", err)
	}
}
