package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// fields are the normalised properties of one object. A key is a compose
// key or, when there is none, Docker's own name; entries of a map get a
// key each, like environment[TZ].
type fields map[string]any

// observation is what a deployed project looks like to Docker. Objects are
// named "service web", "network default" and "volume data".
type observation struct {
	objects map[string]fields
}

// containerKeys maps Docker's create options to compose keys. Options that
// are not listed keep Docker's name, so none is left out of the comparison.
var containerKeys = map[string]string{
	"Config.Hostname": "hostname", "Config.Domainname": "domainname", "Config.User": "user",
	"Config.Tty": "tty", "Config.OpenStdin": "stdin_open", "Config.Cmd": "command", "Config.Entrypoint": "entrypoint",
	"Config.Env": "environment", "Config.Labels": "labels", "Config.Image": "image", "Config.WorkingDir": "working_dir",
	"Config.Healthcheck": "healthcheck", "Config.StopSignal": "stop_signal", "Config.StopTimeout": "stop_grace_period",
	"Config.ExposedPorts": "expose",

	"HostConfig.PortBindings": "ports", "HostConfig.RestartPolicy": "restart", "HostConfig.NetworkMode": "network_mode",
	"HostConfig.CapAdd": "cap_add", "HostConfig.CapDrop": "cap_drop", "HostConfig.Dns": "dns", "HostConfig.DnsOptions": "dns_opt",
	"HostConfig.DnsSearch": "dns_search", "HostConfig.ExtraHosts": "extra_hosts", "HostConfig.GroupAdd": "group_add",
	"HostConfig.IpcMode": "ipc", "HostConfig.PidMode": "pid", "HostConfig.UTSMode": "uts", "HostConfig.UsernsMode": "userns_mode",
	"HostConfig.CgroupnsMode": "cgroup", "HostConfig.CgroupParent": "cgroup_parent", "HostConfig.Privileged": "privileged",
	"HostConfig.ReadonlyRootfs": "read_only", "HostConfig.SecurityOpt": "security_opt", "HostConfig.StorageOpt": "storage_opt",
	"HostConfig.ShmSize": "shm_size", "HostConfig.Sysctls": "sysctls", "HostConfig.Runtime": "runtime", "HostConfig.Init": "init",
	"HostConfig.Isolation": "isolation", "HostConfig.LogConfig": "logging", "HostConfig.VolumesFrom": "volumes_from",
	"HostConfig.VolumeDriver": "volume_driver", "HostConfig.Links": "links", "HostConfig.Annotations": "annotations",
	"HostConfig.Memory": "mem_limit", "HostConfig.MemoryReservation": "mem_reservation", "HostConfig.MemorySwap": "memswap_limit",
	"HostConfig.MemorySwappiness": "mem_swappiness", "HostConfig.NanoCpus": "cpus", "HostConfig.CpuShares": "cpu_shares",
	"HostConfig.CpuPeriod": "cpu_period", "HostConfig.CpuQuota": "cpu_quota", "HostConfig.CpuRealtimePeriod": "cpu_rt_period",
	"HostConfig.CpuRealtimeRuntime": "cpu_rt_runtime", "HostConfig.CpusetCpus": "cpuset", "HostConfig.CpuCount": "cpu_count",
	"HostConfig.CpuPercent": "cpu_percent", "HostConfig.PidsLimit": "pids_limit", "HostConfig.OomKillDisable": "oom_kill_disable",
	"HostConfig.OomScoreAdj": "oom_score_adj", "HostConfig.Ulimits": "ulimits", "HostConfig.Devices": "devices",
	"HostConfig.DeviceCgroupRules": "device_cgroup_rules", "HostConfig.DeviceRequests": "gpus",
	"HostConfig.BlkioWeight": "blkio_config.weight", "HostConfig.BlkioWeightDevice": "blkio_config.weight_device",
	"HostConfig.BlkioDeviceReadBps": "blkio_config.device_read_bps", "HostConfig.BlkioDeviceReadIOps": "blkio_config.device_read_iops",
	"HostConfig.BlkioDeviceWriteBps": "blkio_config.device_write_bps", "HostConfig.BlkioDeviceWriteIOps": "blkio_config.device_write_iops",
}

// notCompared are options the comparison reads elsewhere or that only
// describe the client.
var notCompared = map[string]string{
	"Config.Volumes":             "in Mounts",
	"HostConfig.Binds":           "read by mounts",
	"HostConfig.Mounts":          "read by mounts",
	"HostConfig.Tmpfs":           "read by mounts",
	"HostConfig.ConsoleSize":     "size of the client's terminal",
	"HostConfig.ContainerIDFile": "written by the docker CLI only",
	"Config.MacAddress":          "older engines repeat the mac_address of a network here",
	"Config.AttachStdin":         "only concerns the client that created the container",
	"Config.AttachStdout":        "only concerns the client that created the container",
	"Config.AttachStderr":        "only concerns the client that created the container",
}

// zeroMeans are options where 0 is a setting and not the default.
var zeroMeans = map[string]bool{"HostConfig.MemorySwappiness": true, "Config.StopTimeout": true}

// bookkeeping reports whether a label only tracks the project.
func bookkeeping(label string) bool {
	return strings.HasPrefix(label, "com.docker.compose.") || strings.HasPrefix(label, "dockmesh.")
}

// normaliser replaces what has to differ between two projects on one
// host: the project name, its directory and generated IDs.
type normaliser struct {
	project  string
	dir      string
	resolved *resolvedProject
	ids      map[string]string
	// idOrder lists the keys of ids longest first, so that an ID that is
	// part of another one is never replaced inside it.
	idOrder []string
}

var anonymousVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (n *normaliser) text(s string) string {
	if n.dir != "" {
		s = strings.ReplaceAll(s, n.dir, "<dir>")
	}
	for _, id := range n.idOrder {
		s = strings.ReplaceAll(s, id, "<"+n.ids[id]+">")
	}
	return strings.ReplaceAll(s, n.project, "<project>")
}

func (n *normaliser) value(v any) any {
	switch v := v.(type) {
	case string:
		return n.text(v)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = n.value(v[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[n.text(k)] = n.value(e)
		}
		return out
	}
	return v
}

func empty(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case bool:
		return !v
	case json.Number:
		return v == "0"
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

func (n *normaliser) observe(containers, networks, volumes []map[string]any) *observation {
	o := &observation{objects: map[string]fields{}}
	n.ids = map[string]string{}
	replicas := map[string][]map[string]any{}
	for _, c := range containers {
		s := str(at(c, "Config", "Labels", "com.docker.compose.service"))
		n.ids[str(c["Id"])] = s
		replicas[s] = append(replicas[s], c)
	}
	n.idOrder = slices.SortedFunc(maps.Keys(n.ids), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	for s, cs := range replicas {
		slices.SortFunc(cs, func(a, b map[string]any) int { return cmp.Compare(str(a["Name"]), str(b["Name"])) })
		f := n.container(s, cs[0])
		f["replicas"] = len(cs)
		o.objects["service "+s] = f
	}
	for _, nw := range networks {
		o.objects["network "+n.key(str(nw["Name"]))] = n.network(nw)
	}
	for _, v := range volumes {
		if name := str(v["Name"]); !anonymousVolume.MatchString(name) {
			o.objects["volume "+n.key(name)] = n.volume(v)
		}
	}
	return o
}

// key is the name a network or volume has in the compose file, as far as
// the real name shows it.
func (n *normaliser) key(name string) string {
	if k, ok := strings.CutPrefix(name, n.project+"_"); ok {
		return k
	}
	return n.text(name)
}

func (n *normaliser) container(service string, c map[string]any) fields {
	f := fields{}
	for _, section := range []string{"Config", "HostConfig"} {
		opts, _ := c[section].(map[string]any)
		for name, v := range opts {
			name = section + "." + name
			if notCompared[name] != "" || (empty(v) && (!zeroMeans[name] || v == nil)) {
				continue
			}
			key := containerKeys[name]
			if key == "" {
				key = name
			}
			n.option(f, key, v)
		}
	}
	// Docker fills in the ID, of the owner in a shared network namespace,
	// when no host name is set.
	if h := str(at(c, "Config", "Hostname")); h != "" {
		for id := range n.ids {
			if strings.HasPrefix(id, h) {
				delete(f, "hostname")
			}
		}
	}
	f["platform image"] = str(c["Image"])
	f["name"] = n.text(strings.TrimPrefix(str(c["Name"]), "/"))
	f["state"] = state(c)
	n.mounts(f, service, c)
	n.endpoints(f, service, c)
	return f
}

// option adds one create option, split into entries where a compose key
// holds a map or an unordered list.
func (n *normaliser) option(f fields, key string, v any) {
	switch key {
	case "environment":
		// An entry without = removes a variable of the image.
		for _, e := range list(v) {
			if k, val, ok := strings.Cut(str(e), "="); ok {
				if strings.HasSuffix(strings.ToLower(k), "_proxy") && val != "" {
					// docker compose copies these from the Docker client's
					// config, and they can hold a password.
					val = "<hidden>"
				}
				f[key+"["+k+"]"] = n.text(val)
			}
		}
	case "labels":
		for k, val := range v.(map[string]any) {
			if !bookkeeping(k) {
				f[key+"["+k+"]"] = n.value(val)
			}
		}
	case "ports", "sysctls", "annotations", "storage_opt":
		for k, val := range v.(map[string]any) {
			f[key+"["+k+"]"] = sorted(n.value(val))
		}
	case "healthcheck":
		for k, val := range v.(map[string]any) {
			if !empty(val) {
				f[key+"."+strings.ToLower(k)] = n.value(val)
			}
		}
	case "network_mode":
		// Any other value is the first network, and all networks are
		// compared one by one.
		if m := str(v); m == "host" || m == "none" || strings.HasPrefix(m, "container:") {
			f[key] = n.text(m)
		}
	case "expose":
		f[key] = sorted(slices.Collect(maps.Keys(v.(map[string]any))))
	case "cap_add", "cap_drop", "security_opt", "group_add", "extra_hosts", "volumes_from", "ulimits", "devices":
		f[key] = sorted(n.value(v))
	default:
		f[key] = n.value(v)
	}
}

// mounts merges what Docker reports as mounted with the options that only
// the create request shows.
func (n *normaliser) mounts(f fields, service string, c map[string]any) {
	set := func(target, option string, v any) {
		if empty(v) {
			return
		}
		key := n.mountKey(service, target)
		if option != "" {
			key += "." + option
		}
		f[key] = n.value(v)
	}
	for _, e := range list(c["Mounts"]) {
		m := e.(map[string]any)
		target, kind := str(m["Destination"]), str(m["Type"])
		source := str(m["Source"])
		if kind == "volume" {
			if source = str(m["Name"]); anonymousVolume.MatchString(source) {
				source = "<anonymous>"
			}
		}
		access := "rw"
		if rw, _ := m["RW"].(bool); !rw {
			access = "ro"
		}
		set(target, "", strings.TrimSpace(kind+" "+source+" "+access))
		if p := str(m["Propagation"]); p != "rprivate" {
			set(target, "propagation", p)
		}
	}
	for _, e := range list(at(c, "HostConfig", "Binds")) {
		parts := strings.Split(str(e), ":")
		if len(parts) < 3 {
			continue
		}
		for _, o := range strings.Split(parts[len(parts)-1], ",") {
			switch o {
			case "z", "Z":
				set(parts[len(parts)-2], "selinux", o)
			case "nocopy":
				set(parts[len(parts)-2], "nocopy", true)
			}
		}
	}
	for _, e := range list(at(c, "HostConfig", "Mounts")) {
		m := e.(map[string]any)
		target := str(m["Target"])
		for _, group := range []string{"BindOptions", "VolumeOptions", "TmpfsOptions"} {
			opts, _ := m[group].(map[string]any)
			for k, v := range opts {
				// CreateMountpoint is how a client asks for what -v does anyway.
				if k != "Propagation" && k != "CreateMountpoint" && !ownLabels(k, v) {
					set(target, strings.TrimSuffix(strings.ToLower(k), "bytes"), v)
				}
			}
		}
	}
	tmpfs, _ := at(c, "HostConfig", "Tmpfs").(map[string]any)
	for target, opts := range tmpfs {
		f["tmpfs["+target+"]"] = opts
	}
}

// ownLabels reports a volume label set that only tracks the project.
func ownLabels(option string, v any) bool {
	m, ok := v.(map[string]any)
	if option != "Labels" || !ok {
		return false
	}
	for k := range m {
		if !bookkeeping(k) {
			return false
		}
	}
	return true
}

// mountKey files a mount under the compose key that asked for it: secrets
// and configs are bind mounts to Docker.
func (n *normaliser) mountKey(service, target string) string {
	if n.resolved != nil {
		svc := n.resolved.Services[service]
		for _, s := range svc.Secrets {
			if target == "/run/secrets/"+cmp.Or(s.Target, s.Source) || target == s.Target {
				return "secrets[" + target + "]"
			}
		}
		for _, c := range svc.Configs {
			if target == cmp.Or(c.Target, "/"+c.Source) {
				return "configs[" + target + "]"
			}
		}
	}
	return "volumes[" + target + "]"
}

// shortIDLen is the length of the short container ID Docker adds as an alias.
const shortIDLen = 12

func (n *normaliser) endpoints(f fields, service string, c map[string]any) {
	own := strings.TrimPrefix(str(c["Name"]), "/")
	nets, _ := at(c, "NetworkSettings", "Networks").(map[string]any)
	for name, e := range nets {
		ep, _ := e.(map[string]any)
		key := "networks[" + n.key(name) + "]"
		f[key] = "attached"
		var aliases []string
		for _, a := range list(ep["Aliases"]) {
			// Docker resolves the container's own name and short ID without an alias. A name like "db" can also start an ID.
			if a := str(a); a != own && (len(a) < shortIDLen || !strings.HasPrefix(str(c["Id"]), a)) {
				aliases = append(aliases, n.text(a))
			}
		}
		if len(aliases) > 0 {
			f[key+".aliases"] = slices.Compact(slices.Sorted(slices.Values(aliases)))
		}
		if !empty(ep["Links"]) {
			f["links"] = sorted(n.value(ep["Links"]))
		}
		for option, v := range map[string]any{"driver_opts": ep["DriverOpts"], "gw_priority": ep["GwPriority"],
			"ipv4_address": at(ep, "IPAMConfig", "IPv4Address"), "ipv6_address": at(ep, "IPAMConfig", "IPv6Address"),
			"link_local_ips": at(ep, "IPAMConfig", "LinkLocalIPs")} {
			if !empty(v) {
				f[key+"."+option] = n.value(v)
			}
		}
		if n.resolved != nil {
			for k, nw := range n.resolved.Services[service].Networks {
				if nw.MacAddress != "" && n.resolved.Networks[k].Name == strings.Replace(name, n.project, n.resolved.Name, 1) {
					f[key+".mac_address"] = str(ep["MacAddress"])
				}
			}
		}
	}
}

func (n *normaliser) network(nw map[string]any) fields {
	f := fields{"name": n.text(str(nw["Name"])), "driver": str(nw["Driver"])}
	for docker, key := range map[string]string{"Internal": "internal", "Attachable": "attachable", "EnableIPv4": "enable_ipv4",
		"EnableIPv6": "enable_ipv6", "Options": "driver_opts", "ConfigOnly": "ConfigOnly", "Ingress": "Ingress"} {
		if v := nw[docker]; !empty(v) {
			f[key] = n.value(v)
		}
	}
	f.labels(n, nw["Labels"])
	// Docker picks the subnets the file doesn't name.
	if n.resolved != nil {
		for _, want := range n.resolved.Networks {
			if want.Name != strings.Replace(str(nw["Name"]), n.project, n.resolved.Name, 1) {
				continue
			}
			for _, pool := range want.IPAM.Config {
				for _, e := range list(at(nw, "IPAM", "Config")) {
					if str(at(e, "Subnet")) == pool.Subnet {
						f["ipam["+pool.Subnet+"]"] = e
					}
				}
			}
		}
	}
	return f
}

func (n *normaliser) volume(v map[string]any) fields {
	f := fields{"name": n.text(str(v["Name"])), "driver": str(v["Driver"])}
	if !empty(v["Options"]) {
		f["driver_opts"] = n.value(v["Options"])
	}
	f.labels(n, v["Labels"])
	return f
}

func (f fields) labels(n *normaliser, v any) {
	m, _ := v.(map[string]any)
	for k, val := range m {
		if !bookkeeping(k) {
			f["labels["+k+"]"] = n.value(val)
		}
	}
}

func state(c map[string]any) string {
	s := str(at(c, "State", "Status"))
	if h := str(at(c, "State", "Health", "Status")); h != "" && s == "running" {
		return s + ", " + h
	}
	if s == "exited" {
		return fmt.Sprintf("exited %v", at(c, "State", "ExitCode"))
	}
	return s
}

func at(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

// encode is the form values are compared and reported in.
func encode(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func sorted(v any) any {
	var out []string
	switch v := v.(type) {
	case []string:
		for _, e := range v {
			out = append(out, encode(e))
		}
	case []any:
		for _, e := range v {
			out = append(out, encode(e))
		}
	default:
		return v
	}
	slices.Sort(out)
	raw := make([]json.RawMessage, len(out))
	for i, s := range out {
		raw[i] = json.RawMessage(s)
	}
	return raw
}
