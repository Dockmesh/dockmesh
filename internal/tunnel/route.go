package tunnel

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Route is the server's grant for one dial on one agent. There is no field
// for a free address: the agent only ever dials a container it resolves on
// its own Docker daemon.
type Route struct {
	Agent string `json:"agent"`
	// Kind is empty for a container route, which names Container.
	Kind      string `json:"kind,omitempty"`
	Container string `json:"container,omitempty"`
	// Cluster, Node, Service and Tasks make up a RouteSwarmTask grant.
	// Tasks are the container IDs of the service's running tasks on Node,
	// taken from the manager's task list.
	Cluster string   `json:"cluster,omitempty"`
	Node    string   `json:"node,omitempty"`
	Service string   `json:"service,omitempty"`
	Tasks   []string `json:"tasks,omitempty"`
	Port    int      `json:"port"`
	Exp     int64    `json:"exp"`
	// JTI makes every grant single-use on the agent.
	JTI string `json:"jti"`
}

// RouteSwarmTask is the kind of a grant to one of a Swarm service's tasks
// on the agent's node. Agents without CapTunnelSwarm refuse it: their route
// decoder rejects the unknown fields.
const RouteSwarmTask = "swarm_task"

// MaxGrantTasks bounds the task containers one grant names.
const MaxGrantTasks = 64

const (
	// RouteTTL is how long a signed route stays valid; the server signs
	// right before it opens the stream.
	RouteTTL = 30 * time.Second
	// ClockSkew is the difference between server and agent clocks a route
	// tolerates.
	ClockSkew = time.Minute
	// maxReplayEntries bounds the agent's replay cache; when it is full of
	// unexpired grants, new dials are refused rather than unchecked. Entries
	// live about RouteTTL+ClockSkew, so this allows ~2900 dials a second.
	maxReplayEntries = 1 << 18
)

var (
	ErrRouteSignature = errors.New("route signature invalid")
	ErrRouteExpired   = errors.New("route expired")
	ErrRouteAgent     = errors.New("route is for another agent")
	ErrRouteReplayed  = errors.New("route already used")
	ErrReplayFull     = errors.New("too many dials in flight")
)

// NewRouteKey returns a fresh signing key. The server makes one per process
// and hands the public half to each agent in the welcome of its mTLS
// session, so a key never outlives the sessions that trust it.
func NewRouteKey() (ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	return priv, err
}

// Sign stamps r with a fresh JTI and an expiry and encodes it as
// payload.signature (both base64url).
func (r Route) Sign(key ed25519.PrivateKey, now time.Time) (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	r.JTI = hex.EncodeToString(id[:])
	r.Exp = now.Add(RouteTTL).Unix()
	payload, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(ed25519.Sign(key, payload)), nil
}

// parseRoute verifies token against pub and checks that it is for agent
// self and inside its validity window.
func parseRoute(token string, pub ed25519.PublicKey, self string, now time.Time) (Route, error) {
	var r Route
	p, s, ok := strings.Cut(token, ".")
	if !ok || len(pub) != ed25519.PublicKeySize {
		return r, ErrRouteSignature
	}
	enc := base64.RawURLEncoding
	payload, err := enc.DecodeString(p)
	if err != nil {
		return r, ErrRouteSignature
	}
	sig, err := enc.DecodeString(s)
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, payload, sig) {
		return r, ErrRouteSignature
	}
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Route{}, fmt.Errorf("route payload: %w", err)
	}
	if r.Agent == "" || r.Agent != self {
		return Route{}, ErrRouteAgent
	}
	exp := time.Unix(r.Exp, 0)
	if !now.Before(exp.Add(ClockSkew)) || exp.Sub(now) > RouteTTL+ClockSkew {
		return Route{}, ErrRouteExpired
	}
	if len(r.JTI) != 32 {
		return Route{}, ErrRouteSignature
	}
	return r, nil
}

// replayCache remembers the JTIs of routes until they could no longer pass
// the expiry check. order holds them by insertion, which is close to expiry
// order, so expired ones are dropped from the front.
type replayCache struct {
	mu    sync.Mutex
	seen  map[string]time.Time
	order []string
}

func (c *replayCache) use(r Route, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]time.Time{}
	}
	for len(c.order) > 0 && now.After(c.seen[c.order[0]]) {
		delete(c.seen, c.order[0])
		c.order = c.order[1:]
	}
	if _, ok := c.seen[r.JTI]; ok {
		return ErrRouteReplayed
	}
	if len(c.seen) >= maxReplayEntries {
		return ErrReplayFull
	}
	c.seen[r.JTI] = time.Unix(r.Exp, 0).Add(ClockSkew)
	c.order = append(c.order, r.JTI)
	return nil
}
