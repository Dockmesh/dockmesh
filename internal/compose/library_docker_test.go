//go:build dockertest

// Tests of the compose engine against a real Docker. They need a daemon and
// the busybox image: go test -tags dockertest ./internal/compose/

package compose

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	composeapi "github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
)

const testImage = "busybox:1.38@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4"

type realStack struct {
	t    *testing.T
	ctx  context.Context
	cli  *client.Client
	svc  *Service
	name string
	dir  string
}

func newRealStack(t *testing.T) *realStack {
	t.Helper()
	ctx := t.Context()
	d, err := docker.New(ctx)
	if err != nil {
		t.Fatalf("docker: %v", err)
	}
	s := &realStack{t: t, ctx: ctx, cli: d.Raw(), svc: NewService(d, nil), dir: t.TempDir(),
		name: "dmtest-" + strings.ToLower(strings.NewReplacer("/", "-", "_", "-", ",", "").Replace(t.Name()))}
	s.clean()
	t.Cleanup(s.clean)
	return s
}

func (s *realStack) clean() {
	ctx := context.Background()
	f := client.Filters{}.Add("label", LabelProject+"="+s.name)
	cs, err := s.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
	if err != nil {
		s.t.Fatal(err)
	}
	for _, c := range cs.Items {
		_, _ = s.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	ns, _ := s.cli.NetworkList(ctx, client.NetworkListOptions{Filters: f})
	for _, n := range ns.Items {
		_, _ = s.cli.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{})
	}
	vs, _ := s.cli.VolumeList(ctx, client.VolumeListOptions{Filters: f})
	for _, v := range vs.Items {
		_, _ = s.cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true})
	}
}

func (s *realStack) deploy(e Engine, yaml string) (*DeployResult, error) {
	return s.deployCtx(WithEngine(s.ctx, e), yaml)
}

func (s *realStack) deployCtx(ctx context.Context, yaml string) (*DeployResult, error) {
	s.t.Helper()
	yaml = strings.ReplaceAll(yaml, "IMAGE", testImage)
	if err := os.WriteFile(filepath.Join(s.dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		s.t.Fatal(err)
	}
	proj, err := LoadProject(ctx, s.dir, s.name, "")
	if err != nil {
		s.t.Fatal(err)
	}
	return s.svc.DeployProject(ctx, proj)
}

func (s *realStack) mustDeploy(e Engine, yaml string) *DeployResult {
	s.t.Helper()
	res, err := s.deploy(e, yaml)
	if err != nil {
		s.t.Fatalf("%s deploy: %v", e, err)
	}
	return res
}

// mustDeployKept deploys with the compose engine as the server does for a
// stack it recorded as adopted from classic.
func (s *realStack) mustDeployKept(yaml string) *DeployResult {
	s.t.Helper()
	res, err := s.deployCtx(WithKeptReplicas(WithEngine(s.ctx, EngineCompose), true), yaml)
	if err != nil {
		s.t.Fatalf("compose deploy: %v", err)
	}
	return res
}

// containers returns the stack's containers by name.
func (s *realStack) containers() map[string]container.Summary {
	s.t.Helper()
	list, err := listProjectContainers(s.ctx, s.cli, s.name)
	if err != nil {
		s.t.Fatal(err)
	}
	out := map[string]container.Summary{}
	for _, c := range list {
		out[strings.TrimPrefix(containerName(c), s.name+"-")] = c
	}
	return out
}

func (s *realStack) ids() map[string]string {
	out := map[string]string{}
	for n, c := range s.containers() {
		out[n] = c.ID
	}
	return out
}

func (s *realStack) wantNames(want ...string) {
	s.t.Helper()
	got := slices.Sorted(maps.Keys(s.containers()))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		s.t.Fatalf("containers %v, want %v", got, want)
	}
	for n, c := range s.containers() {
		if c.State != container.StateRunning {
			s.t.Errorf("%s is %s", n, c.State)
		}
	}
}

// wantLabels checks that each replica has the number its name says.
func (s *realStack) wantLabels() {
	s.t.Helper()
	for n, c := range s.containers() {
		if c.Labels[composeapi.ConfigHashLabel] == "" {
			s.t.Errorf("%s has no config hash", n)
		}
		want := "1"
		if i := strings.LastIndex(n, "-"); i >= 0 {
			if _, err := strconv.Atoi(n[i+1:]); err == nil {
				want = n[i+1:]
			}
		}
		if got := c.Labels[composeapi.ContainerNumberLabel]; got != want {
			s.t.Errorf("%s has number %q, want %s", n, got, want)
		}
	}
}

func (s *realStack) exec(name string, cmd ...string) string {
	s.t.Helper()
	c, ok := s.containers()[name]
	if !ok {
		s.t.Fatalf("no container %s", name)
	}
	ex, err := s.cli.ExecCreate(s.ctx, c.ID, client.ExecCreateOptions{Cmd: cmd, AttachStdout: true, TTY: true})
	if err != nil {
		s.t.Fatal(err)
	}
	at, err := s.cli.ExecAttach(s.ctx, ex.ID, client.ExecAttachOptions{TTY: true})
	if err != nil {
		s.t.Fatal(err)
	}
	defer at.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := at.Reader.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return strings.TrimSpace(b.String())
		}
	}
}

// scale changes the service web.
func (s *realStack) scale(e Engine, n int) {
	s.t.Helper()
	ctx := WithEngine(s.ctx, e)
	proj, err := LoadProject(ctx, s.dir, s.name, "")
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.svc.ScaleService(ctx, proj, "web", n); err != nil {
		s.t.Fatalf("%s scale: %v", e, err)
	}
}

const threeServices = `
services:
  db:
    image: IMAGE
    command: sleep 1000
    stop_signal: KILL
    volumes: ["named:/named", "/anon"]
    networks: [back]
  named:
    image: IMAGE
    container_name: dmtest-own-name
    command: sleep 1000
    stop_signal: KILL
    networks: [back, front]
    depends_on: [db]
  web:
    image: IMAGE
    command: sleep 1000
    stop_signal: KILL
    environment: {MARK: "MARKVALUE"}
    networks: [front]
volumes: {named: {}}
networks: {back: {}, front: {}}
`

func TestDockerAdoptAndBack(t *testing.T) {
	s := newRealStack(t)
	file := threeServices
	s.mustDeploy(EngineClassic, file)
	s.scale(EngineClassic, 3)
	names := []string{"db-1", "dmtest-own-name", "web-1", "web-2", "web-3"}
	s.wantNames(names...)
	s.exec("db-1", "sh", "-c", "echo a > /named/f; echo b > /anon/f")
	data := func(when string) {
		t.Helper()
		if got := s.exec("db-1", "cat", "/named/f", "/anon/f"); strings.Join(strings.Fields(got), "") != "ab" {
			t.Fatalf("%s: data is %q", when, got)
		}
	}
	nets := func() []string {
		res, err := s.cli.NetworkList(s.ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("label", LabelProject+"="+s.name)})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, n := range res.Items {
			ids = append(ids, n.ID)
		}
		slices.Sort(ids)
		return ids
	}
	netsBefore := nets()

	classic := s.ids()
	s.mustDeployKept(file)
	s.wantNames(names...)
	s.wantLabels()
	data("adopted")
	if !slices.Equal(nets(), netsBefore) {
		t.Error("the networks were created again")
	}
	adopted := s.ids()
	for n := range classic {
		if classic[n] == adopted[n] {
			t.Errorf("%s was not replaced by the adoption", n)
		}
	}

	s.mustDeployKept(file)
	if got := s.ids(); !maps.Equal(got, adopted) {
		t.Errorf("an unchanged stack was replaced: %v, was %v", got, adopted)
	}

	file = strings.ReplaceAll(file, "MARKVALUE", "changed")
	s.mustDeployKept(file)
	s.wantNames(names...)
	s.wantLabels()
	for n, id := range s.ids() {
		if changed := strings.HasPrefix(n, "web-"); changed == (id == adopted[n]) {
			t.Errorf("%s: replaced %v, want %v", n, !changed, changed)
		}
	}

	before := s.ids()
	if _, err := s.deployCtx(WithRecreate(WithKeptReplicas(WithEngine(s.ctx, EngineCompose), true)), file); err != nil {
		t.Fatal(err)
	}
	s.wantNames(names...)
	data("recreated")
	for n, id := range s.ids() {
		if id == before[n] {
			t.Errorf("%s was not recreated", n)
		}
	}

	s.mustDeploy(EngineClassic, file)
	s.wantNames(names...)
	data("back on classic")
	s.mustDeployKept(file)
	s.wantNames(names...)
	s.wantLabels()
	data("adopted again")

	if err := s.svc.Stop(WithEngine(s.ctx, EngineCompose), s.name); err != nil {
		t.Fatal(err)
	}
	if got := s.containers(); len(got) != 0 {
		t.Errorf("left after stop: %v", got)
	}
	if got := nets(); len(got) != 0 {
		t.Errorf("networks left after stop: %v", got)
	}
}

const scaled = `
services:
  web:
    image: IMAGE
    command: sh -c "COMMAND"
    stop_signal: KILL
    scale: 3
    healthcheck: {test: ["CMD", "test", "-f", "/ok"], interval: 1s, retries: 2, start_period: 1s}
`

func TestDockerReplicasOneByOne(t *testing.T) {
	for _, from := range []Engine{EngineClassic, EngineCompose} {
		t.Run(string(from), func(t *testing.T) {
			s := newRealStack(t)
			good := strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000")
			s.mustDeploy(from, good)
			s.scale(from, 3)
			s.wantNames("web-1", "web-2", "web-3")
			before := s.ids()

			_, err := s.deploy(EngineCompose, strings.ReplaceAll(scaled, "COMMAND", "sleep 1000"))
			if err == nil || !strings.Contains(err.Error(), "did not become ready") {
				t.Fatalf("deploy of an unhealthy version: %v", err)
			}
			s.wantNames("web-1", "web-2", "web-3")
			after := s.ids()
			if after["web-1"] == before["web-1"] || after["web-2"] != before["web-2"] || after["web-3"] != before["web-3"] {
				t.Errorf("only web-1 should be new: %v, was %v", after, before)
			}

			s.mustDeploy(EngineCompose, strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 999"))
			s.wantNames("web-1", "web-2", "web-3")
			s.wantLabels()
			for n, id := range s.ids() {
				if id == after[n] {
					t.Errorf("%s was not replaced", n)
				}
			}
		})
	}
}

func TestDockerScaleWithLibrary(t *testing.T) {
	s := newRealStack(t)
	file := strings.ReplaceAll(strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000"), "scale: 3", "scale: 2")
	s.mustDeploy(EngineCompose, file)
	s.wantNames("web-1", "web-2")
	before := s.ids()
	s.scale(EngineCompose, 4)
	s.wantNames("web-1", "web-2", "web-3", "web-4")
	s.wantLabels()
	if got := s.ids(); got["web-1"] != before["web-1"] || got["web-2"] != before["web-2"] {
		t.Error("scaling replaced running replicas")
	}
	s.scale(EngineCompose, 1)
	s.wantNames("web-1")
}

// A stack created on the compose engine follows scale like docker compose;
// one adopted from classic keeps its number until it is let follow the
// file.
func TestDockerReplicasFromFile(t *testing.T) {
	file := func(n int) string {
		return strings.ReplaceAll(strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000"), "scale: 3", "scale: "+strconv.Itoa(n))
	}
	t.Run("created on compose", func(t *testing.T) {
		s := newRealStack(t)
		s.mustDeploy(EngineCompose, file(2))
		s.wantNames("web-1", "web-2")
		res := s.mustDeploy(EngineCompose, file(3))
		s.wantNames("web-1", "web-2", "web-3")
		if len(res.ReplicasIgnored) != 0 || res.AdoptedFromClassic {
			t.Errorf("ignored %v, adopted %v", res.ReplicasIgnored, res.AdoptedFromClassic)
		}
		s.scale(EngineCompose, 4)
		s.wantNames("web-1", "web-2", "web-3", "web-4")
		s.mustDeploy(EngineCompose, file(3))
		s.wantNames("web-1", "web-2", "web-3")
	})
	t.Run("adopted from classic", func(t *testing.T) {
		s := newRealStack(t)
		s.mustDeploy(EngineClassic, file(2))
		s.scale(EngineClassic, 3)
		s.wantNames("web-1", "web-2", "web-3")
		res := s.mustDeploy(EngineCompose, file(2))
		s.wantNames("web-1", "web-2", "web-3")
		if !res.AdoptedFromClassic || !slices.Equal(res.ReplicasIgnored, []string{"web"}) {
			t.Errorf("adoption: adopted %v, ignored %v", res.AdoptedFromClassic, res.ReplicasIgnored)
		}
		kept := WithKeptReplicas(WithEngine(s.ctx, EngineCompose), true)
		if _, err := s.deployCtx(kept, file(4)); err != nil {
			t.Fatal(err)
		}
		s.wantNames("web-1", "web-2", "web-3")

		following := WithKeptReplicas(WithEngine(s.ctx, EngineCompose), false)
		if _, err := s.deployCtx(following, file(2)); err != nil {
			t.Fatal(err)
		}
		s.wantNames("web-1", "web-2")
		if _, err := s.deployCtx(following, file(3)); err != nil {
			t.Fatal(err)
		}
		s.wantNames("web-1", "web-2", "web-3")
	})
}

// A deploy that died halfway leaves wrong numbers, replacements under their
// temporary name and stopped containers behind.
func TestDockerRepairHalfReplaced(t *testing.T) {
	file := strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000")
	recreate := func(s *realStack, name string, change func(*container.Config), newName string) string {
		s.t.Helper()
		old := s.containers()[name]
		res, err := s.cli.ContainerInspect(s.ctx, old.ID, client.ContainerInspectOptions{})
		if err != nil {
			s.t.Fatal(err)
		}
		cfg := *res.Container.Config
		cfg.Labels = maps.Clone(cfg.Labels)
		change(&cfg)
		if newName == "" {
			if _, err := s.cli.ContainerRemove(s.ctx, old.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
				s.t.Fatal(err)
			}
			newName = s.name + "-" + name
		}
		c, err := s.cli.ContainerCreate(s.ctx, client.ContainerCreateOptions{Name: newName, Config: &cfg, HostConfig: res.Container.HostConfig})
		if err != nil {
			s.t.Fatal(err)
		}
		return c.ID
	}
	check := func(s *realStack) {
		s.t.Helper()
		s.mustDeploy(EngineCompose, file)
		s.wantNames("web-1", "web-2", "web-3")
		s.wantLabels()
	}

	t.Run("same number three times", func(t *testing.T) {
		s := newRealStack(t)
		s.mustDeploy(EngineCompose, file)
		for _, n := range []string{"web-2", "web-3"} {
			id := recreate(s, n, func(c *container.Config) { c.Labels[composeapi.ContainerNumberLabel] = "1" }, "")
			if _, err := s.cli.ContainerStart(s.ctx, id, client.ContainerStartOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		check(s)
	})
	for _, oldGone := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement not renamed, old gone %v", oldGone), func(t *testing.T) {
			s := newRealStack(t)
			s.mustDeploy(EngineCompose, file)
			old := s.containers()["web-2"]
			recreate(s, "web-2", func(c *container.Config) { c.Labels[composeapi.ContainerReplaceLabel] = "web-2" },
				old.ID[:12]+"_"+s.name+"-web-2")
			if _, err := s.cli.ContainerStop(s.ctx, old.ID, client.ContainerStopOptions{}); err != nil {
				t.Fatal(err)
			}
			if oldGone {
				if _, err := s.cli.ContainerRemove(s.ctx, old.ID, client.ContainerRemoveOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			swaps, err := s.svc.ResolveInterrupted(s.ctx, s.name)
			if err != nil {
				t.Fatal(err)
			}
			want := SwapUndone
			if oldGone {
				want = SwapFinished
			}
			if len(swaps) != 1 || swaps[0].Outcome != want || swaps[0].Error != "" {
				t.Fatalf("resolved %+v, want one %s", swaps, want)
			}
			s.wantNames("web-1", "web-2", "web-3")
			check(s)
		})
	}
	t.Run("replacement never started", func(t *testing.T) {
		s := newRealStack(t)
		s.mustDeploy(EngineCompose, file)
		recreate(s, "web-2", func(c *container.Config) { c.Labels[composeapi.ContainerReplaceLabel] = "web-2" }, "")
		if swaps, err := s.svc.ResolveInterrupted(s.ctx, s.name); err != nil || len(swaps) != 1 || swaps[0].Outcome != SwapFinished {
			t.Fatalf("resolved %+v, %v", swaps, err)
		}
		s.wantNames("web-1", "web-2", "web-3")
	})
}

// A deploy that fails or is cancelled while it replaces containers must not
// leave a service down.
func TestDockerFailedRunKeepsServicesUp(t *testing.T) {
	file := `
services:
  a:
    image: IMAGE
    command: sleep 1000
    stop_signal: KILL
    environment: {MARK: "MARKVALUE"}
  b:
    image: IMAGE
    command: sleep 1000
    stop_signal: KILL
    environment: {MARK: "MARKVALUE"}
`
	t.Run("start fails", func(t *testing.T) {
		s := newRealStack(t)
		s.mustDeploy(EngineCompose, file)
		broken := strings.ReplaceAll(strings.Replace(file, "command: sleep 1000", "command: /no-such-program", 1), "MARKVALUE", "x")
		if _, err := s.deploy(EngineCompose, broken); err == nil {
			t.Fatal("deployed a program that doesn't exist")
		}
		if c := s.containers()["b-1"]; c.State != container.StateRunning {
			t.Errorf("b is %s after a failed start of a", c.State)
		}
		s.mustDeploy(EngineCompose, file)
		s.wantNames("a-1", "b-1")
	})
	t.Run("cancelled", func(t *testing.T) {
		s := newRealStack(t)
		slow := strings.ReplaceAll(file, "stop_signal: KILL", "stop_grace_period: 3s")
		s.mustDeploy(EngineCompose, slow)
		ctx, cancel := context.WithCancel(WithEngine(s.ctx, EngineCompose))
		time.AfterFunc(1500*time.Millisecond, cancel)
		if _, err := s.deployCtx(ctx, strings.ReplaceAll(slow, "MARKVALUE", "x")); err == nil {
			t.Fatal("the cancelled deploy succeeded")
		}
		s.wantNames("a-1", "b-1")
		s.mustDeploy(EngineCompose, slow)
		s.wantNames("a-1", "b-1")
		s.wantLabels()
	})
}

func TestDockerWarningOfLibraryIsReported(t *testing.T) {
	s := newRealStack(t)
	res, err := s.deploy(EngineCompose, `
services:
  web: {image: IMAGE, command: sleep 1000, stop_signal: KILL, secrets: [{source: s, uid: "1"}]}
secrets: {s: {file: /etc/hostname}}
`)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "uid") }) {
		t.Errorf("warnings %q", res.Warnings)
	}
}

func TestDockerChangedNetworkOfScaledService(t *testing.T) {
	s := newRealStack(t)
	file := strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000") + "networks: {default: {driver_opts: {com.docker.network.bridge.enable_icc: \"ICC\"}}}\n"
	s.mustDeploy(EngineCompose, strings.ReplaceAll(file, "ICC", "true"))
	s.mustDeploy(EngineCompose, strings.ReplaceAll(file, "ICC", "false"))
	s.wantNames("web-1", "web-2", "web-3")
	res, err := s.cli.NetworkInspect(s.ctx, s.name+"_default", client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Network.Options["com.docker.network.bridge.enable_icc"]; got != "false" {
		t.Errorf("network option is %q", got)
	}
}

func TestDockerRollingUpdateThenDeploy(t *testing.T) {
	for _, order := range []UpdateOrder{OrderStopFirst, OrderStartFirst} {
		t.Run(string(order), func(t *testing.T) {
			s := newRealStack(t)
			file := strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000")
			s.mustDeploy(EngineCompose, file)
			before := s.ids()
			ctx := WithEngine(s.ctx, EngineCompose)
			changed := strings.ReplaceAll(strings.ReplaceAll(file, "sleep 1000", "sleep 999"), "IMAGE", testImage)
			if err := os.WriteFile(filepath.Join(s.dir, "compose.yaml"), []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
			proj, err := LoadProject(ctx, s.dir, s.name, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.svc.RollingReplace(ctx, proj, "web", RollingOptions{Order: order}); err != nil {
				t.Fatal(err)
			}
			s.wantNames("web-1", "web-2", "web-3")
			s.wantLabels()
			rolled := s.ids()
			for n := range before {
				if before[n] == rolled[n] {
					t.Errorf("%s was not replaced", n)
				}
			}
			s.mustDeploy(EngineCompose, changed)
			if !maps.Equal(s.ids(), rolled) {
				t.Error("the deploy after a rolling update replaced its containers")
			}
		})
	}
}
