package stacks

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// envFileRow prefixes the sum rows of the files a Swarm deploy read for
// env_file entries; the rest of the row name is the path in the stack
// folder.
const envFileRow = "env_file:"

// EnvFile is a file a compose env_file entry names: its content, Missing,
// or the reason it can't be read.
type EnvFile struct {
	Content []byte
	Missing bool
	Err     error
}

func (f EnvFile) sum() string {
	switch {
	case f.Missing:
		return ""
	case f.Err != nil:
		return unreadableSum
	}
	h := sha256.Sum256(f.Content)
	return hex.EncodeToString(h[:])
}

// AddEnvFiles puts the env_file contents into snap. A file that differs
// from what the last deploy read counts as changed outside Dockmesh; one no
// deploy read before doesn't.
func (m *Manager) AddEnvFiles(snap *Snapshot, files map[string]EnvFile) error {
	snap.EnvFiles = files
	if m.sums == nil {
		return nil
	}
	recorded, err := m.sums.get(snap.Name)
	if err != nil {
		return err
	}
	for _, f := range slices.Sorted(maps.Keys(files)) {
		sum := files[f].sum()
		if was, ok := recorded[envFileRow+f]; ok && (sum != was || sum == unreadableSum) {
			snap.Changed = append(snap.Changed, f)
		}
		snap.sums[envFileRow+f] = sum
	}
	slices.Sort(snap.Changed)
	return nil
}

// RecordSnapshotEnvFiles records the env files of a snapshot a deploy is
// about to write, missing ones included.
func (m *Manager) RecordSnapshotEnvFiles(snap *Snapshot) error {
	if m.sums == nil {
		return nil
	}
	for f, file := range snap.EnvFiles {
		if err := m.sums.set(snap.Name, envFileRow+f, file.sum()); err != nil {
			return err
		}
	}
	return nil
}

// DeployedEnvFiles lists the env files a Swarm deploy of the stack read.
func (m *Manager) DeployedEnvFiles(name string) ([]string, error) {
	if m.sums == nil {
		return nil, nil
	}
	recorded, err := m.sums.get(name)
	if err != nil {
		return nil, err
	}
	var out []string
	for row := range recorded {
		if f, ok := strings.CutPrefix(row, envFileRow); ok {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out, nil
}

// RecordEnvFile records content as what Dockmesh wrote to an env file that
// DeployedEnvFiles lists.
func (m *Manager) RecordEnvFile(name, file string, content []byte) error {
	return m.sums.set(name, envFileRow+file, EnvFile{Content: content}.sum())
}

// recordRestoredEnvFile records file as it is now when a deploy read it
// before.
func (m *Manager) recordRestoredEnvFile(name, file string) error {
	files, err := m.DeployedEnvFiles(name)
	if err != nil || !slices.Contains(files, file) {
		return err
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return err
	}
	sum, err := fileSum(filepath.Join(dir, filepath.FromSlash(file)))
	if err != nil {
		return err
	}
	return m.sums.set(name, envFileRow+file, sum)
}
