package compose

import (
	"maps"
	"slices"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
)

// ReplicaCount is a service whose file asks for another number of
// containers than the host runs.
type ReplicaCount struct {
	Service string `json:"service"`
	File    int    `json:"file"`
	Running int    `json:"running"`
}

// SwitchCheck is what the first deploy of a stack with the compose engine
// changes on a host that deploys with classic today.
type SwitchCheck struct {
	// NowApplied are the settings classic left out that compose applies.
	NowApplied []KeyWarning `json:"now_applied"`
	// Refused are the keys compose refuses: the deploy would fail.
	Refused []KeyWarning `json:"refused"`
	// Replicas are kept as they run: an adopted stack follows the file only
	// once someone chooses so.
	Replicas []ReplicaCount `json:"replicas"`
}

// CheckSwitch lists what changes for proj, loaded with the compose engine,
// when that engine takes over the containers cs of the host.
func CheckSwitch(proj *composetypes.Project, cs []container.Summary) SwitchCheck {
	out := SwitchCheck{NowApplied: NowApplied(proj), Refused: RefusedIn(proj), Replicas: []ReplicaCount{}}
	if out.NowApplied == nil {
		out.NowApplied = []KeyWarning{}
	}
	running := map[string]int{}
	for _, c := range cs {
		if IsReplica(c, proj.Name) {
			running[c.Labels[LabelService]]++
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		svc := proj.Services[name]
		if svc.Scale == nil && (svc.Deploy == nil || svc.Deploy.Replicas == nil) {
			continue
		}
		file := svc.GetScale()
		if have := running[name]; have > 0 && have != file {
			out.Replicas = append(out.Replicas, ReplicaCount{Service: name, File: file, Running: have})
		}
	}
	return out
}

// RefusedIn lists every refused key of proj, one per service.
func RefusedIn(proj *composetypes.Project) []KeyWarning {
	out := []KeyWarning{}
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		if key := refusedInService(proj.Services[name]); key != "" {
			out = append(out, KeyWarning{Service: name, Key: key, Message: refusedMessage(key)})
		}
	}
	return out
}

func refusedMessage(key string) string {
	for _, k := range RefusedKeys {
		if k.Key == key {
			return k.Message
		}
	}
	return ""
}
