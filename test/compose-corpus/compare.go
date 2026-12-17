package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// diff is one field of one object that differs.
type diff struct {
	Object   string `json:"object"`
	Field    string `json:"field"`
	Compose  string `json:"compose"`
	Dockmesh string `json:"dockmesh"`
	// Class is gap or intended.
	Class string `json:"class"`
	// Known: the gap is listed in the engine's file of knownFiles.
	Known bool `json:"known,omitempty"`
	// Announced: the deploy told the user, by its error or its list of
	// ignored keys.
	Announced bool   `json:"announced"`
	Reason    string `json:"reason,omitempty"`
}

const (
	gap      = "gap"
	intended = "intended"
	equal    = "equal"
	absent   = "(not set)"
)

// fieldCount says how a compose key did in a case. A key nobody set is
// not listed: it does not apply.
type fieldCount struct {
	Field    string `json:"field"`
	Equal    int    `json:"equal"`
	Gap      int    `json:"gap"`
	Intended int    `json:"intended"`
}

func (c fieldCount) class() string {
	switch {
	case c.Gap > 0:
		return gap
	case c.Intended > 0:
		return intended
	}
	return equal
}

// base is the column of the matrix a field belongs to.
func base(object, field string) string {
	field, rest, entry := strings.Cut(field, "[")
	if entry {
		if _, option, ok := strings.Cut(rest, "]."); ok {
			field += "." + option
		}
	}
	if kind, _, _ := strings.Cut(object, " "); kind == "network" || kind == "volume" {
		return "top-level " + kind + "s." + field
	}
	return field
}

// compareSides lists every field that differs, and per field how often it
// was compared.
func compareSides(c *testCase, ref, got *side) ([]*diff, []fieldCount) {
	var diffs []*diff
	counts := map[string]*fieldCount{}
	count := func(object, field string) *fieldCount {
		b := base(object, field)
		if counts[b] == nil {
			counts[b] = &fieldCount{Field: b}
		}
		return counts[b]
	}
	add := func(object, field, want, have string) {
		count(object, field).Gap++
		told := got.refused || announced(got.warnings, object, field)
		diffs = append(diffs, &diff{Object: object, Field: field, Compose: want, Dockmesh: have, Class: gap,
			Announced: told})
	}
	if got.failure != "" {
		add("case", "deploy", "deployed", got.failure)
		return diffs, flatten(counts)
	}
	count("case", "deploy").Equal++
	objects := maps.Clone(ref.obs.objects)
	maps.Copy(objects, got.obs.objects)
	for _, object := range slices.Sorted(maps.Keys(objects)) {
		want, have := ref.obs.objects[object], got.obs.objects[object]
		if want == nil || have == nil {
			add(object, "exists", fmt.Sprint(want != nil), fmt.Sprint(have != nil))
			continue
		}
		keys := maps.Clone(want)
		maps.Copy(keys, have)
		for _, field := range slices.Sorted(maps.Keys(keys)) {
			w, h := show(want, field), show(have, field)
			if w == h {
				count(object, field).Equal++
			} else {
				add(object, field, w, h)
			}
		}
	}
	for _, p := range c.Probes {
		if res := got.probes[p.Name]; res.OK {
			count("case", "behaviour").Equal++
		} else {
			add("case", "behaviour["+p.Name+"]", "works", res.Detail)
		}
	}
	return diffs, flatten(counts)
}

func show(f fields, key string) string {
	v, ok := f[key]
	if !ok {
		return absent
	}
	return encode(v)
}

func flatten(counts map[string]*fieldCount) []fieldCount {
	var out []fieldCount
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		out = append(out, *counts[k])
	}
	return out
}

// announced reports whether a warning of the deploy covers the field.
func announced(ws []warning, object, field string) bool {
	kind, name, _ := strings.Cut(object, " ")
	key := base("", field)
	group, option, nested := strings.Cut(key, ".")
	for _, w := range ws {
		if kind == "network" && strings.HasPrefix(w.Key, "networks."+name+"."+key) {
			return true
		}
		if kind != "service" || w.Service != name {
			continue
		}
		// Keys below volumes and networks are options of one entry.
		entry := key == "volumes" || key == "networks"
		if w.Key == key || (!entry && under(w.Key, key)) || (nested && w.Key == group) || slices.ContainsFunc(otherKeys[key], func(k string) bool { return under(w.Key, k) }) {
			return true
		}
		// volumes[/data].subpath is announced as volumes.volume.subpath.
		if nested && under(w.Key, group) && strings.HasSuffix(w.Key, "."+option) {
			return true
		}
	}
	return false
}

func under(key, parent string) bool { return key == parent || strings.HasPrefix(key, parent+".") }

// otherKeys are further compose keys that set a field.
var otherKeys = map[string][]string{
	"mem_limit":       {"deploy.resources"},
	"memswap_limit":   {"deploy.resources", "mem_limit"},
	"mem_reservation": {"deploy.resources"},
	"cpus":            {"deploy.resources"},
	"pids_limit":      {"deploy.resources"},
	"gpus":            {"deploy.resources"},
	"replicas":        {"scale", "deploy.replicas"},
	"exists":          {"scale", "deploy.replicas", "profiles"},
	"restart":         {"deploy.restart_policy"},
	"volumes":         {"volumes_from"},
}

// rule names one field of one case. There are no wildcards.
type rule struct {
	Case   string `yaml:"case"`
	Object string `yaml:"object"`
	Field  string `yaml:"field"`
	// Reason says why a difference is intended; Ref is a public issue.
	Reason string `yaml:"reason,omitempty"`
	Ref    string `yaml:"ref,omitempty"`
}

func (r *rule) String() string { return r.Case + " / " + r.Object + " / " + r.Field }

const intendedFile = "intended-differences.yaml"

// knownFiles lists the gaps of each compose engine.
var knownFiles = map[string]string{
	"classic": "known-gaps.yaml",
	"compose": "known-gaps-compose.yaml",
}

type rules struct {
	intended []*rule
	known    []*rule
}

func loadRules(root, knownFile string) (*rules, error) {
	rs := &rules{}
	for file, dst := range map[string]*[]*rule{intendedFile: &rs.intended, knownFile: &rs.known} {
		path := filepath.Join(root, file)
		if err := readYAML(path, dst); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		have := map[string]bool{}
		for _, r := range *dst {
			switch {
			case r == nil || r.Case == "" || r.Object == "" || r.Field == "":
				return nil, fmt.Errorf("%s: a rule needs case, object and field", file)
			case strings.ContainsRune(r.Case+r.Object+r.Field, '*'):
				return nil, fmt.Errorf("%s: %s: rules have no wildcards", file, r)
			case file == intendedFile && r.Reason == "":
				return nil, fmt.Errorf("%s: %s: reason is missing", file, r)
			case file == intendedFile && (r.Field == "deploy" || strings.HasPrefix(r.Field, "behaviour[")):
				return nil, fmt.Errorf("%s: %s: a failed deploy or probe is never intended", file, r)
			case have[r.String()]:
				return nil, fmt.Errorf("%s: %s is listed twice", file, r)
			}
			have[r.String()] = true
		}
	}
	return rs, nil
}

func find(list []*rule, name string, d *diff) *rule {
	for _, r := range list {
		if r.Case == name && r.Object == d.Object && r.Field == d.Field {
			return r
		}
	}
	return nil
}

// judge classifies the differences and sets the status.
func (r *caseResult) judge(rs *rules) {
	if !r.compared {
		return
	}
	seen := map[*rule]bool{}
	for _, d := range r.Diffs {
		if x := find(rs.intended, r.Name, d); x != nil {
			d.Class, d.Reason = intended, x.Reason
			seen[x] = true
			for i := range r.Fields {
				if r.Fields[i].Field == base(d.Object, d.Field) {
					r.Fields[i].Gap--
					r.Fields[i].Intended++
				}
			}
		} else if x := find(rs.known, r.Name, d); x != nil {
			d.Known = true
			seen[x] = true
		}
	}
	for _, x := range slices.Concat(rs.intended, rs.known) {
		if x.Case == r.Name && !seen[x] {
			r.Stale = append(r.Stale, x.String())
		}
	}
	slices.SortFunc(r.Diffs, func(a, b *diff) int {
		return cmp.Or(cmp.Compare(a.Object, b.Object), cmp.Compare(a.Field, b.Field))
	})
	r.Status = pass
	if slices.ContainsFunc(r.Diffs, func(d *diff) bool { return d.Class == gap }) {
		r.Status = fail
	}
}

// unexpected reports whether the case did worse or better than the rule
// files say.
func (r *caseResult) unexpected() bool {
	if !r.compared {
		return true
	}
	return len(r.Stale) > 0 || slices.ContainsFunc(r.Diffs, func(d *diff) bool { return d.Class == gap && !d.Known })
}

// updateKnown replaces the entries of the cases that were compared. The
// comment at the top of the file stays.
func updateKnown(path string, rs *rules, cases []*caseResult) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	done := map[string]bool{}
	var out []*rule
	for _, c := range cases {
		if !c.compared {
			continue
		}
		done[c.Name] = true
		for _, d := range c.Diffs {
			if d.Class == gap {
				out = append(out, &rule{Case: c.Name, Object: d.Object, Field: d.Field})
			}
		}
	}
	for _, r := range rs.known {
		if !done[r.Case] {
			out = append(out, r)
		} else if i := slices.IndexFunc(out, func(x *rule) bool { return x.String() == r.String() }); i >= 0 {
			out[i].Reason, out[i].Ref = r.Reason, r.Ref
		}
	}
	slices.SortFunc(out, func(a, b *rule) int {
		return cmp.Or(cmp.Compare(a.Case, b.Case), cmp.Compare(a.Object, b.Object), cmp.Compare(a.Field, b.Field))
	})
	var b strings.Builder
	for line := range strings.Lines(string(old)) {
		if !strings.HasPrefix(line, "#") {
			break
		}
		b.WriteString(line)
	}
	if len(out) > 0 {
		y, err := yaml.Marshal(out)
		if err != nil {
			return err
		}
		b.Write(y)
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}
