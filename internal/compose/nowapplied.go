package compose

import (
	composetypes "github.com/compose-spec/compose-go/v2/types"
)

// NowApplied lists the keys of proj the classic engine left out and the
// compose engine applies: what changes for a stack the compose engine
// takes over. scale and deploy.replicas are not among them, because such
// a stack keeps the number of containers it runs.
func NowApplied(proj *composetypes.Project) []KeyWarning {
	ignored := map[[2]string]bool{}
	for _, w := range ComposeWarnings(proj, EngineCompose) {
		ignored[[2]string{w.Service, w.Key}] = true
	}
	var out []KeyWarning
	for _, w := range ComposeWarnings(proj, EngineClassic) {
		if ignored[[2]string{w.Service, w.Key}] || w.Key == "scale" || w.Key == "deploy.replicas" {
			continue
		}
		out = append(out, w)
	}
	return out
}
