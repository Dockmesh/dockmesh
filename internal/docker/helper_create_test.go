package docker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// fakeCreate makes a container when release is closed, whatever happened
// to the request meanwhile, and fails when its context ends first.
type fakeCreate struct {
	asked, release chan struct{}
	removed        chan string
}

func newFakeCreate() *fakeCreate {
	return &fakeCreate{asked: make(chan struct{}), release: make(chan struct{}), removed: make(chan string, 1)}
}

func (f *fakeCreate) ContainerCreate(ctx context.Context, _ client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	close(f.asked)
	select {
	case <-f.release:
		return client.ContainerCreateResult{ID: "h1"}, nil
	case <-ctx.Done():
		return client.ContainerCreateResult{}, ctx.Err()
	}
}

func (f *fakeCreate) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	f.removed <- id
	return client.ContainerRemoveResult{}, nil
}

func TestCreateHelperCancelledWhileDockerCreates(t *testing.T) {
	f := newFakeCreate()
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-f.asked; cancel() }()
	if _, err := CreateHelper(ctx, f, client.ContainerCreateOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	start := time.Now()
	WaitHelpers(100 * time.Millisecond)
	if d := time.Since(start); d < 100*time.Millisecond || d > 5*time.Second {
		t.Errorf("waited %v with a helper still being created", d)
	}
	select {
	case id := <-f.removed:
		t.Fatalf("removed %s before it was created", id)
	default:
	}
	close(f.release)
	WaitHelpers(10 * time.Second)
	select {
	case <-f.removed:
	default:
		t.Error("the helper was not removed")
	}
}

// A helper whose caller got its ID belongs to the caller, also when the
// context ends right after.
func TestCreateHelperLeavesAHandedOverOne(t *testing.T) {
	f := newFakeCreate()
	close(f.release)
	ctx, cancel := context.WithCancel(t.Context())
	resp, err := CreateHelper(ctx, f, client.ContainerCreateOptions{})
	if err != nil || resp.ID != "h1" {
		t.Fatalf("%v %v", resp, err)
	}
	cancel()
	select {
	case id := <-f.removed:
		t.Errorf("removed %s", id)
	case <-time.After(50 * time.Millisecond):
	}
	RemoveHelper(ctx, f, resp.ID)
}

// A stop that comes after the create waits for the caller's removal too,
// but not for a helper whose work goes on.
func TestWaitHelpersCoversTheRemoval(t *testing.T) {
	f := newFakeCreate()
	close(f.release)
	ctx, cancel := context.WithCancel(t.Context())
	resp, err := CreateHelper(ctx, f, client.ContainerCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	WaitHelpers(10 * time.Second)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("waited %v for a helper that is in use", d)
	}
	cancel()
	go func() {
		time.Sleep(100 * time.Millisecond)
		RemoveHelper(ctx, f, resp.ID)
	}()
	WaitHelpers(10 * time.Second)
	select {
	case <-f.removed:
	default:
		t.Error("did not wait for the removal")
	}
}

func TestCreateHelperAsksNothingOnceCancelled(t *testing.T) {
	f := newFakeCreate()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := CreateHelper(ctx, f, client.ContainerCreateOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-f.asked:
		t.Error("Docker was asked to create a container")
	default:
	}
}
