package compose

import (
	"context"
	"fmt"
)

// Engine is what deploys the stacks of a host.
type Engine string

const (
	// EngineClassic is Dockmesh's own executor, which applies the keys in
	// hostServiceKeys and replaces every container on each deploy.
	EngineClassic Engine = "classic"
	// EngineCompose is the docker/compose library.
	EngineCompose Engine = "compose"
)

// ParseEngine accepts the names of the engines.
func ParseEngine(s string) (Engine, error) {
	switch e := Engine(s); e {
	case EngineClassic, EngineCompose:
		return e, nil
	}
	return "", fmt.Errorf("unknown compose engine %q; use %s or %s", s, EngineClassic, EngineCompose)
}

type engineCtxKey struct{}

// WithEngine selects the engine for the stack operations that run with ctx.
func WithEngine(ctx context.Context, e Engine) context.Context {
	return context.WithValue(ctx, engineCtxKey{}, e)
}

// EngineOf returns the engine chosen with WithEngine, classic without one.
func EngineOf(ctx context.Context) Engine {
	if e, ok := ctx.Value(engineCtxKey{}).(Engine); ok && e == EngineCompose {
		return EngineCompose
	}
	return EngineClassic
}

type recreateCtxKey struct{}

// WithRecreate makes a deploy replace containers whose service didn't
// change. The classic engine always does.
func WithRecreate(ctx context.Context) context.Context {
	return context.WithValue(ctx, recreateCtxKey{}, true)
}

// RecreateRequested reports whether ctx came from WithRecreate.
func RecreateRequested(ctx context.Context) bool {
	v, _ := ctx.Value(recreateCtxKey{}).(bool)
	return v
}
