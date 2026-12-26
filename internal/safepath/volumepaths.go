package safepath

import (
	"path"
	"strings"
)

// VolumePaths returns the absolute host paths behind a volume with the given
// options of Docker's local driver: its device and the layers of an overlay.
// A network share is its protocol and path; the server is left out, since
// one server has many spellings.
func VolumePaths(opts map[string]string) []string {
	var out []string
	add := func(p string) {
		if path.IsAbs(p) {
			out = append(out, path.Clean(p))
		}
	}
	dev := opts["device"]
	switch typ := opts["type"]; {
	case strings.HasPrefix(typ, "nfs"):
		// An IPv6 server is in brackets.
		if _, export, ok := strings.Cut(dev[strings.LastIndex(dev, "]")+1:], ":"); ok {
			out = append(out, "nfs:"+path.Clean("/"+export))
		}
	case typ == "cifs" || strings.HasPrefix(typ, "smb"):
		// Shares and their folders ignore case.
		if _, share, ok := strings.Cut(strings.TrimLeft(strings.ReplaceAll(dev, `\`, "/"), "/"), "/"); ok {
			out = append(out, "cifs:"+strings.ToLower(path.Clean("/"+share)))
		}
	default:
		add(dev)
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
