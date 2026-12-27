package compose

import (
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"gopkg.in/yaml.v3"

	"github.com/dockmesh/dockmesh/internal/composekeys"
	"github.com/dockmesh/dockmesh/internal/envfile"
)

// KeyWarning is a compose key a deploy to a host does not apply.
type KeyWarning = composekeys.Warning

// IgnoredKey is a compose key a host deploy leaves out, as a dotted path;
// `*` stands for the user's name of a network.
type IgnoredKey struct {
	Key     string
	Message string
}

// IgnoredKeys is every key a host deploy parses but does not apply. The
// list in docs/site/concepts/stacks.md is generated from it.
var IgnoredKeys = []IgnoredKey{
	{"profiles", "The service is not deployed, because no profile is ever active."},
	{"scale", "Use Scale on the stack page; a deploy keeps the number of containers that run."},
	{"deploy.mode", "A host runs the number of containers set with Scale."},
	{"deploy.replicas", "Use Scale on the stack page; a deploy keeps the number of containers that run."},
	{"deploy.resources", "The container runs without these CPU, memory and device settings."},
	{"deploy.restart_policy", "Use restart: instead."},
	{"deploy.placement", "Placement only works on a Swarm."},
	{"deploy.endpoint_mode", "Endpoint modes only work on a Swarm."},
	{"deploy.labels", "Labels of a Swarm service; use labels: for the container."},
	{"deploy.rollback_config", "A rolling update rolls back with its own settings."},
	{"deploy.update_config.monitor", "A rolling update waits for the healthcheck instead."},
	{"deploy.update_config.max_failure_ratio", "A rolling update stops at the first failure unless failure_action is continue."},
	{"build", "Dockmesh doesn't build images; it uses image: as it is."},
	{"dockerfile", "Dockmesh doesn't build images; it uses image: as it is."},
	{"pull_policy", "Only always has an effect; otherwise an image is pulled when it is missing."},
	{"pull_refresh_after", "An image is pulled when it is missing, or on every deploy with pull_policy: always."},
	{"provider", "Dockmesh doesn't run compose provider plugins."},
	{"models", "Dockmesh doesn't run models."},
	{"jobs", "Dockmesh doesn't run compose jobs."},
	{"pre_start", "The hook does not run."},
	{"post_start", "The hook does not run."},
	{"pre_stop", "The hook does not run."},

	{"cpus", "The container runs without this limit."},
	{"cpu_count", "The container runs without this limit."},
	{"cpu_percent", "The container runs without this limit."},
	{"cpu_period", "The container runs without this limit."},
	{"cpu_quota", "The container runs without this limit."},
	{"cpu_rt_period", "The container runs without this limit."},
	{"cpu_rt_runtime", "The container runs without this limit."},
	{"cpu_shares", "The container runs without this limit."},
	{"cpuset", "The container may run on every CPU."},
	{"mem_limit", "The container runs without this limit."},
	{"mem_reservation", "The container runs without this limit."},
	{"memswap_limit", "The container runs without this limit."},
	{"mem_swappiness", "The host's setting applies."},
	{"pids_limit", "The container runs without this limit."},
	{"shm_size", "/dev/shm has Docker's default of 64 MB."},
	{"ulimits", "Docker's default limits apply."},
	{"blkio_config", "The container runs without this limit."},
	{"oom_kill_disable", "The kernel may stop the container when memory runs out."},
	{"oom_score_adj", "Docker's default applies."},
	{"storage_opt", "Docker's default applies."},

	{"devices", "The container gets no access to the device."},
	{"device_cgroup_rules", "The container gets no access to the device."},
	{"gpus", "The container gets no GPU."},
	{"runtime", "The container uses Docker's default runtime."},
	{"platform", "The image is pulled for the host's platform."},
	{"isolation", "Docker's default applies."},
	{"credential_spec", "The container runs without it."},

	{"security_opt", "Docker's default security profile applies."},
	{"group_add", "The user gets no additional groups."},
	{"userns_mode", "Docker's default applies."},
	{"use_api_socket", "The container gets no access to the Docker API."},
	{"umask", "The image's default applies."},
	{"sysctls", "The container runs with the default kernel settings."},
	{"cgroup", "Docker's default applies."},
	{"cgroup_parent", "Docker's default applies."},
	{"pid", "The container has its own process namespace."},
	{"ipc", "The container has its own IPC namespace."},
	{"uts", "The container has its own host name."},

	{"init", "The container starts without an init process."},
	{"stop_signal", "The image's stop signal applies."},
	{"stop_grace_period", "Docker waits its default of 10 seconds before it kills the container."},
	{"logging", "The Docker daemon's log settings apply."},
	{"log_driver", "The Docker daemon's log settings apply."},
	{"log_opt", "The Docker daemon's log settings apply."},
	{"annotations", "The container has no annotations."},

	{"secrets", "The secret is not mounted. Use an environment variable or a bind mount."},
	{"configs", "The config is not mounted. Use a bind mount."},
	{"tmpfs", "Nothing is mounted there. Use a volumes entry with type: tmpfs."},
	{"volumes_from", "Nothing is mounted. Mount the same named volume in both services."},
	{"volume_driver", "Set the driver of the volume under the top-level volumes."},
	{"volumes.bind.propagation", "Docker's default applies."},
	{"volumes.bind.selinux", "The path is not relabelled; on an SELinux host the container may not be able to read it."},
	{"volumes.bind.create_host_path", "Docker creates a missing path as a directory."},
	{"volumes.bind.recursive", "Docker's default applies."},
	{"volumes.volume.nocopy", "An empty volume is filled with the image's files."},
	{"volumes.volume.subpath", "The whole volume is mounted."},
	{"volumes.volume.labels", "The volume gets no additional labels."},
	{"volumes.tmpfs.size", "The tmpfs has no size limit."},
	{"volumes.tmpfs.mode", "Docker's default mode applies."},

	{"expose", "Services in the same network reach every port without it."},
	{"extra_hosts", "The names are not added to /etc/hosts."},
	{"dns", "Docker's DNS settings apply."},
	{"dns_search", "Docker's DNS settings apply."},
	{"dns_opt", "Docker's DNS settings apply."},
	{"domainname", "The container has no domain name."},
	{"mac_address", "Docker assigns the address."},
	{"links", "The start order is kept, and the service is restarted after a rolling or image update of the linked one unless depends_on names it too. Services reach each other by name, or with networks aliases."},
	{"external_links", "Attach both containers to the same network instead."},
	{"net", "Use network_mode: instead."},
	{"networks.ipv4_address", "Docker assigns the address."},
	{"networks.ipv6_address", "Docker assigns the address."},
	{"networks.link_local_ips", "Docker assigns the address."},
	{"networks.mac_address", "Docker assigns the address."},
	{"networks.driver_opts", "The attachment has no driver options."},
	{"networks.priority", "Docker chooses the order."},
	{"networks.gw_priority", "Docker chooses the default gateway."},
	{"networks.interface_name", "Docker names the interface."},
	{"networks.use_service_name_alias", "The service name is always an alias."},
	{"networks.*.ipam", "Docker chooses the subnet."},
	{"networks.*.enable_ipv4", "Docker's default applies."},
	{"networks.*.enable_ipv6", "Docker's default applies."},
}

// hostServiceKeys are the keys of a service a host deploy applies, plus
// those without a meaning there: attach and develop only concern
// `docker compose` in a terminal, port names and modes and consistency
// have no effect on a Linux host.
var hostServiceKeys = composekeys.Table{
	Mapped: composekeys.Set(
		"image", "container_name", "command", "entrypoint", "environment", "env_file", "labels", "label_file",
		"user", "working_dir", "hostname", "restart", "privileged", "read_only", "cap_add", "cap_drop",
		"tty", "stdin_open", "healthcheck", "network_mode", "depends_on", "extends",
		"ports.target", "ports.published", "ports.host_ip", "ports.protocol",
		"volumes.type", "volumes.source", "volumes.target", "volumes.read_only",
		"networks.aliases",
		"deploy.update_config.parallelism", "deploy.update_config.delay",
		"deploy.update_config.order", "deploy.update_config.failure_action",
		"attach", "develop", "ports.name", "ports.mode", "ports.app_protocol", "volumes.consistency",
		// A volume of type image is refused.
		"volumes.image",
	),
	Walked: composekeys.Set("ports", "volumes", "volumes.bind", "volumes.volume", "volumes.tmpfs", "deploy", "deploy.update_config"),
	Named:  composekeys.Set("networks"),
}

var hostNetworkKeys = composekeys.Table{
	Mapped: composekeys.Set("name", "driver", "driver_opts", "external", "internal", "attachable", "labels"),
}

// ignoredByCompose are the keys the compose engine leaves out too: those
// that only mean something on a Swarm, what Dockmesh decides itself, and
// services without an active profile.
var ignoredByCompose = composekeys.Set(
	"profiles", "deploy.mode", "deploy.placement", "deploy.endpoint_mode", "deploy.labels", "deploy.rollback_config",
	"deploy.update_config.monitor", "deploy.update_config.max_failure_ratio", "pull_policy", "pull_refresh_after",
)

var ignoredMessages = func() map[string]string {
	m := make(map[string]string, len(IgnoredKeys))
	for _, k := range IgnoredKeys {
		m[k.Key] = k.Message
	}
	return m
}()

func keyWarning(service, key, tableKey string) KeyWarning {
	msg, ok := ignoredMessages[tableKey]
	if !ok {
		msg = "Dockmesh doesn't know this key and leaves it out."
	}
	return KeyWarning{Service: service, Key: key, Message: msg}
}

// ComposeWarnings lists every key of the project that a deploy to a host
// does not apply, by service and key, the top-level ones first.
func ComposeWarnings(proj *composetypes.Project, engine Engine) []KeyWarning {
	if engine == EngineCompose {
		out := slices.DeleteFunc(ComposeWarnings(proj, EngineClassic), func(w KeyWarning) bool {
			key, _, _ := strings.Cut(w.Key, ".")
			job := key == "jobs" && w.Service == ""
			return !ignoredByCompose[w.Key] && !job
		})
		for i := range out {
			if out[i].Key == "profiles" {
				out[i].Message = "The service is not deployed, because none of its profiles is in COMPOSE_PROFILES."
			}
		}
		return out
	}
	var out []KeyWarning
	for _, name := range slices.Sorted(maps.Keys(proj.Networks)) {
		nw := proj.Networks[name]
		if nw.External {
			continue
		}
		for _, key := range unmapped(hostNetworkKeys, nw) {
			out = append(out, keyWarning("", "networks."+name+"."+key, "networks.*."+key))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Jobs)) {
		out = append(out, keyWarning("", "jobs."+name, "jobs"))
	}
	for _, name := range slices.Sorted(maps.Keys(proj.DisabledServices)) {
		out = append(out, keyWarning(name, "profiles", "profiles"))
	}
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		svc := proj.Services[name]
		for _, key := range unmapped(hostServiceKeys, svc) {
			if !sameAsDefault(svc, key) {
				out = append(out, keyWarning(name, key, key))
			}
		}
	}
	slices.SortStableFunc(out, func(a, b KeyWarning) int { return strings.Compare(a.Service, b.Service) })
	return out
}

func unmapped(t composekeys.Table, v any) []string {
	form, err := composekeys.JSONForm(v)
	if err != nil {
		slog.Error("compose warnings: encode", "err", err)
		return nil
	}
	return t.Unmapped(form)
}

// sameAsDefault reports whether an ignored key is set to what a deploy
// does anyway.
func sameAsDefault(svc composetypes.ServiceConfig, key string) bool {
	switch key {
	case "scale":
		return *svc.Scale == 1
	case "deploy.replicas":
		return *svc.Deploy.Replicas == 1
	case "deploy.mode":
		return svc.Deploy.Mode == "replicated"
	case "pull_policy":
		p := strings.ToLower(svc.PullPolicy)
		return p == composetypes.PullPolicyAlways || p == composetypes.PullPolicyMissing || p == composetypes.PullPolicyIfNotPresent
	case "init":
		return !*svc.Init
	}
	return false
}

// OutdatedAgentWarnings lists the services whose depends_on is dropped by
// an agent that predates it.
func OutdatedAgentWarnings(proj *composetypes.Project) []KeyWarning {
	var out []KeyWarning
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		if len(proj.Services[name].DependsOn) > 0 {
			out = append(out, KeyWarning{Service: name, Key: "depends_on",
				Message: "The agent on this host is too old for it and starts services in alphabetical order. Update the agent."})
		}
	}
	return out
}

// OutdatedAgentEnvWarnings lists what an agent that predates EnvReading and
// the split of global variables did differently with the environment
// envContent of a deploy.
func OutdatedAgentEnvWarnings(composeYAML, envContent string, reading envfile.Reading) []KeyWarning {
	var out []KeyWarning
	stackEnv := envfile.StackOnly(envContent)
	if stackEnv != envContent {
		for _, name := range namesOwnEnv(composeYAML) {
			out = append(out, KeyWarning{Service: name, Key: "env_file",
				Message: "The agent on this host is too old and gives the container every global variable through env_file: .env. Update the agent, then deploy again."})
		}
	}
	if reading == envfile.Compose && strings.Contains(composeYAML, "$") {
		if keys, unreadable := envfile.Diff(stackEnv); len(keys) > 0 || unreadable {
			// A line of a quoted multi-line value counts as a key in the
			// legacy reading, so only names compose reads too are shown.
			composed, _ := envfile.ReadCompose(stackEnv, nil)
			named := slices.DeleteFunc(keys, func(k string) bool { _, ok := composed[k]; return !ok })
			which := "some lines of .env"
			if len(named) > 0 {
				which = "these variables of .env"
			}
			msg := "The agent on this host is too old and reads " + which + " differently than Docker Compose"
			if len(named) > 0 {
				msg += ": " + strings.Join(named, ", ")
			}
			out = append(out, KeyWarning{Key: ".env", Message: msg + ". Update the agent, then deploy again."})
		}
	}
	return out
}

// namesOwnEnv lists the services of a compose file whose env_file names the
// stack's .env.
func namesOwnEnv(composeYAML string) []string {
	var doc struct {
		Services map[string]struct {
			EnvFile any `yaml:"env_file"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeYAML), &doc); err != nil {
		return nil
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(doc.Services)) {
		entries, ok := doc.Services[name].EnvFile.([]any)
		if !ok {
			entries = []any{doc.Services[name].EnvFile}
		}
		if slices.ContainsFunc(entries, func(e any) bool {
			p, err := envFileEntryPath(e)
			return err == nil && p != "" && path.Clean(p) == ".env"
		}) {
			out = append(out, name)
		}
	}
	return out
}
