package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// customSecretRef stands for the provider's secret in custom settings.
const customSecretRef = "{secret}"

const (
	maxCustomSettings = 16 << 10
	maxCustomDepth    = 6
)

var customModuleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)

// validateCustom checks the module name and settings of a custom
// provider. Caddy placeholders other than {secret} are refused: they would
// let the settings read files of the proxy container, among them the
// credentials of the other providers.
func (in *DNSProviderInput) validateCustom(stored map[string]bool) error {
	if m := in.Config["module"]; m != "" && !customModuleRe.MatchString(m) {
		return dnsErr("config.module", "lower-case letters, digits and _ only, as in dns.providers.<module>")
	}
	raw := in.Config["settings"]
	if raw == "" {
		return nil
	}
	settings, err := parseCustomSettings(raw)
	if err != nil {
		return dnsErr("config.settings", "%v", err)
	}
	uses := strings.Contains(raw, customSecretRef)
	has := in.Secrets["secret"] != "" || stored["secret"]
	switch {
	case uses && !has:
		return dnsErr("secrets.secret", "the settings use {secret}, so a secret is required")
	case !uses && in.Secrets["secret"] != "":
		return dnsErr("config.settings", "write {secret} where the secret goes")
	}
	compact, err := json.Marshal(settings)
	if err != nil {
		return dnsErr("config.settings", "%v", err)
	}
	in.Config["settings"] = string(compact)
	return nil
}

func parseCustomSettings(raw string) (map[string]any, error) {
	if len(raw) > maxCustomSettings {
		return nil, errors.New("too long")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var settings map[string]any
	if err := dec.Decode(&settings); err != nil || settings == nil {
		return nil, errors.New("must be a JSON object")
	}
	if dec.More() {
		return nil, errors.New("must be a single JSON object")
	}
	if _, ok := settings["name"]; ok {
		return nil, errors.New(`leave out "name"; Dockmesh sets it from the module`)
	}
	if err := checkCustomValue(settings, 0); err != nil {
		return nil, err
	}
	return settings, nil
}

func checkCustomValue(v any, depth int) error {
	if depth > maxCustomDepth {
		return errors.New("nested too deep")
	}
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if strings.ContainsAny(k, "{}") {
				return fmt.Errorf("key %q: braces are not allowed", k)
			}
			if err := checkCustomValue(e, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range x {
			if err := checkCustomValue(e, depth+1); err != nil {
				return err
			}
		}
	case string:
		if strings.ContainsAny(strings.ReplaceAll(x, customSecretRef, ""), "{}") {
			return fmt.Errorf("%q: placeholders other than {secret} are not allowed", x)
		}
	}
	return nil
}

// customProvider is the provider object of a custom provider: its
// settings with {secret} replaced by the placeholder of the secret file.
func (d dnsIssuer) customProvider() map[string]any {
	module := d.config["module"]
	if module == "" {
		module = customDNS
	}
	p := map[string]any{}
	if raw := d.config["settings"]; raw != "" {
		if s, err := parseCustomSettings(raw); err == nil {
			p = s
		}
	}
	file := "{file." + SecretsMountDir + "/" + dnsSecretFile(d.id, "secret", d.secretsSet) + "}"
	hasSecret := false
	for _, k := range d.secrets {
		hasSecret = hasSecret || k == "secret"
	}
	replaced, _ := replaceSecretRef(p, file, hasSecret).(map[string]any)
	if replaced == nil {
		replaced = map[string]any{}
	}
	replaced["name"] = module
	return replaced
}

func replaceSecretRef(v any, file string, hasSecret bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = replaceSecretRef(e, file, hasSecret)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = replaceSecretRef(e, file, hasSecret)
		}
		return out
	case string:
		if !hasSecret {
			return x
		}
		return strings.ReplaceAll(x, customSecretRef, file)
	case json.Number:
		return json.RawMessage(bytes.TrimSpace([]byte(x.String())))
	}
	return v
}
