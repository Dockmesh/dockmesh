package clusters

import (
	"context"
	"log/slog"
	"strings"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

func nodeDrainedPrefix(clusterID string) string { return "swarm.node-drained." + clusterID + "." }

func nodeDrainedKey(clusterID, nodeID string) string { return nodeDrainedPrefix(clusterID) + nodeID }

// ObjectMissingPrefix starts the keys of the notices for secrets and
// configs of the cluster page whose active version the Swarm lost.
func ObjectMissingPrefix(clusterID string) string { return "swarm.object-missing." + clusterID + "." }

// ObjectsHook is called after a reconcile read cluster clusterID's nodes
// through manager, to refresh what depends on the Swarm's objects.
type ObjectsHook func(ctx context.Context, clusterID, manager string)

// SetObjectsHook sets the hook Reconcile calls per cluster it read.
func (s *Service) SetObjectsHook(fn ObjectsHook) { s.objectsHook.Store(&fn) }

func (s *Service) runObjectsHook(ctx context.Context, clusterID, manager string) {
	if fn := s.objectsHook.Load(); fn != nil && *fn != nil {
		(*fn)(ctx, clusterID, manager)
	}
}

// refreshNodeNotices keeps an info notice open for every node of c that is
// paused or drained, so a node left in maintenance shows up. Only changes
// against the last list are written; the first list after a start also
// resolves notices of nodes that left the Swarm meanwhile.
func (s *Service) refreshNodeNotices(ctx context.Context, c Cluster, nodes []agents.SwarmNode) {
	if s.notices == nil {
		return
	}
	cur := map[string]agents.SwarmNode{}
	for _, n := range nodes {
		if n.Availability == agents.NodePause || n.Availability == agents.NodeDrain {
			cur[n.ID] = n
		}
	}
	s.nmu.Lock()
	defer s.nmu.Unlock()
	prev, known := s.drained[c.ID]
	if !known {
		keys, err := s.notices.OpenKeys(ctx, nodeDrainedPrefix(c.ID))
		if err != nil {
			slog.Warn("node notice", "cluster", c.ID, "err", err)
			return
		}
		prev = map[string]string{}
		for _, k := range keys {
			prev[strings.TrimPrefix(k, nodeDrainedPrefix(c.ID))] = ""
		}
	}
	next := map[string]string{}
	for id, n := range cur {
		was, open := prev[id]
		next[id] = n.Availability
		if open && (was == n.Availability || was == "") {
			continue
		}
		// The availability is in the text, so a node that went from
		// pause to drain gets its notice again with the new one.
		if open {
			s.setNodeNotice(ctx, c, n, false)
		}
		s.setNodeNotice(ctx, c, n, true)
	}
	for id := range prev {
		if _, ok := cur[id]; !ok {
			s.setNodeNotice(ctx, c, agents.SwarmNode{ID: id}, false)
		}
	}
	if s.drained == nil {
		s.drained = map[string]map[string]string{}
	}
	s.drained[c.ID] = next
}

func (s *Service) setNodeNotice(ctx context.Context, c Cluster, n agents.SwarmNode, active bool) {
	name := n.Hostname
	if name == "" {
		name = n.ID
	}
	in := notices.RaiseInput{
		Key: nodeDrainedKey(c.ID, n.ID), Audience: notices.WithPermission(string(rbac.PermHostsUpdate)), Severity: notices.SevInfo,
		Link: "/clusters/" + c.ID + "?tab=nodes",
	}
	if n.Availability == agents.NodePause {
		in.Title = i18n.Msg("notice.swarm_node_paused.title", name, c.Name)
		in.Body = i18n.Msg("notice.swarm_node_paused.body", name, c.Name)
	} else {
		in.Title = i18n.Msg("notice.swarm_node_drained.title", name, c.Name)
		in.Body = i18n.Msg("notice.swarm_node_drained.body", name, c.Name)
	}
	if err := s.notices.Set(ctx, active, in); err != nil {
		slog.Warn("node notice", "cluster", c.ID, "node", n.ID, "err", err)
	}
}

// NodeAvailabilityChanged refreshes the node notices of cluster id right
// after Dockmesh changed a node, without waiting for the next reconcile.
func (s *Service) NodeAvailabilityChanged(ctx context.Context, id string, nodes []agents.SwarmNode) {
	c, err := s.get(ctx, id)
	if err != nil {
		return
	}
	s.refreshNodeNotices(ctx, c, nodes)
}

// forgetClusterNotices ends the node and object notices of a deleted cluster.
func (s *Service) forgetClusterNotices(ctx context.Context, id string) {
	if s.notices == nil {
		return
	}
	s.nmu.Lock()
	delete(s.drained, id)
	s.nmu.Unlock()
	var keys []string
	for _, prefix := range []string{nodeDrainedPrefix(id), ObjectMissingPrefix(id)} {
		k, err := s.notices.OpenKeys(ctx, prefix)
		if err != nil {
			slog.Warn("cluster notice", "cluster", id, "prefix", prefix, "err", err)
			return
		}
		keys = append(keys, k...)
	}
	for _, k := range keys {
		if err := s.notices.Set(ctx, false, notices.RaiseInput{Key: k}); err != nil {
			slog.Warn("node notice", "cluster", id, "err", err)
		}
	}
}
