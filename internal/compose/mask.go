package compose

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/operations"
)

// maskedError is an error whose text has the stack's values replaced.
// errors.Is and errors.As still see the original.
type maskedError struct {
	text string
	err  error
}

func (e *maskedError) Error() string { return e.text }
func (e *maskedError) Unwrap() error { return e.err }

// maskValues hides the stack's values in err, which can quote what a hook
// or a healthcheck printed: the environment, and the content of secrets
// and configs without a file. more are further values to hide.
func maskValues(proj *composetypes.Project, err error, more ...string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	masked := maskText(text, operations.SecretForms(append(projectValues(proj), more...)...))
	if masked == text {
		return err
	}
	return &maskedError{text: masked, err: err}
}

// projectValues lists the values maskValues hides. The stack's name, its
// service names and their ports stay readable, as a message without them
// doesn't say what failed.
func projectValues(proj *composetypes.Project) []string {
	plain := map[string]bool{proj.Name: true}
	var vals []string
	env := func(m composetypes.MappingWithEquals) {
		for _, v := range m {
			if v != nil {
				vals = append(vals, *v)
			}
		}
	}
	for name, svc := range proj.Services {
		plain[name] = true
		for _, p := range svc.Ports {
			plain[p.Published] = true
			plain[strconv.FormatUint(uint64(p.Target), 10)] = true
		}
		env(svc.Environment)
		for _, h := range svc.PreStart {
			env(h.Environment)
		}
		for _, h := range svc.PostStart {
			env(h.Environment)
		}
		for _, h := range svc.PreStop {
			env(h.Environment)
		}
	}
	for _, v := range proj.Environment {
		vals = append(vals, v)
	}
	for _, s := range proj.Secrets {
		vals = append(vals, s.Content)
	}
	for _, c := range proj.Configs {
		vals = append(vals, c.Content)
	}
	kept := vals[:0]
	for _, v := range vals {
		if !plain[strings.TrimSpace(v)] {
			kept = append(kept, v)
		}
	}
	return kept
}

var (
	// hookOutput ends where the library puts a hook's output.
	hookOutput = regexp.MustCompile(`(?:hook exited with status|exited with code) -?\d+: `)
	// outputEnd is what follows output that was cut off.
	outputEnd = regexp.MustCompile(`(?: \(hook container [0-9a-f]+ retained for inspection\)|…)$`)
)

// minCut is how much of a cut value is worth hiding.
const minCut = 4

func maskText(text string, secrets []string) string {
	text = operations.MaskText(text, secrets)
	// The output is quoted up to a length, so a value can be cut at its
	// start or at the end of a line.
	if loc := hookOutput.FindStringIndex(text); loc != nil {
		text = text[:loc[1]] + maskCutStart(text[loc[1]:], secrets)
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		end := len(line)
		if loc := outputEnd.FindStringIndex(line); loc != nil {
			end = loc[0]
		}
		lines[i] = maskCutEnd(line[:end], secrets) + line[end:]
	}
	return strings.Join(lines, "\n")
}

func maskCutStart(s string, secrets []string) string {
	cut := 0
	for _, sec := range secrets {
		for n := min(len(sec)-1, len(s)); n >= minCut && n > cut; n-- {
			if s[:n] == sec[len(sec)-n:] {
				cut = n
			}
		}
	}
	if cut == 0 {
		return s
	}
	return operations.Masked + s[cut:]
}

func maskCutEnd(s string, secrets []string) string {
	cut := 0
	for _, sec := range secrets {
		for n := min(len(sec)-1, len(s)); n >= minCut && n > cut; n-- {
			if s[len(s)-n:] == sec[:n] {
				cut = n
			}
		}
	}
	if cut == 0 {
		return s
	}
	return s[:len(s)-cut] + operations.Masked
}

// oldEnv returns the environment of the containers a failed run was
// replacing: a pre_stop hook runs in the old one, whose values can differ
// from the stack's.
func (r *libraryRun) oldEnv(ctx context.Context) []string {
	hooks := false
	for _, svc := range r.proj.Services {
		hooks = hooks || len(svc.PreStop) > 0
	}
	if !hooks {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var out []string
	for id := range r.before {
		res, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil || res.Container.Config == nil {
			continue
		}
		for _, kv := range res.Container.Config.Env {
			_, v, _ := strings.Cut(kv, "=")
			out = append(out, v)
		}
	}
	return out
}
