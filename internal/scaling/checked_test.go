package scaling

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

func TestCheckedScaleRefusesActiveMigration(t *testing.T) {
	errStore := errors.New("store down")
	tests := []struct {
		name      string
		active    bool
		hookErr   error
		wantErr   error
		wantScale bool
	}{
		{name: "no migration", wantScale: true},
		{name: "migration or rollback unfinished", active: true, wantErr: errMigrating},
		{name: "store error", hookErr: errStore, wantErr: errStore},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _, dir, database := scalingEnvDB(t)
			saveMeta(t, m, dir, validRules)
			deployments := stacks.NewDeploymentStore(database)
			if err := deployments.Set(context.Background(), "app", "agent-1", "deployed"); err != nil {
				t.Fatal(err)
			}
			locks := stacklock.New()
			target := &fakeTarget{replicas: 1}
			lockHeld := false
			migrating := func(_ context.Context, stack string) (bool, error) {
				if stack != "app" {
					t.Errorf("hook asked for stack %q", stack)
				}
				if release, err := locks.TryLock(target.LockKey(), stacklock.OpDeploy); err == nil {
					release()
				} else {
					lockHeld = true
				}
				return tt.active, tt.hookErr
			}

			err := CheckedScale(m, locks, deployments, migrating)(context.Background(), "app", target, 1, 2)
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && err != nil {
				t.Fatalf("err = %v", err)
			}
			if !lockHeld {
				t.Error("migration checked without the stack lock")
			}
			if scaled := target.replicas == 2; scaled != tt.wantScale {
				t.Errorf("scaled = %v, want %v", scaled, tt.wantScale)
			}
			release, err := locks.TryLock(target.LockKey(), stacklock.OpDeploy)
			if err != nil {
				t.Fatalf("stack lock kept: %v", err)
			}
			release()
		})
	}
}

type scaleHost struct {
	listHost
	scaled *int
}

func (scaleHost) ListVolumes(context.Context) ([]any, error) { return nil, nil }

func (h scaleHost) ScaleService(_ context.Context, _, _, _, _ string, n int) (*compose.ScaleResult, error) {
	*h.scaled = n
	return &compose.ScaleResult{}, nil
}

// The auto-scaler repeats what is deployed: replicas of a stack that mounts
// one of Dockmesh's own volumes, but not a mount saved since.
func TestCheckedScaleAddsNoOwnVolume(t *testing.T) {
	state := []container.MountPoint{{Type: mount.TypeVolume, Name: "state"}}
	for _, tt := range []struct {
		name   string
		mounts []container.MountPoint
		scales bool
	}{
		{"deployed with it", state, true},
		{"saved since the deploy", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, _, dir, database := scalingEnvDB(t)
			saveMeta(t, m, dir, validRules)
			if _, err := m.Update("app", "services: {web: {image: x, volumes: [\"data:/d\"]}}\nvolumes: {data: {name: state}}\n", ""); err != nil {
				t.Fatal(err)
			}
			deployments := stacks.NewDeploymentStore(database)
			if err := deployments.Set(t.Context(), "app", "agent-1", "deployed"); err != nil {
				t.Fatal(err)
			}
			scaled := 0
			h := scaleHost{listHost{list: []container.Summary{
				{ID: "s", Image: host.OwnImagePrefix + "dockmesh:1", Mounts: state},
				{ID: "w", Names: []string{"/app-web-1"}, State: "running", Mounts: tt.mounts,
					Labels: map[string]string{compose.LabelProject: "app", compose.LabelService: "web"}},
			}}, &scaled}
			migrating := func(context.Context, string) (bool, error) { return false, nil }
			err := CheckedScale(m, stacklock.New(), deployments, migrating)(t.Context(), "app", NewHostTarget(h, "app", "web"), 1, 2)
			if (err == nil) != tt.scales || (scaled == 2) != tt.scales {
				t.Errorf("err %v, scaled to %d, want scaled %v", err, scaled, tt.scales)
			}
		})
	}
}
