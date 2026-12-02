package agents

import (
	"errors"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/moby/moby/api/types/swarm"
)

// Bounds for the container options of one service.
const (
	maxOptionEntries = 64
	maxOptionValue   = 4096
)

var (
	optUserRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,63})?$`)
	optHostnameRe  = regexp.MustCompile(`^[A-Za-z0-9{}][A-Za-z0-9{}._ -]{0,252}$`)
	optDNSNameRe   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,252})?$`)
	optDNSOptRe    = regexp.MustCompile(`^[a-z0-9_-]{1,32}(:[0-9]{1,6})?$`)
	optCapRe       = regexp.MustCompile(`^(ALL|CAP_[A-Z0-9_]{1,32})$`)
	optSignalRe    = regexp.MustCompile(`^((SIG)?[A-Z][A-Z0-9+-]{0,15}|[0-9]{1,2})$`)
	optLogDriverRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:-]{0,127}$`)
	optKeyRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$`)
	optSysctlRe    = regexp.MustCompile(`^[a-z0-9_]+(\.[A-Za-z0-9_-]+)+$`)
)

// ulimitNames are the limits the daemon sets on a task container.
var ulimitNames = []string{
	"core", "cpu", "data", "fsize", "locks", "memlock", "msgqueue", "nice", "nofile", "nproc",
	"rss", "rtprio", "rttime", "sigpending", "stack",
}

// namespacedSysctls are the sysctls the daemon lets a container set
// without touching the node: docker/cli opts.ValidateSysctl.
var namespacedSysctls = []string{
	"kernel.msgmax", "kernel.msgmnb", "kernel.msgmni", "kernel.sem",
	"kernel.shmall", "kernel.shmmax", "kernel.shmmni", "kernel.shm_rmid_forced",
}

func namespacedSysctl(key string) bool {
	return slices.Contains(namespacedSysctls, key) || strings.HasPrefix(key, "net.") || strings.HasPrefix(key, "fs.mqueue.")
}

// SwarmContainerOptions lists, by compose key, the container options a
// service spec sets that an agent without CapSwarmContainerOptions does
// not take.
func SwarmContainerOptions(spec swarm.ServiceSpec) []string {
	var out []string
	add := func(set bool, key string) {
		if set {
			out = append(out, key)
		}
	}
	if c := spec.TaskTemplate.ContainerSpec; c != nil {
		add(c.User != "", "user")
		add(c.Dir != "", "working_dir")
		add(c.Hostname != "", "hostname")
		add(len(c.CapabilityAdd) > 0, "cap_add")
		add(len(c.CapabilityDrop) > 0, "cap_drop")
		add(c.Init != nil, "init")
		add(c.StopGracePeriod != nil, "stop_grace_period")
		add(c.StopSignal != "", "stop_signal")
		add(len(c.Sysctls) > 0, "sysctls")
		add(len(c.Ulimits) > 0, "ulimits")
		add(c.ReadOnly, "read_only")
		add(c.TTY, "tty")
		add(c.OpenStdin, "stdin_open")
		if d := c.DNSConfig; d != nil {
			add(len(d.Nameservers) > 0, "dns")
			add(len(d.Search) > 0, "dns_search")
			add(len(d.Options) > 0, "dns_opt")
		}
		add(len(c.Hosts) > 0, "extra_hosts")
	}
	add(spec.TaskTemplate.LogDriver != nil, "logging")
	return out
}

// ContainerOptions lists the container options any service of r sets,
// sorted and without duplicates.
func (r SwarmDeployReq) ContainerOptions() []string {
	var out []string
	for _, s := range r.Services {
		out = append(out, SwarmContainerOptions(s.Spec)...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// validContainerSpec checks a container spec field by field. Every field
// the converter does not write must be unset; the ones it writes must hold
// a value the converter can produce.
func validContainerSpec(name string, c swarm.ContainerSpec) error {
	if p := c.Privileges; p != nil && !reflect.DeepEqual(*p, swarm.Privileges{}) {
		return refuse("service %s: privileges are not set by a stack deploy", name)
	}
	rest := c
	rest.Image, rest.Labels, rest.Command, rest.Args, rest.Env = "", nil, nil, nil, nil
	rest.Healthcheck, rest.Mounts, rest.Secrets, rest.Configs, rest.Privileges = nil, nil, nil, nil, nil
	rest.User, rest.Dir, rest.Hostname, rest.Init, rest.StopGracePeriod, rest.StopSignal = "", "", "", nil, nil, ""
	rest.TTY, rest.OpenStdin, rest.ReadOnly = false, false, false
	rest.Sysctls, rest.CapabilityAdd, rest.CapabilityDrop, rest.Ulimits = nil, nil, nil, nil
	rest.DNSConfig, rest.Hosts = nil, nil
	if !reflect.DeepEqual(rest, swarm.ContainerSpec{}) {
		return refuse("service %s: container options are not set by a stack deploy", name)
	}

	if c.User != "" && !optUserRe.MatchString(c.User) {
		return refuse("service %s: user must be a name or id, optionally with :group", name)
	}
	if c.Dir != "" && (!strings.HasPrefix(c.Dir, "/") || len(c.Dir) > maxOptionValue || strings.ContainsAny(c.Dir, "\x00\n")) {
		return refuse("service %s: working_dir must be an absolute path", name)
	}
	if c.Hostname != "" && !optHostnameRe.MatchString(c.Hostname) {
		return refuse("service %s: invalid hostname", name)
	}
	if c.StopGracePeriod != nil && *c.StopGracePeriod < 0 {
		return refuse("service %s: stop_grace_period is negative", name)
	}
	if c.StopSignal != "" && !optSignalRe.MatchString(c.StopSignal) {
		return refuse("service %s: invalid stop_signal", name)
	}
	if err := validCaps(name, "cap_add", c.CapabilityAdd); err != nil {
		return err
	}
	if err := validCaps(name, "cap_drop", c.CapabilityDrop); err != nil {
		return err
	}
	if len(c.Sysctls) > maxOptionEntries {
		return refuse("service %s: too many sysctls", name)
	}
	for k, v := range c.Sysctls {
		if !optSysctlRe.MatchString(k) || len(k) > 128 || !namespacedSysctl(k) {
			return refuse("service %s: sysctl %s can't be set on a task container", name, k)
		}
		if len(v) > maxOptionValue || strings.ContainsAny(v, "\x00\n") {
			return refuse("service %s: invalid value for sysctl %s", name, k)
		}
	}
	if len(c.Ulimits) > len(ulimitNames) {
		return refuse("service %s: too many ulimits", name)
	}
	seen := map[string]bool{}
	for _, u := range c.Ulimits {
		if u == nil || !slices.Contains(ulimitNames, u.Name) || seen[u.Name] {
			return refuse("service %s: invalid ulimit", name)
		}
		seen[u.Name] = true
		if u.Soft < -1 || u.Hard < -1 || u.Hard != -1 && (u.Soft == -1 || u.Soft > u.Hard) {
			return refuse("service %s: ulimit %s: soft must be at most hard", name, u.Name)
		}
	}
	if d := c.DNSConfig; d != nil {
		if len(d.Nameservers) > maxOptionEntries || len(d.Search) > maxOptionEntries || len(d.Options) > maxOptionEntries {
			return refuse("service %s: too many DNS settings", name)
		}
		for _, a := range d.Nameservers {
			if !a.IsValid() || a.Zone() != "" {
				return refuse("service %s: invalid DNS server", name)
			}
		}
		for _, s := range d.Search {
			if !optDNSNameRe.MatchString(s) {
				return refuse("service %s: invalid DNS search domain", name)
			}
		}
		for _, o := range d.Options {
			if !optDNSOptRe.MatchString(o) {
				return refuse("service %s: invalid DNS option", name)
			}
		}
	}
	if len(c.Hosts) > 4*maxOptionEntries {
		return refuse("service %s: too many extra hosts", name)
	}
	for _, h := range c.Hosts {
		if err := validHostsLine(h); err != nil {
			return refuse("service %s: extra host %q: %s", name, h, err.Error())
		}
	}
	return nil
}

func validCaps(name, key string, caps []string) error {
	if len(caps) > maxOptionEntries {
		return refuse("service %s: too many entries in %s", name, key)
	}
	for _, c := range caps {
		if !optCapRe.MatchString(c) {
			return refuse("service %s: %s holds %q, not a capability", name, key, c)
		}
	}
	return nil
}

// validHostsLine checks one /etc/hosts line as the converter writes it:
// an address and one host name.
func validHostsLine(line string) error {
	f := strings.Split(line, " ")
	if len(f) != 2 {
		return errors.New("want an address and a host name")
	}
	// host-gateway is the daemon's name for the node's own address.
	if a, err := netip.ParseAddr(f[0]); f[0] != "host-gateway" && (err != nil || a.Zone() != "") {
		return errors.New("invalid address")
	}
	if !optDNSNameRe.MatchString(f[1]) {
		return errors.New("invalid host name")
	}
	return nil
}

// validLogDriver checks the task's log driver: a driver name and its
// options, as compose's logging: writes them.
func validLogDriver(name string, d *swarm.Driver) error {
	if d == nil {
		return nil
	}
	if !optLogDriverRe.MatchString(d.Name) {
		return refuse("service %s: invalid logging driver", name)
	}
	if len(d.Options) > maxOptionEntries {
		return refuse("service %s: too many logging options", name)
	}
	for k, v := range d.Options {
		if !optKeyRe.MatchString(k) || len(v) > maxOptionValue || strings.ContainsAny(v, "\x00") {
			return refuse("service %s: invalid logging option %s", name, strconv.Quote(k))
		}
	}
	return nil
}
