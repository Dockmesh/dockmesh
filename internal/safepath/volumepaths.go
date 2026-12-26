package safepath

import (
	"net/url"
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
		// Docker takes a relative path from its working directory, "/". A
		// word without a slash is "tmpfs" or the like.
		if path.IsAbs(p) || strings.Contains(p, "/") && !strings.Contains(p, ":") {
			out = append(out, path.Clean("/"+p))
		}
	}
	// A bind mount ignores the type, so the device counts whatever it says.
	dev := opts["device"]
	add(dev)
	switch typ := opts["type"]; {
	case strings.HasPrefix(typ, "nfs"):
		// An IPv6 server is in brackets.
		addr := dev
		if strings.HasPrefix(dev, "[") {
			_, addr, _ = strings.Cut(dev, "]")
		}
		if _, export, ok := strings.Cut(addr, ":"); ok {
			out = append(out, "nfs:"+path.Clean("/"+export))
		}
	case typ == "cifs" || strings.HasPrefix(typ, "smb"):
		// Shares ignore case, and Docker decodes the address.
		if d, err := url.PathUnescape(dev); err == nil {
			dev = d
		}
		if _, share, ok := strings.Cut(strings.TrimLeft(strings.ReplaceAll(dev, `\`, "/"), "/"), "/"); ok {
			out = append(out, "cifs:"+strings.ToLower(path.Clean("/"+share)))
		}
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
