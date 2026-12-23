//go:build dockertest

package compose

import (
	"strings"
	"testing"
)

// What a failing hook or healthcheck prints reaches the error without the
// stack's values.
func TestDockerFailingHookOutputIsMasked(t *testing.T) {
	const env = "DB_PASSWORD=hunter2-long\nTOKEN=s3cret-token\nDEBUG=true\n"
	const tail = `
    environment: {DB_PASSWORD: "${DB_PASSWORD}"}
    secrets: [token]
    configs: [{source: settings, target: /etc/settings.conf}]
secrets: {token: {environment: TOKEN}}
configs: {settings: {content: "inline-config-line"}}
`
	const service = "services:\n  web:\n    image: IMAGE\n    command: [\"sleep\", \"1000\"]\n"
	const leak = `echo pw $$DB_PASSWORD; cat /run/secrets/token /etc/settings.conf; echo; echo debug is true; exit 3`
	for name, part := range map[string]string{
		"post_start":  "    post_start: [{command: [sh, -c, '" + leak + "']}]",
		"pre_start":   "    pre_start: [{image: IMAGE, environment: {P: \"${DB_PASSWORD}\"}, command: [sh, -c, 'echo $$P; echo debug is true; exit 3']}]",
		"healthcheck": "    healthcheck: {test: [CMD-SHELL, '" + leak + "'], interval: 1s, retries: 1}",
	} {
		t.Run(name, func(t *testing.T) {
			s := newRealStack(t)
			_, err := s.svc.DeployProject(WithEngine(s.ctx, EngineCompose), s.load(service+part+tail, env))
			wantMasked(t, err)
		})
	}
	t.Run("scale", func(t *testing.T) {
		s := newRealStack(t)
		ctx := WithEngine(s.ctx, EngineCompose)
		if _, err := s.svc.DeployProject(ctx, s.load(service+tail, env)); err != nil {
			t.Fatal(err)
		}
		_, err := s.svc.ScaleService(ctx, s.load(service+"    post_start: [{command: [sh, -c, '"+leak+"']}]"+tail, env), "web", 2)
		wantMasked(t, err)
	})
	t.Run("pre_stop with the old value", func(t *testing.T) {
		s := newRealStack(t)
		ctx := WithEngine(s.ctx, EngineCompose)
		file := service + "    pre_stop: [{command: [sh, -c, 'echo $$DB_PASSWORD; echo debug is true; exit 3']}]" + tail
		if _, err := s.svc.DeployProject(ctx, s.load(file, env)); err != nil {
			t.Fatal(err)
		}
		_, err := s.svc.DeployProject(ctx, s.load(file, strings.Replace(env, "hunter2-long", "changed-value", 1)))
		wantMasked(t, err)
	})
}

func wantMasked(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	t.Log(err)
	for _, v := range []string{"hunter2-long", "s3cret-token", "inline-config-line", "changed-value"} {
		if strings.Contains(err.Error(), v) {
			t.Errorf("error shows %q: %v", v, err)
		}
	}
	if !strings.Contains(err.Error(), "********") || !strings.Contains(err.Error(), "debug is true") {
		t.Errorf("error lost the output: %v", err)
	}
}
