package compose

import (
	composetypes "github.com/compose-spec/compose-go/v2/types"
)

// NowApplied lists the keys of proj the classic engine left out and the
// compose engine applies: what changes for a stack the compose engine
// takes over. scale and deploy.replicas are not among them, because such
// a stack keeps the number of containers it runs. A service with a key
// the compose engine refuses has none: its deploy fails.
func NowApplied(proj *composetypes.Project) []KeyWarning {
	ignored := map[[2]string]bool{}
	for _, w := range ComposeWarnings(proj, EngineCompose) {
		ignored[[2]string{w.Service, w.Key}] = true
	}
	refused := map[string]bool{}
	for _, w := range RefusedIn(proj) {
		refused[w.Service] = true
	}
	var out []KeyWarning
	for _, w := range ComposeWarnings(proj, EngineClassic) {
		if ignored[[2]string{w.Service, w.Key}] || refused[w.Service] || w.Key == "scale" || w.Key == "deploy.replicas" {
			continue
		}
		out = append(out, w)
	}
	return out
}
