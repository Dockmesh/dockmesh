package swarmconvert

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
)

// convertDNS maps dns, dns_search and dns_opt. The CLI's compose schema
// has no dns_opt; a Swarm takes it as a resolver option all the same.
func convertDNS(svc types.ServiceConfig) (*swarm.DNSConfig, error) {
	if len(svc.DNS) == 0 && len(svc.DNSSearch) == 0 && len(svc.DNSOpts) == 0 {
		return nil, nil
	}
	out := &swarm.DNSConfig{Search: []string(svc.DNSSearch), Options: svc.DNSOpts}
	for _, s := range svc.DNS {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("dns: %q is not an IP address", s)
		}
		out.Nameservers = append(out.Nameservers, a)
	}
	return out, nil
}

// convertExtraHosts writes `<address> <host>` lines. compose-go keeps
// extra_hosts in a map, so the order of the file is lost; hosts are
// sorted by name, their addresses keep the file's order.
func convertExtraHosts(hosts types.HostsList) []string {
	names := make([]string, 0, len(hosts))
	for h := range hosts {
		names = append(names, h)
	}
	sort.Strings(names)
	var out []string
	for _, h := range names {
		for _, ip := range hosts[h] {
			out = append(out, ip+" "+h)
		}
	}
	return out
}

func convertSysctls(m types.Mapping) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// convertUlimits sorts by name; `single` sets soft and hard.
func convertUlimits(in map[string]*types.UlimitsConfig) []*container.Ulimit {
	if len(in) == 0 {
		return nil
	}
	out := make([]*container.Ulimit, 0, len(in))
	for _, name := range sortedKeys(in) {
		u := in[name]
		if u == nil {
			continue
		}
		soft, hard := int64(u.Soft), int64(u.Hard)
		if u.Single != 0 {
			soft, hard = int64(u.Single), int64(u.Single)
		}
		out = append(out, &container.Ulimit{Name: name, Soft: soft, Hard: hard})
	}
	return out
}

func convertLogging(l *types.LoggingConfig) *swarm.Driver {
	if l == nil {
		return nil
	}
	return &swarm.Driver{Name: l.Driver, Options: map[string]string(l.Options)}
}

const (
	allCaps   = "ALL"
	resetCaps = "RESET"
)

func normalizeCap(c string) string {
	c = strings.ToUpper(strings.TrimSpace(c))
	if c == allCaps || c == resetCaps || strings.HasPrefix(c, "CAP_") {
		return c
	}
	return "CAP_" + c
}

// effectiveCaps is docker/cli opts.EffectiveCapAddCapDrop: names get the
// CAP_ prefix, an added capability is not dropped, ALL stands alone and
// RESET is left out.
func effectiveCaps(add, drop []string) (capAdd, capDrop []string) {
	addSet, dropSet := map[string]bool{}, map[string]bool{}
	for _, c := range add {
		addSet[normalizeCap(c)] = true
	}
	for _, c := range drop {
		dropSet[normalizeCap(c)] = true
	}
	if addSet[allCaps] {
		addSet = map[string]bool{allCaps: true}
	}
	if dropSet[allCaps] {
		dropSet = map[string]bool{allCaps: true}
	}
	for c := range dropSet {
		if !addSet[c] && c != resetCaps {
			capDrop = append(capDrop, c)
		}
	}
	for c := range addSet {
		if c != resetCaps {
			capAdd = append(capAdd, c)
		}
	}
	sort.Strings(capAdd)
	sort.Strings(capDrop)
	return capAdd, capDrop
}
