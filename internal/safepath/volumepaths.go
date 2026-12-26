package safepath

import (
	"path"
	"strings"
)

// VolumePaths returns the absolute host paths behind a volume with the given
// options of Docker's local driver: its device and the layers of an overlay.
func VolumePaths(opts map[string]string) []string {
	var out []string
	add := func(p string) {
		if path.IsAbs(p) {
			out = append(out, path.Clean(p))
		}
	}
	add(opts["device"])
	for _, o := range strings.Split(opts["o"], ",") {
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
