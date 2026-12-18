package compose

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	composeapi "github.com/docker/compose/v5/pkg/api"
)

// RefusedKey is a compose key a deploy with the compose engine refuses.
type RefusedKey struct {
	Key     string
	Message string
}

// RefusedKeys would make the process that deploys run programs of its host,
// read files there or hand out its credentials, need a builder, or hide
// containers from the library. The
// list in docs/site/concepts/stacks.md is generated from it.
// TestHostAccessIsReviewed fails when a new version of the library reaches
// the host in a place nobody looked at.
var RefusedKeys = []RefusedKey{
	{"build", "Dockmesh doesn't build images. Build the image elsewhere, push it to a registry and use image: without build:."},
	{"provider", "It runs a program on the host."},
	{"models", "It runs a Docker plugin on the host."},
	{"use_api_socket", "It gives the container the Docker socket and Dockmesh's registry credentials. Mount the socket under volumes if the container needs it."},
	{"labels: " + composeapi.HookLabel, "Docker compose marks its own containers with it."},
	{"labels: " + composeapi.HookIndexLabel, "Docker compose marks its own containers with it."},
	{"labels: " + composeapi.ContainerReplaceLabel, "Docker compose marks its own containers with it."},
	{"security_opt: seccomp=<file>", "It reads a file of the host. Use seccomp=unconfined or leave it out for Docker's default profile."},
}

// checkRefused returns an error naming the first refused key of proj.
func checkRefused(proj *composetypes.Project) error {
	for _, name := range slices.Sorted(maps.Keys(proj.Services)) {
		if key := refusedInService(proj.Services[name]); key != "" {
			return refusedKeyError(name, key)
		}
	}
	return nil
}

// refusedInService returns the first refused key of svc, empty when it has
// none.
func refusedInService(svc composetypes.ServiceConfig) string {
	switch {
	case svc.Build != nil:
		return "build"
	case svc.Provider != nil:
		return "provider"
	case len(svc.Models) > 0:
		return "models"
	}
	if key := refusedInSpec(&svc.ContainerSpec); key != "" {
		return key
	}
	for i := range svc.PreStart {
		if key := refusedInSpec(&svc.PreStart[i].ContainerSpec); key != "" {
			return key
		}
	}
	return ""
}

func refusedInSpec(spec *composetypes.ContainerSpec) string {
	for _, l := range []string{composeapi.HookLabel, composeapi.HookIndexLabel, composeapi.ContainerReplaceLabel} {
		if _, ok := spec.Labels[l]; ok {
			return "labels: " + l
		}
	}
	if spec.UseAPISocket {
		return "use_api_socket"
	}
	if slices.ContainsFunc(spec.SecurityOpt, readsSeccompFile) {
		return "security_opt: seccomp=<file>"
	}
	return ""
}

// readsSeccompFile follows the library, which takes `=` or, without one,
// `:` as separator and reads every value but these two as a path.
func readsSeccompFile(opt string) bool {
	key, value, ok := strings.Cut(opt, "=")
	if !ok {
		key, value, _ = strings.Cut(opt, ":")
	}
	return strings.TrimSpace(key) == "seccomp" && value != "unconfined" && value != "builtin"
}

func refusedKeyError(service, key string) error {
	if msg := refusedMessage(key); msg != "" {
		return fmt.Errorf("%w: service %s: %s is not supported. %s", ErrNotDeployable, service, key, msg)
	}
	return fmt.Errorf("%w: service %s: %s is not supported", ErrNotDeployable, service, key)
}
