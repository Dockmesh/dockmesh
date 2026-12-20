package agents

import (
	"sort"
	"strings"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/swarm"
)

// Node availabilities as Swarm names them.
const (
	NodeActive = "active"
	NodePause  = "pause"
	NodeDrain  = "drain"
)

// ValidAvailability reports whether s is one of the node availabilities.
func ValidAvailability(s string) bool {
	return s == NodeActive || s == NodePause || s == NodeDrain
}

// SwarmPlatform is one platform a service's image runs on.
type SwarmPlatform struct {
	OS   string `json:"os,omitempty"`
	Arch string `json:"arch,omitempty"`
}

// SwarmLocalMount is a mount whose data lives on the node that runs the
// task: a bind mount or a volume that is not shared storage. Source is
// empty for an anonymous volume.
type SwarmLocalMount struct {
	Type   string `json:"type"`
	Source string `json:"source,omitempty"`
	Target string `json:"target"`
}

// SwarmPlacementService is what the scheduler looks at when it places a
// service's tasks.
type SwarmPlacementService struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Stack           string            `json:"stack,omitempty"`
	Mode            string            `json:"mode"`
	Replicas        *uint64           `json:"replicas,omitempty"`
	Constraints     []string          `json:"constraints,omitempty"`
	Platforms       []SwarmPlatform   `json:"platforms,omitempty"`
	MaxPerNode      uint64            `json:"max_replicas_per_node,omitempty"`
	ReserveNanoCPUs int64             `json:"reserve_nano_cpus,omitempty"`
	ReserveMemory   int64             `json:"reserve_memory_bytes,omitempty"`
	HostPorts       []SwarmPort       `json:"host_ports,omitempty"`
	LocalMounts     []SwarmLocalMount `json:"local_mounts,omitempty"`
}

// SwarmPlacementTask is a task whose desired state is running.
type SwarmPlacementTask struct {
	ID        string `json:"id"`
	ServiceID string `json:"service_id"`
	NodeID    string `json:"node_id,omitempty"`
	State     string `json:"state"`
}

// SwarmPlacementResp is one manager's view of nodes, services and the
// tasks meant to run, read together for a drain preview.
type SwarmPlacementResp struct {
	Nodes     []SwarmNode             `json:"nodes"`
	Services  []SwarmPlacementService `json:"services"`
	Tasks     []SwarmPlacementTask    `json:"tasks"`
	Truncated bool                    `json:"truncated,omitempty"`
}

// SwarmNodeUpdateReq sets a node's availability. From is the availability
// the server's preview saw; the manager refuses when the node has another
// one by now.
type SwarmNodeUpdateReq struct {
	NodeID       string `json:"node_id"`
	From         string `json:"from"`
	Availability string `json:"availability"`
}

// SwarmNodeUpdateResp names the node that was changed.
type SwarmNodeUpdateResp struct {
	NodeID   string `json:"node_id"`
	Hostname string `json:"hostname,omitempty"`
}

// Validate checks a node update: a node id, two known availabilities.
func (r SwarmNodeUpdateReq) Validate() error {
	if token(r.NodeID, 64, "") == "" {
		return refuse("invalid node id")
	}
	if !ValidAvailability(r.From) || !ValidAvailability(r.Availability) {
		return refuse("unknown availability")
	}
	if r.From == r.Availability {
		return refuse("the node already has availability %s", r.Availability)
	}
	return nil
}

// sharedVolumeTypes are the driver_opts types of the local driver that
// mount network storage.
var sharedVolumeTypes = map[string]bool{"nfs": true, "nfs4": true, "cifs": true, "smb3": true}

// SharedVolumeDriver reports whether a volume with this driver and these
// options is shared storage that every node reaches, rather than a
// directory on one node.
func SharedVolumeDriver(driver string, opts map[string]string) bool {
	if driver != "" && driver != "local" {
		return true
	}
	return sharedVolumeTypes[strings.ToLower(opts["type"])]
}

// SwarmPlacementFrom builds the placement answer from a daemon's lists.
// Driver options never leave the host: they only decide whether a volume
// is shared.
func SwarmPlacementFrom(nodes []swarm.Node, services []swarm.Service, tasks []swarm.Task) SwarmPlacementResp {
	out := SwarmPlacementResp{Nodes: SwarmNodesFrom(nodes)}
	for _, s := range services {
		out.Services = append(out.Services, placementOf(s))
	}
	for _, t := range tasks {
		if t.DesiredState != swarm.TaskStateRunning {
			continue
		}
		out.Tasks = append(out.Tasks, SwarmPlacementTask{ID: t.ID, ServiceID: t.ServiceID, NodeID: t.NodeID, State: string(t.Status.State)})
	}
	return SanitizeSwarmPlacement(out)
}

func placementOf(s swarm.Service) SwarmPlacementService {
	sum := serviceSummary(s)
	p := SwarmPlacementService{ID: sum.ID, Name: sum.Name, Stack: sum.Stack, Mode: sum.Mode, Replicas: sum.Replicas}
	t := s.Spec.TaskTemplate
	if pl := t.Placement; pl != nil {
		p.Constraints = pl.Constraints
		p.MaxPerNode = pl.MaxReplicas
		for _, x := range pl.Platforms {
			p.Platforms = append(p.Platforms, SwarmPlatform{OS: x.OS, Arch: x.Architecture})
		}
	}
	if r := t.Resources; r != nil && r.Reservations != nil {
		p.ReserveNanoCPUs = r.Reservations.NanoCPUs
		p.ReserveMemory = r.Reservations.MemoryBytes
	}
	for _, port := range sum.Ports {
		if port.PublishMode == string(swarm.PortConfigPublishModeHost) && port.PublishedPort != 0 {
			p.HostPorts = append(p.HostPorts, port)
		}
	}
	if cs := t.ContainerSpec; cs != nil {
		for _, m := range cs.Mounts {
			if localMount(m) {
				p.LocalMounts = append(p.LocalMounts, SwarmLocalMount{Type: string(m.Type), Source: m.Source, Target: m.Target})
			}
		}
	}
	return p
}

func localMount(m mount.Mount) bool {
	switch m.Type {
	case mount.TypeBind:
		return true
	case mount.TypeVolume:
		if o := m.VolumeOptions; o != nil && o.DriverConfig != nil {
			return !SharedVolumeDriver(o.DriverConfig.Name, o.DriverConfig.Options)
		}
		return true
	}
	return false
}

// SanitizeSwarmPlacement bounds and cleans a placement answer; it runs on
// both sides like the other Swarm answers.
func SanitizeSwarmPlacement(r SwarmPlacementResp) SwarmPlacementResp {
	out := SwarmPlacementResp{Nodes: SanitizeSwarmNodes(r.Nodes), Truncated: r.Truncated}
	seen := map[string]bool{}
	for _, s := range r.Services {
		if len(out.Services) == maxSwarmServices {
			out.Truncated = true
			break
		}
		sum, ok := sanitizeService(SwarmService{ID: s.ID, Name: s.Name, Stack: s.Stack, Mode: s.Mode, Replicas: s.Replicas, Constraints: s.Constraints, Ports: s.HostPorts})
		if !ok || seen[sum.ID] {
			continue
		}
		seen[sum.ID] = true
		s.ID, s.Name, s.Stack, s.Mode, s.Replicas, s.Constraints, s.HostPorts = sum.ID, sum.Name, sum.Stack, sum.Mode, sum.Replicas, sum.Constraints, sum.Ports
		s.Platforms = capList(s.Platforms)
		for i := range s.Platforms {
			s.Platforms[i] = SwarmPlatform{OS: token(strings.ToLower(s.Platforms[i].OS), 32, ""), Arch: token(strings.ToLower(s.Platforms[i].Arch), 32, "_-")}
		}
		s.ReserveNanoCPUs = max(s.ReserveNanoCPUs, 0)
		s.ReserveMemory = max(s.ReserveMemory, 0)
		s.LocalMounts = capList(s.LocalMounts)
		for i := range s.LocalMounts {
			m := &s.LocalMounts[i]
			m.Type = token(m.Type, 16, "")
			m.Source = text(m.Source, maxTextLen)
			m.Target = text(m.Target, maxTextLen)
		}
		out.Services = append(out.Services, s)
	}
	sort.Slice(out.Services, func(i, j int) bool { return out.Services[i].Name < out.Services[j].Name })
	seen = map[string]bool{}
	for _, t := range r.Tasks {
		if len(out.Tasks) == maxSwarmTasks {
			out.Truncated = true
			break
		}
		t.ID = token(t.ID, 64, "")
		t.ServiceID = token(t.ServiceID, 64, "")
		if t.ID == "" || t.ServiceID == "" || seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		t.NodeID = token(t.NodeID, 64, "")
		t.State = token(t.State, 16, "")
		out.Tasks = append(out.Tasks, t)
	}
	out.Services, out.Truncated = fitEncoded(out.Services, out.Truncated)
	return out
}
