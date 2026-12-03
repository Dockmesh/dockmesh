package compose

import (
	"fmt"
	"strings"
	"testing"
)

func TestSwarmNameWarnings(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  []string // a part of each warning, in order
	}{
		{"plain", []string{"services:\n  a:\n    image: x\n    labels: {app: a}\nnetworks:\n  back:\n"}, nil},
		{"label map", []string{"services:\n  a:\n    labels:\n      com.docker.stack.namespace: web\n"}, []string{`service "a": label "com.docker.stack.namespace"`}},
		{"label list", []string{"services:\n  a:\n    labels: [\"com.docker.stack.namespace=web\", app=a]\n"}, []string{`service "a"`}},
		{"network and volume labels", []string{"networks:\n  n:\n    labels: {com.docker.stack.image: x}\nvolumes:\n  v:\n    labels: {com.docker.stack.namespace: x}\n"},
			[]string{`network "n": label`, `volume "v": label`}},
		{"overlay", []string{"networks:\n  default:\n    driver: overlay\n"}, []string{`"web_default"`}},
		{"named overlay", []string{"networks:\n  n:\n    driver: overlay\n    name: shared\n"}, []string{`"shared"`}},
		{"external is not created", []string{"networks:\n  n:\n    external: true\n    driver: overlay\n    labels: {com.docker.stack.namespace: x}\n"}, nil},
		{"override repeats it", []string{"networks:\n  n:\n    driver: overlay\n", "networks:\n  n:\n    driver: overlay\n"}, []string{`"web_n"`}},
		{"broken file", []string{"services: [", "networks:\n  n:\n    driver: overlay\n"}, []string{`"web_n"`}},
		{"odd shapes", []string{"services: x\nnetworks:\n  - n\nvolumes:\n  v: 1\n", "services:\n  a:\n    labels: 3\n", ""}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SwarmNameWarnings("web", tc.files)
			if len(got) != len(tc.want) {
				t.Fatalf("got %q", got)
			}
			for i := range got {
				if !strings.Contains(got[i], tc.want[i]) {
					t.Errorf("warning %d is %q, want it to contain %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// Aliases let a small file repeat large labels or a long name many times.
func TestSwarmNameWarningsBounded(t *testing.T) {
	var labels strings.Builder
	labels.WriteString("x-l: &l\n")
	for i := range 2000 {
		fmt.Fprintf(&labels, "  com.docker.stack.%d: x\n", i)
	}
	labels.WriteString("services:\n")
	for i := range 90 {
		fmt.Fprintf(&labels, "  s%d:\n    labels: *l\n", i)
	}
	var nets strings.Builder
	fmt.Fprintf(&nets, "x-n: &n {driver: overlay, name: %s}\nnetworks:\n", strings.Repeat("a", 50_000))
	for i := range 5000 {
		fmt.Fprintf(&nets, "  n%d: *n\n", i)
	}
	for name, file := range map[string]string{"labels": labels.String(), "networks": nets.String()} {
		got := SwarmNameWarnings("web", []string{file})
		if len(got) != maxSwarmNameWarnings {
			t.Errorf("%s: %d warnings", name, len(got))
		}
		for _, w := range got {
			if len(w) > 400 {
				t.Errorf("%s: a warning has %d bytes", name, len(w))
			}
		}
	}
}
