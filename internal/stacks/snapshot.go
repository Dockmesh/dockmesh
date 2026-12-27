package stacks

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"syscall"
)

// Snapshot is the stack files read once. Detail and Meta hold the bytes
// whose checksums were compared, so a caller that builds containers from
// them uses exactly what was checked, not a later read a container could
// have swapped in between.
type Snapshot struct {
	Name   string
	Detail *Detail
	// Meta is the content of the meta file, nil when there is none.
	Meta []byte
	// ActiveOverride is the default environment override the meta file
	// names, OverrideFile the content of its compose.<env>.yaml (nil when
	// missing).
	ActiveOverride string
	OverrideFile   []byte
	// EnvFiles are the files env_file entries and the file: of the stack's
	// configs name, by path in the stack folder. Only Swarm deploys read
	// them.
	EnvFiles map[string]EnvFile
	// MissingFile is why the referenced files could not be listed when one
	// isn't in the stack folder.
	MissingFile error
	// Changed lists the tracked files and env files that differ from what
	// Dockmesh recorded.
	Changed []string
	sums    map[string]string
	links   []Link
}

// ChangeToken names the outside changes of s: the listed files with the
// checksums they had when they were read. A confirmation sends it back, so
// a file that changed again after the list was shown is not accepted with
// it. It is "" when nothing changed.
func (s *Snapshot) ChangeToken() string {
	if len(s.Changed) == 0 {
		return ""
	}
	parts := []string{"files", s.Name}
	for _, f := range s.Changed {
		parts = append(parts, f, s.sums[f], s.sums[linkRow+f], s.sums[envFileRow+f], s.sums[mountRow+f])
	}
	return ConfirmToken(parts...)
}

// SameFiles reports whether o read the same files with the same content
// as s.
func (s *Snapshot) SameFiles(o *Snapshot) bool {
	return s.Name == o.Name && maps.Equal(s.sums, o.sums)
}

// differing lists the files that s and o read with different content or
// that only one of them read.
func (s *Snapshot) differing(o *Snapshot) []string {
	var out []string
	add := func(row string) {
		for _, prefix := range []string{envFileRow, linkRow, mountRow} {
			row = strings.TrimPrefix(row, prefix)
		}
		out = append(out, row)
	}
	for f, sum := range s.sums {
		if got, ok := o.sums[f]; !ok || got != sum {
			add(f)
		}
	}
	for f := range o.sums {
		if _, ok := s.sums[f]; !ok {
			add(f)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// tokenKey keys the confirm tokens. A token in a 409 must not let its
// reader test guesses of a file's content offline; one from before a
// restart asks again.
var tokenKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}()

// ConfirmToken is a keyed checksum over parts, for a 409 whose retry must
// confirm exactly what it listed.
func ConfirmToken(parts ...string) string {
	h := hmac.New(sha256.New, tokenKey)
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(p))
		_, _ = io.WriteString(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Snapshot reads the tracked files of stack name once and compares them
// with the recorded checksums. A stack without any recorded checksum is
// recorded as it is now, as ModifiedOutside does. Links that are held
// return a *LinkError and raise a notice.
func (m *Manager) Snapshot(name string) (*Snapshot, error) {
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	var recorded map[string]string
	if m.sums != nil {
		if recorded, err = m.sums.get(name); err != nil {
			return nil, err
		}
	}
	files, err := filesOf(dir, recorded)
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{Name: name, sums: map[string]string{}}
	content := map[string][]byte{}
	var held []Link
	read := func(f string) ([]byte, error) {
		t, err := readTracked(dir, f, recorded)
		if err != nil {
			return nil, err
		}
		if t.held {
			held = append(held, *t.link)
			return nil, nil
		}
		if t.sum == unreadableSum && slices.Contains(trackedFiles, f) {
			return nil, fmt.Errorf("%s of stack %s is not a regular file or too large", f, name)
		}
		snap.sums[f] = t.sum
		if t.link != nil {
			snap.sums[linkRow+f] = t.link.target
			snap.links = append(snap.links, *t.link)
		}
		if m.sums != nil && len(recorded) > 0 && t.differs(f, recorded) {
			snap.Changed = append(snap.Changed, f)
		}
		return t.data, nil
	}
	for _, f := range trackedFiles {
		if content[f], err = read(f); err != nil {
			return nil, err
		}
	}
	var active struct {
		ActiveEnvironment string `json:"active_environment"`
	}
	if b := content[MetaFileName]; b != nil && json.Unmarshal(b, &active) == nil && overrideName.MatchString(active.ActiveEnvironment) {
		snap.ActiveOverride = active.ActiveEnvironment
	}
	// Only the active override is kept; the others are hashed and dropped.
	for _, f := range files[len(trackedFiles):] {
		b, err := read(f)
		if err != nil {
			return nil, err
		}
		if snap.ActiveOverride != "" && f == "compose."+snap.ActiveOverride+".yaml" {
			snap.OverrideFile = b
		}
	}
	if len(held) > 0 {
		err := &LinkError{Stack: name, Links: held}
		m.reportHeldLinks(context.Background(), err)
		return nil, err
	}
	sort.Strings(snap.Changed)
	if m.sums != nil && len(recorded) == 0 {
		if err := m.recordSnapshot(snap); err != nil {
			return nil, err
		}
	}
	compose, ok := content["compose.yaml"]
	if !ok || compose == nil {
		return nil, ErrNotFound
	}
	env, err := m.envFrom(content[".env.age"], content[".env"])
	if err != nil {
		return nil, err
	}
	snap.Detail = &Detail{
		Name:           name,
		Compose:        string(compose),
		Env:            env,
		ComposeVersion: contentVersion(string(compose)),
		EnvVersion:     contentVersion(env),
	}
	if strings.TrimSpace(snap.Detail.Compose) == "" {
		snap.Detail.Status = "needs_recovery"
	}
	snap.Meta = content[MetaFileName]
	return snap, nil
}

// envFrom is readEnv on bytes already read.
func (m *Manager) envFrom(age, plain []byte) (string, error) {
	if age != nil {
		if m.secrets == nil || !m.secrets.Enabled() {
			return "", errors.New("found .env.age but secrets service is disabled")
		}
		pt, err := m.secrets.Decrypt(age)
		if err != nil {
			return "", fmt.Errorf("decrypt .env.age: %w", err)
		}
		return string(pt), nil
	}
	return string(plain), nil
}

// AcceptSnapshot records the files of snap as reviewed: the checksums of
// the bytes the snapshot holds, not of what is on disk by now.
func (m *Manager) AcceptSnapshot(ctx context.Context, snap *Snapshot) error {
	if err := m.recordSnapshot(snap); err != nil {
		return err
	}
	m.resolveNotice(ctx, GitDeployHeldNoticeKey(snap.Name))
	return nil
}

func (m *Manager) recordSnapshot(snap *Snapshot) error {
	if m.sums == nil {
		return nil
	}
	for f, sum := range snap.sums {
		if strings.HasPrefix(f, linkRow) {
			continue
		}
		if err := m.sums.setLinked(snap.Name, f, sum, snap.sums[linkRow+f]); err != nil {
			return err
		}
	}
	return nil
}

// CheckSnapshotOverride is Manager.CheckOverride against the override content the
// snapshot holds.
func (m *Manager) CheckSnapshotOverride(snap *Snapshot, override string) error {
	if m.sums == nil || override == "" {
		return nil
	}
	if !overrideName.MatchString(override) {
		return fmt.Errorf("invalid environment name %q", override)
	}
	recorded, err := m.sums.get(snap.Name)
	if err != nil {
		return err
	}
	if recorded[overrideRow] != override+":"+snap.sums["compose."+override+".yaml"] {
		return fmt.Errorf("%w: %s", ErrOverrideUnconfirmed, override)
	}
	return nil
}

// OverrideContent reads compose.<override>.yaml of snap's stack and refuses
// it unless it still has the checksum the snapshot recorded.
func (m *Manager) OverrideContent(snap *Snapshot, override string) ([]byte, error) {
	if !overrideName.MatchString(override) {
		return nil, fmt.Errorf("invalid environment name %q", override)
	}
	if override == snap.ActiveOverride && snap.OverrideFile != nil {
		return snap.OverrideFile, nil
	}
	dir, err := m.safeDir(snap.Name)
	if err != nil {
		return nil, err
	}
	f := "compose." + override + ".yaml"
	b, err := readInFolder(dir, f)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(b)
	if want, ok := snap.sums[f]; !ok || want != hex.EncodeToString(h[:]) {
		return nil, fmt.Errorf("%w: %s", ErrModifiedOutside, f)
	}
	return b, nil
}

// ReadOverride reads compose.<override>.yaml of the stack directory dir,
// nil when it doesn't exist.
func ReadOverride(dir, override string) ([]byte, error) {
	if !overrideName.MatchString(override) {
		return nil, fmt.Errorf("invalid environment name %q", override)
	}
	b, err := readInFolder(dir, "compose."+override+".yaml")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// readInFolder reads the regular file name directly in dir through an
// os.Root, so a symlink can't lead it out of the folder.
func readInFolder(dir, name string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxTrackedSize {
		return nil, fmt.Errorf("%s is not a regular file or too large", name)
	}
	return io.ReadAll(io.LimitReader(f, maxTrackedSize))
}
