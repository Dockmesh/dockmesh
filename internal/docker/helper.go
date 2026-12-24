package docker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// HelperTimeout bounds stopping and removing a short-lived helper
// container, so its cleanup can't hang on a context nobody cancels.
const HelperTimeout = time.Minute

// helperLogConfig keeps a helper's stdout out of Docker's log: the helpers
// stream archives and files of volumes there, which the log driver would
// store on the host or send elsewhere. CreateHelper sets it, so a helper's
// output is only read by attaching to it.
var helperLogConfig = container.LogConfig{Type: "none"}

// HelperStopWait bounds how long a process that ends waits for its
// helpers to be removed, see WaitHelpers.
const HelperStopWait = 5 * time.Second

// HelperRemoveAPI is the part of the Docker client RemoveHelper needs.
type HelperRemoveAPI interface {
	ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
}

// HelperCreateAPI is the part of the Docker client CreateHelper needs.
type HelperCreateAPI interface {
	HelperRemoveAPI
	ContainerCreate(ctx context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error)
}

// helperSet has the contexts of the helpers that are not removed yet.
type helperSet struct {
	mu sync.Mutex
	// creating counts those Docker is still making, whose ID is unknown.
	creating int
	made     map[string]context.Context
	holds    int
}

var helpers = helperSet{made: map[string]context.Context{}}

func (s *helperSet) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creating++
}

// settle ends a create; id is empty when it made no container.
func (s *helperSet) settle(ctx context.Context, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.creating--
	if id != "" {
		s.made[id] = ctx
	}
}

func (s *helperSet) removed(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.made, id)
}

func (s *helperSet) hold(ctx context.Context) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holds++
	key := fmt.Sprintf("hold-%d", s.holds)
	s.made[key] = ctx
	return func() { s.removed(key) }
}

// cleaning reports whether a helper is being created, or its work was
// cancelled and it is not removed yet.
func (s *helperSet) cleaning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ctx := range s.made {
		if ctx.Err() != nil {
			return true
		}
	}
	return s.creating > 0
}

// CreateHelper creates a helper container. Docker finishes a create whose
// request was cancelled, and then nobody knows the container's ID. So the
// request outlives ctx: CreateHelper returns as soon as ctx ends, and the
// container is removed in the background once Docker has made it. The
// caller removes a helper it got with RemoveHelper or FinishHelper.
// The helper writes no log, see helperLogConfig.
func CreateHelper(ctx context.Context, cli HelperCreateAPI, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	hostCfg := container.HostConfig{}
	if opts.HostConfig != nil {
		hostCfg = *opts.HostConfig
	}
	hostCfg.LogConfig = helperLogConfig
	opts.HostConfig = &hostCfg
	helpers.begin()
	if err := ctx.Err(); err != nil {
		helpers.settle(ctx, "")
		return client.ContainerCreateResult{}, err
	}
	type created struct {
		resp client.ContainerCreateResult
		err  error
	}
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan created, 1)
	go func() {
		resp, err := cli.ContainerCreate(cctx, opts)
		done <- created{resp, err}
	}()
	select {
	case c := <-done:
		cancel()
		helpers.settle(ctx, c.resp.ID)
		return c.resp, c.err
	case <-ctx.Done():
	}
	go func() {
		defer cancel()
		defer time.AfterFunc(HelperTimeout, cancel).Stop()
		c := <-done
		helpers.settle(ctx, c.resp.ID)
		switch {
		case c.err == nil:
			RemoveHelper(cctx, cli, c.resp.ID)
		case cctx.Err() != nil:
			slog.Warn("docker did not answer in time; a helper container may be left", "err", c.err)
		}
	}()
	return client.ContainerCreateResult{}, ctx.Err()
}

// HoldHelpers makes WaitHelpers wait for release as well once ctx has
// ended, for work that cleans up with a further helper after its own.
func HoldHelpers(ctx context.Context) (release func()) {
	return helpers.hold(ctx)
}

// RemoveHelper removes a helper container on its own deadline, also when
// ctx is already done.
func RemoveHelper(ctx context.Context, cli HelperRemoveAPI, id string) {
	defer helpers.removed(id)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HelperTimeout)
	defer cancel()
	if _, err := cli.ContainerRemove(rctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
		slog.Warn("remove helper container", "id", id, "err", err)
	}
}

// WaitHelpers waits until no helper is being created and those whose
// context ended are removed, at most limit. A process calls it before it
// exits, after it cancelled its work; helpers of work that goes on don't
// hold it up.
func WaitHelpers(limit time.Duration) {
	for end := time.Now().Add(limit); helpers.cleaning(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			slog.Warn("a helper container was not removed in time and may be left")
			return
		}
	}
}

// HelperAPI is the part of the Docker client FinishHelper needs.
type HelperAPI interface {
	ContainerKill(ctx context.Context, id string, opts client.ContainerKillOptions) (client.ContainerKillResult, error)
	ContainerWait(ctx context.Context, id string, opts client.ContainerWaitOptions) client.ContainerWaitResult
	ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
}

// FinishHelper waits for a helper container to exit and removes it. With
// aborted set the reader went away, so the helper is killed first: it would
// otherwise keep running with nobody reading its output. It runs on its
// own deadline, also when ctx is already done.
func FinishHelper(ctx context.Context, cli HelperAPI, id string, aborted bool) (int64, error) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HelperTimeout)
	defer cancel()
	defer RemoveHelper(ctx, cli, id)
	if aborted {
		_, _ = cli.ContainerKill(cctx, id, client.ContainerKillOptions{Signal: "KILL"})
	}
	wait := cli.ContainerWait(cctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case s := <-wait.Result:
		return s.StatusCode, nil
	case err := <-wait.Error:
		return -1, err
	case <-cctx.Done():
		return -1, cctx.Err()
	}
}

// BackupHelperComponent is the dockmesh.component label of the helpers
// that tar volumes in and out for backups and restores.
const BackupHelperComponent = "backup-helper"

// HelperOwnerLabel names the process that runs a backup helper, so the
// server and an agent sharing one daemon only ever sweep their own.
const HelperOwnerLabel = "dockmesh.helper-owner"

const (
	HelperOwnerServer = "server"
	HelperOwnerAgent  = "agent"
)

// BackupHelperLabels returns the labels of a backup helper run by owner.
func BackupHelperLabels(owner string) map[string]string {
	return map[string]string{
		LabelManaged:         "true",
		"dockmesh.component": BackupHelperComponent,
		HelperOwnerLabel:     owner,
	}
}

// HelperSweepAPI is the part of the Docker client RemoveOrphanHelpers needs.
type HelperSweepAPI interface {
	ContainerList(ctx context.Context, opts client.ContainerListOptions) (client.ContainerListResult, error)
	ContainerRemove(ctx context.Context, id string, opts client.ContainerRemoveOptions) (client.ContainerRemoveResult, error)
	ImageInspect(ctx context.Context, image string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error)
}

// RemoveOrphanHelpers removes the stopped backup helpers of owner created
// before startedAt, the start of this process: a helper outlives its job
// only when the process that ran it died or lost the daemon before
// removing it. Running helpers stay. Helpers without an owner label were
// made by servers that did not set one yet, so they count as the server's.
func RemoveOrphanHelpers(ctx context.Context, cli HelperSweepAPI, owner string, startedAt time.Time) (int, error) {
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", "dockmesh.component="+BackupHelperComponent),
	})
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, c := range list.Items {
		if !orphanHelper(c, owner, startedAt) {
			continue
		}
		inherited, err := labelFromImage(ctx, cli, c, "dockmesh.component")
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect image of helper %s: %w", c.ID, err))
			continue
		}
		if inherited {
			continue
		}
		if _, err := cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
			errs = append(errs, fmt.Errorf("remove helper %s: %w", c.ID, err))
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}

// labelFromImage reports whether c has the label from its image, which
// Dockmesh's helper images don't carry.
func labelFromImage(ctx context.Context, cli HelperSweepAPI, c container.Summary, label string) (bool, error) {
	img, err := cli.ImageInspect(ctx, c.ImageID)
	if err != nil {
		return false, err
	}
	return img.Config != nil && img.Config.Labels[label] != "", nil
}

func orphanHelper(c container.Summary, owner string, startedAt time.Time) bool {
	if c.Labels["dockmesh.component"] != BackupHelperComponent || c.Labels["com.docker.compose.project"] != "" {
		return false
	}
	got, labelled := c.Labels[HelperOwnerLabel]
	if got != owner && (labelled || owner != HelperOwnerServer) {
		return false
	}
	// Created has whole seconds, so a helper of this process can carry
	// the second it started in; only earlier ones are orphans.
	if c.Created >= startedAt.Unix() {
		return false
	}
	switch c.State {
	case container.StateCreated, container.StateExited, container.StateDead:
		return true
	}
	return false
}

// BrowseHelperLabel and BrowseHelperValue mark the helpers that read
// volumes for the browser. BrowseHelperComponent, missing on those of
// earlier versions, counts them as Dockmesh's own containers.
const (
	BrowseHelperLabel     = "com.dockmesh.helper"
	BrowseHelperValue     = "volume-browse"
	BrowseHelperComponent = "volume-browse-helper"
)

// removeOldBrowseHelpers removes the stopped browse helpers of earlier
// versions, which kept what they read in their log.
func removeOldBrowseHelpers(ctx context.Context, cli HelperSweepAPI, startedAt time.Time) error {
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", BrowseHelperLabel+"="+BrowseHelperValue),
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, c := range list.Items {
		stopped := c.State == container.StateExited || c.State == container.StateDead
		// The label names no owner and the server and an agent can share a
		// daemon, so a new version's helper may still be in use.
		if !stopped || c.Labels["dockmesh.component"] != "" || c.Labels["com.docker.compose.project"] != "" || c.Created >= startedAt.Unix() {
			continue
		}
		inherited, err := labelFromImage(ctx, cli, c, BrowseHelperLabel)
		if err == nil && !inherited {
			_, err = cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{})
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("remove helper %s: %w", c.ID, err))
		}
	}
	return errors.Join(errs...)
}

// SweepOrphanHelpers removes the helpers an earlier run left behind and
// logs the outcome.
func SweepOrphanHelpers(ctx context.Context, cli HelperSweepAPI, owner string, startedAt time.Time) {
	n, err := RemoveOrphanHelpers(ctx, cli, owner, startedAt)
	if n > 0 {
		slog.Info("removed backup helpers left by an earlier run", "count", n)
	}
	if err != nil {
		slog.Warn("remove leftover backup helpers", "err", err)
	}
	if err := removeOldBrowseHelpers(ctx, cli, startedAt); err != nil {
		slog.Warn("remove leftover volume helpers", "err", err)
	}
}
