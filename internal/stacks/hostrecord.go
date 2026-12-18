package stacks

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const hostScanRow = "@scan"

// Only containers Dockmesh deployed for a stack count: anyone can start a
// compose project of the same name with the docker CLI, and Dockmesh refuses
// these labels in compose files.
const (
	labelComposeProject = "com.docker.compose.project"
	labelManaged        = "dockmesh.managed"
	labelComponent      = "dockmesh.component"
)

// HostListing is the containers of every host that could be listed.
// Complete is false when a host a stack may run on could not be; Unlisted
// names those hosts.
type HostListing struct {
	Containers []ContainerInfo
	Complete   bool
	Unlisted   []string
}

// Why a stack from before the upgrade still has no host.
const (
	HostlessListingFailed     = "listing_failed"
	HostlessSeveralHosts      = "several_hosts"
	HostlessNoHost            = "no_host"
	HostlessDeployedElsewhere = "deployed_elsewhere"
)

// HostlessStack is a stack from before the upgrade that still has no
// host. Hosts are where its containers run, or for HostlessListingFailed
// the hosts that could not be listed.
type HostlessStack struct {
	Stack  string
	Reason string
	Hosts  []string
}

// RecordedHost is a stack whose host was recorded from its containers.
type RecordedHost struct {
	Stack      string
	HostID     string
	Containers int
}

// MarkUnrecordedHosts lists, once, every stack directory without a
// recorded host. The scan row and the list are written in one transaction,
// so a stack created after the first start is never listed. When that
// fails, the scan row is removed anyway and no stack gets a host this way:
// a later start could not tell the stacks created in between from the old
// ones.
func (s *DeploymentStore) MarkUnrecordedHosts(ctx context.Context, mgr *Manager) error {
	err := s.markUnrecordedHosts(ctx, mgr)
	if err != nil {
		if _, dropErr := s.db.ExecContext(ctx, `DELETE FROM stack_host_unrecorded WHERE stack = ?`, hostScanRow); dropErr != nil {
			return errors.Join(err, dropErr)
		}
	}
	return err
}

func (s *DeploymentStore) markUnrecordedHosts(ctx context.Context, mgr *Manager) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM stack_host_unrecorded WHERE stack = ?`, hostScanRow)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	entries, err := os.ReadDir(mgr.rootAbs)
	if err != nil {
		return err
	}
	var marked []string
	for _, e := range entries {
		if !e.IsDir() || ValidateName(e.Name()) != nil {
			continue
		}
		has, err := hasHost(ctx, tx, e.Name())
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO stack_host_unrecorded (stack) VALUES (?) ON CONFLICT (stack) DO NOTHING`, e.Name()); err != nil {
			return err
		}
		marked = append(marked, e.Name())
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(marked) > 0 {
		slog.Info("stacks without a recorded host, looking for their containers", "stacks", marked)
	}
	return nil
}

func hasHost(ctx context.Context, tx *sql.Tx, stack string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM stack_deployments WHERE stack_name = ? AND target_id != '')
		     + (SELECT COUNT(*) FROM stack_targets WHERE stack_name = ? AND host_id != '')`,
		stack, stack).Scan(&n)
	return n > 0, err
}

// UnrecordedHosts returns the listed stacks not decided yet.
func (s *DeploymentStore) UnrecordedHosts(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT stack FROM stack_host_unrecorded WHERE stack != ? AND reason IN ('', ?) ORDER BY stack`,
		hostScanRow, HostlessListingFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// RecordUnrecordedHosts decides every listed stack: the host its containers
// run on when that is exactly one and Dockmesh deployed it there last,
// nothing when they run on several or, with
// a complete listing, on none. Without a complete listing a stack seen on
// one host or on none waits, since an unlisted host may run it as well.
// A stack that got a host in the meantime keeps it. Every stack left
// without a host keeps its row with the reason, for HostlessStacks.
func (s *DeploymentStore) RecordUnrecordedHosts(ctx context.Context, mgr *Manager, l HostListing) ([]RecordedHost, error) {
	pending, err := s.UnrecordedHosts(ctx)
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	type seen struct {
		containers int
		running    bool
	}
	found := map[string]map[string]*seen{}
	for _, c := range l.Containers {
		stack := c.Labels[labelComposeProject]
		if stack == "" || c.Labels[labelManaged] != "true" || c.Labels[labelComponent] != "" || !slices.Contains(pending, stack) {
			continue
		}
		if found[stack] == nil {
			found[stack] = map[string]*seen{}
		}
		h := found[stack][c.HostID]
		if h == nil {
			h = &seen{}
			found[stack][c.HostID] = h
		}
		h.containers++
		h.running = h.running || c.Running
	}
	var recorded []RecordedHost
	for _, stack := range pending {
		if _, err := os.Stat(filepath.Join(mgr.rootAbs, stack)); errors.Is(err, fs.ErrNotExist) {
			if err := s.dropUnrecorded(ctx, stack); err != nil {
				return recorded, err
			}
			continue
		}
		hosts := found[stack]
		switch {
		case len(hosts) > 1:
			slog.Info("stack runs on several hosts, its host is left for an admin to choose", "stack", stack, "hosts", slices.Sorted(maps.Keys(hosts)))
			err = s.leaveHostless(ctx, stack, HostlessSeveralHosts, slices.Sorted(maps.Keys(hosts)))
		case !l.Complete:
			err = s.leaveHostless(ctx, stack, HostlessListingFailed, l.Unlisted)
		case len(hosts) == 0:
			slog.Info("stack runs on no host, its host is left for an admin to choose", "stack", stack)
			err = s.leaveHostless(ctx, stack, HostlessNoHost, nil)
		default:
			for hostID, h := range hosts {
				var ok bool
				ok, err = s.recordHost(ctx, stack, hostID, h.running)
				if ok {
					recorded = append(recorded, RecordedHost{Stack: stack, HostID: hostID, Containers: h.containers})
				} else if err == nil {
					slog.Info("stack left without a recorded host: it has one by now, or Dockmesh did not deploy it last on the host its containers run on",
						"stack", stack, "host", hostID)
				}
			}
		}
		if err != nil {
			return recorded, err
		}
	}
	return recorded, nil
}

func (s *DeploymentStore) dropUnrecorded(ctx context.Context, stack string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM stack_host_unrecorded WHERE stack = ?`, stack)
	return err
}

// leaveHostless records why a stack not decided yet has no host.
// HostlessListingFailed keeps it waiting; every other reason decides it.
func (s *DeploymentStore) leaveHostless(ctx context.Context, stack, reason string, hosts []string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE stack_host_unrecorded SET reason = ?, hosts = ? WHERE stack = ? AND reason IN ('', ?)`,
		reason, strings.Join(hosts, ","), stack, HostlessListingFailed)
	return err
}

// HostlessStacks returns the stacks from before the upgrade that were left
// without a host and still have none, waiting ones included once a host
// could not be listed for them.
func (s *DeploymentStore) HostlessStacks(ctx context.Context, mgr *Manager) ([]HostlessStack, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT u.stack, u.reason, u.hosts FROM stack_host_unrecorded u
		 WHERE u.stack != ? AND u.reason != ''
		   AND NOT EXISTS (SELECT 1 FROM stack_deployments d WHERE d.stack_name = u.stack AND d.target_id != '')
		   AND NOT EXISTS (SELECT 1 FROM stack_targets t WHERE t.stack_name = u.stack AND t.host_id != '')
		 ORDER BY u.stack`, hostScanRow)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HostlessStack
	for rows.Next() {
		var h HostlessStack
		var hosts string
		if err := rows.Scan(&h.Stack, &h.Reason, &hosts); err != nil {
			return nil, err
		}
		if hosts != "" {
			h.Hosts = strings.Split(hosts, ",")
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(out, func(h HostlessStack) bool {
		_, err := os.Stat(filepath.Join(mgr.rootAbs, h.Stack))
		return err != nil
	}), nil
}

// recordHost stores hostID as the stack's host and takes it off the list,
// in one transaction. It reports false and marks the stack
// HostlessDeployedElsewhere when the stack's last successful deploy in the
// server's own history was on another host or there is none: an agent's
// container list alone is not trusted, since whoever controls its Docker
// daemon can set any label. A stack that got a host in the meantime keeps
// it, and HostlessStacks leaves it out.
func (s *DeploymentStore) recordHost(ctx context.Context, stack, hostID string, running bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE stack_host_unrecorded SET reason = ?, hosts = ? WHERE stack = ? AND reason IN ('', ?)`,
		HostlessDeployedElsewhere, hostID, stack, HostlessListingFailed)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	res, err = tx.ExecContext(ctx, `
		INSERT INTO stack_targets (stack_name, host_id, created_by)
		SELECT ?, ?, ''
		 WHERE NOT EXISTS (SELECT 1 FROM stack_deployments WHERE stack_name = ? AND target_id != '')
		   AND (SELECT host_id FROM stack_deploy_history
		         WHERE stack_name = ? AND (success IS NULL OR success = 1)
		         ORDER BY id DESC LIMIT 1) = ?
		ON CONFLICT(stack_name) DO UPDATE SET host_id = excluded.host_id WHERE stack_targets.host_id = ''`,
		stack, hostID, stack, stack, hostID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM stack_host_unrecorded WHERE stack = ?`, stack); err != nil {
			return false, err
		}
		status := "stopped"
		if running {
			status = "deployed"
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO stack_deployments (stack_name, target_kind, target_id, host_id, status, deployed_at, updated_at)
			VALUES (?, 'host', ?, ?, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
			ON CONFLICT(stack_name) DO NOTHING`,
			stack, hostID, hostID, status); err != nil {
			return false, err
		}
	}
	return n > 0, tx.Commit()
}
