package compose

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/envfile"
)

// compose-go never returns on an anchor that merges itself; the plain
// decode in front of it refuses the file.
func TestLoadProjectRefusesSelfMergingAnchor(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("&a\n<<: *a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := LoadProject(ctx, dir, "loop", ""); err == nil || !strings.Contains(err.Error(), "invalid compose file") {
		t.Fatalf("err = %v", err)
	}
}

func loadEnvStack(t *testing.T, ctx context.Context, env string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	yaml := "services:\n  app:\n    image: busybox\n    env_file: .env\n    environment:\n      FROM_FILE: ${PW}\n      FROM_GLOBAL: ${G_SECRET}\n"
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProject(ctx, dir, "envs", env)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range proj.Services["app"].Environment {
		if v != nil {
			out[k] = *v
		}
	}
	return out
}

// Global variables count for ${VAR} only; env_file: .env gets the stack's
// own lines.
func TestEnvFileGetsNoGlobals(t *testing.T) {
	env := envfile.WithGlobals([]string{"G_SECRET=s3cret"}, "PW=pw\n")
	for _, r := range []envfile.Reading{envfile.Compose, envfile.Legacy} {
		got := loadEnvStack(t, WithEnvReading(context.Background(), r), env)
		if _, ok := got["G_SECRET"]; ok {
			t.Errorf("%s: env_file: .env passed the global into the container", r)
		}
		if got["FROM_GLOBAL"] != "s3cret" || got["PW"] != "pw" {
			t.Errorf("%s: environment = %v", r, got)
		}
	}
}

func TestEnvReadingOfStack(t *testing.T) {
	t.Cleanup(func() { SetEnvReadings(nil) })
	tests := []struct {
		name   string
		ctx    context.Context
		lookup func(string) envfile.Reading
		want   string
	}{
		{"no lookup: legacy", context.Background(), nil, `"pw"`},
		{"lookup", context.Background(), func(string) envfile.Reading { return envfile.Compose }, "pw"},
		{"request wins over lookup", WithEnvReading(context.Background(), envfile.Legacy), func(string) envfile.Reading { return envfile.Compose }, `"pw"`},
		{"request", WithEnvReading(context.Background(), envfile.Compose), nil, "pw"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			SetEnvReadings(tt.lookup)
			if got := loadEnvStack(t, tt.ctx, "PW=\"pw\"\n")["FROM_FILE"]; got != tt.want {
				t.Errorf("FROM_FILE = %q, want %q", got, tt.want)
			}
		})
	}
}
