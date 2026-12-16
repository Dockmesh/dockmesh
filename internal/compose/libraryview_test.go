package compose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/sirupsen/logrus"
)

func replica(id, name string, labels map[string]string) container.Summary {
	l := map[string]string{LabelProject: "s", LabelService: "web", LabelManaged: "true"}
	maps.Copy(l, labels)
	maps.DeleteFunc(l, func(_, v string) bool { return v == "" })
	return container.Summary{ID: id, Names: []string{"/" + name}, Labels: l, State: container.StateRunning}
}

func hashed(number string) map[string]string {
	return map[string]string{composeapi.ConfigHashLabel: "h", composeapi.ContainerNumberLabel: number, composeapi.OneoffLabel: "False"}
}

// seen lists id:number, with ! for a container the library will replace.
func seen(cs []container.Summary) string {
	var out []string
	for _, c := range cs {
		mark := ""
		if c.Labels[composeapi.ConfigHashLabel] == outdatedHash {
			mark = "!"
		}
		out = append(out, fmt.Sprintf("%s:%s%s", c.ID, c.Labels[composeapi.ContainerNumberLabel], mark))
	}
	return strings.Join(out, " ")
}

func TestStackView(t *testing.T) {
	swapped := hashed("2")
	swapped[composeapi.ContainerReplaceLabel] = "web-2"
	tests := []struct {
		name string
		view stackView
		in   []container.Summary
		want string
	}{
		{"unchanged", stackView{}, []container.Summary{replica("a", "s-web-1", hashed("1")), replica("b", "s-web-2", hashed("2"))}, "a:1 b:2"},
		{"classic, adopting", stackView{adopt: true}, []container.Summary{replica("b", "s-web-2", nil), replica("a", "s-web-1", nil)}, "a:1! b:2!"},
		{"classic, not adopting", stackView{}, []container.Summary{replica("a", "s-web-1", nil)}, ""},
		{"not from Dockmesh", stackView{adopt: true}, []container.Summary{replica("a", "s-web-1", map[string]string{LabelManaged: ""})}, ""},
		{"created with docker compose", stackView{}, []container.Summary{replica("a", "s-web-1", map[string]string{LabelManaged: "", composeapi.ConfigHashLabel: "h", composeapi.ContainerNumberLabel: "1"})}, "a:1!"},
		{"container_name", stackView{adopt: true}, []container.Summary{replica("a", "own", nil)}, "a:1!"},
		{"same number", stackView{}, []container.Summary{replica("a", "s-web-1", hashed("1")), replica("b", "s-web-2", hashed("1")), replica("c", "s-web-3", hashed("1"))}, "a:1 b:2! c:3!"},
		{"two without a usable name", stackView{}, []container.Summary{replica("a", "own", hashed("1")), replica("b", "other", hashed("1"))}, "a:1 b:2!"},
		{"missing number", stackView{}, []container.Summary{replica("a", "s-web-1", hashed(""))}, "a:1!"},
		{"first replicas only", stackView{shown: map[string]int{"web": 1}}, []container.Summary{replica("b", "s-web-2", hashed("2")), replica("a", "s-web-1", hashed("1"))}, "a:1"},
		{"none shown", stackView{shown: map[string]int{"web": 0}}, []container.Summary{replica("a", "s-web-1", hashed("1"))}, ""},
		{"renew", stackView{renew: map[string]bool{"b": true}}, []container.Summary{replica("a", "s-web-1", hashed("1")), replica("b", "s-web-2", hashed("2"))}, "a:1 b:2!"},
		{"hook", stackView{adopt: true}, []container.Summary{replica("a", "s-web-1", hashed("1")), replica("h", "s-web-hook", map[string]string{composeapi.HookLabel: "pre_start", composeapi.HookIndexLabel: "0"})}, "a:1"},
		{"image with a hook label", stackView{adopt: true}, []container.Summary{replica("a", "s-web-1", map[string]string{composeapi.HookLabel: "x"})}, "a:1!"},
		{"replacement beside the old one", stackView{}, []container.Summary{replica("a", "s-web-2", hashed("2")), replica("b", "0123456789ab_s-web-2", swapped)}, "a:2"},
		{"replacement whose old one is gone", stackView{}, []container.Summary{replica("b", "0123456789ab_s-web-2", swapped)}, "b:2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.view.stack = "s"
			labels := make([]map[string]string, len(tt.in))
			for i, c := range tt.in {
				labels[i] = maps.Clone(c.Labels)
			}
			if got := seen(tt.view.containers(tt.in)); got != tt.want {
				t.Errorf("the library sees %q, want %q", got, tt.want)
			}
			for i, c := range tt.in {
				if !maps.Equal(c.Labels, labels[i]) {
					t.Errorf("the labels of %s were changed in place", c.ID)
				}
			}
		})
	}
}

type listClient struct {
	client.APIClient
	items []container.Summary
	asked []client.ContainerListOptions
}

func (c *listClient) ContainerList(_ context.Context, o client.ContainerListOptions) (client.ContainerListResult, error) {
	c.asked = append(c.asked, o)
	return client.ContainerListResult{Items: slices.Clone(c.items)}, nil
}

// The library takes every container with this label for a hook.
func TestHookLabelOfImageIsHidden(t *testing.T) {
	v := stackView{stack: "s", adopt: true}
	got := v.containers([]container.Summary{replica("a", "s-web-1", map[string]string{composeapi.HookLabel: "pre_start"})})
	if len(got) != 1 || got[0].Labels[composeapi.HookLabel] != "" {
		t.Errorf("the library sees %+v", got)
	}
}

func TestCreateOverridesHookLabelsOfImage(t *testing.T) {
	for _, hook := range []string{"", "pre_start"} {
		rec := &createRecorder{}
		v := &stackView{APIClient: rec, dependsOn: map[string]string{"web": "db:service_started:false"}}
		in := map[string]string{LabelService: "web"}
		if hook != "" {
			in[composeapi.HookLabel] = hook
		}
		sent := maps.Clone(in)
		if _, err := v.ContainerCreate(t.Context(), client.ContainerCreateOptions{Config: &container.Config{Labels: in}}); !errors.Is(err, errRecorded) {
			t.Fatal(err)
		}
		want := maps.Clone(sent)
		if hook == "" {
			want[composeapi.HookLabel], want[composeapi.HookIndexLabel], want[LabelDependsOn] = "", "", "db:service_started:false"
		}
		if got := rec.got.Config.Labels; !maps.Equal(got, want) || !maps.Equal(in, sent) {
			t.Errorf("hook %q: labels %v, want %v", hook, got, want)
		}
	}
}

func TestStackViewFilters(t *testing.T) {
	stopped := replica("b", "s-web-2", nil)
	stopped.State = container.StateExited
	docker := &listClient{items: []container.Summary{replica("a", "s-web-1", nil), stopped}}
	v := &stackView{APIClient: docker, stack: "s", adopt: true}
	list := func(all bool, labels ...string) string {
		f := client.Filters{}.Add("label", LabelProject+"=s")
		for _, l := range labels {
			f.Add("label", l)
		}
		res, err := v.ContainerList(t.Context(), client.ContainerListOptions{All: all, Filters: f})
		if err != nil {
			t.Fatal(err)
		}
		return seen(res.Items)
	}
	hash := composeapi.ConfigHashLabel
	for _, tt := range []struct {
		all    bool
		labels []string
		want   string
	}{
		{true, []string{hash}, "a:1! b:2!"},
		{false, []string{hash}, "a:1!"},
		{true, []string{hash, composeapi.OneoffLabel + "=False"}, "a:1! b:2!"},
		{true, []string{hash, composeapi.OneoffLabel + "=True"}, ""},
		{true, []string{hash, composeapi.ContainerNumberLabel + "=2"}, "b:2!"},
		{true, []string{hash, LabelService + "=db"}, ""},
	} {
		if got := list(tt.all, tt.labels...); got != tt.want {
			t.Errorf("all=%v %v: %q, want %q", tt.all, tt.labels, got, tt.want)
		}
	}
	docker.asked = nil
	list(true, composeapi.HookLabel+"=pre_start")
	if len(docker.asked) != 1 || !docker.asked[0].Filters["label"][composeapi.HookLabel+"=pre_start"] {
		t.Errorf("a list without the hash must reach Docker as it is: %+v", docker.asked)
	}
}

func TestInterruptedLibrarySwap(t *testing.T) {
	label := func(extra map[string]string) map[string]string {
		l := hashed("1")
		l[composeapi.ContainerReplaceLabel] = "web-1"
		maps.Copy(l, extra)
		return l
	}
	created := func(c container.Summary) container.Summary { c.State = container.StateCreated; return c }
	tests := []struct {
		name string
		c    container.Summary
		want bool
	}{
		{"temporary name", replica("a", "0123456789ab_s-web-1", label(nil)), true},
		{"final name, never started", created(replica("a", "s-web-1", label(nil))), true},
		{"final name, running", replica("a", "s-web-1", label(nil)), false},
		{"first create, never started", created(replica("a", "s-web-1", hashed("1"))), false},
		{"of docker compose itself", replica("a", "0123456789ab_s-web-1", label(map[string]string{LabelManaged: ""})), false},
		{"own name that looks temporary", replica("a", "0123456789ab_s-web-1", hashed("1")), false},
	}
	for _, tt := range tests {
		if got := Interrupted(tt.c); got != tt.want {
			t.Errorf("%s: interrupted = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestLibraryLogGoesToOneRunOnly(t *testing.T) {
	logged := func(text, function string) {
		if err := libraryLog.Fire(&logrus.Entry{Message: text, Caller: &runtime.Frame{Function: function}}); err != nil {
			t.Fatal(err)
		}
	}
	const library = libraryModule + "pkg/compose.warn"
	a, b := &libraryEvents{stack: "a"}, &libraryEvents{stack: "b"}
	doneA := libraryLog.attach(a)
	logged("about a", library)
	logged("from another module", "github.com/compose-spec/compose-go/v2/template.Substitute")
	doneB := libraryLog.attach(b)
	logged("about one of them", library)
	doneA()
	logged("about b", library)
	doneB()
	if got := a.warnings(); !slices.Equal(got, []string{"about a"}) {
		t.Errorf("a got %v", got)
	}
	if got := b.warnings(); !slices.Equal(got, []string{"about b"}) {
		t.Errorf("b got %v", got)
	}
}

// Loading a stack logs the names of unset variables. In a password with a
// bare $ they are a part of it, which no other stack's deploy may show.
func TestLoadOfOtherStackIsNotReported(t *testing.T) {
	run := &libraryEvents{stack: "a"}
	defer libraryLog.attach(run)()
	project(t, "services: {db: {image: x, environment: {PASSWORD: 'pre$uperSecret99'}}}\n")
	if got := run.warnings(); len(got) != 0 {
		t.Errorf("the deploy of a shows %v", got)
	}
}

func TestComposeEngineWarnings(t *testing.T) {
	proj := project(t, `services:
  web:
    image: app
    mem_limit: 1g
    scale: 2
    deploy: {replicas: 2, placement: {constraints: [node.role == manager]}}
jobs: {nightly: {image: app, triggers: {manual: true}}}
`)
	var got []string
	for _, w := range ComposeWarnings(proj, EngineCompose) {
		got = append(got, w.Service+":"+w.Key)
	}
	if want := []string{":jobs.nightly", "web:deploy.placement"}; !slices.Equal(got, want) {
		t.Errorf("warnings %v, want %v", got, want)
	}
}
