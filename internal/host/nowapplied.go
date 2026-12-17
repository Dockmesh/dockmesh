package host

import (
	"context"
	"fmt"

	"github.com/dockmesh/dockmesh/internal/compose"
)

// NowApplied lists the settings of a stack that a deploy to h starts to
// apply: nil unless h deploys with the compose engine and still runs
// containers of the stack that the classic engine created. A file that
// doesn't load has none; the deploy says what is wrong with it.
func NowApplied(ctx context.Context, h Host, name, composeYAML, envContent string) ([]compose.KeyWarning, error) {
	ctx = WithEngine(ctx, h)
	if compose.EngineOf(ctx) != compose.EngineCompose {
		return nil, nil
	}
	cs, err := h.ListContainers(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("list the containers of %s: %w", name, err)
	}
	if !compose.HasClassicContainers(cs, name) {
		return nil, nil
	}
	proj, err := LoadComposeText(ctx, name, composeYAML, envContent)
	if err != nil {
		return nil, nil //nolint:nilerr // the deploy loads the same file and reports it
	}
	return compose.NowApplied(proj), nil
}
