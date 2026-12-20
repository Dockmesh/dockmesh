package agents

import (
	"regexp"
	"strconv"
)

// MaxUIObjectName is the longest name of a secret or config created on the
// cluster page; "_v" and the version number must still fit Docker's 64.
const MaxUIObjectName = 56

var uiVersionSuffix = regexp.MustCompile(`_v[1-9][0-9]{0,6}$`)

// ValidUIObjectName reports whether s can name a secret or config created
// on the cluster page. A name ending like a version name is refused, so
// no object's name is another one's version.
func ValidUIObjectName(s string) bool {
	return len(s) <= MaxUIObjectName && swarmObjectName.MatchString(s) && !uiVersionSuffix.MatchString(s)
}

// MaxUIObjectBytes is Docker's limit on the data of a secret or config.
func MaxUIObjectBytes(kind string) int {
	if kind == SwarmObjectConfig {
		return MaxConfigBytes
	}
	return MaxStackObjectBytes
}

// UIObjectSwarmName is the Swarm name of version v of UI object name.
func UIObjectSwarmName(name string, v int) string {
	return name + "_v" + strconv.Itoa(v)
}

// IsUIObjectVersionOf reports whether swarmName is name itself or one of
// its version names, the names a UI object of that name would take.
func IsUIObjectVersionOf(swarmName, name string) bool {
	if swarmName == name {
		return true
	}
	loc := uiVersionSuffix.FindStringIndex(swarmName)
	return loc != nil && swarmName[:loc[0]] == name
}

// OwnedUIObject reports whether labels mark a version of the UI object
// name.
func OwnedUIObject(labels map[string]string, name string) bool {
	return labels[LabelDockmeshObject] == ObjectKindUI && labels[LabelDockmeshKey] == name && labels[LabelDockmeshVersion] != ""
}

// UIObjectCreateReq creates one version of a secret or config created on
// the cluster page. The payload is a SwarmObjectWrite, which keeps the
// data out of every log line.
type UIObjectCreateReq = SwarmObjectWrite

// UIObjectCreateResp names the object the manager created.
type UIObjectCreateResp struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ValidateUIObjectCreate checks a create request: a UI object's labels,
// a name that matches them and data within Docker's limit for the kind.
func ValidateUIObjectCreate(o UIObjectCreateReq) error {
	if o.Kind != SwarmObjectSecret && o.Kind != SwarmObjectConfig {
		return refuse("object kind must be secret or config")
	}
	key := o.Labels[LabelDockmeshKey]
	v, err := strconv.Atoi(o.Labels[LabelDockmeshVersion])
	if !ValidUIObjectName(key) || err != nil || v < 1 || o.Labels[LabelDockmeshObject] != ObjectKindUI {
		return refuse("%s %s lacks the labels of a Dockmesh object", o.Kind, o.Name)
	}
	if o.Name != UIObjectSwarmName(key, v) {
		return refuse("%s name %s does not match its labels", o.Kind, o.Name)
	}
	if len(o.Labels) != 3 {
		return refuse("%s %s carries other labels", o.Kind, o.Name)
	}
	limit := MaxUIObjectBytes(o.Kind)
	if len(o.Data) == 0 || len(o.Data) > limit {
		return refuse("%s %s: data must be 1 byte to %d KB", o.Kind, o.Name, limit/1024)
	}
	return nil
}

// UIObjectRemoveReq removes one version of a UI object by id. Name is the
// name it is expected to have; the manager checks both and its labels.
type UIObjectRemoveReq struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Validate checks a remove request.
func (r UIObjectRemoveReq) Validate() error {
	if r.Kind != SwarmObjectSecret && r.Kind != SwarmObjectConfig {
		return refuse("object kind must be secret or config")
	}
	if id := SanitizeObjectID(r.ID); id == "" || id != r.ID || !ValidStackObjectName(r.Name) {
		return refuse("invalid %s", r.Kind)
	}
	return nil
}

// UIObjectRemoveResp says what the remove did.
type UIObjectRemoveResp struct {
	Result SwarmWriteResult `json:"result"`
}
