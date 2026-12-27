// Package updater handles one-click container image updates with
// rollback snapshots. The flow per update:
//
//  1. Pull the latest version of the container's image ref (for stack
//     containers: the image compose.yaml names for the service).
//  2. If the local image id is unchanged, return "already up to date".
//  3. Otherwise tag the *old* image as <repo>:<tag>-rollback-<unix> so it
//     survives the next prune and stays the rollback target.
//  4. Swap the container: the old one is renamed aside and stopped, the
//     new one is created under the original name, and the old one is only
//     removed once the new one runs. Volumes are carried over.
//  5. Record the change in update_history (and in the stack's deploy
//     history for stack containers), prune old rollback tags.
//
// Rollback runs the same swap with the stored rollback tag as the image.
package updater

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	composetypes "github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/deploy"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/host"
	"github.com/dockmesh/dockmesh/internal/migration"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/stacklock"
	"github.com/dockmesh/dockmesh/internal/stacks"
	"github.com/dockmesh/dockmesh/internal/swarmtask"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dnetwork "github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

var (
	ErrDockerUnavailable = errors.New("docker unavailable")
	ErrAlreadyRolledBack = errors.New("already rolled back")
	ErrHistoryNotFound   = errors.New("history entry not found")
	ErrRollbackImageGone = errors.New("rollback image no longer exists (pruned or removed)")
	// ErrNoHost refuses to rebuild a container of a stack nobody chose a
	// host for: its compose.yaml may have been written for another host.
	ErrNoHost = errors.New("the stack has no recorded host")
	ErrBusy   = errors.New("an update of this container or stack is already running")
)

// Steps of an image update, in order, as reported to its operation.
const (
	StepPull        = "pull"
	StepRollbackTag = "rollback_tag"
	StepSwap        = "swap"
)

// UpdateSteps lists the steps Update reports.
var UpdateSteps = []operations.StepSpec{
	{Key: StepPull, Label: "Pull image"},
	{Key: StepRollbackTag, Label: "Keep current image for rollback"},
	{Key: StepSwap, Label: "Replace container and wait until it runs"},
}

// DefaultRollbackKeep is how many rollback tags per image ref survive
// a successful update.
const DefaultRollbackKeep = 3

// authResolver mirrors compose.authResolver so a registries.HostAuth can
// be wired in without an import cycle.
type authResolver interface {
	ResolveAuthForImage(ctx context.Context, image string) (string, error)
}

type deployRecorder interface {
	RecordEnvironment(ctx context.Context, stackName, hostID, composeYAML, environment, note, userID string, services []stacks.DeployHistoryService) (int64, error)
	LastEnvironment(ctx context.Context, stackName string) (string, error)
}

type Service struct {
	docker       *docker.Client
	db           *sql.DB
	auth         authResolver
	stacks       *stacks.Manager
	history      deployRecorder
	globals      deploy.GlobalVars
	rollbackKeep int

	locks     *stacklock.Locks
	mayMount  func(ctx context.Context, m compose.Mounts, userID string) error
	migrating func(ctx context.Context, stack string) (bool, error)
	target    func(ctx context.Context, stack string) (stacks.Target, error)
	engine    func() compose.Engine
	ops       host.OpRecorder

	mu   sync.Mutex
	busy map[string]bool
}

func NewService(dockerCli *docker.Client, db *sql.DB) *Service {
	return &Service{docker: dockerCli, db: db, rollbackKeep: DefaultRollbackKeep, locks: stacklock.New(), busy: make(map[string]bool)}
}

// SetLocks replaces the updater's own stack locks with the ones deploys,
// scaling and rolling updates share.
func (s *Service) SetLocks(l *stacklock.Locks) { s.locks = l }

// SetMigrating makes updates and rollbacks of stack containers refuse a
// stack with an unfinished migration: its rollback would undo the swap.
func (s *Service) SetMigrating(f func(ctx context.Context, stack string) (bool, error)) {
	s.migrating = f
}

// SetTargets wires in the lookup of the host or cluster a stack belongs to
// (DeploymentStore.TargetOf). Without it every stack counts as this
// server's.
func (s *Service) SetTargets(f func(ctx context.Context, stack string) (stacks.Target, error)) {
	s.target = f
}

// ErrOwnVolume refuses to rebuild a container from a stack that mounts one
// of Dockmesh's own volumes for someone who is no admin.
var ErrOwnVolume = errors.New("only an admin can update a container of a stack that uses Dockmesh's own volumes")

// SetMountCheck wires in whether userID may run a stack that mounts m on
// this host. An update applies the compose file on disk, which may have
// changed since the last deploy.
func (s *Service) SetMountCheck(f func(ctx context.Context, m compose.Mounts, userID string) error) {
	s.mayMount = f
}

// localStack returns the stack a container on this host belongs to, or ""
// when Dockmesh doesn't manage it. A stack of another host can share its
// name with a compose project here; its compose.yaml must not be used for
// these containers.
func (s *Service) localStack(ctx context.Context, cfg *container.Config) (string, error) {
	if s.stacks == nil || cfg == nil {
		return "", nil
	}
	stack := cfg.Labels[compose.LabelProject]
	if stack == "" || cfg.Labels[compose.LabelService] == "" || !s.stacks.Has(stack) {
		return "", nil
	}
	if s.target == nil {
		return stack, nil
	}
	t, err := s.target(ctx, stack)
	if err != nil {
		return "", fmt.Errorf("look up the host of stack %s: %w", stack, err)
	}
	switch t {
	case stacks.HostTarget("local"):
		return stack, nil
	case stacks.Target{}:
		return "", fmt.Errorf("%w: check the compose file of stack %s, deploy it once by hand on its host, then update its containers", ErrNoHost, stack)
	}
	return "", nil
}

// acquire serialises swaps per stack (or per standalone container), so
// two updates never rename and recreate the same replicas at once. A stack
// container takes the shared stack lock; the updater only runs on the
// local host.
func (s *Service) acquire(info *container.InspectResponse, st *stackTarget, op string) (func(), error) {
	if st != nil {
		return s.locks.TryLock(stacklock.HostKey("local", st.stack), op)
	}
	key := "container:" + strings.TrimPrefix(info.Name, "/")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy[key] {
		return nil, ErrBusy
	}
	s.busy[key] = true
	return func() {
		s.mu.Lock()
		delete(s.busy, key)
		s.mu.Unlock()
	}, nil
}

// refuseMigrating returns migration.ErrMigrationActive while st's stack
// has an unfinished migration. Called with the stack lock held, which a
// migration takes before it records itself.
func (s *Service) refuseMigrating(ctx context.Context, st *stackTarget) error {
	if st == nil || s.migrating == nil {
		return nil
	}
	active, err := s.migrating(ctx, st.stack)
	if err != nil {
		return fmt.Errorf("check migration state: %w", err)
	}
	if active {
		return migration.ErrMigrationActive
	}
	return nil
}

// ManagedStack returns the stack a container belongs to when that stack
// is managed here (and an update would rebuild it from compose.yaml), or
// "" otherwise. If the stack's host can't be looked up it returns the
// stack anyway, so callers still check permissions on it.
func (s *Service) ManagedStack(ctx context.Context, containerID string) string {
	if s.docker == nil || s.stacks == nil {
		return ""
	}
	res, err := s.docker.Raw().ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	info := res.Container
	if err != nil || info.Config == nil {
		return ""
	}
	stack, err := s.localStack(ctx, info.Config)
	if err != nil {
		return info.Config.Labels[compose.LabelProject]
	}
	return stack
}

// SetOps makes image updates of stack containers record themselves until
// they succeed, like deploys do.
func (s *Service) SetOps(o host.OpRecorder) { s.ops = o }

// beginOp records an image update of st's stack on the server's host.
func (s *Service) beginOp(ctx context.Context, st *stackTarget) func(error) {
	if s.ops == nil || st == nil {
		return func(error) {}
	}
	return s.ops.Begin(ctx, "local", st.stack, stacks.OpImageUpdate)
}

// SetEngine tells which compose engine stacks of the server's own host use.
func (s *Service) SetEngine(f func() compose.Engine) { s.engine = f }

// withEngine selects that engine for ctx.
func (s *Service) withEngine(ctx context.Context) context.Context {
	if s.engine == nil {
		return ctx
	}
	return compose.WithEngine(ctx, s.engine())
}

// SetAuthResolver wires in registry-credential resolution so the
// single-container "Update" button can pull from authenticated
// registries (GHCR, ECR, private Hub repos, etc.) Nil = anonymous pulls.
func (s *Service) SetAuthResolver(r authResolver) { s.auth = r }

// SetStacks makes updates of stack containers go through compose.yaml
// and land in the stack's deploy history. Without it every container is
// treated as standalone.
func (s *Service) SetStacks(m *stacks.Manager, h deployRecorder) {
	s.stacks = m
	s.history = h
}

// SetGlobalEnv wires in the global variables a deploy fills into
// compose.yaml. Without it a stack is loaded with its own .env only.
func (s *Service) SetGlobalEnv(f deploy.GlobalVars) { s.globals = f }

// SetRollbackKeep sets how many rollback tags per image ref are kept;
// values below 1 keep the default.
func (s *Service) SetRollbackKeep(n int) {
	if n >= 1 {
		s.rollbackKeep = n
	}
}

func (s *Service) resolveImageAuth(ctx context.Context, image string) string {
	if s.auth == nil {
		return ""
	}
	auth, err := s.auth.ResolveAuthForImage(ctx, image)
	if err != nil {
		return ""
	}
	return auth
}

type Result struct {
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name"`
	Image         string `json:"image"`
	OldDigest     string `json:"old_digest"`
	NewDigest     string `json:"new_digest"`
	Updated       bool   `json:"updated"`
	RollbackTag   string `json:"rollback_tag,omitempty"`
	HistoryID     int64  `json:"history_id,omitempty"`
	// Stack is set when the container belongs to a managed stack and
	// was rebuilt from its compose.yaml.
	Stack string `json:"stack,omitempty"`
}

type Entry struct {
	ID            int64      `json:"id"`
	ContainerName string     `json:"container_name"`
	ImageRef      string     `json:"image_ref"`
	OldDigest     string     `json:"old_digest"`
	NewDigest     string     `json:"new_digest"`
	RollbackTag   string     `json:"rollback_tag"`
	AppliedAt     time.Time  `json:"applied_at"`
	RolledBackAt  *time.Time `json:"rolled_back_at,omitempty"`
}

// Update pulls the latest image for the container and, if it differs,
// snapshots the old image and replaces the container. A container that
// belongs to a Dockmesh stack is rebuilt from the stack's compose.yaml
// (every replica of its service), so the stack stays the source of truth.
func (s *Service) Update(ctx context.Context, containerID, userID string) (*Result, error) {
	if s.docker == nil {
		return nil, ErrDockerUnavailable
	}
	ctx = s.withEngine(ctx)
	cli := s.docker.Raw()

	inspected, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspect: %w", err)
	}
	info := inspected.Container
	if err := swarmtask.Refuse(containerLabels(&info)); err != nil {
		return nil, err
	}
	st, err := s.stackTarget(ctx, &info, userID)
	if err != nil {
		return nil, err
	}
	image := baseRef(info.Config.Image)
	if st != nil {
		image = st.svc.Image
	}
	ref := normalizeImageRef(image)
	containerName := strings.TrimPrefix(info.Name, "/")
	oldImageID := info.Image
	release, err := s.acquire(&info, st, stacklock.OpImageUpdate)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.refuseMigrating(ctx, st); err != nil {
		return nil, err
	}
	if err := st.accept(ctx); err != nil {
		return nil, err
	}

	op := operations.FromContext(ctx)
	authBlob := s.resolveImageAuth(ctx, ref)
	secrets := operations.RegistryAuthSecrets(authBlob)
	op.AddSecrets(secrets...)
	op.StepStart(StepPull, "")
	op.Logf("info", "pulling %s", ref)
	if err := pull(ctx, cli, ref, authBlob, secrets); err != nil {
		op.StepFail(StepPull, err)
		return nil, err
	}

	newInfo, err := cli.ImageInspect(ctx, ref)
	if err != nil {
		err = fmt.Errorf("inspect new image: %w", err)
		op.StepFail(StepPull, err)
		return nil, err
	}
	newImageID := newInfo.ID
	op.StepDone(StepPull, shortID(newImageID))

	res := &Result{
		ContainerID:   containerID,
		ContainerName: containerName,
		Image:         ref,
		OldDigest:     oldImageID,
		NewDigest:     newImageID,
	}
	if st != nil {
		res.Stack = st.stack
	}
	if oldImageID == newImageID {
		op.Logf("info", "%s is already up to date", containerName)
		op.StepSkip(StepRollbackTag, "already up to date")
		op.StepSkip(StepSwap, "already up to date")
		return res, nil
	}

	// Tagged before the swap so it is also there when the swap fails.
	rollbackTag := sanitizeTag(ref, time.Now().Unix())
	op.StepStart(StepRollbackTag, "")
	if _, err := cli.ImageTag(ctx, client.ImageTagOptions{Source: oldImageID, Target: rollbackTag}); err != nil {
		err = fmt.Errorf("tag rollback image: %w", err)
		op.StepFail(StepRollbackTag, err)
		return nil, err
	}
	op.StepDone(StepRollbackTag, rollbackTag)
	op.StepStart(StepSwap, "")

	var newContainerID string
	if st != nil {
		end := s.beginOp(ctx, st)
		defer host.EndOnPanic(end)
		newContainerID, err = s.swapService(ctx, cli, st, containerName, image, rollbackTag)
		end(err)
	} else {
		oldCfg := imageConfig(ctx, cli, oldImageID)
		spec := standaloneSpec(&info, ref, oldCfg, newInfo.Config)
		newContainerID, err = swapContainer(ctx, cli, &info, spec)
	}
	if err != nil {
		err = fmt.Errorf("update %s: %w (previous image kept as %s)", containerName, err, rollbackTag)
		op.StepFail(StepSwap, err)
		return nil, err
	}
	op.StepDone(StepSwap, shortID(newContainerID))

	exec, err := s.db.ExecContext(ctx, `
		INSERT INTO update_history (container_name, image_ref, old_digest, new_digest, rollback_tag)
		VALUES (?, ?, ?, ?, ?)
	`, containerName, ref, oldImageID, newImageID, rollbackTag)
	if err != nil {
		slog.Warn("update history insert failed", "err", err)
	} else if id, err := exec.LastInsertId(); err == nil {
		res.HistoryID = id
	}
	if st != nil {
		digest := imageDigest(&newInfo.InspectResponse, ref)
		note := fmt.Sprintf("image update: service %s, %s now resolves to %s (was %s)",
			st.svc.Name, image, digest, shortID(oldImageID))
		s.recordStack(ctx, st, userID, note, image+"@"+digest)
	}
	s.pruneRollbackTags(ctx, cli, ref)

	res.ContainerID = newContainerID
	res.RollbackTag = rollbackTag
	res.Updated = true
	return res, nil
}

// pull pulls ref and reads the progress stream to its end. Only the pull
// can be cancelled: nothing has changed yet, and the container keeps
// running on its current image.
func pull(ctx context.Context, cli *client.Client, ref, authBlob string, secrets []string) error {
	op := operations.FromContext(ctx)
	pctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	op.AllowCancel(stop)
	defer op.DisallowCancel(pctx)
	rc, err := cli.ImagePull(pctx, ref, client.ImagePullOptions{RegistryAuth: authBlob})
	if err == nil {
		// Ends a read of the progress stream that blocks on the registry.
		defer context.AfterFunc(pctx, func() { _ = rc.Close() })()
		err = drainPull(rc, op, secrets)
		rc.Close()
	}
	if c := context.Cause(pctx); pctx.Err() != nil && errors.Is(c, operations.ErrCancelled) {
		err = c
	}
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	return nil
}

// Rollback reverts the container to the image stored in the given history
// entry, which must belong to that container. Stack containers are
// rebuilt from compose.yaml with only the image swapped for the rollback
// tag.
func (s *Service) Rollback(ctx context.Context, containerID string, historyID int64, userID string) (*Result, error) {
	if s.docker == nil {
		return nil, ErrDockerUnavailable
	}
	ctx = s.withEngine(ctx)
	cli := s.docker.Raw()
	inspected, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("inspect: %w", err)
	}
	info := inspected.Container
	if err := swarmtask.Refuse(containerLabels(&info)); err != nil {
		return nil, err
	}
	var e Entry
	var rolledAt sql.NullTime
	err = s.db.QueryRowContext(ctx, `
		SELECT id, container_name, image_ref, old_digest, new_digest, rollback_tag, applied_at, rolled_back_at
		FROM update_history WHERE id = ? AND container_name = ?`, historyID, strings.TrimPrefix(info.Name, "/")).
		Scan(&e.ID, &e.ContainerName, &e.ImageRef, &e.OldDigest, &e.NewDigest, &e.RollbackTag, &e.AppliedAt, &rolledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrHistoryNotFound
	}
	if err != nil {
		return nil, err
	}
	if rolledAt.Valid {
		return nil, ErrAlreadyRolledBack
	}

	if _, err := cli.ImageInspect(ctx, e.RollbackTag); err != nil {
		if cerrdefs.IsNotFound(err) {
			return nil, ErrRollbackImageGone
		}
		return nil, fmt.Errorf("inspect rollback image: %w", err)
	}

	st, err := s.stackTarget(ctx, &info, userID)
	if err != nil {
		return nil, err
	}
	release, err := s.acquire(&info, st, stacklock.OpRollback)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.refuseMigrating(ctx, st); err != nil {
		return nil, err
	}
	if err := st.accept(ctx); err != nil {
		return nil, err
	}

	var newID string
	if st != nil {
		end := s.beginOp(ctx, st)
		defer host.EndOnPanic(end)
		newID, err = s.swapService(ctx, cli, st, e.ContainerName, e.RollbackTag, info.Image)
		end(err)
	} else {
		rbInfo, ierr := cli.ImageInspect(ctx, e.RollbackTag)
		if ierr != nil {
			return nil, fmt.Errorf("inspect rollback image: %w", ierr)
		}
		spec := standaloneSpec(&info, e.RollbackTag, imageConfig(ctx, cli, info.Image), rbInfo.Config)
		newID, err = swapContainer(ctx, cli, &info, spec)
	}
	if err != nil {
		return nil, fmt.Errorf("rollback %s: %w", e.ContainerName, err)
	}

	if _, err := s.db.ExecContext(ctx,
		`UPDATE update_history SET rolled_back_at = CURRENT_TIMESTAMP WHERE id = ?`, historyID); err != nil {
		slog.Warn("update history rollback update failed", "err", err)
	}
	res := &Result{
		ContainerID:   newID,
		ContainerName: e.ContainerName,
		Image:         e.RollbackTag,
		OldDigest:     e.NewDigest,
		NewDigest:     e.OldDigest,
		Updated:       true,
		HistoryID:     historyID,
	}
	if st != nil {
		res.Stack = st.stack
		note := fmt.Sprintf("image rollback: service %s runs %s; compose.yaml still names %s, so the next deploy uses that again",
			st.svc.Name, e.RollbackTag, st.svc.Image)
		s.recordStack(ctx, st, userID, note, e.RollbackTag)
	}
	return res, nil
}

// History returns the update history for a single container, newest first.
func (s *Service) History(ctx context.Context, containerName string) ([]Entry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, container_name, image_ref, old_digest, new_digest, rollback_tag, applied_at, rolled_back_at
		FROM update_history
		WHERE container_name = ?
		ORDER BY id DESC
		LIMIT 50
	`, containerName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		var rolledAt sql.NullTime
		if err := rows.Scan(&e.ID, &e.ContainerName, &e.ImageRef, &e.OldDigest, &e.NewDigest, &e.RollbackTag, &e.AppliedAt, &rolledAt); err != nil {
			return nil, err
		}
		if rolledAt.Valid {
			t := rolledAt.Time
			e.RolledBackAt = &t
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// stackTarget is a container that belongs to a stack this server manages.
type stackTarget struct {
	stack       string
	composeYAML string
	proj        *composetypes.Project
	svc         *composetypes.ServiceConfig
	confirmed   *stacks.Confirmation
}

// accept records the confirmed outside changes of the stack as reviewed.
func (t *stackTarget) accept(ctx context.Context) error {
	if t == nil || t.confirmed == nil {
		return nil
	}
	return t.confirmed.Accept(ctx)
}

// stackTarget returns nil for containers outside any managed stack
// (plain `docker run`, compose projects Dockmesh doesn't own, a stack of
// another host with the same name).
func (s *Service) stackTarget(ctx context.Context, info *container.InspectResponse, userID string) (*stackTarget, error) {
	stack, err := s.localStack(ctx, info.Config)
	if err != nil || stack == "" {
		return nil, err
	}
	service := info.Config.Labels[compose.LabelService]
	snap, err := s.stacks.Snapshot(stack)
	if err != nil {
		return nil, fmt.Errorf("load stack %s: %w", stack, err)
	}
	// A confirmation covers the referenced files too, so it only matches a
	// snapshot that has them.
	if err := deploy.AddReferencedFiles(ctx, s.globals, s.stacks, snap, []byte(snap.Detail.Compose), snap.ActiveOverride, snap.OverrideFile); err != nil {
		return nil, fmt.Errorf("load stack %s: %w", stack, err)
	}
	confirmed, err := stacks.RequireConfirmed(ctx, snap)
	if err != nil {
		return nil, err
	}
	dir, err := s.stacks.Dir(stack)
	if err != nil {
		return nil, err
	}
	detail := snap.Detail
	env, err := s.globals.Merge(ctx, detail.Env)
	if err != nil {
		return nil, fmt.Errorf("load stack %s: %w", stack, err)
	}
	operations.FromContext(ctx).AddSecrets(operations.EnvValues(env)...)
	proj, err := loadChecked(deploy.WithSnapshotFiles(ctx, snap), dir, stack, detail.Compose, env)
	if err != nil {
		return nil, fmt.Errorf("load stack %s: %w", stack, err)
	}
	if s.mayMount != nil {
		if err := s.mayMount(ctx, compose.MountsOf(proj), userID); err != nil {
			return nil, err
		}
	}
	svc, ok := proj.Services[service]
	if !ok {
		return nil, fmt.Errorf("service %s is no longer in stack %s; redeploy the stack instead", service, stack)
	}
	if svc.Image == "" {
		return nil, fmt.Errorf("service %s in stack %s has no image", service, stack)
	}
	return &stackTarget{stack: stack, composeYAML: detail.Compose, proj: proj, svc: &svc, confirmed: confirmed}, nil
}

// loadChecked parses the checked compose file from a staging copy, as a
// deploy does, so only the referenced files ctx carries are read besides
// it. Relative paths point at the stack directory.
func loadChecked(ctx context.Context, stackDir, stack, composeYAML, env string) (*composetypes.Project, error) {
	staged, cleanup, err := host.WriteStagingDir(stack, composeYAML, env)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := compose.StageStackFiles(ctx, staged); err != nil {
		return nil, err
	}
	proj, err := compose.LoadProject(ctx, staged, stack, env)
	if err != nil {
		return nil, err
	}
	compose.RebaseStagedPaths(proj, staged, stackDir)
	return proj, nil
}

// swapService moves every container of the stack service onto image,
// one at a time. If one fails, the replicas already moved are put back
// on fallback so the service doesn't end up split across two images.
// Returns the new ID of the container called name.
func (s *Service) swapService(ctx context.Context, cli *client.Client, st *stackTarget, name, image, fallback string) (string, error) {
	if compose.EngineOf(ctx) == compose.EngineCompose {
		return s.swapWithLibrary(ctx, cli, st, name, image, fallback)
	}
	cs, err := compose.ServiceContainers(ctx, cli, st.stack, st.svc.Name)
	if err != nil {
		return "", err
	}
	op := operations.FromContext(ctx)
	warnings, err := compose.WaitDependencies(ctx, cli, st.proj, st.svc.Name)
	if err != nil {
		return "", err
	}
	for _, w := range warnings {
		op.Logf("warn", "%s", w)
	}
	dependents, err := compose.FindDependents(ctx, cli, st.proj, st.svc.Name)
	if err != nil {
		return "", err
	}
	// Also after a failure: the old container was stopped and started
	// again, which cuts off what shares its network.
	defer func() {
		if err := dependents.Renew(ctx, cli); err != nil {
			op.Logf("error", "%s", err)
			slog.Error("updater: renew dependents failed", "stack", st.stack, "service", st.svc.Name, "err", err)
		}
	}()
	var done []string
	var picked string
	for _, c := range cs {
		if compose.IsParked(c) {
			continue
		}
		op.Logf("info", "replacing %s", containerNameOf(c))
		id, err := s.swapReplica(ctx, cli, st, c.ID, image)
		if err != nil {
			op.Logf("error", "%s: %s", containerNameOf(c), err)
			for _, d := range done {
				op.Logf("warn", "putting %s back on the previous image", shortID(d))
				if _, rerr := s.swapReplica(context.WithoutCancel(ctx), cli, st, d, fallback); rerr != nil {
					slog.Error("updater: put replica back failed", "stack", st.stack, "container", d, "err", rerr)
				}
			}
			return "", err
		}
		done = append(done, id)
		if containerNameOf(c) == name {
			picked = id
		}
	}
	if picked == "" && len(done) > 0 {
		picked = done[0]
	}
	return picked, nil
}

// swapWithLibrary is swapService on a host with the compose engine. The
// library replaces the replicas, so hooks and secrets or configs without a
// file are set up as a deploy does.
func (s *Service) swapWithLibrary(ctx context.Context, cli *client.Client, st *stackTarget, name, image, fallback string) (string, error) {
	op := operations.FromContext(ctx)
	dependents, err := compose.FindDependents(ctx, cli, st.proj, st.svc.Name)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := dependents.Renew(ctx, cli); err != nil {
			op.Logf("error", "%s", err)
			slog.Error("updater: renew dependents failed", "stack", st.stack, "service", st.svc.Name, "err", err)
		}
	}()
	engine := compose.NewService(s.docker, s.stacks)
	if s.auth != nil {
		engine.SetAuthResolver(s.auth)
	}
	op.Logf("info", "replacing the replicas of %s one by one", st.svc.Name)
	res, err := engine.ReplaceService(ctx, st.proj, st.svc.Name, image, fallback)
	for _, e := range res.Errors {
		op.Logf("error", "%s", e)
	}
	if err != nil {
		return "", err
	}
	cs, err := compose.ServiceContainers(ctx, cli, st.stack, st.svc.Name)
	if err != nil {
		return "", err
	}
	var picked string
	for _, c := range cs {
		if !compose.IsParked(c) && (containerNameOf(c) == name || picked == "") {
			picked = c.ID
		}
	}
	return picked, nil
}

func (s *Service) swapReplica(ctx context.Context, cli *client.Client, st *stackTarget, containerID, image string) (string, error) {
	res, err := cli.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("inspect: %w", err)
	}
	old := res.Container
	cfg, hostCfg, netCfg, svc, err := compose.ServiceContainerConfig(ctx, cli, st.proj, st.svc.Name)
	if err != nil {
		return "", err
	}
	if image != svc.Image {
		compose.MarkOutdated(cfg)
	}
	cfg.Image = image
	compose.NumberReplica(cfg, strings.TrimPrefix(old.Name, "/"))
	mask := func(err error) error { return compose.MaskValues(st.proj, err, compose.EnvValues(cfg)...) }
	return swapContainer(ctx, cli, &old, newSpec{cfg: cfg, hostCfg: hostCfg, netCfg: netCfg, health: svc, mask: mask})
}

// recordStack adds a deploy-history row so the stack's history shows
// that its containers now run a different image than the last deploy.
func (s *Service) recordStack(ctx context.Context, st *stackTarget, userID, note, image string) {
	if s.history == nil {
		return
	}
	services := []stacks.DeployHistoryService{{Service: st.svc.Name, Image: image}}
	// The containers keep the override they were deployed with.
	env, err := s.history.LastEnvironment(ctx, st.stack)
	if err != nil {
		slog.Warn("updater: read stack history failed", "stack", st.stack, "err", err)
	}
	if _, err := s.history.RecordEnvironment(ctx, st.stack, "local", st.composeYAML, env, note, userID, services); err != nil {
		slog.Warn("updater: record stack history failed", "stack", st.stack, "err", err)
	}
}

// imageConfig is the config of an image, nil when it can't be read.
func imageConfig(ctx context.Context, cli *client.Client, ref string) *dockerspec.DockerOCIImageConfig {
	info, err := cli.ImageInspect(ctx, ref)
	if err != nil {
		slog.Warn("updater: inspect current image", "image", ref, "err", err)
		return nil
	}
	return info.Config
}

// standaloneSpec rebuilds a non-stack container from its own inspected
// config with a new image. The inspected config already holds the old
// image's defaults; those are dropped so the new image's apply, and only
// what the container set itself is carried over. Without the old image's
// config everything is kept.
func standaloneSpec(info *container.InspectResponse, image string, oldImg, newImg *dockerspec.DockerOCIImageConfig) newSpec {
	cfg := *info.Config
	cfg.Image = image
	dropImageDefaults(&cfg, oldImg)
	health := cfg.Healthcheck
	if health == nil && newImg != nil {
		health = newImg.Healthcheck
	}
	if info.Config.Volumes != nil {
		cfg.Volumes = make(map[string]struct{}, len(info.Config.Volumes))
		for k, v := range info.Config.Volumes {
			cfg.Volumes[k] = v
		}
	}
	hostCfg := *info.HostConfig
	hostCfg.Mounts = append([]mount.Mount(nil), info.HostConfig.Mounts...)

	netCfg := &dnetwork.NetworkingConfig{}
	if info.NetworkSettings != nil && len(info.NetworkSettings.Networks) > 0 {
		netCfg.EndpointsConfig = make(map[string]*dnetwork.EndpointSettings, len(info.NetworkSettings.Networks))
		short := shortID(info.ID)
		for netName, ep := range info.NetworkSettings.Networks {
			if ep == nil {
				continue
			}
			// Docker adds the container's short ID as an alias; the new
			// container gets its own.
			var aliases []string
			for _, a := range ep.Aliases {
				if a != short {
					aliases = append(aliases, a)
				}
			}
			netCfg.EndpointsConfig[netName] = &dnetwork.EndpointSettings{
				IPAMConfig: ep.IPAMConfig,
				Links:      ep.Links,
				Aliases:    aliases,
				DriverOpts: ep.DriverOpts,
			}
		}
	}
	mask := func(err error) error { return compose.MaskEnv(err, &cfg) }
	return newSpec{cfg: &cfg, hostCfg: &hostCfg, netCfg: netCfg, health: compose.HealthFromConfig(health), mask: mask}
}

// dropImageDefaults removes from cfg what it inherited from img, so the
// container create applies the defaults of the image it runs now. An
// entrypoint set on the container keeps its command, as docker resets
// the image command when the entrypoint is overridden. The user is kept:
// one set on the container can't be told apart from the image's, and
// dropping it could run the new container as root.
func dropImageDefaults(cfg *container.Config, img *dockerspec.DockerOCIImageConfig) {
	if img == nil {
		return
	}
	inherited := make(map[string]bool, len(img.Env))
	for _, e := range img.Env {
		inherited[e] = true
	}
	cfg.Env = slices.DeleteFunc(slices.Clone(cfg.Env), func(e string) bool { return inherited[e] })
	entrypointInherited := slices.Equal(cfg.Entrypoint, img.Entrypoint)
	if entrypointInherited {
		cfg.Entrypoint = nil
		if slices.Equal(cfg.Cmd, img.Cmd) {
			cfg.Cmd = nil
		}
	}
	if cfg.WorkingDir == img.WorkingDir {
		cfg.WorkingDir = ""
	}
	if cfg.StopSignal == img.StopSignal {
		cfg.StopSignal = ""
	}
	if img.Healthcheck != nil && reflect.DeepEqual(cfg.Healthcheck, img.Healthcheck) {
		cfg.Healthcheck = nil
	}
	if len(img.Labels) > 0 && cfg.Labels != nil {
		labels := maps.Clone(cfg.Labels)
		for k, v := range img.Labels {
			if labels[k] == v {
				delete(labels, k)
			}
		}
		cfg.Labels = labels
	}
}

func containerLabels(info *container.InspectResponse) map[string]string {
	if info.Config == nil {
		return nil
	}
	return info.Config.Labels
}

func containerNameOf(c container.Summary) string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func normalizeImageRef(ref string) string {
	// If the ref has no tag, docker treats it as :latest.
	// Only check the final path segment so `localhost:5000/foo` doesn't
	// get misread as `localhost` + tag `5000/foo`.
	lastSlash := strings.LastIndex(ref, "/")
	tagPart := ref[lastSlash+1:]
	if !strings.Contains(tagPart, ":") {
		return ref + ":latest"
	}
	return ref
}

// sanitizeTag builds a rollback tag in the form <repo>:<original-tag>-rollback-<ts>.
func sanitizeTag(ref string, ts int64) string {
	return fmt.Sprintf("%s%d", rollbackPrefix(ref), ts)
}

// rollbackPrefix is the part of every rollback tag for ref before the
// timestamp.
func rollbackPrefix(ref string) string {
	lastSlash := strings.LastIndex(ref, "/")
	tagPart := ref[lastSlash+1:]
	colon := strings.LastIndex(tagPart, ":")
	if colon < 0 {
		return ref + ":rollback-"
	}
	repo := ref[:lastSlash+1+colon]
	tag := tagPart[colon+1:]
	return fmt.Sprintf("%s:%s-rollback-", repo, tag)
}
