package envfile

import "regexp"

var (
	secretName = regexp.MustCompile(`(?i)pass|pwd|secret|token|key|credential|dsn|salt|auth|cookie|session|cert|webhook|private`)
	urlUserPW  = regexp.MustCompile(`://[^/@\s]*:[^@\s]*@`)
)

// LooksSecret reports whether a variable probably holds a secret: by its
// name, or by a value that carries a password in a URL. It errs towards
// yes, since it only decides what a preview hides.
func LooksSecret(key, value string) bool {
	return secretName.MatchString(key) || urlUserPW.MatchString(value)
}
