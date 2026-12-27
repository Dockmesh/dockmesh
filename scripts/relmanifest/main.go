// Command relmanifest turns a CHANGELOG.md version section into GitHub
// release notes and release-manifest.json, and checks the changie fragments
// of pull requests. The changelog syntax is documented at the top of
// CHANGELOG.md, which changie generates from .changes/.
//
//	relmanifest release -version v0.3.4 [-changelog CHANGELOG.md] [-fragments .changes/unreleased] -notes notes.md [-body body.md] -manifest release-manifest.json
//	relmanifest check -base base-CHANGELOG.md -changed changed.txt [-changelog CHANGELOG.md] [-fragments .changes/unreleased]
//	relmanifest latest -version v0.5.4 -published published-tags.txt
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/changelog"
	"gopkg.in/yaml.v3"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "relmanifest:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: relmanifest release|check|latest [flags]")
	}
	switch args[0] {
	case "release":
		return runRelease(args[1:], stdout)
	case "check":
		return runCheck(args[1:], stdout)
	case "latest":
		return runLatest(args[1:], stdout)
	default:
		return fmt.Errorf("unknown command %q (want release, check or latest)", args[0])
	}
}

func runRelease(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("release", flag.ContinueOnError)
	changelogPath := fl.String("changelog", "CHANGELOG.md", "changelog path")
	version := fl.String("version", "", "version or tag to release, e.g. v0.3.4")
	notesOut := fl.String("notes", "", "write release notes (Markdown) here")
	bodyOut := fl.String("body", "", "write the short release body (Markdown) here")
	manifestOut := fl.String("manifest", "", "write release-manifest.json here")
	fragDir := fl.String("fragments", ".changes/unreleased", "changie fragments a pre-release is built from")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *version == "" || *notesOut == "" || *manifestOut == "" {
		return errors.New("release: -version, -notes and -manifest are required")
	}
	var s *changelog.Section
	if strings.Contains(*version, "-") {
		var err error
		if s, err = preReleaseSection(*fragDir, *version, time.Now()); err != nil {
			return err
		}
	} else {
		sections, err := parseFile(*changelogPath)
		if err != nil {
			return err
		}
		s = changelog.Find(sections, *version)
		if s == nil || s.Version == changelog.Unreleased {
			return fmt.Errorf("%s has no section for %s; rename [Unreleased] to the release version before tagging", *changelogPath, *version)
		}
	}
	if s.Empty() {
		return fmt.Errorf("section [%s] has no entries", s.Version)
	}
	// A candidate comes before the release PR that adds the highlights.
	if !s.Prerelease() {
		if err := s.CheckHighlights(); err != nil {
			return err
		}
	}
	manifest, err := ManifestJSON(s)
	if err != nil {
		return err
	}
	if err := os.WriteFile(*notesOut, []byte(RenderNotes(s)), 0o644); err != nil { //nolint:gosec // release artifact, not secret
		return err
	}
	if *bodyOut != "" {
		if err := os.WriteFile(*bodyOut, []byte(RenderBody(s)), 0o644); err != nil { //nolint:gosec // release artifact, not secret
			return err
		}
	}
	if err := os.WriteFile(*manifestOut, manifest, 0o644); err != nil { //nolint:gosec // release artifact, not secret
		return err
	}
	fmt.Fprintf(stdout, "%s (%s): %s, %s\n", s.Version, s.Severity, *notesOut, *manifestOut)
	return nil
}

func runCheck(args []string, stdout io.Writer) error {
	fl := flag.NewFlagSet("check", flag.ContinueOnError)
	changelogPath := fl.String("changelog", "CHANGELOG.md", "changelog path in the PR head")
	base := fl.String("base", "", "changelog from the PR base; a missing file counts as empty")
	fragDir := fl.String("fragments", ".changes/unreleased", "changie fragments directory in the PR head")
	changed := fl.String("changed", "", "file listing the paths the PR adds or modifies, one per line")
	optional := fl.Bool("optional", false, "validate fragments but don't require one (PR labelled no-changelog)")
	if err := fl.Parse(args); err != nil {
		return err
	}
	if *base == "" || (*changed == "" && !*optional) {
		return errors.New("check: -base and -changed are required")
	}
	frags, err := checkFragments(*fragDir)
	if err != nil {
		return err
	}
	head, err := parseFile(*changelogPath)
	if err != nil {
		return err
	}
	if changelog.Find(head, changelog.Unreleased) == nil {
		return fmt.Errorf("%s has no [Unreleased] section", *changelogPath)
	}
	var baseSections []*changelog.Section
	if _, statErr := os.Stat(*base); statErr == nil {
		if baseSections, err = parseFile(*base); err != nil {
			return fmt.Errorf("base: %w", err)
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return statErr
	}
	if baseSections != nil {
		for _, s := range newReleases(head, baseSections) {
			if err := s.CheckHighlights(); err != nil {
				return err
			}
		}
	}
	if hasNewRelease(head, baseSections) {
		fmt.Fprintln(stdout, "changelog: release section added")
		return nil
	}
	if *optional {
		fmt.Fprintf(stdout, "changelog: %d fragment(s) valid, none required\n", len(frags))
		return nil
	}
	added, err := changedFragments(*changed, frags)
	if err != nil {
		return err
	}
	if added == 0 {
		return fmt.Errorf("no changelog fragment added under %s; run changie new, or label the PR no-changelog if users won't notice the change", *fragDir)
	}
	fmt.Fprintf(stdout, "changelog: %d fragment(s) added or changed\n", added)
	return nil
}

type fragment struct {
	Kind   string            `yaml:"kind"`
	Body   string            `yaml:"body"`
	Custom map[string]string `yaml:"custom"`
}

var oldActionPrefix = regexp.MustCompile(`^\[[a-z0-9-]+, (all|admins)\] `)

// bullet is the fragment as changie renders it into CHANGELOG.md, without
// the leading "- ".
func (f fragment) bullet(body string) (string, error) {
	if f.Kind != "Upgrade notes" {
		return body, nil
	}
	if oldActionPrefix.MatchString(body) {
		return "", errors.New("put the id and audience in the Id and Audience fields, not in the body")
	}
	a, err := changelog.NewAction(f.Custom["Id"], f.Custom["Audience"], body)
	if err != nil {
		return "", err
	}
	if err := checkGate(f.Custom["Gate"]); err != nil {
		return "", err
	}
	return changelog.ActionBullet(a), nil
}

var (
	gateRules = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*( +[A-Za-z0-9][A-Za-z0-9_-]*)*$`)
	gateNone  = regexp.MustCompile(`(?i)(^|[ ,])none([ ,-]|$)`)
	gateWhy   = regexp.MustCompile(`^none +[-–—] +\PC*[\pL\pN]\PC*$`)
)

// checkGate requires an upgrade note to say how the upgrade test, which
// compares an installation before and after the update, treats its change.
func checkGate(gate string) error {
	gate = strings.TrimSpace(gate)
	switch {
	case gate == "":
		return errors.New(`upgrade note has no Gate field; name the upgrade test rules that accept the change (Gate: rule-id other-id) or write "none - <reason>"`)
	case gateWhy.MatchString(gate):
		return nil
	case gateNone.MatchString(gate):
		return fmt.Errorf(`the Gate field %q must be written as "none - <reason>", in lower case and without rule ids`, gate)
	case !gateRules.MatchString(gate):
		return fmt.Errorf(`the Gate field %q must be rule ids separated by spaces, or "none - <reason>"`, gate)
	}
	return nil
}

// checkFragments parses each fragment in dir as its own bullet, then all of
// them together to catch clashes such as duplicate upgrade ids. It returns
// the file names.
func checkFragments(dir string) (map[string]bool, error) {
	names, byKind, err := loadFragments(dir)
	if err != nil {
		return nil, err
	}
	if _, err := changelog.Parse(renderSection("## [Unreleased]", byKind)); err != nil {
		return nil, fmt.Errorf("fragments: %w", err)
	}
	return names, nil
}

// loadFragments reads the fragments in dir and returns their file names and
// their bullets by kind, in file name order.
func loadFragments(dir string) (map[string]bool, map[string][]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	names := map[string]bool{}
	byKind := map[string][]string{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // repository file
		if err != nil {
			return nil, nil, err
		}
		var f fragment
		if err := yaml.Unmarshal(b, &f); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		body := strings.TrimSpace(f.Body)
		switch {
		case !changelog.IsSubsection(f.Kind):
			return nil, nil, fmt.Errorf("%s: unknown kind %q", e.Name(), f.Kind)
		case body == "":
			return nil, nil, fmt.Errorf("%s: body is empty", e.Name())
		case strings.ContainsAny(body, "\r\n"):
			return nil, nil, fmt.Errorf("%s: body must be one line", e.Name())
		}
		line, err := f.bullet(body)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if _, err := changelog.Parse("## [Unreleased]\n### " + f.Kind + "\n- " + line + "\n"); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		names[e.Name()] = true
		byKind[f.Kind] = append(byKind[f.Kind], line)
	}
	return names, byKind, nil
}

// kindOrder is the subsection order changie writes.
var kindOrder = []string{"Highlights", "Added", "Changed", "Fixed", "Security", "Upgrade notes"}

// renderSection writes a changelog section with header and the bullets of
// byKind, the way changie would batch them.
func renderSection(header string, byKind map[string][]string) string {
	var b strings.Builder
	b.WriteString(header + "\n")
	for _, kind := range kindOrder {
		if len(byKind[kind]) == 0 {
			continue
		}
		b.WriteString("\n### " + kind + "\n\n")
		for _, line := range byKind[kind] {
			b.WriteString("- " + line + "\n")
		}
	}
	return b.String()
}

// preReleaseTag matches the release candidates the release workflow builds.
var preReleaseTag = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.(0|[1-9][0-9]*)$`)

// preReleaseSummary opens the notes of every release candidate.
const preReleaseSummary = "This is a pre-release for testing the next version. Don't install it on a production server; it is offered only to installations on the pre-release update channel."

// preReleaseIntro is an optional file next to the fragments with what to test
// in the next candidates. header.md is the final release's summary.
const preReleaseIntro = "prerelease.md"

// preReleaseSection builds a release candidate's section from the fragments
// that are not released yet: a candidate gets no section in CHANGELOG.md,
// the final release does.
func preReleaseSection(fragDir, version string, now time.Time) (*changelog.Section, error) {
	if !preReleaseTag.MatchString(version) {
		return nil, fmt.Errorf("%s is not a release candidate tag (want vX.Y.Z-rc.N)", version)
	}
	_, byKind, err := loadFragments(fragDir)
	if err != nil {
		return nil, err
	}
	intro, err := os.ReadFile(filepath.Join(fragDir, preReleaseIntro)) //nolint:gosec // repository file
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	header := fmt.Sprintf("## [%s] - %s [normal]\n\n%s\n\n%s", strings.TrimPrefix(version, "v"), now.UTC().Format("2006-01-02"), preReleaseSummary, intro)
	sections, err := changelog.Parse(renderSection(header, byKind))
	if err != nil {
		return nil, fmt.Errorf("fragments: %w", err)
	}
	s := sections[0]
	for _, a := range s.Actions {
		if ghsaID.MatchString(a.ID) {
			return nil, fmt.Errorf("upgrade note id %q names an advisory; release candidate notes must not", a.ID)
		}
	}
	withoutAdvisories(s)
	return s, nil
}

var (
	advisoryLink = regexp.MustCompile(`\[([^\]]*)\]\(https://github\.com/[^/\s)]+/[^/\s)]+/security/advisories/[^)\s]*\)`)
	advisoryURLs = regexp.MustCompile(`https://github\.com/[^/\s)]+/[^/\s)]+/security/advisories/\S*`)
	ghsaInParens = regexp.MustCompile(`(?i)\s*\(\s*(?:GHSA(?:-[0-9a-z]{4}){3}|CVE-\d{4}-\d{4,})\s*\)`)
	ghsaID       = regexp.MustCompile(`(?i)(?:GHSA(?:-[0-9a-z]{4}){3}|CVE-\d{4}-\d{4,}):?\s*`)
	spaces       = regexp.MustCompile(`\s{2,}`)
)

// withoutAdvisories keeps the neutral security text of a release candidate
// but drops advisory and CVE ids and links: the advisories are published with the
// final release, not before.
func withoutAdvisories(s *changelog.Section) {
	for _, a := range s.Advisories {
		s.Security = append(s.Security, a.Title)
	}
	s.Advisories = nil
	for _, list := range []*[]string{&s.Highlights, &s.Added, &s.Changed, &s.Fixed, &s.Security} {
		kept := (*list)[:0]
		for _, item := range *list {
			if item = stripAdvisoryRefs(item); item != "" {
				kept = append(kept, item)
			}
		}
		*list = kept
	}
	for i := range s.Actions {
		s.Actions[i].Text = stripAdvisoryRefs(s.Actions[i].Text)
	}
}

func stripAdvisoryRefs(text string) string {
	text = advisoryLink.ReplaceAllString(text, "$1")
	text = advisoryURLs.ReplaceAllString(text, "")
	text = ghsaInParens.ReplaceAllString(text, "")
	text = ghsaID.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, "()", "")
	return strings.TrimSpace(spaces.ReplaceAllString(text, " "))
}

// changedFragments counts the paths listed in the file at path that name
// one of the fragments.
func changedFragments(path string, frags map[string]bool) (int, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path from the CLI caller
	if err != nil {
		return 0, err
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && frags[filepath.Base(line)] {
			n++
		}
	}
	return n, nil
}

// hasNewRelease reports whether head carries a versioned section that base
// lacks, i.e. the PR cuts a release.
func hasNewRelease(head, base []*changelog.Section) bool {
	return len(newReleases(head, base)) > 0
}

func newReleases(head, base []*changelog.Section) []*changelog.Section {
	var out []*changelog.Section
	for _, s := range head {
		if s.Version != changelog.Unreleased && changelog.Find(base, s.Version) == nil {
			out = append(out, s)
		}
	}
	return out
}

func parseFile(path string) ([]*changelog.Section, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from the CLI caller
	if err != nil {
		return nil, err
	}
	sections, err := changelog.Parse(string(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return sections, nil
}
