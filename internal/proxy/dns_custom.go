package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// customSecrets are the secret fields of a custom provider; the settings
// reference each as {<key>}.
var customSecrets = []string{"secret", "secret_2", "secret_3"}

const (
	maxCustomSettings = 16 << 10
	maxCustomDepth    = 6
)

var customModuleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)

// validateCustom checks the module name and settings of a custom
// provider. Caddy placeholders other than the secret references are
// refused: they would let the settings read files of the proxy container,
// among them the credentials of the other providers.
func (in *DNSProviderInput) validateCustom(stored map[string]bool) error {
	if m := in.Config["module"]; m != "" && !customModuleRe.MatchString(m) {
		return dnsErr("config.module", "lower-case letters, digits and _ only, as in dns.providers.<module>")
	}
	raw := in.Config["settings"]
	if raw == "" {
		return nil
	}
	settings, used, err := parseCustomSettings(raw)
	if err != nil {
		return dnsErr("config.settings", "%v", err)
	}
	for _, k := range customSecrets {
		has := in.Secrets[k] != "" || stored[k]
		switch {
		case used[k] && !has:
			return dnsErr("secrets."+k, "the settings use {%s}, so it is required", k)
		case !used[k] && in.Secrets[k] != "":
			return dnsErr("config.settings", "write {%s} where that secret goes", k)
		}
	}
	compact, err := json.Marshal(settings)
	if err != nil {
		return dnsErr("config.settings", "%v", err)
	}
	in.Config["settings"] = string(compact)
	return nil
}

// parseCustomSettings decodes custom settings and returns the secret
// references they use.
func parseCustomSettings(raw string) (map[string]any, map[string]bool, error) {
	if len(raw) > maxCustomSettings {
		return nil, nil, errors.New("too long")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var settings map[string]any
	if err := dec.Decode(&settings); err != nil || settings == nil {
		return nil, nil, errors.New("must be a JSON object")
	}
	if dec.More() {
		return nil, nil, errors.New("must be a single JSON object")
	}
	if _, ok := settings["name"]; ok {
		return nil, nil, errors.New(`leave out "name"; Dockmesh sets it from the module`)
	}
	used := map[string]bool{}
	if err := checkCustomValue(settings, 0, used); err != nil {
		return nil, nil, err
	}
	return settings, used, nil
}

func checkCustomValue(v any, depth int, used map[string]bool) error {
	if depth > maxCustomDepth {
		return errors.New("nested too deep")
	}
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if strings.ContainsAny(k, "{}") {
				return fmt.Errorf("key %q: braces are not allowed", k)
			}
			if err := checkCustomValue(e, depth+1, used); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range x {
			if err := checkCustomValue(e, depth+1, used); err != nil {
				return err
			}
		}
	case string:
		rest := x
		for _, k := range customSecrets {
			if strings.Contains(rest, "{"+k+"}") {
				used[k] = true
				rest = strings.ReplaceAll(rest, "{"+k+"}", "")
			}
		}
		if strings.ContainsAny(rest, "{}") {
			return fmt.Errorf("%q: placeholders other than {secret}, {secret_2} and {secret_3} are not allowed", x)
		}
	}
	return nil
}

// customProvider is the provider object of a custom provider: its
// settings with each secret reference replaced by the placeholder of its
// file.
func (d dnsIssuer) customProvider() map[string]any {
	p := map[string]any{}
	if raw := d.config["settings"]; raw != "" {
		if s, _, err := parseCustomSettings(raw); err == nil {
			p = s
		}
	}
	files := map[string]string{}
	for _, k := range customSecrets {
		if slices.Contains(d.secrets, k) {
			files["{"+k+"}"] = "{file." + SecretsMountDir + "/" + dnsSecretFile(d.id, k, d.secretsSet) + "}"
		}
	}
	replaced := replaceSecretRefs(p, files).(map[string]any)
	replaced["name"] = d.config["module"]
	return replaced
}

func replaceSecretRefs(v any, files map[string]string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = replaceSecretRefs(e, files)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = replaceSecretRefs(e, files)
		}
		return out
	case string:
		for ref, file := range files {
			x = strings.ReplaceAll(x, ref, file)
		}
		return x
	case json.Number:
		return json.RawMessage(x)
	}
	return v
}
