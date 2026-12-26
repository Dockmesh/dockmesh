package safepath

import (
	"path"
	"strings"
)

// VolumePaths returns the absolute host paths behind a volume with the given
// options of Docker's local driver: its device and the layers of an overlay.
// An NFS export is "nfs:" and its path; the server is left out, since one
// server has many spellings.
func VolumePaths(opts map[string]string) []string {
	var out []string
	add := func(p string) {
		if path.IsAbs(p) {
			out = append(out, path.Clean(p))
		}
	}
	add(opts["device"])
	if _, export, ok := strings.Cut(opts["device"], ":/"); ok && strings.HasPrefix(opts["type"], "nfs") {
		out = append(out, "nfs:"+path.Clean("/"+export))
	}
	// The kernel drops the backslashes in the paths of overlay layers.
	for _, o := range strings.Split(strings.ReplaceAll(opts["o"], `\`, ""), ",") {
		key, val, _ := strings.Cut(o, "=")
		switch strings.TrimSpace(key) {
		case "lowerdir", "lowerdir+", "datadir+", "upperdir", "workdir":
			for _, p := range strings.Split(val, ":") {
				add(p)
			}
		}
	}
	return out
}
