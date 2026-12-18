package tunnel

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Route kinds an agent may be asked to dial. There is deliberately no kind
// for a free host:port: the agent never dials an address the server names.
const (
	KindContainer = "container"
	KindDocker    = "docker"
)

// MaxRouteTTL bounds how far in the future a route may expire, so a leaked
// route cannot be replayed for long.
const MaxRouteTTL = 5 * time.Minute

// Route is the server's grant for one dial on one agent.
type Route struct {
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Container string `json:"container,omitempty"`
	Port      int    `json:"port,omitempty"`
	Exp       int64  `json:"exp"`
}

// Sign encodes r as payload.signature (both base64url).
func (r Route) Sign(key ed25519.PrivateKey) (string, error) {
	payload, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sig := ed25519.Sign(key, payload)
	enc := base64.RawURLEncoding
	return enc.EncodeToString(payload) + "." + enc.EncodeToString(sig), nil
}

var (
	ErrRouteSignature = errors.New("route signature invalid")
	ErrRouteExpired   = errors.New("route expired")
	ErrRouteAgent     = errors.New("route is for another agent")
)

// ParseRoute verifies token against the server key and checks that it is for
// agent self and not expired.
func ParseRoute(token string, pub ed25519.PublicKey, self string, now time.Time) (Route, error) {
	var r Route
	dot := bytes.IndexByte([]byte(token), '.')
	if dot < 0 {
		return r, ErrRouteSignature
	}
	enc := base64.RawURLEncoding
	payload, err := enc.DecodeString(token[:dot])
	if err != nil {
		return r, ErrRouteSignature
	}
	sig, err := enc.DecodeString(token[dot+1:])
	if err != nil || len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, payload, sig) {
		return r, ErrRouteSignature
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Route{}, fmt.Errorf("route payload: %w", err)
	}
	if r.Agent != self {
		return Route{}, ErrRouteAgent
	}
	exp := time.Unix(r.Exp, 0)
	if !now.Before(exp) || exp.Sub(now) > MaxRouteTTL {
		return Route{}, ErrRouteExpired
	}
	return r, nil
}
