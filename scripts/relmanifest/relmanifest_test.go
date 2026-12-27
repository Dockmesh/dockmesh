package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/changelog"
)

const sample = `# Changelog

Preamble with ## not at line start and - bullets that are ignored.

## [Unreleased]

### Fixed
- Pending fix.

## [0.3.4] - 2026-11-05 [security]

Closes several access-control issues.
Everyone has to sign in again.

Minimum upgrade from: 0.3.0

### Highlights
- Sessions are typed per purpose.

### Security
- GHSA-2xq8-c4fv-9m7w (critical): MFA could be disabled with a half-finished login.
- Session tokens are now typed
  per purpose.

### Upgrade notes
- Sign in again after the upgrade. <!-- re-login -->
- **Admins:** Re-save each SFTP backup target. <!-- sftp-host-key -->

### Added
- Release manifest.

### Changed

### Fixed
- One.
- Two.

## [0.3.3] - 2026-10-01 [normal]

### Fixed
- Older fix.

[0.3.4]: https://github.com/Dockmesh/dockmesh/releases/tag/v0.3.4
`

func TestParseSample(t *testing.T) {
	sections, err := changelog.Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	if len(sections) != 3 {
		t.Fatalf("got %d sections, want 3", len(sections))
	}
	s := changelog.Find(sections, "v0.3.4")
	if s == nil {
		t.Fatal("0.3.4 not found via tag name")
	}
	want := changelog.Manifest{
		Schema:     1,
		Version:    "0.3.4",
		Date:       "2026-11-05",
		Severity:   "security",
		Summary:    "Closes several access-control issues.\nEveryone has to sign in again.",
		Highlights: []string{"Sessions are typed per purpose."},
		Changes: changelog.Changes{
			Added:    []string{"Release manifest."},
			Changed:  []string{},
			Fixed:    []string{"One.", "Two."},
			Security: []string{"Session tokens are now typed per purpose."},
		},
		Advisories: []changelog.Advisory{{ID: "GHSA-2xq8-c4fv-9m7w", Severity: "critical", Title: "MFA could be disabled with a half-finished login."}},
		Actions: []changelog.Action{
			{ID: "re-login", Audience: "all", Text: "Sign in again after the upgrade."},
			{ID: "sftp-host-key", Audience: "admins", Text: "Re-save each SFTP backup target."},
		},
		MinUpgradeFrom: "0.3.0",
	}
	if got := changelog.BuildManifest(s); !reflect.DeepEqual(got, want) {
		t.Errorf("manifest mismatch\n got %+v\nwant %+v", got, want)
	}
	if old := changelog.Find(sections, "0.3.3"); old == nil || len(old.Fixed) != 1 || old.Fixed[0] != "Older fix." {
		t.Errorf("0.3.3 parsed wrong (link reference must not leak into Fixed): %+v", old)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"missing severity", "## [1.0.0] - 2026-01-01\n", "malformed version header"},
		{"bad severity", "## [1.0.0] - 2026-01-01 [urgent]\n", "malformed version header"},
		{"bad date", "## [1.0.0] - 2026-1-1 [normal]\n", "malformed version header"},
		{"unknown subsection", "## [Unreleased]\n### Removed\n- x\n", "unknown subsection"},
		{"prose under subsection", "## [Unreleased]\n### Added\nsome prose\n", "expected a \"- \" bullet"},
		{"upgrade note without id", "## [Unreleased]\n### Upgrade notes\n- Just do it.\n", "must be"},
		{"unknown audience label", "## [Unreleased]\n### Upgrade notes\n- **Users:** Do it. <!-- x -->\n", "must be"},
		{"duplicate action", "## [Unreleased]\n### Upgrade notes\n- A. <!-- x -->\n- **Admins:** B. <!-- x -->\n", "duplicate upgrade action"},
		{"duplicate section", "## [Unreleased]\n## [Unreleased]\n", "duplicate section"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := changelog.Parse(tt.src)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestAdvisoryLookalikeStaysPlainSecurityEntry(t *testing.T) {
	sections, err := changelog.Parse("## [Unreleased]\n### Security\n- GHSA-2xq8-c4fv-9m7w (urgent): not a valid severity.\n")
	if err != nil {
		t.Fatal(err)
	}
	s := sections[0]
	if len(s.Advisories) != 0 || len(s.Security) != 1 {
		t.Errorf("advisories=%v security=%v", s.Advisories, s.Security)
	}
}

func TestRenderNotes(t *testing.T) {
	sections, err := changelog.Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	got := RenderNotes(changelog.Find(sections, "0.3.4"))
	want := `**Security release.** Update as soon as possible.

Closes several access-control issues.
Everyone has to sign in again.

### Highlights

- Sessions are typed per purpose.

### Security

- [GHSA-2xq8-c4fv-9m7w](https://github.com/Dockmesh/dockmesh/security/advisories/GHSA-2xq8-c4fv-9m7w) (critical): MFA could be disabled with a half-finished login.
- Session tokens are now typed per purpose.

### Upgrade notes

- Sign in again after the upgrade.
- **Admins:** Re-save each SFTP backup target.

### Added

- Release manifest.

### Fixed

- One.
- Two.

Direct upgrades are supported from 0.3.0 or later.
`
	if got != want {
		t.Errorf("notes mismatch\n--- got\n%s--- want\n%s", got, want)
	}
}

func TestRenderBody(t *testing.T) {
	src := `## [0.4.0] - 2026-10-29 [security]

Fixes two issues.

### Security
- GHSA-2xq8-c4fv-9m7w (critical): MFA could be disabled.
- GHSA-3xq8-c4fv-9m7w (high): Another one.

### Upgrade notes
- Sign in again once. <!-- re-login -->
- **Admins:** Re-save each SFTP target. <!-- sftp -->

### Fixed
- Long list entry that stays out of the body.
`
	sections, err := changelog.Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	got := RenderBody(sections[0])
	for _, want := range []string{
		"This is a security release. It fixes 2 vulnerabilities;",
		"Fixes two issues.",
		"curl -fsSL https://get.dockmesh.dev | sudo bash\n",
		"rebuild it from the v0.4.0 tag",
		"`dockmesh version` is 0.4.0",
		"- Sign in again once.\n- **Admins:** Re-save each SFTP target.\n",
		"- [GHSA-2xq8-c4fv-9m7w](https://github.com/Dockmesh/dockmesh/security/advisories/GHSA-2xq8-c4fv-9m7w) (critical): MFA could be disabled.",
		"blob/v0.4.0/CHANGELOG.md#040---2026-10-29-security)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("body lacks %q\n%s", want, got)
		}
	}
	if strings.Index(got, "## Upgrade notes") > strings.Index(got, "## How to upgrade") {
		t.Error("the upgrade notes come after the upgrade command")
	}
	for _, bad := range []string{"Long list entry", "### ", "systemctl restart"} {
		if strings.Contains(got, bad) {
			t.Errorf("body contains %q", bad)
		}
	}
}

func TestRenderBodyNormalNoAdvisories(t *testing.T) {
	sections, err := changelog.Parse("## [1.0.0] - 2026-01-01 [normal]\n\n### Fixed\n- A fix.\n")
	if err != nil {
		t.Fatal(err)
	}
	got := RenderBody(sections[0])
	for _, bad := range []string{"security release", "After upgrading", "## Security"} {
		if strings.Contains(got, bad) {
			t.Errorf("body contains %q\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "#100---2026-01-01-normal)") {
		t.Errorf("anchor wrong\n%s", got)
	}
}

func TestReleaseCommandWritesBody(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", sample)
	body := filepath.Join(dir, "body.md")
	args := []string{"release", "-changelog", cl, "-version", "v0.3.4", "-notes", filepath.Join(dir, "n"), "-body", body, "-manifest", filepath.Join(dir, "m")}
	if err := run(args, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "## How to upgrade") {
		t.Errorf("body = %s", b)
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReleaseCommand(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", sample)
	notes := filepath.Join(dir, "notes.md")
	manifest := filepath.Join(dir, "release-manifest.json")

	tests := []struct {
		name    string
		version string
		wantErr string
	}{
		{"tag with v", "v0.3.4", ""},
		{"missing section", "v0.3.5", "has no section for v0.3.5"},
		{"unreleased is not releasable", "Unreleased", "has no section"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := run([]string{"release", "-changelog", cl, "-version", tt.version, "-notes", notes, "-manifest", manifest}, &out)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(manifest)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"schema", "version", "date", "severity", "summary", "changes", "advisories", "actions", "min_upgrade_from"} {
				if _, ok := m[k]; !ok {
					t.Errorf("manifest lacks %q", k)
				}
			}
		})
	}
}

func TestReleaseRejectsEmptySection(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", "## [1.0.0] - 2026-01-01 [normal]\n\nNothing.\n")
	err := run([]string{"release", "-changelog", cl, "-version", "1.0.0", "-notes", filepath.Join(dir, "n"), "-manifest", filepath.Join(dir, "m")}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no entries") {
		t.Errorf("err = %v", err)
	}
}

// cut returns a changelog where the base's Unreleased entry moved into a
// new version section with n highlights.
func cut(version string, n int) string {
	var hl string
	if n > 0 {
		hl = "### Highlights\n" + strings.Repeat("- A highlight.\n", n) + "\n"
	}
	return "# Changelog\n\n## [Unreleased]\n\n## [" + version + "] - 2026-10-20 [normal]\n\n" + hl +
		"### Fixed\n- Old entry.\n\n## [0.3.3] - 2026-10-01 [normal]\n\n### Fixed\n- x\n"
}

func TestReleaseRequiresHighlightsForMinor(t *testing.T) {
	tests := []struct {
		version string
		n       int
		wantErr string
	}{
		{"0.4.0", 3, ""},
		{"0.4.0", 0, "has 0"},
		{"0.3.4", 0, ""},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%d", tt.version, tt.n), func(t *testing.T) {
			dir := t.TempDir()
			cl := writeFile(t, dir, "CHANGELOG.md", cut(tt.version, tt.n))
			err := run([]string{"release", "-changelog", cl, "-version", tt.version, "-notes", filepath.Join(dir, "n"), "-manifest", filepath.Join(dir, "m")}, &bytes.Buffer{})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckCommand(t *testing.T) {
	base := "# Changelog\n\n## [Unreleased]\n\n## [0.3.3] - 2026-10-01 [normal]\n\n### Fixed\n- x\n"
	added := "kind: Added\nbody: A new thing.\ntime: 2026-11-01T12:00:00Z\n"
	tests := []struct {
		name     string
		base     string // "" = base file missing
		head     string
		frags    map[string]string
		changed  string
		optional bool
		wantErr  string
	}{
		{name: "fragment added", base: base, head: base, frags: map[string]string{"a.yaml": added}, changed: ".changes/unreleased/a.yaml\n"},
		{name: "no fragment changed", base: base, head: base, frags: map[string]string{"a.yaml": added}, changed: "README.md\n", wantErr: "no changelog fragment added"},
		{name: "no fragments at all", base: base, head: base, changed: "", wantErr: "no changelog fragment added"},
		{name: "other yaml files are not fragments", base: base, head: base, frags: map[string]string{"a.yaml": added}, changed: ".github/a.yml\n", wantErr: "no changelog fragment added"},
		{name: "non-yaml file ignored", base: base, head: base, frags: map[string]string{"a.yaml": added, ".gitkeep": ""}, changed: ".changes/unreleased/a.yaml\n"},
		{name: "unknown kind", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Removed\nbody: x\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: `a.yaml: unknown kind "Removed"`},
		{name: "empty body", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Fixed\nbody: ''\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: "a.yaml: body is empty"},
		{name: "multi-line body", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Fixed\nbody: |\n  one\n  two\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: "a.yaml: body must be one line"},
		{name: "invalid fragment fails even when not changed", base: base, head: base, frags: map[string]string{"a.yaml": added, "b.yaml": "kind: Fixed\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: "b.yaml: body is empty"},
		{name: "upgrade note without id", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Upgrade notes\nbody: Sign in again.\ncustom:\n  Audience: all\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: `id "" must be lower-case kebab-case`},
		{name: "upgrade note with bad audience", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Upgrade notes\nbody: Sign in again.\ncustom:\n  Id: re-login\n  Audience: users\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: `audience "users" must be all or admins`},
		{name: "upgrade note with id in the body", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Upgrade notes\nbody: '[re-login, all] Sign in again.'\ncustom:\n  Id: re-login\n  Audience: all\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: "Id and Audience fields"},
		{name: "upgrade note with id", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Upgrade notes\nbody: Sign in again.\ncustom:\n  Id: re-login\n  Audience: all\n  Gate: login-notice login-sessions\n"}, changed: ".changes/unreleased/a.yaml\n"},
		{name: "upgrade note without gate", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Upgrade notes\nbody: Sign in again.\ncustom:\n  Id: re-login\n  Audience: all\n"}, changed: ".changes/unreleased/a.yaml\n", wantErr: "a.yaml: upgrade note has no Gate field"},
		{name: "upgrade note without gate on a no-changelog PR", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Upgrade notes\nbody: Sign in again.\ncustom:\n  Id: re-login\n  Audience: all\n"}, optional: true, wantErr: "a.yaml: upgrade note has no Gate field"},
		{name: "duplicate upgrade ids across fragments", base: base, head: base,
			frags:   map[string]string{"a.yaml": "kind: Upgrade notes\nbody: One.\ncustom:\n  Id: re-login\n  Audience: all\n  Gate: none - text only\n", "b.yaml": "kind: Upgrade notes\nbody: Two.\ncustom:\n  Id: re-login\n  Audience: admins\n  Gate: none - text only\n"},
			changed: ".changes/unreleased/b.yaml\n", wantErr: `duplicate upgrade action id "re-login"`},
		{name: "minor release cut with highlights", base: base, head: cut("0.4.0", 3)},
		{name: "minor release cut with four highlights", base: base, head: cut("0.4.0", 4)},
		{name: "minor release cut without highlights", base: base, head: cut("0.4.0", 0), wantErr: "needs 3 or 4 ### Highlights bullets, has 0"},
		{name: "minor release cut with two highlights", base: base, head: cut("0.4.0", 2), wantErr: "has 2"},
		{name: "minor release cut with five highlights", base: base, head: cut("0.4.0", 5), wantErr: "has 5"},
		{name: "patch release cut without highlights", base: base, head: cut("0.3.4", 0)},
		{name: "old minor release without highlights is not rechecked",
			base:  "# Changelog\n\n## [Unreleased]\n\n## [0.3.0] - 2026-09-01 [normal]\n\n### Fixed\n- x\n",
			head:  "# Changelog\n\n## [Unreleased]\n\n## [0.3.0] - 2026-09-01 [normal]\n\n### Fixed\n- x\n",
			frags: map[string]string{"a.yaml": added}, changed: ".changes/unreleased/a.yaml\n"},
		{name: "no base changelog yet", head: base, frags: map[string]string{"a.yaml": added}, changed: ".changes/unreleased/a.yaml\n"},
		{name: "head has no unreleased", base: base, head: "# Changelog\n", frags: map[string]string{"a.yaml": added}, changed: ".changes/unreleased/a.yaml\n", wantErr: "no [Unreleased] section"},
		{name: "malformed head", base: base, head: base + "\n### Removed\n- z\n", wantErr: "unknown subsection"},
		{name: "no-changelog label needs no fragment", base: base, head: base, optional: true},
		{name: "no-changelog label still validates fragments", base: base, head: base, frags: map[string]string{"a.yaml": "kind: Fixed\n"}, optional: true, wantErr: "a.yaml: body is empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			head := writeFile(t, dir, "CHANGELOG.md", tt.head)
			basePath := filepath.Join(dir, "base.md")
			if tt.base != "" {
				writeFile(t, dir, "base.md", tt.base)
			}
			fragDir := filepath.Join(dir, "unreleased")
			if err := os.Mkdir(fragDir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range tt.frags {
				writeFile(t, fragDir, name, body)
			}
			changed := writeFile(t, dir, "changed.txt", tt.changed)
			args := []string{"check", "-changelog", head, "-base", basePath, "-fragments", fragDir, "-changed", changed}
			if tt.optional {
				args = append(args, "-optional")
			}
			err := run(args, &bytes.Buffer{})
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckGate(t *testing.T) {
	tests := []struct {
		gate    string
		wantErr string
	}{
		{"proxy-notice", ""},
		{"Proxy-2-binary proxy_dir  saml-notice", ""},
		{"proxy-notice, saml-notice", "separated by spaces"},
		{"none - only the wording of a page changes", ""},
		{"none — only the wording of a page changes", ""},
		{"", "no Gate field"},
		{"  ", "no Gate field"},
		{"none", "must be written as"},
		{"None - because", "must be written as"},
		{"none -", "must be written as"},
		{"none, proxy-notice", "must be written as"},
		{"proxy-notice none", "must be written as"},
		{"none-because", "must be written as"},
		{"none - -", "must be written as"},
		{"none - one\ntwo", "must be written as"},
		{"nonexistent-volume", ""},
		{"proxy-notice,", "separated by spaces"},
		{"proxy-*", "separated by spaces"},
		{"proxy-.*", "separated by spaces"},
	}
	for _, tt := range tests {
		err := checkGate(tt.gate)
		if tt.wantErr == "" {
			if err != nil {
				t.Errorf("checkGate(%q) = %v", tt.gate, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("checkGate(%q) = %v, want containing %q", tt.gate, err, tt.wantErr)
		}
	}
}

func writeFragments(t *testing.T, dir string, frags map[string]string) string {
	t.Helper()
	fd := filepath.Join(dir, "unreleased")
	if err := os.MkdirAll(fd, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range frags {
		writeFile(t, fd, name, content)
	}
	return fd
}

func TestReleasePreRelease(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", sample)
	fd := writeFragments(t, dir, map[string]string{
		"Fixed-20261101-100000.yaml":         "kind: Fixed\nbody: A fix.\n",
		"Changed-20261101-090000.yaml":       "kind: Changed\nbody: First change.\n",
		"Changed-20261102-090000.yaml":       "kind: Changed\nbody: Second change.\n",
		"Upgrade-notes-20261101-090000.yaml": "kind: Upgrade notes\nbody: Re-save the targets\ncustom:\n    Audience: admins\n    Id: resave\n    Gate: resave-notice\n",
		"header.md":                          "not a fragment\n",
	})
	notes, body, manifest := filepath.Join(dir, "n.md"), filepath.Join(dir, "b.md"), filepath.Join(dir, "m.json")
	// A minor's candidate needs no highlights and no CHANGELOG.md section.
	args := []string{"release", "-changelog", cl, "-fragments", fd, "-version", "v0.6.0-rc.1", "-notes", notes, "-body", body, "-manifest", manifest}
	if err := run(args, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var m changelog.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.Version != "0.6.0-rc.1" || !m.Prerelease || m.Severity != "normal" || m.Summary != preReleaseSummary {
		t.Errorf("manifest = %+v", m)
	}
	if want := []string{"First change.", "Second change."}; !reflect.DeepEqual(m.Changes.Changed, want) {
		t.Errorf("changed = %v, want %v", m.Changes.Changed, want)
	}
	if len(m.Changes.Fixed) != 1 || len(m.Actions) != 1 || m.Actions[0].ID != "resave" || m.Actions[0].Audience != "admins" {
		t.Errorf("fixed = %v, actions = %+v", m.Changes.Fixed, m.Actions)
	}
	rb, err := os.ReadFile(body)
	if err != nil {
		t.Fatal(err)
	}
	got := string(rb)
	for _, want := range []string{
		"curl -fsSL https://github.com/Dockmesh/dockmesh/releases/download/v0.6.0-rc.1/install.sh | sudo bash -s -- --version v0.6.0-rc.1",
		"is 0.6.0-rc.1",
		"### Changed\n\n- First change.\n- Second change.\n",
		"- **Admins:** Re-save the targets\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("body lacks %q\n%s", want, got)
		}
	}
	for _, bad := range []string{"curl -fsSL https://get.dockmesh.dev |", "CHANGELOG.md#"} {
		if strings.Contains(got, bad) {
			t.Errorf("body contains %q\n%s", bad, got)
		}
	}
}

func TestReleasePreReleaseIntro(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", sample)
	fd := writeFragments(t, dir, map[string]string{
		"Fixed-1.yaml":  "kind: Fixed\nbody: A fix.\n",
		"prerelease.md": "Make a backup first.\n\n- test this\n",
	})
	body, manifest := filepath.Join(dir, "b.md"), filepath.Join(dir, "m.json")
	if err := run([]string{"release", "-changelog", cl, "-fragments", fd, "-version", "v0.6.0-rc.1", "-notes", filepath.Join(dir, "n.md"), "-body", body, "-manifest", manifest}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var m changelog.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if want := preReleaseSummary + "\n\nMake a backup first.\n\n- test this"; m.Summary != want {
		t.Errorf("summary = %q, want %q", m.Summary, want)
	}
	if len(m.Changes.Fixed) != 1 {
		t.Errorf("fixed = %v", m.Changes.Fixed)
	}
	if b, err = os.ReadFile(body); err != nil || !strings.HasPrefix(string(b), m.Summary) {
		t.Errorf("body = %s, %v", b, err)
	}
}

func TestReleasePreReleaseErrors(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", sample)
	full := writeFragments(t, dir, map[string]string{"Fixed-1.yaml": "kind: Fixed\nbody: A fix.\n"})
	empty := filepath.Join(dir, "none")
	tests := []struct {
		name, version, frags, wantErr string
	}{
		{"other pre-release kind", "v0.6.0-beta.1", full, "not a release candidate tag"},
		{"rc without number", "v0.6.0-rc", full, "not a release candidate tag"},
		{"no fragments", "v0.6.0-rc.1", empty, "no entries"},
		{"advisory as upgrade note id", "v0.6.0-rc.1", writeFragments(t, filepath.Join(dir, "ghsa"), map[string]string{
			"Upgrade-notes-1.yaml": "kind: Upgrade notes\nbody: Re-login\ncustom:\n    Audience: all\n    Id: ghsa-2c4m-59x9-fr2g\n    Gate: none - text only\n",
		}), "names an advisory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := run([]string{"release", "-changelog", cl, "-fragments", tt.frags, "-version", tt.version, "-notes", filepath.Join(dir, "n"), "-manifest", filepath.Join(dir, "m")}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestStableManifestIsNotPrerelease(t *testing.T) {
	sections, err := changelog.Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ManifestJSON(changelog.Find(sections, "0.3.4"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"prerelease": false`) {
		t.Errorf("manifest = %s", b)
	}
}

func TestReleasePreReleaseLeavesOutAdvisories(t *testing.T) {
	dir := t.TempDir()
	cl := writeFile(t, dir, "CHANGELOG.md", sample)
	fd := writeFragments(t, dir, map[string]string{
		"Security-20261101-100000.yaml": "kind: Security\nbody: 'GHSA-2c4m-59x9-fr2g (high): Agent install command fetched the installer over the web port'\n",
		"Security-20261101-110000.yaml": "kind: Security\nbody: Session cookies are refreshed on sign-in (GHSA-3x5p-7q8r-9v2w)\n",
		"Security-20261101-120000.yaml": "kind: Security\nbody: Stricter upload checks, see [GHSA-4w6x-8j9h-2m3c](https://github.com/Dockmesh/dockmesh/security/advisories/GHSA-4w6x-8j9h-2m3c)\n",
		"Fixed-20261101-130000.yaml":    "kind: Fixed\nbody: A fix.\n",
	})
	notes, body, manifest := filepath.Join(dir, "n.md"), filepath.Join(dir, "b.md"), filepath.Join(dir, "m.json")
	args := []string{"release", "-changelog", cl, "-fragments", fd, "-version", "v0.6.0-rc.1", "-notes", notes, "-body", body, "-manifest", manifest}
	if err := run(args, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{notes, body, manifest} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		got := string(b)
		for _, bad := range []string{"GHSA", "ghsa", "security/advisories"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s contains %q\n%s", filepath.Base(path), bad, got)
			}
		}
		for _, want := range []string{
			"Agent install command fetched the installer over the web port",
			"Session cookies are refreshed on sign-in",
			"Stricter upload checks, see",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %q\n%s", filepath.Base(path), want, got)
			}
		}
	}
}

func TestStripAdvisoryRefs(t *testing.T) {
	tests := []struct{ in, want string }{
		{"Plain text", "Plain text"},
		{"Fix (GHSA-2c4m-59x9-fr2g)", "Fix"},
		{"GHSA-2c4m-59x9-fr2g: Fix", "Fix"},
		{"See [the advisory](https://github.com/Dockmesh/dockmesh/security/advisories/GHSA-2c4m-59x9-fr2g) now", "See the advisory now"},
		{"Fix, https://github.com/Dockmesh/dockmesh/security/advisories/GHSA-2c4m-59x9-fr2g", "Fix,"},
		{"GHSA-2c4m-59x9-fr2g", ""},
		{"Fix path traversal in restore (CVE-2026-12345)", "Fix path traversal in restore"},
		{"cve-2026-1234: Fix", "Fix"},
	}
	for _, tt := range tests {
		if got := stripAdvisoryRefs(tt.in); got != tt.want {
			t.Errorf("stripAdvisoryRefs(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
