//go:build dockertest

package compose

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/client"
)

const hooked = `services:
  web:
    image: IMAGE
    command: ["sh", "-c", "touch /ok; sleep 1000"]
    stop_signal: KILL
    scale: 3
    environment:
      ROUND: "ROUND_VALUE"
    healthcheck: {test: ["CMD", "test", "-f", "/ok"], interval: 1s, retries: 2, start_period: 1s}
    pre_start:
      - image: IMAGE
        command: ["sh", "-c", "echo ran > /shared/hook"]
        volumes: [shared:/shared]
    post_start:
      - command: ["sh", "-c", "echo post > /tmp/post"]
    volumes: [shared:/shared]
    secrets: [token]
    configs:
      - source: settings
        target: /etc/settings.conf
secrets:
  token:
    environment: TOKEN
configs:
  settings:
    content: "mode=inline"
volumes:
  shared: {}
`

// load writes file into the stack folder and loads it like a host does.
func (s *realStack) load(file, env string) *composetypes.Project {
	s.t.Helper()
	ctx := WithEngine(s.ctx, EngineCompose)
	if err := os.WriteFile(filepath.Join(s.dir, "compose.yaml"), []byte(strings.ReplaceAll(file, "IMAGE", testImage)), 0o600); err != nil {
		s.t.Fatal(err)
	}
	proj, err := LoadProject(ctx, s.dir, s.name, env)
	if err != nil {
		s.t.Fatal(err)
	}
	return proj
}

// wantInline checks that every replica has the secret, the config and
// what its hooks wrote.
func (s *realStack) wantInline() {
	s.t.Helper()
	files := map[string]string{
		"/run/secrets/token": "s3cret",
		"/etc/settings.conf": "mode=inline",
		"/shared/hook":       "ran",
		"/tmp/post":          "post",
	}
	for name := range s.containers() {
		for path, want := range files {
			if got := s.exec(name, "cat", path); strings.TrimSpace(got) != want {
				s.t.Errorf("%s %s = %q, want %q", name, path, got, want)
			}
		}
	}
}

// A rolling update on the compose engine goes through the library, so a
// service with hooks and a secret and a config without a file is replaced
// replica by replica with all of them set up, and the next deploy keeps it.
func TestDockerRollingUpdateWithHooksAndInlineSecrets(t *testing.T) {
	s := newRealStack(t)
	ctx := WithEngine(s.ctx, EngineCompose)
	const env = "TOKEN=s3cret\n"
	if _, err := s.svc.DeployProject(ctx, s.load(strings.ReplaceAll(hooked, "ROUND_VALUE", "1"), env)); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	s.wantNames("web-1", "web-2", "web-3")
	before := s.ids()
	changed := strings.ReplaceAll(hooked, "ROUND_VALUE", "2")
	res, err := s.svc.RollingReplace(ctx, s.load(changed, env), "web", RollingOptions{})
	if err != nil {
		t.Fatalf("rolling update: %v", err)
	}
	if res.Updated != 3 || res.Failed != 0 {
		t.Errorf("result %+v, want 3 updated", res)
	}
	s.wantNames("web-1", "web-2", "web-3")
	s.wantLabels()
	s.wantInline()
	rolled := s.ids()
	for n := range before {
		if before[n] == rolled[n] {
			t.Errorf("%s was not replaced", n)
		}
		if got := s.exec(n, "sh", "-c", "echo $ROUND"); strings.TrimSpace(got) != "2" {
			t.Errorf("%s runs ROUND=%q, want 2", n, got)
		}
	}
	if _, err := s.svc.DeployProject(ctx, s.load(changed, env)); err != nil {
		t.Fatalf("deploy after: %v", err)
	}
	if !maps.Equal(s.ids(), rolled) {
		t.Error("the deploy after the rolling update replaced its containers")
	}
}

// A replica that doesn't become healthy stops the rollout there: the
// replicas after it keep running what they ran.
func TestDockerRollingUpdateStopsAtUnhealthy(t *testing.T) {
	s := newRealStack(t)
	ctx := WithEngine(s.ctx, EngineCompose)
	good := strings.ReplaceAll(scaled, "COMMAND", "touch /ok; sleep 1000")
	s.mustDeploy(EngineCompose, good)
	before := s.ids()
	bad := strings.ReplaceAll(scaled, "COMMAND", "sleep 1000")
	res, err := s.svc.RollingReplace(ctx, s.load(bad, ""), "web", RollingOptions{})
	if err == nil {
		t.Fatal("a rolling update to an unhealthy service succeeded")
	}
	if res == nil || res.Updated != 0 || res.Failed != 1 || res.Skipped != 2 {
		t.Errorf("result %+v, want 1 failed and 2 skipped", res)
	}
	after := s.ids()
	if after["web-1"] == before["web-1"] {
		t.Error("web-1 was not replaced")
	}
	for _, n := range []string{"web-2", "web-3"} {
		if after[n] != before[n] {
			t.Errorf("%s was replaced after the failure", n)
		}
	}
	s.wantLabels()
}

// An image update on the compose engine puts every replica on the new
// image one by one; when one fails, those already replaced go back.
func TestDockerReplaceServiceRollsBack(t *testing.T) {
	s := newRealStack(t)
	ctx := WithEngine(s.ctx, EngineCompose)
	file := `services:
  web:
    image: IMAGE
    command: ["sh", "-c", "touch /ok; sleep 1000"]
    stop_signal: KILL
    scale: 3
    healthcheck: {test: ["CMD", "sh", "-c", "test -f /ok && test ! -f /broken"], interval: 1s, retries: 2, start_period: 1s}
`
	s.mustDeploy(EngineCompose, file)
	proj := s.load(file, "")

	// An image that is the test image plus /broken, which fails the healthcheck.
	cs := s.containers()
	s.exec("web-1", "touch", "/broken")
	broken := "dockmesh-rollout-test:" + s.name
	if _, err := s.cli.ContainerCommit(s.ctx, cs["web-1"].ID, client.ContainerCommitOptions{Reference: broken}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.cli.ImageRemove(s.ctx, broken, client.ImageRemoveOptions{Force: true}) })
	s.exec("web-1", "rm", "/broken")

	res, err := s.svc.ReplaceService(ctx, proj, "web", broken, testImage)
	if err == nil {
		t.Fatal("an image update to a broken image succeeded")
	}
	if !res.RolledBack {
		t.Errorf("result %+v, want rolled back", res)
	}
	for n, c := range s.containers() {
		if c.Image != testImage {
			t.Errorf("%s runs %s, want %s", n, c.Image, testImage)
		}
	}
	s.wantNames("web-1", "web-2", "web-3")
	s.wantLabels()

	tagged := "dockmesh-rollout-test:ok-" + s.name
	if _, err := s.cli.ImageTag(s.ctx, client.ImageTagOptions{Source: testImage, Target: tagged}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.cli.ImageRemove(s.ctx, tagged, client.ImageRemoveOptions{}) })
	before := s.ids()
	if _, err := s.svc.ReplaceService(ctx, proj, "web", tagged, testImage); err != nil {
		t.Fatalf("image update: %v", err)
	}
	for n, c := range s.containers() {
		if c.Image != tagged || c.ID == before[n] {
			t.Errorf("%s runs %s (%s), want a new container on %s", n, c.Image, c.ID[:12], tagged)
		}
	}
	s.wantLabels()
}
