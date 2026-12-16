package compose

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// outdatedHash stands in for the config hash of a container that has to be
// replaced. It never matches a real one.
const outdatedHash = "dockmesh"

// stackView is the Docker client the library works with. It decides which
// containers of the stack the library sees and corrects their labels.
type stackView struct {
	client.APIClient
	stack string
	// adopt shows containers the classic engine created. They have no config
	// hash, so the library would miss them and fail on their names.
	adopt bool
	// renew holds the IDs of containers to replace even if unchanged.
	renew map[string]bool
	// shown limits a service to its first replicas.
	shown map[string]int
	// keepNetworks hides that the definition of a network changed, which
	// would make the library remove and create it again.
	keepNetworks bool
	// dependsOn is the LabelDependsOn of each service. The library leaves it
	// out for a service deployed without its dependencies.
	dependsOn map[string]string
}

func (v *stackView) ContainerList(ctx context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	labels := o.Filters["label"]
	if !labels[composeapi.ConfigHashLabel] || !labels[LabelProject+"="+v.stack] {
		return v.APIClient.ContainerList(ctx, o)
	}
	all := client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", LabelProject+"="+v.stack)}
	res, err := v.APIClient.ContainerList(ctx, all)
	if err != nil {
		return res, err
	}
	res.Items = slices.DeleteFunc(v.containers(res.Items), func(c container.Summary) bool {
		if !o.All && c.State != container.StateRunning {
			return true
		}
		for l := range labels {
			k, want, exact := strings.Cut(l, "=")
			if got, ok := c.Labels[k]; !ok || (exact && got != want) {
				return true
			}
		}
		return false
	})
	return res, nil
}

// containers returns what the library should see of the stack's containers.
func (v *stackView) containers(all []container.Summary) []container.Summary {
	services := map[string][]container.Summary{}
	var out []container.Summary
	for _, c := range all {
		hash := c.Labels[composeapi.ConfigHashLabel]
		switch {
		case isHook(c):
		case hash == "" && (!v.adopt || c.Labels[LabelManaged] == ""):
		case c.Labels[composeapi.OneoffLabel] == "True":
			out = append(out, c)
		default:
			services[c.Labels[LabelService]] = append(services[c.Labels[LabelService]], c)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(services)) {
		cs := numberReplicas(replicasOf(services[name]), v.stack, name)
		if n, ok := v.shown[name]; ok && n < len(cs) {
			cs = cs[:n]
		}
		for i := range cs {
			// One of docker compose's command line lacks Dockmesh's label,
			// which only a new container can get.
			if v.renew[cs[i].ID] || cs[i].Labels[LabelManaged] == "" {
				cs[i].Labels[composeapi.ConfigHashLabel] = outdatedHash
			}
		}
		out = append(out, cs...)
	}
	return out
}

// numberReplicas gives every replica of a service its own number and
// returns them in that order. The library keeps its books by number: with
// two replicas of the same number it stops both and starts neither. A
// container whose label is wrong or missing counts as outdated, so the
// deploy replaces it with one that has the right label.
func numberReplicas(cs []container.Summary, stack, service string) []container.Summary {
	prefix := stack + "-" + service + "-"
	out := make([]container.Summary, 0, len(cs))
	taken := map[int]bool{}
	add := func(c container.Summary, n int) {
		taken[n] = true
		number := strconv.Itoa(n)
		right := c.Labels[composeapi.ContainerNumberLabel] == number
		c.Labels = maps.Clone(c.Labels)
		// From the image; the library would take the replica for a hook.
		delete(c.Labels, composeapi.HookLabel)
		if c.Labels[composeapi.ConfigHashLabel] == "" || !right {
			c.Labels[composeapi.ConfigHashLabel] = outdatedHash
		}
		c.Labels[composeapi.ContainerNumberLabel] = number
		c.Labels[composeapi.OneoffLabel] = "False"
		out = append(out, c)
	}
	var rest []container.Summary
	for _, c := range cs {
		if n := replicaIndex(c, prefix); n >= 1 && n != unknownReplica && !taken[n] {
			add(c, n)
		} else {
			rest = append(rest, c)
		}
	}
	slices.SortFunc(rest, func(a, b container.Summary) int { return strings.Compare(a.ID, b.ID) })
	for _, c := range rest {
		n, err := strconv.Atoi(c.Labels[composeapi.ContainerNumberLabel])
		if err != nil || n < 1 || taken[n] {
			for n = 1; taken[n]; n++ {
			}
		}
		add(c, n)
	}
	slices.SortFunc(out, func(a, b container.Summary) int { return replicaNumber(a) - replicaNumber(b) })
	return out
}

func replicaNumber(c container.Summary) int {
	n, _ := strconv.Atoi(c.Labels[composeapi.ContainerNumberLabel])
	return n
}

func (v *stackView) NetworkList(ctx context.Context, o client.NetworkListOptions) (client.NetworkListResult, error) {
	res, err := v.APIClient.NetworkList(ctx, o)
	if v.keepNetworks {
		for i := range res.Items {
			res.Items[i].Labels = withoutHash(res.Items[i].Labels)
		}
	}
	return res, err
}

func (v *stackView) NetworkInspect(ctx context.Context, id string, o client.NetworkInspectOptions) (client.NetworkInspectResult, error) {
	res, err := v.APIClient.NetworkInspect(ctx, id, o)
	if v.keepNetworks {
		res.Network.Labels = withoutHash(res.Network.Labels)
	}
	return res, err
}

func withoutHash(labels map[string]string) map[string]string {
	out := maps.Clone(labels)
	delete(out, composeapi.ConfigHashLabel)
	return out
}

// ImagePull refuses: the library would look for registry credentials in the
// environment and the Docker login of the account Dockmesh runs as. Images
// are pulled before, see prePullImages.
func (v *stackView) ImagePull(_ context.Context, ref string, _ client.ImagePullOptions) (client.ImagePullResponse, error) {
	return nil, fmt.Errorf("image %s is not on this host for the platform of the service; deploy the stack to pull it", ref)
}

// ContainerCreate completes the labels of a replica. The empty hook labels
// override those an image may bring along, which would make the library
// remove the replica as a left-over hook.
func (v *stackView) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if o.Config != nil && o.Config.Labels[composeapi.HookLabel] == "" {
		cfg := *o.Config
		cfg.Labels = maps.Clone(cfg.Labels)
		cfg.Labels[composeapi.HookLabel] = ""
		cfg.Labels[composeapi.HookIndexLabel] = ""
		if deps := v.dependsOn[cfg.Labels[LabelService]]; deps != "" {
			cfg.Labels[LabelDependsOn] = deps
		}
		o.Config = &cfg
	}
	return v.APIClient.ContainerCreate(ctx, o)
}

// notAdopted reports whether c comes from the classic engine.
func notAdopted(c container.Summary) bool {
	return c.Labels[composeapi.ConfigHashLabel] == "" && c.Labels[LabelManaged] != ""
}

// libraryTempName is the name the library gives a replacement until the old
// container is gone: the start of the old one's ID and the final name.
var libraryTempName = regexp.MustCompile(`^/?([0-9a-f]{12})_(.+)$`)

// libraryReplacement returns the final name of a container the library
// created to replace oldID, which still has its temporary name.
func libraryReplacement(name string, labels map[string]string) (final, oldID string, ok bool) {
	m := libraryTempName.FindStringSubmatch(name)
	if m == nil || labels[composeapi.ContainerReplaceLabel] == "" || labels[LabelManaged] == "" {
		return "", "", false
	}
	return m[2], m[1], true
}
