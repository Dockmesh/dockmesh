// Package dockerfake has fakes of the Docker daemon for tests.
package dockerfake

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
)

// slowCreate is a daemon that has every image and volume. It holds a
// container create until release is closed and then makes the container,
// also when the client has gone, as Docker does.
type slowCreate struct {
	asked, release, made chan struct{}

	mu               sync.Mutex
	created, removed []string
}

func (d *slowCreate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/containers/create"):
		close(d.asked)
		<-d.release
		d.mu.Lock()
		d.created = append(d.created, "helper")
		d.mu.Unlock()
		close(d.made)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": "helper"})
	case r.Method == http.MethodDelete:
		d.mu.Lock()
		d.removed = append(d.removed, path[strings.LastIndex(path, "/")+1:])
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case strings.Contains(path, "/volumes/"), strings.Contains(path, "/images/"):
		_, _ = w.Write([]byte(`{"Name":"data","Id":"sha256:1"}`))
	default:
		http.Error(w, `{"message":"not part of the test"}`, http.StatusInternalServerError)
	}
}

// CancelledCreate cancels run's context while Docker creates its helper
// container. It fails unless run returns at once and the container, which
// Docker makes nevertheless, is gone when docker.WaitHelpers returns.
func CancelledCreate(t *testing.T, run func(context.Context, *client.Client) error) {
	t.Helper()
	d := &slowCreate{asked: make(chan struct{}), release: make(chan struct{}), made: make(chan struct{})}
	srv := httptest.NewServer(d)
	defer srv.Close()
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, cli) }()
	select {
	case <-d.asked:
	case err := <-done:
		t.Fatalf("ended before it created a helper: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no helper was created")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled run reported success")
		}
	case <-time.After(5 * time.Second):
		t.Error("the run waited for Docker after it was cancelled")
	}
	close(d.release)
	<-d.made
	docker.WaitHelpers(10 * time.Second)

	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.created) != 1 || !slices.Equal(d.removed, d.created) {
		t.Errorf("created %v, removed %v", d.created, d.removed)
	}
}
