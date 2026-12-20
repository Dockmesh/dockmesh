// Package stacklock holds one lock per stack and target, shared by every
// operation that recreates a stack's containers, so two of them never fight
// over the same names and replicas. A maintenance lock takes all stacks of a
// set of targets at once.
package stacklock

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// TargetKind says what a stack is deployed to.
type TargetKind string

const (
	KindHost    TargetKind = "host"
	KindCluster TargetKind = "cluster"
)

// Target is what a stack runs on.
type Target struct {
	Kind TargetKind
	ID   string
}

// Host returns the target for a host id; "" is the local host.
func Host(id string) Target {
	if id == "" {
		id = "local"
	}
	return Target{Kind: KindHost, ID: id}
}

// Key identifies one stack on one target.
type Key struct {
	Target Target
	Stack  string
}

// HostKey is the key of stack on host id.
func HostKey(id, stack string) Key { return Key{Target: Host(id), Stack: stack} }

// TargetKey holds stack by name whatever its target, for the operations
// that may give a stack its target: two of them must not each find it
// free and deploy it to two different places.
func TargetKey(stack string) Key { return Key{Target: Target{Kind: "stack"}, Stack: stack} }

// JoinKey holds host id while it joins or leaves a Swarm, whichever
// cluster that is, so two of these never run on one host at once.
func JoinKey(id string) Key { return Key{Target: Target{Kind: "swarm-join", ID: id}} }

// ClusterKey is the key of stack on Swarm cluster id.
func ClusterKey(id, stack string) Key {
	return Key{Target: Target{Kind: KindCluster, ID: id}, Stack: stack}
}

// Operation names shown to whoever finds a stack busy.
const (
	OpDeploy      = "deploy"
	OpScale       = "scale"
	OpRolling     = "rolling update"
	OpImageUpdate = "image update"
	// OpSwarmUpdate holds a stack on a cluster while Swarm rolls out an
	// update of its services.
	OpSwarmUpdate = "Swarm rolling update"
	OpRollback    = "image rollback"
	OpGitDeploy   = "git auto-deploy"
	OpAutoScale   = "auto-scaling"
	OpMaintenance = "maintenance"
	// OpNodeAvailability holds ClusterKey(cluster, "node:"+node id) while
	// a Swarm node's availability changes.
	OpNodeAvailability = "node availability change"
	// OpNodeJoin holds ClusterKey(cluster, "nodes") and JoinKey(host)
	// while a host joins the Swarm as a worker.
	OpNodeJoin = "node join"
	// OpNodeRemove holds ClusterKey(cluster, "node:"+node id) and the
	// node host's JoinKey while a worker leaves the Swarm, and
	// ClusterKey(cluster, "nodes") while it is drained.
	OpNodeRemove = "node remove"
	// OpJoinTokensRotate holds ClusterKey(cluster, "nodes") while the
	// join tokens are rotated, so no join runs with the old one.
	OpJoinTokensRotate = "join token rotation" //nolint:gosec // G101: an operation name
	// OpServerUpdate holds every stack while the server installs a new version.
	OpServerUpdate = "server update"
	// OpAgentUpdate holds a host's stacks while its agent restarts into
	// a new version.
	OpAgentUpdate = "agent update"
	OpDelete      = "delete"
	OpStop        = "stop"
	OpSave        = "file save"
	OpEnvironment = "environment change"
	OpContainer   = "container action"
	// OpCleanup finishes or undoes a redeploy that a crash interrupted.
	OpCleanup = "cleanup after an interrupted deploy"
	// OpMigration holds a stack on both hosts of a migration while it
	// stops, copies, starts or restores it.
	OpMigration = "migration"
	// OpDependency leaves out which stack needs the dependency: the caller
	// who finds it busy may have no access to that stack.
	OpDependency = "dependency deploy"
	// OpRestore holds a stack on a cluster while a backup restores its
	// volumes.
	OpRestore = "backup restore"
	// OpBackup is a backup run that stopped the stack's services.
	OpBackup = "backup"
	// OpObjectRotation holds a stack on a cluster while its services are
	// switched to a new version of a secret or config.
	OpObjectRotation = "secret or config rotation"
)

// ErrBusy matches every BusyError.
var ErrBusy = errors.New("stack is busy")

// BusyError reports the operation that holds a stack.
type BusyError struct {
	Stack     string
	Operation string
	Since     time.Time
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("stack %s is busy: %s running since %s", e.Stack, e.Operation, e.Since.UTC().Format(time.RFC3339))
}

func (e *BusyError) Is(target error) bool { return target == ErrBusy }

type holder struct {
	op    string
	since time.Time
}

// Locks is safe for concurrent use. A nil *Locks locks nothing.
type Locks struct {
	mu        sync.Mutex
	held      map[Key]holder
	maint     map[Target]holder
	changed   chan struct{}
	now       func() time.Time
	onRelease []func(Key)
}

func New() *Locks {
	return &Locks{
		held:    make(map[Key]holder),
		maint:   make(map[Target]holder),
		changed: make(chan struct{}),
		now:     time.Now,
	}
}

func noop() {}

// OnRelease registers fn to run, in its own goroutine, after a stack lock
// is released. When a maintenance lock ends, fn gets the target's key with
// an empty Stack: every stack of that target became free.
func (l *Locks) OnRelease(fn func(Key)) {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.onRelease = append(l.onRelease, fn)
	l.mu.Unlock()
}

func (l *Locks) releasedLocked(keys ...Key) {
	for _, fn := range l.onRelease {
		for _, k := range keys {
			go fn(k)
		}
	}
}

// TryLock takes the lock for key or returns a *BusyError naming the
// operation that holds it. The returned release may be called more than once.
func (l *Locks) TryLock(key Key, op string) (func(), error) {
	if l == nil {
		return noop, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tryLocked(key, op)
}

func (l *Locks) tryLocked(key Key, op string) (func(), error) {
	if h, ok := l.maint[key.Target]; ok {
		return nil, &BusyError{Stack: key.Stack, Operation: h.op, Since: h.since}
	}
	if h, ok := l.held[key]; ok {
		return nil, &BusyError{Stack: key.Stack, Operation: h.op, Since: h.since}
	}
	l.held[key] = holder{op: op, since: l.now()}
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			delete(l.held, key)
			l.broadcastLocked()
			l.releasedLocked(key)
			l.mu.Unlock()
		})
	}, nil
}

// cleanupWait is longer than the stop and start of a cleanup usually take.
const cleanupWait = time.Minute

// TryLockAfterCleanup is TryLock, but waits up to cleanupWait while an
// OpCleanup holds key: nobody started it who could be told to come back
// later. Whoever else holds key, also right after the cleanup, refuses it
// at once, because the caller's checks may no longer hold after that
// operation.
func (l *Locks) TryLockAfterCleanup(ctx context.Context, key Key, op string) (func(), error) {
	if l == nil {
		return noop, nil
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupWait)
	defer cancel()
	for {
		l.mu.Lock()
		release, err := l.tryLocked(key, op)
		wait := l.changed
		l.mu.Unlock()
		var busy *BusyError
		if !errors.As(err, &busy) || busy.Operation != OpCleanup {
			return release, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, err
		}
	}
}

// Lock waits until key is free and takes it. When ctx ends first it returns
// the *BusyError of the operation that still holds the stack.
func (l *Locks) Lock(ctx context.Context, key Key, op string) (func(), error) {
	if l == nil {
		return noop, nil
	}
	for {
		l.mu.Lock()
		release, err := l.tryLocked(key, op)
		wait := l.changed
		l.mu.Unlock()
		if err == nil {
			return release, nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, fmt.Errorf("%w (%w)", err, ctx.Err())
		}
	}
}

// Maintenance takes every stack lock of targets: from the call on, new locks
// on them are refused, and it waits up to timeout for the running ones to
// finish. On timeout it gives the targets back and names the stacks still
// busy.
func (l *Locks) Maintenance(ctx context.Context, targets []Target, op string, timeout time.Duration) (func(), error) {
	if l == nil {
		return noop, nil
	}
	targets = slices.Clone(targets)
	l.mu.Lock()
	for _, t := range targets {
		if h, ok := l.maint[t]; ok {
			l.mu.Unlock()
			return nil, fmt.Errorf("%w: %s of %s running since %s", ErrBusy, h.op, t.ID, h.since.UTC().Format(time.RFC3339))
		}
	}
	since := l.now()
	for _, t := range targets {
		l.maint[t] = holder{op: op, since: since}
	}
	l.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			keys := make([]Key, 0, len(targets))
			for _, t := range targets {
				delete(l.maint, t)
				keys = append(keys, Key{Target: t})
			}
			l.broadcastLocked()
			l.releasedLocked(keys...)
			l.mu.Unlock()
		})
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		l.mu.Lock()
		busy := l.busyOnLocked(targets)
		wait := l.changed
		l.mu.Unlock()
		if len(busy) == 0 {
			return release, nil
		}
		select {
		case <-wait:
		case <-ctx.Done():
			release()
			return nil, fmt.Errorf("%w: still running: %s (%w)", ErrBusy, strings.Join(busy, ", "), ctx.Err())
		}
	}
}

func (l *Locks) busyOnLocked(targets []Target) []string {
	var busy []string
	for k, h := range l.held {
		if slices.Contains(targets, k.Target) {
			busy = append(busy, k.Stack+" ("+h.op+")")
		}
	}
	slices.Sort(busy)
	return busy
}

func (l *Locks) broadcastLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}
