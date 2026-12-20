package agents

// SwarmLeaveReq makes a worker leave its Swarm. NodeID is the node the
// server means; the agent refuses when its host is another node, so a
// stale link never takes the wrong host out.
type SwarmLeaveReq struct {
	NodeID string `json:"node_id"`
}

// SwarmLeaveResp is the host's local node state after the leave.
type SwarmLeaveResp struct {
	NodeState string `json:"node_state"`
	// AlreadyLeft is set when the host was outside any Swarm before.
	AlreadyLeft bool `json:"already_left,omitempty"`
}

// SwarmNodeRemoveReq removes a worker that is down from the node list.
type SwarmNodeRemoveReq struct {
	NodeID string `json:"node_id"`
}

// SwarmNodeRemoveResp names the removed node. Absent is set when the node
// was no longer in the list, so a repeated remove is no error.
type SwarmNodeRemoveResp struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname,omitempty"`
	Absent   bool   `json:"absent,omitempty"`
}

// SwarmJoinRotateResp reports a rotation of both join tokens. The tokens
// themselves never leave the manager.
type SwarmJoinRotateResp struct {
	Rotated bool `json:"rotated"`
}

// Validate checks a leave. The server runs it before sending, the agent
// again before it touches the daemon.
func (r SwarmLeaveReq) Validate() error {
	if SanitizeNodeID(r.NodeID) == "" {
		return refuse("invalid node id")
	}
	return nil
}

// Validate checks a node remove.
func (r SwarmNodeRemoveReq) Validate() error {
	if SanitizeNodeID(r.NodeID) == "" {
		return refuse("invalid node id")
	}
	return nil
}
