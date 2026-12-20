package agents

import (
	"log/slog"
	"regexp"
)

// Kinds of the Swarm objects a stack deploy writes.
const (
	SwarmObjectSecret = "secret"
	SwarmObjectConfig = "config"
)

// Bounds for the secrets and configs of one stack.
const (
	MaxSwarmWriteObjects = 200
	// MaxStackObjectBytes bounds the data of one stack secret or config;
	// Docker's own limit for secrets is 500 KB.
	MaxStackObjectBytes = 500 * 1024
	// MaxStackObjectsBytes bounds the data of all objects of one deploy, so
	// the request stays well inside one agent frame (MaxFrameBytes) even
	// base64-encoded.
	MaxStackObjectsBytes = 8 << 20
	// MaxSwarmObjectName is the longest name Docker takes for a secret or
	// config.
	MaxSwarmObjectName = 64
)

// swarmObjectName is swarmkit's rule for secret and config names.
var swarmObjectName = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9_.-]*[a-zA-Z0-9])?$`)

// ValidStackObjectName reports whether Docker takes s as a secret or
// config name.
func ValidStackObjectName(s string) bool {
	return len(s) <= MaxSwarmObjectName && swarmObjectName.MatchString(s)
}

// SwarmObjectWrite is one secret or config a stack owns. Its name ends in
// a hash of the data, so a changed value is a new object and the old one
// stays until no service uses it. Data never goes into a log.
type SwarmObjectWrite struct {
	Kind   string            `json:"kind"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	Data   []byte            `json:"data"`
}

// LogValue keeps the data out of every log line the request reaches.
func (o SwarmObjectWrite) LogValue() slog.Value {
	return slog.GroupValue(slog.String("kind", o.Kind), slog.String("name", o.Name))
}

func (o SwarmObjectWrite) String() string { return o.Kind + " " + o.Name }

// GoString keeps %#v from printing the data.
func (o SwarmObjectWrite) GoString() string { return o.String() }

// OwnedStackObject reports whether labels mark a secret or config that
// Dockmesh created for stack.
func OwnedStackObject(labels map[string]string, stack string) bool {
	return labels[LabelStackNamespace] == stack && labels[LabelDockmeshObject] == ObjectKindStack && labels[LabelDockmeshKey] != ""
}

func validStackObject(stack string, o SwarmObjectWrite) error {
	if o.Kind != SwarmObjectSecret && o.Kind != SwarmObjectConfig {
		return refuse("object kind must be secret or config")
	}
	if !ValidStackObjectName(o.Name) {
		return refuse("invalid %s name", o.Kind)
	}
	if !OwnedStackObject(o.Labels, stack) {
		return refuse("%s %s lacks the stack labels", o.Kind, o.Name)
	}
	if reservedIn(o.Labels, LabelDockmeshObject, LabelDockmeshKey) {
		return refuse("%s %s carries a label reserved for Dockmesh", o.Kind, o.Name)
	}
	if len(o.Data) == 0 || len(o.Data) > MaxStackObjectBytes {
		return refuse("%s %s: data must be 1 byte to %d KB", o.Kind, o.Name, MaxStackObjectBytes/1024)
	}
	return nil
}

func validStackObjects(stack string, objs []SwarmObjectWrite) error {
	if len(objs) > MaxSwarmWriteObjects {
		return refuse("a stack deploy carries at most %d secrets and configs", MaxSwarmWriteObjects)
	}
	seen := map[string]bool{}
	total := 0
	for _, o := range objs {
		if err := validStackObject(stack, o); err != nil {
			return err
		}
		if total += len(o.Data); total > MaxStackObjectsBytes {
			return refuse("the secrets and configs of one deploy carry at most %d MiB", MaxStackObjectsBytes>>20)
		}
		k := o.Kind + "/" + o.Name
		if seen[k] {
			return refuse("%s %s listed twice", o.Kind, o.Name)
		}
		seen[k] = true
	}
	return nil
}

// StackObjectNames returns the names of the objects of kind in objs.
func StackObjectNames(objs []SwarmObjectWrite, kind string) map[string]bool {
	out := map[string]bool{}
	for _, o := range objs {
		if o.Kind == kind {
			out[o.Name] = true
		}
	}
	return out
}

// SwarmObjectsGCReq asks a manager to remove the secrets and configs
// Dockmesh created for Stack that no service uses in its current or its
// previous spec, except the names in Keep. Nothing is removed while a
// service of the stack is updating, rolling back or paused: its tasks may
// still run with an older version.
type SwarmObjectsGCReq struct {
	Stack string   `json:"stack"`
	Keep  []string `json:"keep,omitempty"`
}

// Validate checks a collect request.
func (r SwarmObjectsGCReq) Validate() error {
	if !ValidStackName(r.Stack) {
		return refuse("invalid stack name")
	}
	if len(r.Keep) > MaxSwarmWriteObjects {
		return refuse("too many names to keep")
	}
	for _, n := range r.Keep {
		if !ValidStackObjectName(n) {
			return refuse("invalid object name")
		}
	}
	return nil
}

// SwarmObjectsGCResp lists what was removed or failed. Busy names the
// service whose rollout kept the manager from removing anything.
type SwarmObjectsGCResp struct {
	Secrets []SwarmWriteResult `json:"secrets"`
	Configs []SwarmWriteResult `json:"configs"`
	Busy    string             `json:"busy,omitempty"`
}

func validRemoveObjects(names []string, kind string) error {
	if len(names) > MaxSwarmWriteObjects {
		return refuse("too many %ss in one remove", kind)
	}
	for _, n := range names {
		if !ValidStackObjectName(n) {
			return refuse("invalid %s name", kind)
		}
	}
	return nil
}
