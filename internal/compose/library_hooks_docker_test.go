//go:build dockertest

package compose

import (
	"testing"
)

// A service with hooks and a secret and a config without a file deploys on
// the compose engine, and a scale gives every new replica the same content
// and runs its post_start hook.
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
	proj := s.load(file, env)
	if _, err := s.svc.DeployProject(ctx, proj); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	s.wantNames("web-1", "web-2")
	if _, err := s.svc.ScaleService(ctx, proj, "web", 3); err != nil {
		t.Fatalf("scale: %v", err)
	}
	s.wantNames("web-1", "web-2", "web-3")
	s.wantInline()
}
