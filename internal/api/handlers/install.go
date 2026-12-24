package handlers

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/dockmesh/dockmesh/internal/agents"
)

// removedInstallScript has to be a script: commands from before 0.6 pipe the
// answer into bash, where an error status would end silently with exit code 0.
const removedInstallScript = `#!/bin/sh
echo "Dockmesh no longer serves the agent installer on this port." >&2
echo "Copy a new install command from Hosts > Add host in the Dockmesh UI." >&2
exit 1
`

// AgentInstallScript answers install commands created before 0.6.
func (h *Handlers) AgentInstallScript(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, removedInstallScript)
}

// AgentBinary serves the cross-compiled linux agent binary. Agents of 0.3.x
// download their update from here, without a client certificate. Path is
// configurable so we can run the dev server from a checkout but a
// production deployment ships /usr/local/share/dockmesh/bin/.
func (h *Handlers) AgentBinary(w http.ResponseWriter, r *http.Request) {
	name := chiURLParam(r, "name")
	if name == "" {
		http.Error(w, "missing name", http.StatusBadRequest)
		return
	}
	// Whitelist exactly what we ship, including dmctl for the platforms
	// operators run it on.
	allowed := map[string]bool{
		"dockmesh-agent-linux-amd64": true,
		"dockmesh-agent-linux-arm64": true,
		"dmctl-linux-amd64":          true,
		"dmctl-linux-arm64":          true,
		"dmctl-darwin-amd64":         true,
		"dmctl-darwin-arm64":         true,
		"dmctl-windows-amd64.exe":    true,
	}
	if !allowed[name] {
		http.NotFound(w, r)
		return
	}

	full := filepath.Join(agents.BinaryDir(), name)
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w,
				"agent binary not bundled with this server build — "+
					"run `make agent-bundle` and restart, or set DOCKMESH_BINARY_DIR",
				http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()
	stat, _ := f.Stat()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, stat.ModTime(), f)
}

// chiURLParam is a thin wrapper to keep this file independent of the chi
// import; we need the same behaviour without import cycles.
func chiURLParam(r *http.Request, key string) string {
	// We import chi elsewhere in the handlers package, so use the
	// symbol indirectly via a small helper kept in handlers.go's scope.
	// In practice this is just chi.URLParam — see install_chi.go.
	return chiParam(r, key)
}
