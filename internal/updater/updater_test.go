package updater

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/moby/moby/api/types/container"
)

func TestBaseRef(t *testing.T) {
	tests := []struct{ in, want string }{
		{"nginx:1.27", "nginx:1.27"},
		{"nginx:1.27-rollback-1700000000", "nginx:1.27"},
		{"nginx:rollback-1700000000", "nginx:latest"},
		{"localhost:5000/app:v2-rollback-17", "localhost:5000/app:v2"},
		{"localhost:5000/app", "localhost:5000/app"},
	}
	for _, tt := range tests {
		if got := baseRef(tt.in); got != tt.want {
			t.Errorf("baseRef(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if got := baseRef(sanitizeTag("ghcr.io/o/app:1", 42)); got != "ghcr.io/o/app:1" {
		t.Errorf("baseRef(sanitizeTag) = %q", got)
	}
}

func TestRepoDigestFor(t *testing.T) {
	const a = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const b = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digests := []string{"mirror.local/library/nginx@" + a, "nginx@" + b}
	tests := []struct {
		ref, want string
	}{
		{"nginx:1.27", b},
		{"docker.io/library/nginx:latest", b},
		{"mirror.local/library/nginx:1.27", a},
		{"redis:7", ""},
	}
	for _, tt := range tests {
		if got := repoDigestFor(tt.ref, digests); got != tt.want {
			t.Errorf("repoDigestFor(%q) = %q, want %q", tt.ref, got, tt.want)
		}
	}
}

func TestRollbackTagsToPrune(t *testing.T) {
	tags := []string{
		"nginx:1.27-rollback-100",
		"nginx:1.27-rollback-300",
		"nginx:1.27-rollback-200",
		"nginx:1.27-rollback-400",
		"nginx:1.27",
		"nginx:1.27-rollback-x",
		"nginx:1.28-rollback-50",
	}
	got := rollbackTagsToPrune("nginx:1.27", tags, 2)
	want := []string{"nginx:1.27-rollback-100", "nginx:1.27-rollback-200"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := rollbackTagsToPrune("nginx:1.27", tags, 4); got != nil {
		t.Fatalf("keep 4: got %v", got)
	}
}

// The bell rings once per remote digest: a pending update doesn't notify
// on every poll or restart, a newer release does.
func TestAnnounceDue(t *testing.T) {
	tests := []struct {
		name     string
		info     UpdateInfo
		notified string
		want     bool
	}{
		{"new update", UpdateInfo{UpdateAvailable: true, RemoteDigest: "d1"}, "", true},
		{"already notified", UpdateInfo{UpdateAvailable: true, RemoteDigest: "d1"}, "d1", false},
		{"newer release", UpdateInfo{UpdateAvailable: true, RemoteDigest: "d2"}, "d1", true},
		{"up to date", UpdateInfo{RemoteDigest: "d2"}, "d1", false},
	}
	for _, tt := range tests {
		w := NewWatcher(nil, 0)
		n := &fakeNotifier{}
		w.SetNotifier(n)
		tt.info.Kind, tt.info.HostID, tt.info.Image = KindHost, "local", "nginx:1"
		w.cache[keyOf(tt.info)] = tt.info
		w.notified[keyOf(tt.info)] = tt.notified
		w.announceDue(context.Background(), time.Now())
		if got := n.count() == 1; got != tt.want {
			t.Errorf("%s: notified %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestWatcherPersistsChecks(t *testing.T) {
	database, err := dbtest.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	ctx := context.Background()

	w := NewWatcher(database, 0)
	info := UpdateInfo{Kind: KindHost, HostID: "a1", Image: "nginx:1.27", UpdateAvailable: true, LocalDigest: "l", RemoteDigest: "r", CheckedAt: time.Now()}
	w.store(ctx, info, "r", "")
	stale := UpdateInfo{Kind: KindHost, HostID: "a1", Image: "old:1", CheckedAt: time.Now().Add(-2 * checkRetention)}
	w.store(ctx, stale, "", "")

	restarted := NewWatcher(database, 0)
	restarted.load(ctx)
	got, ok := restarted.Get("a1", "nginx:1.27")
	if !ok || !got.UpdateAvailable || got.RemoteDigest != "r" {
		t.Fatalf("restored info = %+v, %v", got, ok)
	}
	if _, ok := restarted.Get("local", "nginx:1.27"); ok {
		t.Fatal("result of host a1 shows on local")
	}
	bell := &fakeNotifier{}
	restarted.SetNotifier(bell)
	restarted.announceDue(ctx, time.Now())
	if bell.count() != 0 {
		t.Fatal("restart would notify again")
	}

	restarted.MarkUpdated(ctx, "a1", "nginx:1.27")
	if got, _ := restarted.Get("a1", "nginx:1.27"); got.UpdateAvailable {
		t.Fatal("MarkUpdated left the flag set")
	}

	restarted.expire(ctx)
	if _, ok := restarted.Get("a1", "old:1"); ok {
		t.Fatal("stale entry not expired from cache")
	}
	var n int
	if err := database.QueryRow(`SELECT COUNT(*) FROM image_update_results`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("stored rows after expire = %d, want 1", n)
	}
}

func TestAcquireSerialisesPerStack(t *testing.T) {
	s := NewService(nil, nil)
	web := &container.InspectResponse{Name: "/app-web-1"}
	db := &container.InspectResponse{Name: "/app-db-1"}
	st := &stackTarget{stack: "app"}

	release, err := s.acquire(web, st, stacklock.OpImageUpdate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.acquire(db, st, stacklock.OpImageUpdate); !errors.Is(err, stacklock.ErrBusy) {
		t.Fatalf("second swap in the same stack: err = %v, want busy", err)
	}
	other, err := s.acquire(db, nil, stacklock.OpImageUpdate)
	if err != nil {
		t.Fatalf("standalone container blocked by a stack swap: %v", err)
	}
	if _, err := s.acquire(db, nil, stacklock.OpImageUpdate); !errors.Is(err, ErrBusy) {
		t.Fatalf("second swap of a standalone container: err = %v, want ErrBusy", err)
	}
	other()
	release()
	again, err := s.acquire(db, st, stacklock.OpImageUpdate)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	again()
}

func TestAcquireSharesStackLock(t *testing.T) {
	locks := stacklock.New()
	s := NewService(nil, nil)
	s.SetLocks(locks)
	web := &container.InspectResponse{Name: "/app-web-1"}

	deploy, err := locks.TryLock(stacklock.HostKey("local", "app"), stacklock.OpDeploy)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.acquire(web, &stackTarget{stack: "app"}, stacklock.OpImageUpdate)
	var busy *stacklock.BusyError
	if !errors.As(err, &busy) || busy.Operation != stacklock.OpDeploy {
		t.Fatalf("image update during a deploy: err = %v, want busy with the deploy", err)
	}
	other, err := s.acquire(web, &stackTarget{stack: "other"}, stacklock.OpImageUpdate)
	if err != nil {
		t.Fatalf("image update of another stack blocked: %v", err)
	}
	other()
	deploy()
	rel, err := s.acquire(web, &stackTarget{stack: "app"}, stacklock.OpImageUpdate)
	if err != nil {
		t.Fatalf("after the deploy: %v", err)
	}
	if _, err := locks.TryLock(stacklock.HostKey("local", "app"), stacklock.OpDeploy); !errors.Is(err, stacklock.ErrBusy) {
		t.Fatalf("deploy during an image update: err = %v, want busy", err)
	}
	rel()
}
