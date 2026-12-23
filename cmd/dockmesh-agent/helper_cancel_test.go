package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/docker/dockerfake"
)

func TestCancelledCreateLeavesNoHelper(t *testing.T) {
	open := agents.StreamOpen{StreamID: "s1", Params: map[string]any{"volume": "data"}}
	for name, run := range map[string]func(*client.Client, *streamReg) error{
		"export": func(cli *client.Client, reg *streamReg) error { return runVolumeExportStream(nil, cli, open, reg) },
		"import": func(cli *client.Client, reg *streamReg) error { return runVolumeImportStream(nil, cli, open, reg) },
	} {
		t.Run(name, func(t *testing.T) {
			dockerfake.CancelledCreate(t, func(ctx context.Context, cli *client.Client) error {
				return run(cli, &streamReg{ctx: ctx})
			})
		})
	}
}

// A replace import that a stop breaks off puts the volume back with a
// second helper, which must be gone as well.
func TestStoppedReplaceImportLeavesNoHelper(t *testing.T) {
	var mu sync.Mutex
	made := 0
	live := map[string]bool{}
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		switch last := parts[len(parts)-1]; {
		case last == "create":
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			made++
			id := fmt.Sprintf("h%d", made)
			live[id] = true
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"Id":%q}`, id)
		case r.Method == http.MethodDelete:
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			delete(live, last)
			w.WriteHeader(http.StatusNoContent)
		case last == "attach":
			c, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = c.Write([]byte("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"))
		case last == "start":
			w.WriteHeader(http.StatusNoContent)
			if parts[len(parts)-2] == "h1" {
				close(started)
			}
		case last == "wait":
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
		default:
			_, _ = w.Write([]byte(`{"Name":"data","Id":"sha256:1"}`))
		}
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(srv.URL, "http://")), client.WithAPIVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	open := agents.StreamOpen{StreamID: "replace", Params: map[string]any{"volume": "data", "replace": true}}
	reg := registerStream(ctx, open)
	done := make(chan error, 1)
	go func() { done <- runVolumeImportStream(nil, cli, open, reg) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("ended before the helper ran: %v", err)
	}
	cancel()
	docker.WaitHelpers(10 * time.Second)

	mu.Lock()
	if made != 2 || len(live) != 0 {
		t.Errorf("made %d helpers, left %v", made, live)
	}
	mu.Unlock()
	<-done
}
