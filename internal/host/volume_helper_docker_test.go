//go:build integration

package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/dockmesh/dockmesh/internal/docker"
)

// TestDockerVolumeHelpers reads a volume through the helper container, as
// a service that can't read the mountpoint does: listing, preview and
// download work, and no helper has a log that would keep the content.
func TestDockerVolumeHelpers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if err := ensureBrowseHelperImage(ctx, cli); err != nil {
		t.Fatal(err)
	}
	const name = "dockmesh-test-volume-helpers"
	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = cli.VolumeRemove(context.Background(), name, client.VolumeRemoveOptions{Force: true})
	})
	fill, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: helperImage, Entrypoint: []string{"/bin/sh", "-c"},
			Cmd: []string{`cd /v && head -c 3000000 /dev/zero | tr '\0' x > big && echo hello > small && chmod 600 big small`}},
		HostConfig: &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/v"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = cli.ContainerRemove(context.Background(), fill.ID, client.ContainerRemoveOptions{Force: true})
	}()
	if _, err := cli.ContainerStart(ctx, fill.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	wait := cli.ContainerWait(ctx, fill.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-wait.Result:
	case err := <-wait.Error:
		t.Fatal(err)
	}

	var drivers []string
	ectx, stop := context.WithCancel(ctx)
	ev := cli.Events(ectx, client.EventsListOptions{Filters: client.Filters{}.Add("label", docker.BrowseHelperLabel+"="+docker.BrowseHelperValue).Add("event", string(events.ActionCreate))})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case e := <-ev.Messages:
				if info, err := cli.ContainerInspect(ctx, e.Actor.ID, client.ContainerInspectOptions{}); err == nil {
					drivers = append(drivers, info.Container.HostConfig.LogConfig.Type)
				}
			case <-ev.Err:
				return
			}
		}
	}()

	run := dockerHelperRunner(cli, name)
	for range 3 {
		entries, err := browseDirViaHelper(ctx, run, "/")
		if err != nil || len(entries) != 2 {
			t.Fatalf("list: %v, %v", entries, err)
		}
		res, err := readFileViaHelper(ctx, run, "/big", 1<<20)
		if err != nil || res.Size != 3000000 || len(res.Content) != 1<<20 || !res.Truncated {
			t.Fatalf("preview: %+v, %v", res, err)
		}
		rc, err := openFileViaHelper(ctx, cli, name, "/big")
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, bytes.Repeat([]byte("x"), 3000000)) {
			t.Fatalf("download: %d bytes, %v", len(got), err)
		}
	}
	if _, err := readFileViaHelper(ctx, run, "/missing", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	stop()
	<-watched
	if len(drivers) == 0 {
		t.Fatal("no helper was seen, so nothing was checked")
	}
	for _, d := range drivers {
		if d != "none" {
			t.Errorf("a helper logs with %q", d)
		}
	}
}
