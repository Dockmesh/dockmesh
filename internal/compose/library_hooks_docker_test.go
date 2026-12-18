//go:build dockertest

package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A service with pre_start and post_start hooks and a secret and a config without a file
// deploys on the compose engine as with docker compose, and a scale gives
// every new replica the same content and runs its post_start hook.
func TestDockerHooksAndInlineSecretsScale(t *testing.T) {
	s := newRealStack(t)
	const file = `services:
  web:
    image: IMAGE
    command: ["sh", "-c", "sleep 1000"]
    scale: 2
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
	const env = "TOKEN=s3cret\n"
	ctx := WithEngine(s.ctx, EngineCompose)
	if err := os.WriteFile(filepath.Join(s.dir, "compose.yaml"), []byte(strings.ReplaceAll(file, "IMAGE", testImage)), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(ctx, s.dir, s.name, env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.DeployProject(ctx, proj); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	s.wantNames("web-1", "web-2")
	if _, err := s.svc.ScaleService(ctx, proj, "web", 3); err != nil {
		t.Fatalf("scale: %v", err)
	}
	s.wantNames("web-1", "web-2", "web-3")
	for name := range s.containers() {
		for path, want := range map[string]string{"/run/secrets/token": "s3cret", "/etc/settings.conf": "mode=inline", "/shared/hook": "ran", "/tmp/post": "post"} {
			if got := s.exec(name, "cat", path); strings.TrimSpace(got) != want {
				t.Errorf("%s %s = %q, want %q", name, path, got, want)
			}
		}
	}
}
