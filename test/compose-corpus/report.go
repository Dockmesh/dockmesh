package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type report struct {
	Set      string    `json:"set"`
	Compose  string    `json:"docker_compose"`
	Docker   string    `json:"docker_engine"`
	Dockmesh string    `json:"dockmesh"`
	Host     string    `json:"host"`
	Started  time.Time `json:"started"`
	// OK: every case was compared and its gaps are exactly the listed ones.
	// It does not mean that there are no gaps.
	OK     bool           `json:"ok"`
	Counts map[status]int `json:"counts"`
	Cases  []*caseResult  `json:"cases"`
}

func (r *report) finish() {
	r.OK = len(r.Cases) > 0
	r.Counts = map[status]int{}
	for _, c := range r.Cases {
		r.Counts[c.Status]++
		if c.unexpected() {
			r.OK = false
		}
	}
}

func (r *caseResult) summary() string {
	if !r.compared {
		return r.Reason
	}
	var known, fresh, meant int
	for _, d := range r.Diffs {
		switch {
		case d.Class == intended:
			meant++
		case d.Known:
			known++
		default:
			fresh++
		}
	}
	s := fmt.Sprintf("%d new gaps, %d known gaps, %d intended differences", fresh, known, meant)
	if len(r.Stale) > 0 {
		s += fmt.Sprintf(", %d listed differences that no longer occur", len(r.Stale))
	}
	if len(r.PullRetries) > 0 {
		s += fmt.Sprintf(", images pulled after %d attempts", len(r.PullRetries)+1)
	}
	return s
}

func (r *report) verdict() string {
	var parts []string
	for _, s := range []status{pass, fail, inconclusive, skip} {
		parts = append(parts, fmt.Sprintf("%s %d", s, r.Counts[s]))
	}
	v := strings.Join(parts, ", ")
	if r.OK {
		return v + ": as listed in the known-gaps file"
	}
	return v + ": not as listed or not every case was compared, see the report"
}

func (r *report) write(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(r.markdown()), 0o600)
}

func (r *report) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Compose corpus: %s\n\n", r.Set)
	fmt.Fprintf(&b, "docker compose %s against Dockmesh %s (host %s) on Docker %s, %s.\n\n", r.Compose, r.Dockmesh, r.Host, r.Docker, r.Started.Format(time.RFC3339))
	fmt.Fprintf(&b, "%s\n\n## Cases\n\n| Case | Status | Result |\n|---|---|---|\n", r.verdict())
	for _, c := range r.Cases {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", c.Name, c.Status, cell(c.summary()))
	}
	r.matrix(&b)
	b.WriteString("\n## Differences\n")
	for _, c := range r.Cases {
		if len(c.Diffs)+len(c.Stale) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n### %s\n\n%s\n\n", c.Name, c.About)
		if len(c.Diffs) > 0 {
			b.WriteString("| Object | Field | docker compose | Dockmesh | Class | Announced |\n|---|---|---|---|---|---|\n")
		}
		for _, d := range c.Diffs {
			class := d.Class
			if d.Class == gap && !d.Known {
				class = "**new gap**"
			}
			if d.Reason != "" {
				class += ": " + d.Reason
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", cell(d.Object), cell(d.Field), cell(d.Compose), cell(d.Dockmesh), cell(class), d.announcement())
		}
		for _, s := range c.Stale {
			fmt.Fprintf(&b, "\nListed, but no longer different: %s\n", s)
		}
	}
	return b.String()
}

// matrix writes case × field. Fields that are equal everywhere are only
// named, or the table gets too wide to read.
func (r *report) matrix(b *strings.Builder) {
	byField := map[string]map[string]string{}
	for _, c := range r.Cases {
		for _, f := range c.Fields {
			if byField[f.Field] == nil {
				byField[f.Field] = map[string]string{}
			}
			byField[f.Field][c.Name] = f.class()
		}
	}
	var same []string
	b.WriteString("\n## Fields with differences\n\nCases that don't set a field are left out: it does not apply there.\n\n| Field | Gap | Intended | Equal |\n|---|---|---|---|\n")
	for _, f := range slices.Sorted(maps.Keys(byField)) {
		by := map[string][]string{}
		for _, name := range slices.Sorted(maps.Keys(byField[f])) {
			by[byField[f][name]] = append(by[byField[f][name]], name)
		}
		if len(by[gap])+len(by[intended]) == 0 {
			same = append(same, fmt.Sprintf("%s (%d)", f, len(by[equal])))
			continue
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n", cell(f), strings.Join(by[gap], ", "), strings.Join(by[intended], ", "), strings.Join(by[equal], ", "))
	}
	fmt.Fprintf(b, "\nEqual in every case that sets them (number of cases): %s.\n", strings.Join(same, ", "))
}

func cell(s string) string {
	if len(s) > 300 {
		s = strings.ToValidUTF8(s[:300], "") + "…"
	}
	return strings.NewReplacer("|", "\\|", "\n", " ", "\r", " ", "<", "&lt;").Replace(cmp.Or(s, " "))
}

// announcement is "-" for a probe: it fails because of another gap.
func (d *diff) announcement() string {
	switch {
	case strings.HasPrefix(d.Field, "behaviour["):
		return "-"
	case d.Announced:
		return "yes"
	}
	return "no"
}
