// Package composekeys finds the keys of a compose file that a converter
// leaves out, so that none is dropped silently.
package composekeys

import (
	"encoding/json"
	"maps"
	"slices"
)

// Warning is a compose key a deploy leaves out. Service is "" for
// top-level keys.
type Warning struct {
	Service string `json:"service,omitempty"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

// Table says how a converter treats each key, as a dotted path in
// compose-go's JSON form.
type Table struct {
	// Mapped keys are converted completely.
	Mapped map[string]bool
	// Walked keys are maps or lists of maps whose own keys are looked up
	// one level down.
	Walked map[string]bool
	// Named keys are maps from a user's name to such a map; the name is
	// not part of the path.
	Named map[string]bool
}

// Set is a lookup table of keys.
func Set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// Unmapped returns the dotted paths below v that t does not convert,
// sorted and without duplicates. v is compose-go's JSON form, so a key
// compose-go learns later shows up here instead of vanishing.
func (t Table) Unmapped(v any) []string {
	seen := map[string]bool{}
	var walk func(path string, v any)
	walkMap := func(path string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			if !empty(v) {
				seen[path] = true
			}
			return
		}
		for k, el := range m {
			if path != "" {
				k = path + "." + k
			}
			walk(k, el)
		}
	}
	walk = func(path string, v any) {
		switch {
		case empty(v) || t.Mapped[path]:
		case t.Named[path]:
			m, ok := v.(map[string]any)
			if !ok {
				seen[path] = true
				return
			}
			for _, el := range m {
				walkMap(path, el)
			}
		case t.Walked[path]:
			if list, ok := v.([]any); ok {
				for _, el := range list {
					walkMap(path, el)
				}
				return
			}
			walkMap(path, v)
		default:
			seen[path] = true
		}
	}
	walkMap("", v)
	return slices.Sorted(maps.Keys(seen))
}

// JSONForm returns v as the maps and lists of its JSON encoding.
func JSONForm(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// empty reports whether a value from compose-go's JSON form was left
// unset. compose-go omits unset fields, so a value that is present counts
// as set, even false or 0; only empty strings, maps and lists don't.
func empty(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case map[string]any:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}
