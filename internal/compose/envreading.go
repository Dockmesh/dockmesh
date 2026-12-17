package compose

import (
	"context"
	"sync"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

type envReadingCtxKey struct{}

// WithEnvReading sets the .env reading for the loads that run with ctx. An
// agent gets it with each request; the server looks it up by stack name.
func WithEnvReading(ctx context.Context, r envfile.Reading) context.Context {
	if r == "" {
		return ctx
	}
	return context.WithValue(ctx, envReadingCtxKey{}, r)
}

var (
	envReadingsMu sync.RWMutex
	envReadings   func(stack string) envfile.Reading
)

// SetEnvReadings registers the server's lookup of the reading per stack.
func SetEnvReadings(fn func(stack string) envfile.Reading) {
	envReadingsMu.Lock()
	envReadings = fn
	envReadingsMu.Unlock()
}

// EnvReadingFor is the .env reading of stack: the one set on ctx, else the
// registered lookup, else legacy. Legacy is the fallback because a host or
// a server that doesn't know about readings read every .env that way.
func EnvReadingFor(ctx context.Context, stack string) envfile.Reading {
	if r, ok := ctx.Value(envReadingCtxKey{}).(envfile.Reading); ok {
		return r
	}
	envReadingsMu.RLock()
	fn := envReadings
	envReadingsMu.RUnlock()
	if fn != nil && fn(stack) == envfile.Compose {
		return envfile.Compose
	}
	return envfile.Legacy
}

// interpolationEnv is envfile.Interpolation with its error as a refusal.
func interpolationEnv(s string, r envfile.Reading) ([]string, error) {
	vars, err := envfile.Interpolation(s, r)
	if err != nil {
		return nil, refused("%s", err)
	}
	return vars, nil
}
