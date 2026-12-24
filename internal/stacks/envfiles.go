package stacks

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"strings"
)

// envFileRow prefixes the sum rows of the confirmed files env_file
// entries and the file: of stack configs name; the rest of the row name is
// the path in the stack folder.
const envFileRow = "env_file:"

// EnvFile is a file a compose env_file entry or a stack config's file:
// names: its content, Missing, or the reason it can't be read.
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

// ReadableFiles is the content of the files that exist and could be read.
func ReadableFiles(files map[string]EnvFile) map[string][]byte {
	out := map[string][]byte{}
	for p, f := range files {
		if !f.Missing && f.Err == nil {
			out[p] = f.Content
		}
	}
	return out
}

// AddEnvFiles puts the env_file contents into snap. A file that differs
// from the one last confirmed, or was never confirmed, counts as changed
// outside Dockmesh. A missing file that was never confirmed doesn't count.
// An unreadable one can be confirmed as such: a deploy refuses it or goes
// on without it, so its content never matters.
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
		if sum != recorded[envFileRow+f] {
			snap.Changed = append(snap.Changed, f)
		}
		snap.sums[envFileRow+f] = sum
	}
	slices.Sort(snap.Changed)
	return nil
}

// ConfirmedEnvFiles lists the referenced files of a stack that a deploy
// confirmed.
func (m *Manager) ConfirmedEnvFiles(name string) ([]string, error) {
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
// ConfirmedEnvFiles lists.
func (m *Manager) RecordEnvFile(name, file string, content []byte) error {
	if m.sums == nil {
		return nil
	}
	return m.sums.set(name, envFileRow+file, EnvFile{Content: content}.sum())
}
