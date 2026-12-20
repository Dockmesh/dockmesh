// Package swarmconvert turns a compose project into the Swarm service and
// network specs of a stack, the way `docker stack deploy` does. The
// mapping follows docker/cli's cli/compose/convert (Apache-2.0, see
// NOTICE); the golden cases in internal/swarmgolden pin it to what the CLI
// sends.
//
// Every compose key the converter does not map is listed in
// Result.NotConverted, never dropped silently.
package swarmconvert

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"

	"github.com/dockmesh/dockmesh/internal/composekeys"
)

// Labels the CLI puts on everything it creates for a stack.
const (
	LabelNamespace = "com.docker.stack.namespace"
	LabelImage     = "com.docker.stack.image"
)

const defaultNetwork = "default"

// stackName is the stacks manager's name rule. Names without `_` keep
// `<stack>_<key>` from one stack apart from another stack's names.
var stackName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

var errNoImage = errors.New("no image")

// Result is the converted stack.
type Result struct {
	Services []swarm.ServiceSpec
	// Networks are the networks the deploy creates; ExternalNetworks the
	// ones it has to find on the Swarm.
	Networks         []network.CreateRequest
	ExternalNetworks []string
	// Objects are the secrets and configs the stack owns, without their
	// values; the service references name them by StackObject.Name until
	// BindObjects runs.
	Objects []StackObject
	// NotConverted lists the compose keys that are set but not part of
	// the specs above, sorted by service and key.
	NotConverted []NotConverted
	// Warnings say where a converted spec behaves differently on a Swarm
	// than on one host, sorted by service and key.
	Warnings []Warning
}

// NotConverted is one compose key the converter left out. Service is ""
// for top-level keys; Key is the compose path (`deploy.resources`).
type NotConverted struct {
	Service string `json:"service,omitempty"`
	Key     string `json:"key"`
}

func (n NotConverted) String() string {
	if n.Service != "" {
		return n.Service + ": " + n.Key
	}
	return n.Key
}

// Warning is a converted key that behaves differently on a Swarm than on
// one host.
type Warning struct {
	Service string `json:"service,omitempty"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

func (w Warning) String() string {
	s := w.Key + ": " + w.Message
	if w.Service != "" {
		s = w.Service + ": " + s
	}
	return s
}

// Convert converts project into the specs of the stack named stack. The project is loaded with its
// environment resolved, as for a host deploy.
func Convert(project *types.Project, stack string) (*Result, error) {
	if !stackName.MatchString(stack) {
		return nil, fmt.Errorf("stack name %q is not lower-case letters, digits and dashes", stack)
	}
	res := &Result{}
	names := make([]string, 0, len(project.Services))
	for name := range project.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		svc := project.Services[name]
		spec, err := convertService(stack, svc, project)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
		res.Services = append(res.Services, spec)
		left, err := notConverted(svc)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
		res.NotConverted = append(res.NotConverted, left...)
		res.Warnings = append(res.Warnings, serviceWarnings(svc, project)...)
	}
	nets, external, err := convertNetworks(stack, project)
	if err != nil {
		return nil, err
	}
	res.Networks, res.ExternalNetworks = nets, external
	if res.Objects, err = stackObjects(project); err != nil {
		return nil, err
	}
	left, err := projectNotConverted(project)
	if err != nil {
		return nil, err
	}
	res.NotConverted = append(res.NotConverted, left...)
	res.Warnings = append(res.Warnings, networkWarnings(project)...)
	sort.SliceStable(res.NotConverted, func(i, j int) bool {
		a, b := res.NotConverted[i], res.NotConverted[j]
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		return a.Key < b.Key
	})
	sort.SliceStable(res.Warnings, func(i, j int) bool {
		a, b := res.Warnings[i], res.Warnings[j]
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		return a.Key < b.Key
	})
	return res, nil
}

func scoped(stack, name string) string { return stack + "_" + name }

func convertService(stack string, svc types.ServiceConfig, project *types.Project) (swarm.ServiceSpec, error) {
	if svc.Image == "" {
		return swarm.ServiceSpec{}, errNoImage
	}
	labels := map[string]string{}
	if svc.Deploy != nil {
		for k, v := range svc.Deploy.Labels {
			labels[k] = v
		}
	}
	labels[LabelImage] = svc.Image
	labels[LabelNamespace] = stack

	containerLabels := map[string]string{}
	for k, v := range svc.Labels {
		containerLabels[k] = v
	}
	containerLabels[LabelNamespace] = stack

	healthcheck, err := convertHealthcheck(svc.HealthCheck)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	mode, err := convertMode(svc.Deploy)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	endpoint, err := convertEndpoint(svc.Ports)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	if endpoint.Mode, err = convertEndpointMode(svc.Deploy); err != nil {
		return swarm.ServiceSpec{}, err
	}
	restart, err := convertRestartPolicy(svc)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	resources, err := convertResources(svc.Deploy)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	var update, rollback *swarm.UpdateConfig
	if svc.Deploy != nil {
		if update, err = convertUpdateConfig("update_config", svc.Deploy.UpdateConfig); err != nil {
			return swarm.ServiceSpec{}, err
		}
		if rollback, err = convertUpdateConfig("rollback_config", svc.Deploy.RollbackConfig); err != nil {
			return swarm.ServiceSpec{}, err
		}
	}
	mounts, err := convertMounts(stack, svc, project.Volumes)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	networks, err := convertServiceNetworks(stack, svc, project.Networks)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	secrets, err := convertSecrets(svc, project.Secrets)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	configs, err := convertConfigs(svc, project.Configs)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	dns, err := convertDNS(svc)
	if err != nil {
		return swarm.ServiceSpec{}, err
	}
	capAdd, capDrop := effectiveCaps(svc.CapAdd, svc.CapDrop)
	return swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: scoped(stack, svc.Name), Labels: labels},
		TaskTemplate: swarm.TaskSpec{
			ContainerSpec: &swarm.ContainerSpec{
				Image:       svc.Image,
				Labels:      containerLabels,
				Command:     []string(svc.Entrypoint),
				Args:        []string(svc.Command),
				Env:         convertEnvironment(svc.Environment),
				Healthcheck: healthcheck,
				Mounts:      mounts,
				Secrets:     secrets,
				Configs:     configs,
				Privileges:  &swarm.Privileges{},

				User:            svc.User,
				Dir:             svc.WorkingDir,
				Hostname:        svc.Hostname,
				Hosts:           convertExtraHosts(svc.ExtraHosts),
				DNSConfig:       dns,
				StopGracePeriod: durationPtr(svc.StopGracePeriod),
				StopSignal:      svc.StopSignal,
				TTY:             svc.Tty,
				OpenStdin:       svc.StdinOpen,
				ReadOnly:        svc.ReadOnly,
				Init:            svc.Init,
				Sysctls:         convertSysctls(svc.Sysctls),
				CapabilityAdd:   capAdd,
				CapabilityDrop:  capDrop,
				Ulimits:         convertUlimits(svc.Ulimits),
			},
			LogDriver:     convertLogging(svc.Logging),
			Resources:     resources,
			RestartPolicy: restart,
			Placement:     convertPlacement(svc.Deploy),
			Networks:      networks,
		},
		Mode:           mode,
		UpdateConfig:   update,
		RollbackConfig: rollback,
		EndpointSpec:   endpoint,
	}, nil
}

func convertEnvironment(env types.MappingWithEquals) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		if v == nil {
			out = append(out, k)
			continue
		}
		out = append(out, k+"="+*v)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func convertHealthcheck(hc *types.HealthCheckConfig) (*container.HealthConfig, error) {
	if hc == nil {
		return nil, nil
	}
	if hc.Disable {
		if len(hc.Test) != 0 {
			return nil, fmt.Errorf("healthcheck: test and disable can't be set at the same time")
		}
		return &container.HealthConfig{Test: []string{"NONE"}}, nil
	}
	out := &container.HealthConfig{
		Test:          []string(hc.Test),
		Interval:      duration(hc.Interval),
		Timeout:       duration(hc.Timeout),
		StartPeriod:   duration(hc.StartPeriod),
		StartInterval: duration(hc.StartInterval),
	}
	if hc.Retries != nil {
		if *hc.Retries > math.MaxInt32 {
			return nil, fmt.Errorf("healthcheck: retries %d is too large", *hc.Retries)
		}
		out.Retries = int(*hc.Retries)
	}
	return out, nil
}

func duration(d *types.Duration) time.Duration {
	if d == nil {
		return 0
	}
	return time.Duration(*d)
}

func durationPtr(d *types.Duration) *time.Duration {
	if d == nil {
		return nil
	}
	v := time.Duration(*d)
	return &v
}

func convertEndpoint(ports []types.ServicePortConfig) (*swarm.EndpointSpec, error) {
	out := &swarm.EndpointSpec{}
	for _, p := range ports {
		pc := swarm.PortConfig{
			Protocol:    network.IPProtocol(p.Protocol),
			TargetPort:  p.Target,
			PublishMode: swarm.PortConfigPublishMode(p.Mode),
		}
		if p.Published != "" {
			n, err := strconv.ParseUint(p.Published, 10, 16)
			if err != nil {
				return nil, fmt.Errorf("ports: published port %q is not a single port", p.Published)
			}
			pc.PublishedPort = uint32(n)
		}
		out.Ports = append(out.Ports, pc)
	}
	sort.SliceStable(out.Ports, func(i, j int) bool { return out.Ports[i].PublishedPort < out.Ports[j].PublishedPort })
	return out, nil
}

// serviceKeys says how the converter treats each key of a service in
// compose-go's JSON form: mapped keys are converted completely, walked
// keys are maps or lists of maps whose own keys are looked up one level
// down. Every other key that is set is reported as not converted.
var serviceKeys = composekeys.Table{
	Mapped: composekeys.Set(
		"image", "environment", "env_file", "command", "entrypoint", "labels", "healthcheck", "restart",
		"secrets.source", "secrets.target", "secrets.uid", "secrets.gid", "secrets.mode",
		"configs.source", "configs.target", "configs.uid", "configs.gid", "configs.mode",
		"ports.mode", "ports.target", "ports.published", "ports.protocol",
		"deploy.replicas", "deploy.labels", "deploy.restart_policy", "deploy.mode", "deploy.endpoint_mode",
		"deploy.placement.constraints", "deploy.placement.preferences", "deploy.placement.max_replicas_per_node",
		"deploy.update_config.parallelism", "deploy.update_config.delay", "deploy.update_config.failure_action",
		"deploy.update_config.monitor", "deploy.update_config.max_failure_ratio", "deploy.update_config.order",
		"deploy.rollback_config.parallelism", "deploy.rollback_config.delay", "deploy.rollback_config.failure_action",
		"deploy.rollback_config.monitor", "deploy.rollback_config.max_failure_ratio", "deploy.rollback_config.order",
		"deploy.resources.limits.cpus", "deploy.resources.limits.memory", "deploy.resources.limits.pids",
		"deploy.resources.reservations.cpus", "deploy.resources.reservations.memory",
		"deploy.resources.reservations.generic_resources",
		"volumes.type", "volumes.source", "volumes.target", "volumes.read_only", "volumes.consistency",
		"volumes.bind.propagation", "volumes.volume.nocopy", "volumes.volume.subpath",
		"volumes.tmpfs.size", "volumes.image.subpath",
		"networks.aliases", "networks.driver_opts",
		"user", "working_dir", "hostname", "extra_hosts", "dns", "dns_search", "dns_opt",
		"stop_grace_period", "stop_signal", "tty", "stdin_open", "read_only", "init",
		"sysctls", "cap_add", "cap_drop", "ulimits", "logging.driver", "logging.options",
	),
	Walked: composekeys.Set(
		"ports", "deploy", "deploy.placement", "deploy.update_config", "deploy.rollback_config",
		"deploy.resources", "deploy.resources.limits", "deploy.resources.reservations",
		"volumes", "volumes.bind", "volumes.volume", "volumes.tmpfs", "volumes.image",
		"secrets", "configs", "logging",
	),
	// Service networks are keyed by network name; the walk goes through
	// the names to the settings of each attachment.
	Named: composekeys.Set("networks"),
}

var networkKeys = composekeys.Table{
	Mapped: composekeys.Set("name", "driver", "driver_opts", "internal", "attachable", "labels", "external",
		"ipam.driver", "ipam.config.subnet"),
	Walked: composekeys.Set("ipam", "ipam.config"),
}

var volumeKeys = composekeys.Table{
	Mapped: composekeys.Set("name", "driver", "driver_opts", "labels", "external"),
}

// A stack secret takes its value from the stack's environment only.
var secretKeys = composekeys.Table{
	Mapped: composekeys.Set("name", "environment", "labels"),
}

var configKeys = composekeys.Table{
	Mapped: composekeys.Set("name", "file", "environment", "content", "labels"),
}

// notConverted lists the keys of svc that convertService leaves out.
func notConverted(svc types.ServiceConfig) ([]NotConverted, error) {
	v, err := composekeys.JSONForm(svc)
	if err != nil {
		return nil, err
	}
	// The name is the map key of the service, not a setting.
	delete(v.(map[string]any), "name")
	keys := serviceKeys.Unmapped(v)
	out := make([]NotConverted, 0, len(keys))
	for _, k := range keys {
		out = append(out, NotConverted{Service: svc.Name, Key: k})
	}
	return out, nil
}

// projectNotConverted lists the top-level keys besides services that the
// converter leaves out: settings of the used networks and volumes it
// doesn't map, networks no service uses, volumes no service mounts,
// secrets, configs, jobs and models.
func projectNotConverted(project *types.Project) ([]NotConverted, error) {
	usedNets := usedNetworks(project)
	usedVols := map[string]bool{}
	for _, svc := range project.Services {
		for _, v := range svc.Volumes {
			if v.Type == types.VolumeTypeVolume || v.Type == "" {
				usedVols[v.Source] = true
			}
		}
	}
	var out []NotConverted
	for _, name := range sortedKeys(project.Networks) {
		if !usedNets[name] {
			if name != defaultNetwork || !isPlainDefault(project.Networks[name]) {
				out = append(out, NotConverted{Key: "networks." + name})
			}
			continue
		}
		left, err := topLevelUnmapped(networkKeys, "networks."+name, project.Networks[name])
		if err != nil {
			return nil, err
		}
		out = append(out, left...)
	}
	for _, name := range sortedKeys(project.Volumes) {
		if !usedVols[name] {
			out = append(out, NotConverted{Key: "volumes." + name})
			continue
		}
		left, err := topLevelUnmapped(volumeKeys, "volumes."+name, project.Volumes[name])
		if err != nil {
			return nil, err
		}
		out = append(out, left...)
	}
	usedS, usedC := usedObjects(project)
	for _, name := range sortedKeys(project.Secrets) {
		s := project.Secrets[name]
		switch {
		case bool(s.External):
		case !usedS[name]:
			out = append(out, NotConverted{Key: "secrets." + name})
		default:
			left, err := topLevelUnmapped(secretKeys, "secrets."+name, s)
			if err != nil {
				return nil, err
			}
			out = append(out, left...)
		}
	}
	for _, name := range sortedKeys(project.Configs) {
		c := project.Configs[name]
		switch {
		case bool(c.External):
		case !usedC[name]:
			out = append(out, NotConverted{Key: "configs." + name})
		default:
			left, err := topLevelUnmapped(configKeys, "configs."+name, c)
			if err != nil {
				return nil, err
			}
			out = append(out, left...)
		}
	}
	for _, name := range sortedKeys(project.Jobs) {
		out = append(out, NotConverted{Key: "jobs." + name})
	}
	for _, name := range sortedKeys(project.Models) {
		out = append(out, NotConverted{Key: "models." + name})
	}
	return out, nil
}

func topLevelUnmapped(t composekeys.Table, prefix string, v any) ([]NotConverted, error) {
	form, err := composekeys.JSONForm(v)
	if err != nil {
		return nil, err
	}
	keys := t.Unmapped(form)
	out := make([]NotConverted, 0, len(keys))
	for _, k := range keys {
		out = append(out, NotConverted{Key: prefix + "." + k})
	}
	return out, nil
}

// isPlainDefault reports whether the default network is the one compose-go
// adds by itself: only its name set.
func isPlainDefault(n types.NetworkConfig) bool {
	n.Name = ""
	return reflect.DeepEqual(n, types.NetworkConfig{})
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Strings returns the String form of each entry, for messages and tests.
func Strings(ns []NotConverted) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.String()
	}
	return out
}
