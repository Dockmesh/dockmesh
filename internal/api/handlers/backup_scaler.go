package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/audit"
	"github.com/dockmesh/dockmesh/internal/backup"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/stacklock"
)

// backupScaler scales Swarm services for the stop option of cluster backup
// jobs, through the manager write and service state of a manual scale.
type backupScaler struct{ h *Handlers }

// BackupScaler is the backup.StackScaler of the server.
func (h *Handlers) BackupScaler() backup.StackScaler { return backupScaler{h: h} }

func (b backupScaler) LockStack(clusterID, stack string) (func(), error) {
	if b.h.StackLocks == nil {
		return func() {}, nil
	}
	return b.h.StackLocks.TryLock(stacklock.ClusterKey(clusterID, stack), stacklock.OpBackup)
}

func (b backupScaler) ScaleService(ctx context.Context, clusterID, stack, service string, replicas uint64, by string) error {
	h := b.h
	if h.Clusters == nil || h.Deployments == nil {
		return errors.New("clusters are not available")
	}
	if !agents.ValidStackName(stack) || !agents.ValidObjectName(service) || !strings.HasPrefix(service, stack+"_") {
		return fmt.Errorf("invalid service %q of stack %q", service, stack)
	}
	// Stopping waits for a migration; bringing a service back never does.
	if replicas == 0 && h.Migrations != nil {
		active, err := h.Migrations.Store().HasActive(ctx, stack)
		if err != nil {
			return err
		}
		if active {
			return fmt.Errorf("stack %s is being migrated", stack)
		}
	}
	reader, err := h.Clusters.ReadHost(ctx, clusterID)
	if err != nil {
		return err
	}
	list, err := h.swarm().SwarmServices(ctx, reader)
	if err != nil {
		return err
	}
	var svc *agents.SwarmService
	for i := range list.Services {
		if s := list.Services[i]; s.Name == service && s.Stack == stack {
			svc = &list.Services[i]
			break
		}
	}
	if svc == nil {
		return fmt.Errorf("no service %s of stack %s on the cluster", service, stack)
	}
	switch svc.UpdateState {
	case "updating", "paused", "rollback_started", "rollback_paused":
		return fmt.Errorf("the update of service %s is not finished", service)
	}
	if svc.Mode != "replicated" {
		return fmt.Errorf("service %s runs in %s mode; only replicated services are scaled", service, svc.Mode)
	}
	managers, err := h.Clusters.WriteHosts(ctx, clusterID)
	if err != nil {
		return err
	}
	var prev uint64
	if svc.Replicas != nil {
		prev = *svc.Replicas
	}
	manager, err := h.writeSwarmScale(ctx, managers, stack, service, svc.ID, replicas, stacklock.OpBackup)
	if err == nil || errors.Is(err, host.ErrSwarmWriteUnknown) {
		if serr := h.Deployments.SetSwarmReplicas(ctx, stack, clusterID, service, replicas); serr != nil {
			slog.Warn("record swarm replicas", "stack", stack, "service", service, "err", serr)
		}
		h.forgetSwarmChanges(stack)
	}
	if h.Audit != nil {
		details := map[string]any{
			"action": "scale", "service": strings.TrimPrefix(service, stack+"_"), "previous": prev, "current": replicas,
			"cluster": clusterID, "manager": manager, "by": by,
		}
		if err != nil {
			details["error"] = err.Error()
		}
		h.Audit.Write(context.WithoutCancel(ctx), "", audit.ActionStackDeploy, stack, details)
	}
	return err
}
