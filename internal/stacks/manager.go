package stacks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockmesh/dockmesh/internal/composekeys"
	"github.com/dockmesh/dockmesh/internal/envfile"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/pki"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/secrets"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
	"github.com/fsnotify/fsnotify"
)

// selfWriteWindow bounds how long after a Manager-initiated write we
// still classify the resulting fsnotify event as "ours". Filesystem
// notifications usually arrive within milliseconds; 2s is generous
// enough for slow disks while small enough that a real external edit
// arriving moments later is still seen.
const selfWriteWindow = 2 * time.Second

// Manager is the filesystem-backed stack registry.
// Layout: <root>/<name>/compose.yaml (+ optional .env / .env.age, .dockmesh.meta.json).
// The filesystem is the source of truth; the DB only holds metadata.
// When the secrets service is enabled, `.env` is stored as `.env.age` —
// plaintext never touches the disk.
type Manager struct {
	root    string
	rootAbs string
	watcher *fsnotify.Watcher
	secrets *secrets.Service

	mu     sync.RWMutex
	stacks map[string]*Stack

	// writeMu serialises Save and Update, so a save's version check and
	// its write are one step.
	writeMu sync.Mutex

	subsMu sync.Mutex
	subs   []chan Event

	// selfWrites tracks paths the manager itself just wrote so the
	// fsnotify "modified" event that follows can be suppressed instead
	// of fanned out as an "external edit" to subscribers. Fixes the
	// false-positive banner that fired every time git-sync rewrote
	// compose.yaml.
	selfWritesMu sync.Mutex
	selfWrites   map[string]time.Time

	sums         *SumStore
	envReadings  *EnvReadingStore
	envUnchecked atomic.Bool
	replicas     *ReplicaStore
	notices      *notices.Service
	files        *stackhelper.Helper
}

// Event is emitted when a stack file changes on disk from outside Dockmesh
// (external editor, git pull, rsync, etc.) — see concept §15.9.
type Event struct {
	Type string `json:"type"` // "modified" | "removed" | "created"
	Name string `json:"name"`
	File string `json:"file,omitempty"` // "compose.yaml" | ".env" | ""
}

type Stack struct {
	Name        string `json:"name"`
	ComposePath string `json:"compose_path"`
}

// StackDirMount is a read-write bind mount through which a service can
// write its own stack directory.
type StackDirMount struct {
	Service string `json:"service"`
	Source  string `json:"source"`
	Target  string `json:"target"`
}

type Detail struct {
	Name    string `json:"name"`
	Compose string `json:"compose"`
	Env     string `json:"env,omitempty"`
	// ComposeVersion and EnvVersion identify the content returned here; a
	// save sends them back to detect a file that changed in the meantime.
	ComposeVersion string `json:"compose_version,omitempty"`
	EnvVersion     string `json:"env_version,omitempty"`
	// EnvHidden is set when the caller may not read .env.
	EnvHidden bool `json:"env_hidden,omitempty"`
	// ModifiedOutside lists the stack files changed outside Dockmesh
	// since it last wrote them; the next deploy needs a confirmation.
	ModifiedOutside []string `json:"modified_outside,omitempty"`
	// ScalerPaused is set while the auto-scaler leaves the stack alone.
	ScalerPaused *ScalerPause `json:"scaler_paused,omitempty"`
	// MountsStackDir is set when WritableStackDirMounts is not empty.
	MountsStackDir bool `json:"mounts_stack_dir,omitempty"`
	// WritableStackDirMounts are the read-write bind mounts through which
	// a service can rewrite the files the stack deploys from.
	WritableStackDirMounts []StackDirMount `json:"writable_stack_dir_mounts,omitempty"`
	// SwarmNameWarnings says where the files of a host stack use labels or
	// network names of Swarm stacks.
	SwarmNameWarnings []string `json:"swarm_name_warnings,omitempty"`
	// ComposeWarnings lists the compose keys a deploy to a host would not
	// apply.
	ComposeWarnings []composekeys.Warning `json:"compose_warnings,omitempty"`
	// EnvReading is how .env is read for ${VAR}: compose or legacy.
	EnvReading string `json:"env_reading,omitempty"`
	// EnvReadingKeys are the keys of a legacy .env that compose's rules
	// read differently; EnvUnreadable is set when they can't read it.
	EnvReadingKeys []string `json:"env_reading_keys,omitempty"`
	EnvUnreadable  bool     `json:"env_unreadable,omitempty"`
	// EnvReadingsUnchecked is set while the start-up check of the readings
	// failed: every stack reads the legacy way and can't be switched.
	EnvReadingsUnchecked bool `json:"env_readings_unchecked,omitempty"`
	// ReplacedLinks are the links this save replaced with regular files
	// or removed.
	ReplacedLinks []safepath.Replaced `json:"replaced_links,omitempty"`
	// HeldLinks are the links that keep the stack from being used, and
	// HeldLinksToken confirms them when all of them can be.
	HeldLinks      []Link `json:"held_links,omitempty"`
	HeldLinksToken string `json:"held_links_token,omitempty"`
	// ReplicasKept is set for a stack adopted from the classic engine: a
	// deploy keeps the number of containers its services run.
	ReplicasKept bool `json:"replicas_kept,omitempty"`
	// ReplicasFromFile is set when a deploy sets the number of containers
	// from scale and deploy.replicas, so a scale lasts until then.
	ReplicasFromFile bool `json:"replicas_from_file,omitempty"`
	// Status is "ok" when compose.yaml exists and is non-empty.
	// "needs_recovery" means the stack record exists (filesystem entry
	// or deployment row) but the compose file is empty / missing — the
	// UI should offer the recovery flow instead of an empty editor.
	// Empty/omitted on Detail means "ok" for back-compat with existing
	// API consumers.
	Status string `json:"status,omitempty"`
}

var (
	ErrNotFound    = errors.New("stack not found")
	ErrExists      = errors.New("stack already exists")
	ErrInvalidName = errors.New("invalid stack name")
	ErrReserved    = errors.New("stack name is reserved")
	ErrPathEscape  = errors.New("stack path escapes root")
)

// Name validation per concept §15.5 (DNS-label-ish).
var stackNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$`)

var reservedNames = map[string]bool{
	"dockmesh": true,
	"agent":    true,
	"system":   true,
	"api":      true,
	"admin":    true,
	"config":   true,
}

// ValidateName enforces the concept §15.5 naming rules.
func ValidateName(name string) error {
	if len(name) < 2 || len(name) > 63 {
		return fmt.Errorf("%w: length must be 2..63", ErrInvalidName)
	}
	if !stackNameRe.MatchString(name) {
		return fmt.Errorf("%w: must match [a-z0-9][a-z0-9-]*[a-z0-9]", ErrInvalidName)
	}
	if reservedNames[name] {
		return ErrReserved
	}
	return nil
}

func NewManager(root string, secretsSvc *secrets.Service) (*Manager, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", root, err)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("fsnotify: %w", err)
	}
	m := &Manager{
		root:       root,
		rootAbs:    rootAbs,
		watcher:    w,
		secrets:    secretsSvc,
		stacks:     make(map[string]*Stack),
		selfWrites: make(map[string]time.Time),
	}
	if err := m.scan(); err != nil {
		return nil, err
	}
	// Watch the root (for new/deleted stack dirs) and each existing stack dir.
	if err := w.Add(root); err != nil {
		return nil, fmt.Errorf("watch %s: %w", root, err)
	}
	for name := range m.stacks {
		_ = w.Add(filepath.Join(m.rootAbs, name))
	}
	go m.watch()
	return m, nil
}

// Subscribe returns a channel that receives external-change events and a
// function to unsubscribe. The channel is closed when the caller unsubscribes.
func (m *Manager) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 16)
	m.subsMu.Lock()
	m.subs = append(m.subs, ch)
	m.subsMu.Unlock()
	return ch, func() {
		m.subsMu.Lock()
		defer m.subsMu.Unlock()
		for i, c := range m.subs {
			if c == ch {
				m.subs = append(m.subs[:i], m.subs[i+1:]...)
				close(ch)
				return
			}
		}
	}
}

// markSelfWrite remembers that the manager itself is about to write
// (or delete) path. The watcher consults isSelfWrite when an fsnotify
// event arrives and drops events that fall inside the recorded window
// so subscribers don't see "external edit" banners for our own writes.
func (m *Manager) markSelfWrite(path string) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return
	}
	m.selfWritesMu.Lock()
	m.selfWrites[abs] = time.Now()
	m.selfWritesMu.Unlock()
}

// isSelfWrite returns true when absPath was marked within the
// suppression window. Expired entries are evicted lazily so the map
// stays bounded over a long-running process.
func (m *Manager) isSelfWrite(absPath string) bool {
	m.selfWritesMu.Lock()
	defer m.selfWritesMu.Unlock()
	t, ok := m.selfWrites[absPath]
	if !ok {
		return false
	}
	if time.Since(t) > selfWriteWindow {
		delete(m.selfWrites, absPath)
		return false
	}
	return true
}

// stackDir is an open stack directory the manager writes to. Containers
// may have it mounted, so its files are never written through a link; the
// links a write replaced or removed are collected in links.
type stackDir struct {
	m     *Manager
	path  string
	root  *os.Root
	links []safepath.Replaced
}

func (m *Manager) openStackDir(dir string) (*stackDir, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &stackDir{m: m, path: dir, root: root}, nil
}

func (d *stackDir) close() { _ = d.root.Close() }

// write writes a stack file and records it as a self-write, so the
// resulting fsnotify event is suppressed.
func (d *stackDir) write(file string, data []byte, perm os.FileMode) error {
	path := filepath.Join(d.path, file)
	d.m.markSelfWrite(path)
	link, err := safepath.WriteFile(d.root, file, data, perm)
	if link != nil {
		d.links = append(d.links, *link)
	}
	if err != nil {
		return err
	}
	d.m.recordContent(path, data)
	return nil
}

// remove removes a stack file, recorded as a self-write like write.
func (d *stackDir) remove(file string) {
	path := filepath.Join(d.path, file)
	d.m.markSelfWrite(path)
	link := safepath.Link(d.root, file)
	if err := d.root.Remove(file); err == nil && link != nil {
		d.links = append(d.links, *link)
	}
	d.m.recordSum(path)
}

func (m *Manager) publish(ev Event) {
	m.subsMu.Lock()
	defer m.subsMu.Unlock()
	for _, ch := range m.subs {
		select {
		case ch <- ev:
		default:
			// Slow subscriber — drop rather than block the watcher loop.
		}
	}
}

func (m *Manager) scan() error {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if err := ValidateName(name); err != nil {
			continue
		}
		compose := filepath.Join(m.root, name, "compose.yaml")
		if _, err := os.Stat(compose); err == nil {
			m.stacks[name] = &Stack{Name: name, ComposePath: compose}
		}
	}
	return nil
}

func (m *Manager) watch() {
	for {
		select {
		case ev, ok := <-m.watcher.Events:
			if !ok {
				return
			}
			m.handleFSEvent(ev)
		case err, ok := <-m.watcher.Errors:
			if !ok {
				return
			}
			slog.Warn("stack watcher error", "err", err)
		}
	}
}

// handleFSEvent classifies a raw fsnotify event as either a stack-dir
// lifecycle event (create/remove in root) or a stack-file change (inside a
// stack dir) and publishes the result to subscribers.
func (m *Manager) handleFSEvent(ev fsnotify.Event) {
	abs, err := filepath.Abs(ev.Name)
	if err != nil {
		return
	}
	// Top-level event: a stack directory was created or removed.
	if filepath.Dir(abs) == m.rootAbs {
		name := filepath.Base(abs)
		if err := ValidateName(name); err != nil {
			return
		}
		switch {
		case ev.Op&fsnotify.Create != 0:
			_ = m.watcher.Add(abs)
			m.publish(Event{Type: "created", Name: name})
		case ev.Op&fsnotify.Remove != 0:
			_ = m.watcher.Remove(abs)
			m.mu.Lock()
			delete(m.stacks, name)
			m.mu.Unlock()
			m.publish(Event{Type: "removed", Name: name})
		}
		return
	}
	// File-level event inside a stack dir.
	parent := filepath.Dir(abs)
	if filepath.Dir(parent) != m.rootAbs {
		return
	}
	name := filepath.Base(parent)
	file := filepath.Base(abs)
	if file != "compose.yaml" && file != ".env" && file != ".dockmesh.meta.json" {
		return
	}
	if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 && ev.Op&fsnotify.Remove == 0 {
		return
	}
	// Suppress events for paths the manager just wrote itself — without
	// this, every Create/Update/git-sync produces a spurious "modified
	// outside Dockmesh" banner in the UI.
	if m.isSelfWrite(abs) {
		return
	}
	typ := "modified"
	if ev.Op&fsnotify.Remove != 0 {
		typ = "removed"
	}
	m.publish(Event{Type: typ, Name: name, File: file})
}

// safeDir validates the name and returns the absolute stack directory,
// guaranteeing it stays under the manager root.
func (m *Manager) safeDir(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	dir := filepath.Clean(filepath.Join(m.rootAbs, name))
	if dir != filepath.Join(m.rootAbs, name) || !strings.HasPrefix(dir, m.rootAbs+string(os.PathSeparator)) {
		return "", ErrPathEscape
	}
	return dir, nil
}

// Dir returns the absolute stack directory after validating the name and
// guaranteeing the path stays under the manager root.
func (m *Manager) Dir(name string) (string, error) {
	return m.safeDir(name)
}

// Root is the absolute folder that holds the stacks.
func (m *Manager) Root() string { return m.rootAbs }

func (m *Manager) List() []*Stack {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Stack, 0, len(m.stacks))
	for _, s := range m.stacks {
		out = append(out, s)
	}
	// Stable order — map iteration is randomised, and the UI polls
	// every 10s; without this sort the rows reshuffle between refreshes.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Has reports whether a stack with this name is currently tracked.
// Used by the adopt flow to decide whether a running compose project
// (keyed by its `com.docker.compose.project` label) is already under
// management — if so, discovery skips it and adoption rejects it.
func (m *Manager) Has(name string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.stacks[name]
	return ok
}

// DirExists reports whether anything occupies the stack's directory,
// whether or not it is a registered stack.
func (m *Manager) DirExists(name string) bool {
	dir, err := m.safeDir(name)
	if err != nil {
		return false
	}
	_, err = os.Lstat(dir)
	return !errors.Is(err, os.ErrNotExist)
}

// Get reads compose.yaml and the environment. Links that are held return a
// *LinkError; GetHeld has what can be shown of such a stack.
func (m *Manager) Get(name string) (*Detail, error) {
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	recorded, err := m.recordedSums(name)
	if err != nil {
		return nil, err
	}
	compose, err := readStackFile(dir, "compose.yaml", recorded)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	envStr, err := m.readEnvWith(dir, recorded)
	if err != nil {
		return nil, err
	}
	d := &Detail{
		Name:           name,
		Compose:        string(compose),
		Env:            envStr,
		ComposeVersion: contentVersion(string(compose)),
		EnvVersion:     contentVersion(envStr),
	}
	// Detect the empty/0-byte compose case the UI used to render as a
	// blank editor. Empty whitespace counts as needs_recovery too —
	// nobody intentionally writes a compose with only whitespace.
	if strings.TrimSpace(d.Compose) == "" {
		d.Status = "needs_recovery"
	}
	return d, nil
}

// GetHeld is the Detail of a stack whose links are held: the files that are
// not affected, without the environment.
func (m *Manager) GetHeld(held *LinkError) *Detail {
	d := &Detail{Name: held.Stack, HeldLinks: held.Links, HeldLinksToken: held.Token()}
	dir, err := m.safeDir(held.Stack)
	if err != nil {
		return d
	}
	recorded, err := m.recordedSums(held.Stack)
	if err != nil {
		return d
	}
	if b, err := readStackFile(dir, "compose.yaml", recorded); err == nil {
		d.Compose, d.ComposeVersion = string(b), contentVersion(string(b))
	}
	return d
}

// EnvToMask is the stack's environment for masking its values in the output
// of commands, also while a link to it is held: running containers may
// still have the values. It must not be shown, saved or deployed.
func (m *Manager) EnvToMask(name string) string {
	dir, err := m.safeDir(name)
	if err != nil {
		return ""
	}
	recorded, err := m.recordedSums(name)
	if err != nil {
		return ""
	}
	recorded = maps.Clone(recorded)
	if recorded == nil {
		recorded = map[string]string{}
	}
	if t, err := readTracked(dir, ".env", recorded); err == nil && t.link != nil {
		recorded[linkRow+".env"] = t.link.target
	}
	env, err := m.readEnvWith(dir, recorded)
	if err != nil {
		return ""
	}
	return env
}

// GetOrPlaceholder returns a Detail for a stack name even when the
// compose file is missing or unreadable, as long as there's external
// evidence the stack exists (handler decides what counts — usually a
// deployment row or running containers carrying the project label).
// Used by the recovery flow to render the stack-detail page when
// Get would otherwise 404.
func (m *Manager) GetOrPlaceholder(name string) *Detail {
	if err := ValidateName(name); err != nil {
		return nil
	}
	d, err := m.Get(name)
	if err == nil {
		return d
	}
	// Compose file missing entirely. Return an empty placeholder so the
	// UI can render the recovery panel rather than a 404.
	return &Detail{Name: name, Status: "needs_recovery"}
}

// readEnv prefers the encrypted `.env.age` when it exists (and decrypts
// via the secrets service) and falls back to plaintext `.env` for
// backward compatibility.
func (m *Manager) readEnv(dir string) (string, error) {
	recorded, err := m.recordedSums(filepath.Base(dir))
	if err != nil {
		return "", err
	}
	return m.readEnvWith(dir, recorded)
}

func (m *Manager) readEnvWith(dir string, recorded map[string]string) (string, error) {
	if ct, err := readStackFile(dir, ".env.age", recorded); err == nil {
		if m.secrets == nil || !m.secrets.Enabled() {
			return "", fmt.Errorf("found .env.age but secrets service is disabled")
		}
		pt, err := m.secrets.Decrypt(ct)
		if err != nil {
			return "", fmt.Errorf("decrypt .env.age: %w", err)
		}
		return string(pt), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Legacy plaintext fallback.
	b, err := readStackFile(dir, ".env", recorded)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// writeEnv writes the env content either encrypted (preferred) or
// plaintext (legacy) depending on whether the secrets service is active.
// The unused variant is removed so exactly one of the two files exists.
func (m *Manager) writeEnv(d *stackDir, env string) error {
	if env == "" {
		d.remove(".env")
		d.remove(".env.age")
		return nil
	}
	if m.secrets != nil && m.secrets.Enabled() {
		ct, err := m.secrets.Encrypt([]byte(env))
		if err != nil {
			return err
		}
		if err := d.write(".env.age", ct, 0o600); err != nil {
			return err
		}
		d.remove(".env")
		return nil
	}
	if err := d.write(".env", []byte(env), 0o600); err != nil {
		return err
	}
	d.remove(".env.age")
	return nil
}

func (m *Manager) Create(name, compose, env string) (*Detail, error) {
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.rootAbs, 0o755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o755); errors.Is(err, os.ErrExist) {
		return nil, ErrExists
	} else if err != nil {
		return nil, err
	}
	composePath := filepath.Join(dir, "compose.yaml")
	sd, err := m.openStackDir(dir)
	if err == nil {
		defer sd.close()
		err = sd.write("compose.yaml", []byte(compose), 0o644)
	}
	if err == nil {
		err = m.writeEnv(sd, env)
	}
	if err != nil {
		// A half-written directory would keep the name taken.
		_ = os.RemoveAll(dir)
		return nil, err
	}
	m.mu.Lock()
	m.stacks[name] = &Stack{Name: name, ComposePath: composePath}
	m.mu.Unlock()
	// Start watching the new dir so external edits also emit events.
	_ = m.watcher.Add(dir)
	return &Detail{Name: name, Compose: compose, Env: env}, nil
}

func (m *Manager) Update(name, compose, env string) (*Detail, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.update(name, compose, &env)
}

// UpdateCompose writes compose.yaml and leaves the stack's environment as
// it is on disk.
func (m *Manager) UpdateCompose(name, compose string) (*Detail, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.update(name, compose, nil)
}

// OpenEnv decrypts the content of an .env.age. It fails when no key of
// this server opens it, or secrets encryption is off.
func (m *Manager) OpenEnv(sealed []byte) (string, error) {
	return m.envFrom(sealed, nil)
}

// update writes the stack files; a nil env leaves .env as it is. The
// caller holds writeMu.
func (m *Manager) update(name, compose string, env *string) (*Detail, error) {
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	sd, err := m.openStackDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	defer sd.close()
	// Also after a failed write, which may have replaced a link before.
	defer func() { m.ReportReplacedLinks(context.Background(), name, sd.links) }()
	composePath := filepath.Join(dir, "compose.yaml")
	if err := sd.write("compose.yaml", []byte(compose), 0o644); err != nil {
		return nil, err
	}
	d := &Detail{Name: name, Compose: compose, ComposeVersion: contentVersion(compose)}
	if env != nil {
		if err := m.writeEnv(sd, *env); err != nil {
			return nil, err
		}
		d.Env, d.EnvVersion = *env, contentVersion(*env)
	}
	d.ReplacedLinks = sd.links
	// Refresh the in-memory registry. If the entry was dropped by an
	// fsnotify "removed" event before this Update (e.g. the recovery
	// flow rewriting a vanished compose.yaml), List() would otherwise
	// keep returning empty until the next process restart. Cheap to
	// re-set on every Update — keeps cache and disk in lockstep.
	m.mu.Lock()
	m.stacks[name] = &Stack{Name: name, ComposePath: composePath}
	m.mu.Unlock()
	_ = m.watcher.Add(dir)
	if held, err := m.HeldLinks(name); err == nil && held == nil {
		m.resolveNotice(context.Background(), linkHeldNoticeKey(name))
	}
	return d, nil
}

// ReencryptAllBetween encrypts every `.env.age` that newSvc can't open with
// newSvc, decrypting with oldSvc. Neither has to be the manager's own
// service. Files oldSvc can't open either are left alone and named. The
// others change all or not at all: a failed write puts the earlier ones
// back, and each file is replaced in one step.
func (m *Manager) ReencryptAllBetween(oldSvc, newSvc *secrets.Service) (n int, unreadable []string, err error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return 0, nil, err
	}
	type envFile struct {
		path     string
		old, new []byte
	}
	var files []envFile
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		agePath := filepath.Join(m.root, e.Name(), ".env.age")
		// Left by a rotation that was killed.
		stale, _ := filepath.Glob(filepath.Join(filepath.Dir(agePath), stackfiles.EnvTempPattern))
		for _, f := range stale {
			_ = os.Remove(f)
		}
		ct, err := ReadStackFile(agePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if errors.Is(err, ErrLinkHeld) {
			unreadable = append(unreadable, "stack "+e.Name()+" (.env.age is a link)")
			continue
		}
		if err != nil {
			return 0, nil, err
		}
		if _, err := newSvc.Decrypt(ct); err == nil {
			continue
		}
		pt, err := oldSvc.Decrypt(ct)
		if err != nil {
			slog.Warn("key rotation: no known key opens a stack's .env.age", "stack", e.Name(), "err", err)
			unreadable = append(unreadable, "stack "+e.Name()+" (.env.age)")
			continue
		}
		newCT, err := newSvc.Encrypt(pt)
		if err != nil {
			return 0, nil, fmt.Errorf("encrypt %s: %w", agePath, err)
		}
		files = append(files, envFile{agePath, ct, newCT})
	}
	for i, f := range files {
		if err := m.replaceEnv(f.path, f.new); err != nil {
			for _, done := range files[:i] {
				if undoErr := m.replaceEnv(done.path, done.old); undoErr != nil {
					err = errors.Join(err, undoErr)
				}
			}
			return 0, nil, err
		}
	}
	return len(files), unreadable, nil
}

// replaceEnv swaps a `.env.age` for the same content under another key. A
// file changed outside Dockmesh keeps its earlier checksum, so it stays
// marked as changed.
func (m *Manager) replaceEnv(path string, ct []byte) error {
	clean := true
	if m.sums != nil {
		recorded, err := m.sums.get(filepath.Base(filepath.Dir(path)))
		if err != nil {
			return err
		}
		if len(recorded) > 0 {
			before, err := readTracked(filepath.Dir(path), ".env.age", recorded)
			if err != nil {
				return err
			}
			clean = !before.differs(".env.age", recorded)
		}
	}
	m.markSelfWrite(path)
	if err := pki.WriteFileAtomicVia(stackfiles.EnvTempPattern, path, ct, 0o600); err != nil {
		return err
	}
	if clean {
		m.recordSum(path)
	}
	return nil
}

// SetFileHelper lets Delete remove stack data owned by other users, such
// as a database bind directory, through a helper container.
func (m *Manager) SetFileHelper(h *stackhelper.Helper) { m.files = h }

func (m *Manager) Delete(ctx context.Context, name string) error {
	dir, err := m.safeDir(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	realDir := dir
	if r, err := filepath.EvalSymlinks(m.rootAbs); err == nil {
		realDir = filepath.Join(r, name)
	}
	if err := m.files.RemoveAll(ctx, m.rootAbs, dir); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.stacks, name)
	m.mu.Unlock()
	if m.sums != nil {
		if err := m.sums.deleteStack(name); err != nil {
			slog.Warn("forget stack file checksums", "stack", name, "err", err)
		}
		for _, d := range []string{dir, realDir} {
			if err := m.sums.forgetLinksInto(d); err != nil {
				slog.Warn("forget links into the stack folder", "stack", name, "err", err)
			}
		}
	}
	if m.envReadings != nil {
		if err := m.envReadings.set(ctx, name, envfile.Compose); err != nil {
			slog.Warn("forget .env reading of stack", "stack", name, "err", err)
		}
	}
	if m.replicas != nil {
		if err := m.replicas.deleteStack(ctx, name); err != nil {
			slog.Warn("forget replica record of stack", "stack", name, "err", err)
		}
	}
	m.resolveNotice(ctx, GitDeployHeldNoticeKey(name))
	m.resolveNotice(ctx, linksReplacedNoticeKey(name))
	m.resolveNotice(ctx, linkHeldNoticeKey(name))
	return nil
}

func (m *Manager) Close() error {
	return m.watcher.Close()
}
