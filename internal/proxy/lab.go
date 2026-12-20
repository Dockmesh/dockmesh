package proxy

// Lab hooks, set only by lab builds (build tag labkeys), so the release
// gate can issue certificates from a test CA through the managed proxy:
// an ACME directory in place of the configured CA, a CA bundle the proxy
// trusts instead of the system roots, and extra host entries.
var (
	labACMEDirectory func() string
	labCAFile        func() string
	labHosts         func() []string
)

const labCAMount = "/etc/dockmesh-lab/ca.pem"

func labValue(f func() string) string {
	if f == nil {
		return ""
	}
	return f()
}

func labExtraHosts() []string {
	if labHosts == nil {
		return nil
	}
	return labHosts()
}

// labContainerEnv is the environment the lab CA bundle needs.
func labContainerEnv() []string {
	if labValue(labCAFile) == "" {
		return nil
	}
	return []string{"SSL_CERT_FILE=" + labCAMount}
}
