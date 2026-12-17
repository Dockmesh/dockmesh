package operations

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// Masked replaces every secret in log lines, step details and errors.
const Masked = "********"

// minSecretLen keeps short values (a "1", "on") from masking unrelated
// text; they are not worth protecting by substring replacement anyway.
const minSecretLen = 4

var maskPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// key=value / key: value for names that hold credentials.
	{regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential)[a-z0-9_.-]*)(\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`), "${1}${2}" + Masked},
	{regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|x-api-key|cookie)(\s*[=:]\s*)([^\r\n]+)`), "${1}${2}" + Masked},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "${1} " + Masked},
	// Credentials in URLs: scheme://user:password@host.
	{regexp.MustCompile(`(://[^/\s:@]*:)[^@\s/]+@`), "${1}" + Masked + "@"},
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`), Masked},
}

// MaskText applies the generic credential patterns and replaces each of
// secrets, also in its URL-escaped and base64 forms.
func MaskText(s string, secrets []string) string {
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		s = strings.ReplaceAll(s, sec, Masked)
	}
	for _, p := range maskPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

func (o *Op) mask(s string) string {
	if s == "" {
		return s
	}
	return MaskText(s, o.secrets)
}

// appendSecret adds v and the encodings it is likely to appear in,
// longest first so a value never leaks through a shorter variant
// replacing only part of it.
func appendSecret(list []string, v string) []string {
	v = strings.TrimSpace(v)
	if len(v) < minSecretLen {
		return list
	}
	// Output is logged line by line, so a multi-line value such as a
	// private key is also masked one line at a time.
	if strings.Contains(v, "\n") {
		for _, line := range strings.Split(v, "\n") {
			list = appendSecret(list, line)
		}
	}
	quoted, _ := json.Marshal(v)
	for _, form := range []string{
		strings.Trim(string(quoted), `"`),
		base64.StdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)),
		base64.RawStdEncoding.EncodeToString([]byte(v)),
		base64.RawURLEncoding.EncodeToString([]byte(v)),
		url.QueryEscape(v),
		url.PathEscape(v),
		v,
	} {
		if !contains(list, form) {
			list = append(list, form)
		}
	}
	sortByLenDesc(list)
	return list
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func sortByLenDesc(list []string) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && len(list[j]) > len(list[j-1]); j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

// EnvValues returns the values of a .env file, to be masked like secrets:
// an env file mixes harmless settings and credentials without marking
// which is which.
func EnvValues(env string) []string {
	var out []string
	for _, line := range strings.Split(env, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		// A disabled value is still a secret a hook could print.
		line, _ = envfile.Enabled(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		_, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out = append(out, v)
	}
	return out
}

// RegistryAuthSecrets returns the credential values inside a base64 registry
// auth blob, so they can be masked from output and errors.
func RegistryAuthSecrets(blob string) []string {
	if blob == "" {
		return nil
	}
	raw, err := base64.URLEncoding.DecodeString(blob)
	if err != nil {
		if raw, err = base64.StdEncoding.DecodeString(blob); err != nil {
			return []string{blob}
		}
	}
	var a struct {
		Password      string `json:"password"`
		Auth          string `json:"auth"`
		IdentityToken string `json:"identitytoken"`
		RegistryToken string `json:"registrytoken"`
	}
	_ = json.Unmarshal(raw, &a)
	return []string{blob, a.Password, a.Auth, a.IdentityToken, a.RegistryToken}
}
