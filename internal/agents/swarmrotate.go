package agents

// SwarmServiceRefsReq switches one service from older versions of a secret
// or config of the cluster page to its new version. Stack is set for a
// service Dockmesh deployed for that stack; SpecHash is then the label the
// switched spec gets, empty to keep the label as it is. Version, when not
// zero, is the service version the server computed SpecHash from.
type SwarmServiceRefsReq struct {
	Kind      string   `json:"kind"`
	Key       string   `json:"key"`
	ServiceID string   `json:"service_id"`
	Service   string   `json:"service"`
	Stack     string   `json:"stack,omitempty"`
	Version   uint64   `json:"version,omitempty"`
	SpecHash  string   `json:"spec_hash,omitempty"`
	FromIDs   []string `json:"from_ids"`
	ToID      string   `json:"to_id"`
	ToName    string   `json:"to_name"`
}

// maxRefsFrom bounds the old versions one switch names.
const maxRefsFrom = 64

// Validate checks a switch request.
func (r SwarmServiceRefsReq) Validate() error {
	if r.Kind != SwarmObjectSecret && r.Kind != SwarmObjectConfig {
		return refuse("object kind must be secret or config")
	}
	if !ValidUIObjectName(r.Key) || !IsUIObjectVersionOf(r.ToName, r.Key) || r.ToName == r.Key {
		return refuse("invalid %s version", r.Kind)
	}
	if id := SanitizeObjectID(r.ToID); id == "" || id != r.ToID {
		return refuse("invalid %s id", r.Kind)
	}
	if len(r.FromIDs) == 0 || len(r.FromIDs) > maxRefsFrom {
		return refuse("name 1 to %d old versions", maxRefsFrom)
	}
	for _, id := range r.FromIDs {
		if s := SanitizeObjectID(id); s == "" || s != id || id == r.ToID {
			return refuse("invalid %s id", r.Kind)
		}
	}
	if !swarmObjName.MatchString(r.ServiceID) || !swarmObjName.MatchString(r.Service) {
		return refuse("invalid service")
	}
	if r.Stack != "" {
		if !ValidStackName(r.Stack) || len(r.Service) <= len(r.Stack)+1 || r.Service[:len(r.Stack)+1] != r.Stack+"_" {
			return refuse("service name must start with %s_", r.Stack)
		}
	}
	if r.SpecHash != "" && (r.Stack == "" || !specHashRe.MatchString(r.SpecHash)) {
		return refuse("invalid spec hash")
	}
	return nil
}

// Results of a switch besides the write actions: the service names none
// of the old versions (already switched), or its update is not finished.
const (
	SwarmActionUnchanged = "unchanged"
	SwarmActionBusy      = "busy"
)
