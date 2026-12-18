package updater

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Container labels that tune the image checks of one container. They use
// the reverse-DNS form Docker recommends, because labels starting with
// "dockmesh." are reserved for Dockmesh's own containers.
const (
	// LabelMinAge overrides the global minimum age: whole days, "0"
	// announces at once.
	LabelMinAge = "dev.dockmesh.update.min-age"
	// LabelSemver opts the container into "newer version" watching of
	// its pinned tag: major, minor or patch.
	LabelSemver = "dev.dockmesh.update.semver"
	// LabelSemverInclude and LabelSemverExclude are regular expressions
	// a newer tag must (not) match.
	LabelSemverInclude = "dev.dockmesh.update.semver.include"
	LabelSemverExclude = "dev.dockmesh.update.semver.exclude"
)

// MaxMinAgeDays bounds the minimum age, globally and per container.
const MaxMinAgeDays = 365

// maxTagPattern bounds an include or exclude pattern.
const maxTagPattern = 256

// ParseMinAgeDays reads a minimum age in whole days, "3" or "3d".
func ParseMinAgeDays(s string) (int, bool) {
	s = strings.TrimSuffix(strings.TrimSpace(s), "d")
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > MaxMinAgeDays {
		return 0, false
	}
	return n, true
}

// tagPolicy is which newer tags of a pinned tag are reported.
type tagPolicy struct {
	level            string
	include, exclude *regexp.Regexp
}

// policy is what a target's containers ask of the checks of one image.
type policy struct {
	// minAge is the shortest label value in days, -1 when no container
	// has one; global is set when some container has none.
	minAge int
	global bool
	semver *tagPolicy
	// invalid names the labels that were ignored.
	invalid []string
}

// policyFromLabels reads the update labels of one container.
func policyFromLabels(labels map[string]string) policy {
	p := policy{minAge: -1, global: true}
	if v, ok := labels[LabelMinAge]; ok {
		if n, ok := ParseMinAgeDays(v); ok {
			p.minAge, p.global = n, false
		} else {
			p.invalid = append(p.invalid, LabelMinAge)
		}
	}
	level, ok := labels[LabelSemver]
	if !ok {
		return p
	}
	level = strings.ToLower(strings.TrimSpace(level))
	if level != "major" && level != "minor" && level != "patch" {
		p.invalid = append(p.invalid, LabelSemver)
		return p
	}
	tp := &tagPolicy{level: level}
	for _, x := range []struct {
		key string
		re  **regexp.Regexp
	}{{LabelSemverInclude, &tp.include}, {LabelSemverExclude, &tp.exclude}} {
		v, ok := labels[x.key]
		if !ok || v == "" {
			continue
		}
		if len(v) > maxTagPattern {
			p.invalid = append(p.invalid, x.key)
			return p
		}
		re, err := regexp.Compile(v)
		if err != nil {
			p.invalid = append(p.invalid, x.key)
			return p
		}
		*x.re = re
	}
	p.semver = tp
	return p
}

// merge combines the policies of the containers that run one image on a
// host, which may belong to different stacks and users: the shortest
// minimum age wins (resolve compares it with the global one), so a label
// can make an announcement come sooner but never hide it from the others.
// The first container that opts into newer-version watching sets its
// rules.
func (p *policy) merge(o policy) {
	if o.minAge >= 0 && (p.minAge < 0 || o.minAge < p.minAge) {
		p.minAge = o.minAge
	}
	p.global = p.global || o.global
	if p.semver == nil {
		p.semver = o.semver
	}
	for _, k := range o.invalid {
		if !slices.Contains(p.invalid, k) {
			p.invalid = append(p.invalid, k)
		}
	}
}

// resolve fixes the minimum age of containers with and without a label
// to the shorter of the label and globalDays; with labels only or none it
// stays as it is.
func (p *policy) resolve(globalDays int) {
	if p.global && p.minAge >= 0 {
		p.minAge = min(p.minAge, globalDays)
	}
}

// tagVersion is a tag like "1.27.3", "v2.1" or "16-alpine": numbers with
// an optional "v" prefix and a suffix naming the variant.
type tagVersion struct {
	prefix string
	nums   []int
	suffix string
}

var tagVersionRe = regexp.MustCompile(`^(v?)(\d{1,9}(?:\.\d{1,9}){0,2})(-[0-9A-Za-z][0-9A-Za-z._-]*)?$`)

func parseTagVersion(tag string) (tagVersion, bool) {
	m := tagVersionRe.FindStringSubmatch(tag)
	if m == nil {
		return tagVersion{}, false
	}
	v := tagVersion{prefix: m[1], suffix: m[3]}
	for _, part := range strings.Split(m[2], ".") {
		n, _ := strconv.Atoi(part)
		v.nums = append(v.nums, n)
	}
	return v, true
}

// sameKind reports whether o is a tag of the same shape: prefix, number
// of parts and variant suffix. A pre-release like "1.28.0-rc1" has a
// different suffix than "1.27.3", so it is never offered.
func (v tagVersion) sameKind(o tagVersion) bool {
	return v.prefix == o.prefix && v.suffix == o.suffix && len(v.nums) == len(o.nums)
}

func (v tagVersion) compare(o tagVersion) int {
	return slices.Compare(v.nums, o.nums)
}

// newerTag returns the highest tag of tags that is newer than current
// within the policy's level, or "" when there is none or current is no
// version tag.
func newerTag(current string, tags []string, p *tagPolicy) string {
	cur, ok := parseTagVersion(current)
	if !ok || p == nil {
		return ""
	}
	fixed := 0
	switch p.level {
	case "minor":
		fixed = 1
	case "patch":
		fixed = 2
	}
	var best tagVersion
	bestTag := ""
	for _, t := range tags {
		v, ok := parseTagVersion(t)
		if !ok || !cur.sameKind(v) || v.compare(cur) <= 0 {
			continue
		}
		if fixed > 0 && !slices.Equal(v.nums[:min(fixed, len(v.nums))], cur.nums[:min(fixed, len(cur.nums))]) {
			continue
		}
		if (p.include != nil && !p.include.MatchString(t)) || (p.exclude != nil && p.exclude.MatchString(t)) {
			continue
		}
		if bestTag == "" || v.compare(best) > 0 {
			best, bestTag = v, t
		}
	}
	return bestTag
}

// splitTag splits a normalized reference into repository and tag.
func splitTag(ref string) (repo, tag string) {
	i := strings.LastIndexByte(ref, ':')
	if i < 0 || strings.Contains(ref[i:], "/") {
		return ref, ""
	}
	return ref[:i], ref[i+1:]
}
