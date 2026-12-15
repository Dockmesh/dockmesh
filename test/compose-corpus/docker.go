package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// helperImage empties directories that containers filled as root.
const helperImage = "busybox:1.38@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4"

// cleanEnv keeps the caller's variables out of compose interpolation.
func cleanEnv() []string {
	var env []string
	for _, k := range []string{"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY", "DOCKMESH_COMPOSE_ENGINE"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = cleanEnv()
	return cmd
}

// output runs cmd and returns its standard output; the error carries the
// end of standard error.
func output(cmd *exec.Cmd) (string, error) {
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%w: %s", err, tail(errOut.String(), 600))
	}
	return out.String(), nil
}

func docker(ctx context.Context, args ...string) (string, error) {
	return output(command(ctx, "docker", args...))
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "…" + strings.ToValidUTF8(s[len(s)-n:], "")
	}
	return s
}

func dockerVersion(ctx context.Context) string {
	v, err := docker(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(v)
}

// checkCompose makes sure the reference is the pinned version.
func checkCompose(ctx context.Context, o options) (string, error) {
	b, err := os.ReadFile(filepath.Join(o.root, "compose.version"))
	if err != nil {
		return "", err
	}
	want, _, _ := strings.Cut(string(b), " ")
	if o.compose == "" {
		return "", errors.New("set -compose to the docker compose binary (get-compose.sh downloads it)")
	}
	got, err := output(command(ctx, o.compose, "version", "--short"))
	if err != nil {
		return "", fmt.Errorf("%s version: %w", o.compose, err)
	}
	if got = strings.TrimPrefix(strings.TrimSpace(got), "v"); got != strings.TrimPrefix(want, "v") {
		return "", fmt.Errorf("%s is docker compose %s, the corpus is pinned to %s", o.compose, got, want)
	}
	return got, nil
}

// projectIDs lists what a project left on the host: containers, networks
// or volumes.
func projectIDs(ctx context.Context, kind, project string) ([]string, error) {
	args := map[string][]string{
		"container": {"ps", "-aq", "--no-trunc"},
		"network":   {"network", "ls", "-q", "--no-trunc"},
		"volume":    {"volume", "ls", "-q"},
	}[kind]
	out, err := docker(ctx, append(args, "--filter", "label=com.docker.compose.project="+project)...)
	return strings.Fields(out), err
}

func inspectProject(ctx context.Context, kind, project string) ([]map[string]any, error) {
	ids, err := projectIDs(ctx, kind, project)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	out, err := docker(ctx, append([]string{kind, "inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var objs []map[string]any
	dec := json.NewDecoder(strings.NewReader(out))
	dec.UseNumber()
	return objs, dec.Decode(&objs)
}

// dropContainers removes a project's containers at once, without waiting
// for the stop timeout, and their anonymous volumes, which deleting a stack
// in Dockmesh leaves behind.
func dropContainers(ctx context.Context, project string) {
	ids, err := projectIDs(ctx, "container", project)
	if err == nil && len(ids) > 0 {
		_, _ = docker(ctx, append([]string{"rm", "-fv"}, ids...)...)
	}
}

// sweepProject removes everything that still carries the project's label.
func sweepProject(ctx context.Context, project string) {
	rm := map[string][]string{"container": {"rm", "-fv"}, "network": {"network", "rm"}, "volume": {"volume", "rm", "-f"}}
	for _, kind := range []string{"container", "network", "volume"} {
		ids, err := projectIDs(ctx, kind, project)
		if err == nil && len(ids) > 0 {
			_, err = docker(ctx, append(rm[kind], ids...)...)
		}
		if err != nil {
			log.Printf("%s: remove %ss: %v", project, kind, err)
		}
	}
}

// removeTree deletes a directory, also files that containers wrote as root.
func removeTree(ctx context.Context, dir string) {
	if os.RemoveAll(dir) == nil {
		return
	}
	if _, err := docker(ctx, "run", "--rm", "--network", "none", "--mount", "type=bind,src="+dir+",dst=/work", helperImage,
		"find", "/work", "-xdev", "-mindepth", "1", "-delete"); err != nil {
		log.Printf("empty %s: %v", dir, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("remove %s: %v", dir, err)
	}
}

// imageCleaner removes the images of finished cases, for hosts whose disk
// doesn't hold a whole set. It keeps what was there before the run.
type imageCleaner struct {
	before map[string]bool
	uses   [][]string
}

var imageLine = regexp.MustCompile(`(?m)^\s+image: (\S+)`)

func newImageCleaner(ctx context.Context, cases []*testCase) *imageCleaner {
	ic := &imageCleaner{before: map[string]bool{}}
	for _, c := range cases {
		var refs []string
		for _, m := range imageLine.FindAllStringSubmatch(c.compose, -1) {
			refs = append(refs, m[1])
			if _, err := docker(ctx, "image", "inspect", "--format", "{{.Id}}", m[1]); err == nil {
				ic.before[m[1]] = true
			}
		}
		ic.uses = append(ic.uses, refs)
	}
	return ic
}

func (ic *imageCleaner) done(ctx context.Context, finished int) {
	if ic == nil {
		return
	}
	later := slices.Concat(ic.uses[finished+1:]...)
	for _, ref := range ic.uses[finished] {
		if !ic.before[ref] && !slices.Contains(later, ref) {
			_, _ = docker(ctx, "image", "rm", ref)
		}
	}
}
