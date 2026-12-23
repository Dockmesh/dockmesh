package agents

import (
	"errors"
	"sort"
	"time"

	"github.com/moby/moby/api/types/swarm"
)

// Labels on the secrets and configs Dockmesh creates. Objects without
// LabelDockmeshObject were created outside Dockmesh.
const (
	LabelDockmeshObject  = "dockmesh.object" // "stack" | "ui"
	LabelDockmeshKey     = "dockmesh.key"
	LabelDockmeshVersion = "dockmesh.version"
)

// Who created a Swarm secret or config, from its labels.
const (
	ObjectKindStack    = "stack"
	ObjectKindUI       = "ui"
	ObjectKindExternal = "external"
)

const (
	maxSwarmObjects = 1000
	// MaxConfigBytes is Docker's limit on the data of one config.
	MaxConfigBytes = 1000 * 1024
)

// ErrSwarmObjectNotFound answers a config content read of an unknown id.
var ErrSwarmObjectNotFound = errors.New("swarm secret or config not found")

// SwarmObjectUse is a service that references a secret or config in its
// current spec, its previous spec (what a rollback returns to), or both.
type SwarmObjectUse struct {
	ServiceID string `json:"service_id"`
	Service   string `json:"service"`
	Stack     string `json:"stack,omitempty"`
	Current   bool   `json:"current"`
	Previous  bool   `json:"previous"`
	Target    string `json:"target,omitempty"`
}

// SwarmObject is a secret or config without its data.
type SwarmObject struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels,omitempty"`
	// Driver names an external secret store; Templated marks an object
	// whose data is a template the daemon renders per task.
	Driver    string           `json:"driver,omitempty"`
	Templated bool             `json:"templated,omitempty"`
	CreatedAt time.Time        `json:"created_at"`
	UpdatedAt time.Time        `json:"updated_at"`
	UsedBy    []SwarmObjectUse `json:"used_by"`
}

// Kind tells stack, UI and external objects apart by their labels.
func (o SwarmObject) Kind() string {
	switch o.Labels[LabelDockmeshObject] {
	case ObjectKindStack:
		return ObjectKindStack
	case ObjectKindUI:
		return ObjectKindUI
	}
	return ObjectKindExternal
}

// SwarmObjectsResp is a manager's answer to FrameReqSwarmObjects.
type SwarmObjectsResp struct {
	Secrets   []SwarmObject `json:"secrets"`
	Configs   []SwarmObject `json:"configs"`
	Truncated bool          `json:"truncated,omitempty"`
}

// SwarmConfigContentReq names one config by id.
type SwarmConfigContentReq struct {
	ID string `json:"id"`
}

// SwarmConfigContentResp is a config's data.
type SwarmConfigContentResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Data []byte `json:"data"`
}

type objectUses map[string]map[string]*SwarmObjectUse // object id → service id → use

func (u objectUses) add(objectID string, s swarm.Service, target string, previous bool) {
	if objectID == "" {
		return
	}
	if u[objectID] == nil {
		u[objectID] = map[string]*SwarmObjectUse{}
	}
	use := u[objectID][s.ID]
	if use == nil {
		use = &SwarmObjectUse{ServiceID: s.ID, Service: s.Spec.Name, Stack: s.Spec.Labels[LabelStackNamespace]}
		u[objectID][s.ID] = use
	}
	if previous {
		use.Previous = true
	} else {
		use.Current = true
		use.Target = target
	}
	if use.Target == "" {
		use.Target = target
	}
}

func (u objectUses) of(objectID string) []SwarmObjectUse {
	out := make([]SwarmObjectUse, 0, len(u[objectID]))
	for _, use := range u[objectID] {
		out = append(out, *use)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out
}

func usesOf(services []swarm.Service) (secrets, configs objectUses) {
	secrets, configs = objectUses{}, objectUses{}
	for _, s := range services {
		specs := []*swarm.ServiceSpec{&s.Spec, s.PreviousSpec}
		for i, spec := range specs {
			if spec == nil || spec.TaskTemplate.ContainerSpec == nil {
				continue
			}
			cs := spec.TaskTemplate.ContainerSpec
			for _, r := range cs.Secrets {
				if r != nil {
					secrets.add(r.SecretID, s, secretTarget(r.File), i == 1)
				}
			}
			for _, r := range cs.Configs {
				if r != nil {
					configs.add(r.ConfigID, s, configTarget(r.File), i == 1)
				}
			}
		}
	}
	return secrets, configs
}

func secretTarget(f *swarm.SecretReferenceFileTarget) string {
	if f == nil {
		return ""
	}
	return f.Name
}

func configTarget(f *swarm.ConfigReferenceFileTarget) string {
	if f == nil {
		return ""
	}
	return f.Name
}

// SwarmObjectsFrom builds the list from a daemon's secrets, configs and
// services. No data is read: SecretList never returns any, and a config's
// data is dropped here.
func SwarmObjectsFrom(secrets []swarm.Secret, configs []swarm.Config, services []swarm.Service) SwarmObjectsResp {
	secretUse, configUse := usesOf(services)
	out := SwarmObjectsResp{Secrets: make([]SwarmObject, 0, len(secrets)), Configs: make([]SwarmObject, 0, len(configs))}
	for _, s := range secrets {
		o := SwarmObject{
			ID: s.ID, Name: s.Spec.Name, Labels: s.Spec.Labels,
			Templated: s.Spec.Templating != nil, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
			UsedBy: secretUse.of(s.ID),
		}
		if s.Spec.Driver != nil {
			o.Driver = s.Spec.Driver.Name
		}
		out.Secrets = append(out.Secrets, o)
	}
	for _, c := range configs {
		out.Configs = append(out.Configs, SwarmObject{
			ID: c.ID, Name: c.Spec.Name, Labels: c.Spec.Labels,
			Templated: c.Spec.Templating != nil, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
			UsedBy: configUse.of(c.ID),
		})
	}
	return SanitizeSwarmObjects(out)
}

// SanitizeSwarmObjects bounds the list and drops entries whose id or name
// don't look like what dockerd reports. It comes from the agent host and
// is not trusted beyond that.
func SanitizeSwarmObjects(r SwarmObjectsResp) SwarmObjectsResp {
	out := SwarmObjectsResp{Truncated: r.Truncated}
	out.Secrets, out.Truncated = sanitizeObjects(r.Secrets, out.Truncated)
	out.Configs, out.Truncated = sanitizeObjects(r.Configs, out.Truncated)
	return out
}

func sanitizeObjects(in []SwarmObject, truncated bool) ([]SwarmObject, bool) {
	out := make([]SwarmObject, 0, min(len(in), maxSwarmObjects))
	seen := map[string]bool{}
	for _, o := range in {
		if len(out) == maxSwarmObjects {
			truncated = true
			break
		}
		o.ID = token(o.ID, 64, "")
		if o.ID == "" || seen[o.ID] || !ValidObjectName(o.Name) {
			continue
		}
		seen[o.ID] = true
		o.Labels = labels(o.Labels)
		o.Driver = text(o.Driver, 128)
		uses := o.UsedBy
		o.UsedBy = make([]SwarmObjectUse, 0, min(len(uses), maxSwarmServices))
		for _, u := range uses {
			if len(o.UsedBy) == maxSwarmServices {
				truncated = true
				break
			}
			u.ServiceID = token(u.ServiceID, 64, "")
			u.Service = text(u.Service, 128)
			if u.ServiceID == "" || u.Service == "" || !u.Current && !u.Previous {
				continue
			}
			u.Stack = text(u.Stack, 128)
			u.Target = text(u.Target, 256)
			o.UsedBy = append(o.UsedBy, u)
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return fitEncoded(out, truncated)
}

// SanitizeConfigContent checks a config content answer against the
// request: the id must match and the data stay within Docker's limit.
func SanitizeConfigContent(req SwarmConfigContentReq, resp SwarmConfigContentResp) (SwarmConfigContentResp, bool) {
	if resp.ID != req.ID || !ValidObjectName(resp.Name) || len(resp.Data) > MaxConfigBytes {
		return SwarmConfigContentResp{}, false
	}
	return resp, true
}
