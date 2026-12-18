package compose

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Known database image prefixes — used to warn about scaling stateful
// services that probably can't share a volume across replicas.
var dbImagePrefixes = []string{
	"postgres", "mysql", "mariadb", "mongo", "redis",
	"elasticsearch", "cockroach", "influxdb", "clickhouse",
	"neo4j", "cassandra", "memcached", "etcd",
}

// StatefulImage returns the name of image without registry, tag and
// digest ("docker.io/library/postgres:15-alpine" is postgres) and whether
// it is one of the known databases.
func StatefulImage(image string) (string, bool) {
	base := strings.ToLower(image)
	if i := strings.Index(base, "@"); i >= 0 {
		base = base[:i]
	}
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.Index(base, ":"); i >= 0 {
		base = base[:i]
	}
	for _, p := range dbImagePrefixes {
		if base == p {
			return base, true
		}
	}
	return base, false
}

// ScaleCheck is the pre-flight analysis returned by CheckScale so the
// handler / UI can show appropriate warnings before committing.
type ScaleCheck struct {
	Service         string `json:"service"`
	CurrentReplicas int    `json:"current_replicas"`
	// Safety flags — any of these being true should surface a warning
	// or outright refusal at the API layer.
	HasContainerName bool   `json:"has_container_name"`
	HasHardPort      bool   `json:"has_hard_port"`
	HardPortDetail   string `json:"hard_port_detail,omitempty"`
	IsStateful       bool   `json:"is_stateful"`
	StatefulImage    string `json:"stateful_image,omitempty"`
	HasVolumes       bool   `json:"has_volumes"`
}

// ScaleResult is what ScaleService returns after adjusting replica count.
type ScaleResult struct {
	Service  string `json:"service"`
	Previous int    `json:"previous"`
	Current  int    `json:"current"`
	Created  int    `json:"created"`
	Removed  int    `json:"removed"`
}

// CheckScale analyses whether a service can safely be scaled and
// reports the current replica count + any safety flags. The caller
// decides whether to block or warn.
func (s *Service) CheckScale(ctx context.Context, proj *composetypes.Project, serviceName string) (*ScaleCheck, error) {
	svc, ok := proj.Services[serviceName]
	if !ok {
		return nil, fmt.Errorf("service %q not found in project %s", serviceName, proj.Name)
	}
	check := &ScaleCheck{Service: serviceName}

	// Current replica count from running containers.
	containers, err := listServiceContainers(ctx, s.docker.Raw(), proj.Name, serviceName)
	if err != nil {
		return nil, err
	}
	check.CurrentReplicas = len(replicasOf(containers))

	// container_name check.
	check.HasContainerName = svc.ContainerName != ""

	// Hard port check — a fixed host port (not a range) means only one
	// container can bind to it.
	for _, p := range svc.Ports {
		if p.Published != "" && !strings.Contains(p.Published, "-") {
			check.HasHardPort = true
			check.HardPortDetail = fmt.Sprintf("%s:%d", p.Published, p.Target)
			break
		}
	}

	// Stateful check — volumes mounted AND image matches a DB pattern.
	check.HasVolumes = len(svc.Volumes) > 0
	check.StatefulImage, check.IsStateful = StatefulImage(svc.Image)
	if !check.IsStateful {
		check.StatefulImage = ""
	}

	return check, nil
}

// ScaleService adjusts the replica count for a single service within a
// stack. It adds or removes containers to reach the desired count.
//
// Callers should run CheckScale first and refuse or warn as needed —
// ScaleService itself only enforces hard blocks (container_name, hard
// ports) and trusts the caller for soft warnings (stateful).
func (s *Service) ScaleService(ctx context.Context, proj *composetypes.Project, serviceName string, replicas int) (*ScaleResult, error) {
	if replicas < 0 || replicas > maxReplicas {
		return nil, errors.New("replicas must be between 0 and 100")
	}
	if err := s.refuseStagedMounts(ctx, proj); err != nil {
		return nil, err
	}
	svc, ok := proj.Services[serviceName]
	if !ok {
		return nil, fmt.Errorf("service %q not found in project %s", serviceName, proj.Name)
	}
	cli := s.docker.Raw()

	if EngineOf(ctx) == EngineCompose {
		if err := checkRefused(proj); err != nil {
			return nil, err
		}
	}

	// Hard blocks.
	if replicas > 1 && svc.ContainerName != "" {
		return nil, fmt.Errorf("service %s has container_name set — remove it to allow scaling", serviceName)
	}
	if replicas > 1 {
		for _, p := range svc.Ports {
			if p.Published != "" && !strings.Contains(p.Published, "-") {
				return nil, fmt.Errorf("service %s has hard-coded host port %s:%d — use a port range or remove the host binding to allow scaling",
					serviceName, p.Published, p.Target)
			}
		}
	}

	// Only running replicas count; stopped ones are replaced, so scaling
	// to the same N heals them.
	allContainers, err := listServiceContainers(ctx, cli, proj.Name, serviceName)
	if err != nil {
		return nil, err
	}
	sortByReplicaIndex(allContainers, proj.Name, serviceName)
	// Separate running from non-running. Non-running ones get cleaned
	// up before we create replacements so the replica names are free.
	var existing []container.Summary
	var stale []container.Summary
	for _, c := range allContainers {
		if isUp(c) {
			existing = append(existing, c)
		} else {
			stale = append(stale, c)
		}
	}
	dependents, err := FindDependents(ctx, cli, proj, serviceName)
	if err != nil {
		return nil, err
	}
	if shared := dependents.ShareNetwork(); replicas == 0 && len(shared) > 0 {
		return nil, fmt.Errorf("service %s can't be scaled to 0: %s uses its network", serviceName, strings.Join(shared, ", "))
	}
	if replicas > len(existing) {
		if err := checkBeforeReplace(ctx, cli, proj, svc); err != nil {
			return nil, err
		}
	}
	if err := stacks.AcceptConfirmed(ctx, proj.Name); err != nil {
		return nil, err
	}
	if EngineOf(ctx) == EngineCompose {
		return s.scaleWithLibrary(ctx, cli, proj, serviceName, len(existing), replicas, dependents)
	}
	for _, c := range stale {
		_, _ = cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
	}

	current := len(existing)
	result := &ScaleResult{Service: serviceName, Previous: current}

	switch {
	case replicas == current:
		result.Current = current
		return result, nil

	case replicas > current:
		// Scale up: create missing replicas.
		// Find the network names map for container config.
		netNames := make(map[string]string)
		for key, net := range proj.Networks {
			if net.Name != "" {
				netNames[key] = net.Name
			} else {
				netNames[key] = proj.Name + "_" + key
			}
		}
		for i := current + 1; i <= replicas; i++ {
			name := replicaName(proj.Name, serviceName, i)
			cfg, hostCfg, netCfg, err := replicaContainerConfig(ctx, cli, proj, svc, netNames, i)
			if err != nil {
				return nil, fmt.Errorf("config replica %d: %w", i, err)
			}
			// Remove stale container with the same name if it exists.
			if old, inspErr := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{}); inspErr == nil {
				if err := ownedBy(old.Container.Config, proj.Name, serviceName); err != nil {
					return nil, fmt.Errorf("replica %d (%s): %w", i, name, err)
				}
				_, _ = cli.ContainerStop(ctx, old.Container.ID, client.ContainerStopOptions{})
				_, _ = cli.ContainerRemove(ctx, old.Container.ID, client.ContainerRemoveOptions{Force: true})
			}
			resp, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hostCfg, NetworkingConfig: netCfg, Name: name})
			if err != nil {
				return nil, fmt.Errorf("create replica %d: %w", i, err)
			}
			if _, err := cli.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
				return nil, fmt.Errorf("start replica %d: %w", i, err)
			}
			// Gate the next replica behind this one becoming healthy —
			// otherwise a crash-looping replica would still tick result.Created++
			// and the scale-up reports success while nothing works.
			if err := waitReady(ctx, cli, proj, svc, resp.ID); err != nil {
				return nil, fmt.Errorf("replica %d (%s): %w", i, name, err)
			}
			result.Created++
		}

	case replicas < current:
		// Scale down: remove highest-indexed replicas first.
		for i := current - 1; i >= replicas; i-- {
			c := existing[i]
			_, _ = cli.ContainerStop(ctx, c.ID, client.ContainerStopOptions{})
			if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
				return nil, fmt.Errorf("remove replica %s: %w", c.ID[:12], err)
			}
			result.Removed++
		}
	}

	result.Current = replicas
	if err := dependents.RenewDetached(ctx, cli); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) scaleWithLibrary(ctx context.Context, cli *client.Client, proj *composetypes.Project, service string, current, replicas int, dependents *Dependents) (*ScaleResult, error) {
	release, err := lockStack(ctx, proj.Name)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, deployLimit)
	defer cancel()
	// The library pulls without Dockmesh's registry credentials, so a
	// service or hook image removed since the deploy is pulled here.
	if replicas > current {
		if err := s.pullNeeded(ctx, cli, proj, []string{service}, true); err != nil {
			return nil, err
		}
	}
	if err := s.libraryScale(ctx, cli, proj, service, current, replicas); err != nil {
		return nil, err
	}
	if err := dependents.RenewDetached(ctx, cli); err != nil {
		return nil, err
	}
	return &ScaleResult{
		Service: service, Previous: current, Current: replicas,
		Created: max(replicas-current, 0), Removed: max(current-replicas, 0),
	}, nil
}

// listServiceContainers returns containers belonging to a specific
// service within a stack project.
func listServiceContainers(ctx context.Context, cli *client.Client, stackName, serviceName string) ([]container.Summary, error) {
	all, err := listProjectContainers(ctx, cli, stackName)
	if err != nil {
		return nil, err
	}
	var out []container.Summary
	for _, c := range all {
		if c.Labels[LabelService] == serviceName && !isHook(c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// sortByReplicaIndex sorts containers by their replica index suffix
// (e.g. mystack-web-1 < mystack-web-2 < mystack-web-3).
func sortByReplicaIndex(cs []container.Summary, stack, service string) {
	prefix := stack + "-" + service + "-"
	sort.Slice(cs, func(i, j int) bool {
		return replicaIndex(cs[i], prefix) < replicaIndex(cs[j], prefix)
	})
}

// unknownReplica is the index of a container whose name has none; it sorts
// last.
const unknownReplica = 999

func replicaIndex(c container.Summary, prefix string) int {
	for _, name := range c.Names {
		name = strings.TrimPrefix(name, "/")
		if strings.HasPrefix(name, prefix) {
			if n, err := strconv.Atoi(strings.TrimPrefix(name, prefix)); err == nil {
				return n
			}
		}
	}
	return unknownReplica
}
