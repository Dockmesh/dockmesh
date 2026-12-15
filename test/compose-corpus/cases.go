package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// testCase is one directory of a set: compose.yaml, case.yaml, an optional
// stack.env (deployed as .env) and any other files of the project.
type testCase struct {
	Name string `yaml:"-"`
	Dir  string `yaml:"-"`

	About string `yaml:"about"`
	// Timeout is how long the containers may take to get ready, and a
	// probe to succeed after docker compose. Default 60s.
	Timeout time.Duration `yaml:"timeout"`
	// Large cases need about 4 GB of memory; -skip-large leaves them out.
	Large bool `yaml:"large"`
	// Networks and Volumes exist before the deploy, for external: true.
	Networks []string `yaml:"networks"`
	Volumes  []string `yaml:"volumes"`
	Probes   []probe  `yaml:"probes"`

	compose string
	env     string
	files   []string
}

// probe checks the behaviour of a deployed case. It must succeed after
// docker compose deployed the case; otherwise it proves nothing.
type probe struct {
	Name string `yaml:"name"`
	// Exec runs a command in a service's container.
	Service string   `yaml:"service"`
	Exec    []string `yaml:"exec"`
	// Logs reads the service's log instead.
	Logs bool `yaml:"logs"`
	// HTTP requests a URL from the Docker host; redirects count as answers.
	HTTP   string `yaml:"http"`
	Status int    `yaml:"status"`
	// Match is a regular expression the output or body has to match.
	Match string `yaml:"match"`

	re *regexp.Regexp
}

const (
	composeFile = "compose.yaml"
	caseFile    = "case.yaml"
	envFile     = "stack.env"
)

var caseName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,38}[a-z0-9]$`)

func loadCases(dir, only string, skipLarge bool) ([]*testCase, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var want []string
	if only != "" {
		want = strings.Split(only, ",")
	}
	var out []*testCase
	for _, e := range entries {
		if !e.IsDir() || (want != nil && !slices.Contains(want, e.Name())) {
			continue
		}
		c, err := loadCase(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("case %s: %w", e.Name(), err)
		}
		if !c.Large || !skipLarge {
			out = append(out, c)
		}
	}
	for _, w := range want {
		if !slices.ContainsFunc(out, func(c *testCase) bool { return c.Name == w }) {
			return nil, fmt.Errorf("no case %q in %s", w, dir)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no cases in %s", dir)
	}
	return out, nil
}

func loadCase(dir string) (*testCase, error) {
	c := &testCase{Name: filepath.Base(dir), Dir: dir, Timeout: time.Minute}
	if !caseName.MatchString(c.Name) {
		return nil, fmt.Errorf("the name must match %s", caseName)
	}
	if err := readYAML(filepath.Join(dir, caseFile), c); err != nil {
		return nil, err
	}
	if c.About == "" {
		return nil, fmt.Errorf("%s: about is missing", caseFile)
	}
	if len(c.Probes) == 0 {
		return nil, fmt.Errorf("%s: a case needs at least one probe", caseFile)
	}
	for i := range c.Probes {
		if err := c.Probes[i].check(); err != nil {
			return nil, fmt.Errorf("probe %d: %w", i+1, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, composeFile))
	if err != nil {
		return nil, err
	}
	c.compose = string(b)
	if b, err = os.ReadFile(filepath.Join(dir, envFile)); err == nil {
		c.env = string(b)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return c, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel != composeFile && rel != caseFile && rel != envFile {
			c.files = append(c.files, rel)
		}
		return nil
	})
}

func (p *probe) check() error {
	kinds := 0
	for _, set := range []bool{len(p.Exec) > 0, p.Logs, p.HTTP != ""} {
		if set {
			kinds++
		}
	}
	switch {
	case p.Name == "":
		return errors.New("name is missing")
	case kinds != 1:
		return fmt.Errorf("%s: set exactly one of exec, logs and http", p.Name)
	case p.HTTP == "" && p.Service == "":
		return fmt.Errorf("%s: service is missing", p.Name)
	case p.Match == "" && p.Status == 0:
		return fmt.Errorf("%s: without match or status the probe proves nothing", p.Name)
	}
	var err error
	p.re, err = regexp.Compile(p.Match)
	return err
}

func readYAML(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	return nil
}

// writeFiles copies the case's extra files into dir.
func (c *testCase) writeFiles(dir string) error {
	for _, rel := range c.files {
		b, err := os.ReadFile(filepath.Join(c.Dir, rel))
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		// Containers read the files as other users.
		if err := os.WriteFile(dst, b, 0o644); err != nil { //nolint:gosec
			return err
		}
	}
	return nil
}
