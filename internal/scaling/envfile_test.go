package scaling

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

type envFileTarget struct {
	fakeTarget
	files map[string][]byte
}

func (f *envFileTarget) Scale(ctx context.Context, composeYAML, env string, n int) (*compose.ScaleResult, error) {
	f.files = compose.StackFilesOf(ctx)
	return f.fakeTarget.Scale(ctx, composeYAML, env, n)
}

// New replicas get the confirmed env_file; without it the stack pauses
// instead of starting containers that miss its variables.
func TestScaleWithOptionalEnvFile(t *testing.T) {
	ctx := t.Context()
	m, _, dir, database := scalingEnvDB(t)
	if _, err := m.Update("app", "services: {web: {image: x, env_file: [{path: opt.env, required: false}]}}\n", ""); err != nil {
		t.Fatal(err)
	}
	saveMeta(t, m, dir, validRules)
	outside(t, dir, "opt.env", "AUTH=on\n")
	if err := m.RecordEnvFile("app", "opt.env", []byte("AUTH=on\n")); err != nil {
		t.Fatal(err)
	}
	deployments := stacks.NewDeploymentStore(database)
	if err := deployments.Set(ctx, "app", "agent-1", "deployed"); err != nil {
		t.Fatal(err)
	}
	target := &envFileTarget{fakeTarget: fakeTarget{replicas: 1}}
	scale := CheckedScale(m, stacklock.New(), deployments, nil)
	if err := scale(ctx, "app", target, 1, 2); err != nil {
		t.Fatal(err)
	}
	if got := string(target.files["opt.env"]); got != "AUTH=on\n" {
		t.Errorf("the new replica gets opt.env = %q", got)
	}

	if err := os.Remove(filepath.Join(dir, "opt.env")); err != nil {
		t.Fatal(err)
	}
	v, err := Check(ctx, m, "app")
	if err != nil {
		t.Fatal(err)
	}
	if v.Rules != nil || v.Pause == nil || v.Pause.Reason != stacks.PauseModifiedOutside || !slices.Equal(v.Pause.Files, []string{"opt.env"}) {
		t.Errorf("after the file is gone: rules %v, pause %+v", v.Rules, v.Pause)
	}
	if err := scale(ctx, "app", target, 2, 1); err == nil {
		t.Error("scaled without the confirmed env_file")
	}
}

// A deploy with an override may never list a file that compose.yaml names,
// so nobody can confirm it: it must not pause the stack, nor reach a replica.
func TestUnconfirmedEnvFileDoesNotPause(t *testing.T) {
	m, _, dir, _ := scalingEnvDB(t)
	if _, err := m.Update("app", "services: {web: {image: x, env_file: [{path: dev.env, required: false}]}}\n", ""); err != nil {
		t.Fatal(err)
	}
	saveMeta(t, m, dir, validRules)
	outside(t, dir, "dev.env", "MODE=dev\n")
	v, err := Check(t.Context(), m, "app")
	if err != nil {
		t.Fatal(err)
	}
	if v.Pause != nil || v.Rules == nil {
		t.Fatalf("rules %v, pause %+v", v.Rules, v.Pause)
	}
	if len(v.Files.EnvFiles) > 0 {
		t.Errorf("unconfirmed files passed on: %v", v.Files.EnvFiles)
	}
}

// A stack over the file limit pauses with a reason instead of being
// skipped in silence.
func TestFileLimitPauses(t *testing.T) {
	m, _, dir, _ := scalingEnvDB(t)
	var files strings.Builder
	for i := range 200 {
		fmt.Fprintf(&files, "{path: e%d.env, required: false},", i)
		outside(t, dir, fmt.Sprintf("e%d.env", i), "A=1\n")
	}
	if _, err := m.Update("app", "services: {web: {image: x, env_file: ["+files.String()+"]}}\n", ""); err != nil {
		t.Fatal(err)
	}
	saveMeta(t, m, dir, validRules)
	v, err := Check(t.Context(), m, "app")
	if err != nil {
		t.Fatal(err)
	}
	if v.Rules != nil || v.Pause == nil || v.Pause.Reason != stacks.PauseFileLimit || v.Pause.Error == "" {
		t.Errorf("rules %v, pause %+v", v.Rules, v.Pause)
	}
}

// The env_file of a service behind COMPOSE_PROFILES counts on the compose
// engine.
func TestEnvFileOfAnActiveProfilePauses(t *testing.T) {
	m, _, dir, _ := scalingEnvDB(t)
	if _, err := m.Update("app", "services: {web: {image: x}, db: {image: x, profiles: [data], env_file: db.env}}\n", "COMPOSE_PROFILES=data\n"); err != nil {
		t.Fatal(err)
	}
	saveMeta(t, m, dir, validRules)
	if err := m.RecordEnvFile("app", "db.env", []byte("PW=one\n")); err != nil {
		t.Fatal(err)
	}
	outside(t, dir, "db.env", "PW=two\n")
	v, err := Check(compose.WithEngine(t.Context(), compose.EngineCompose), m, "app")
	if err != nil {
		t.Fatal(err)
	}
	if v.Pause == nil || !slices.Equal(v.Pause.Files, []string{"db.env"}) {
		t.Errorf("pause %+v", v.Pause)
	}
}
