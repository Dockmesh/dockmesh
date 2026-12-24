package stacks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
)

// ErrModifiedOnDisk refuses a save whose compose.yaml or .env changed on
// disk since the editor loaded them.
var ErrModifiedOnDisk = errors.New("the stack files changed on disk since they were loaded")

// ConflictError is the ErrModifiedOnDisk of one save: the files that
// differ and what is on disk now.
type ConflictError struct {
	Files   []string
	Current *Detail
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("%v: %s", ErrModifiedOnDisk, strings.Join(e.Files, ", "))
}

func (e *ConflictError) Unwrap() error { return ErrModifiedOnDisk }

// SaveInput is one save of a stack's files. An empty version skips the
// check for that file. Force writes despite a conflict.
type SaveInput struct {
	Compose        string
	Env            string
	ComposeVersion string
	EnvVersion     string
	// KeepEnv leaves .env alone, for a caller that may not read it: the
	// content is unknown to them and their save must not replace it.
	KeepEnv bool
	Force   bool
}

// contentVersion hashes the decrypted content, so re-encrypting .env.age
// under a new key doesn't look like a change.
func contentVersion(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

// Save writes the stack files unless one changed on disk since the caller
// loaded it, which returns a *ConflictError and writes nothing. It also
// returns the files a forced save overwrote.
func (m *Manager) Save(name string, in SaveInput) (*Detail, []string, error) {
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if in.KeepEnv {
		in.EnvVersion = ""
	}
	if !in.Force {
		if err := m.heldInSave(name, in.KeepEnv); err != nil {
			return nil, nil, err
		}
	}
	conflict, err := m.findConflict(name, in)
	if err != nil {
		return nil, nil, err
	}
	var overwritten []string
	if conflict != nil {
		if !in.Force {
			return nil, nil, conflict
		}
		overwritten = conflict.Files
	}
	env := &in.Env
	if in.KeepEnv {
		env = nil
	}
	d, err := m.update(name, in.Compose, env)
	if err != nil {
		return nil, nil, err
	}
	return d, overwritten, nil
}

// heldInSave refuses a save that would replace a held link: its content was
// not shown, so the editor holds something else. A forced save replaces it.
func (m *Manager) heldInSave(name string, keepEnv bool) error {
	held, err := m.HeldLinks(name)
	if err != nil || held == nil {
		// Whatever else is wrong with the files is reported below.
		return nil //nolint:nilerr // see above
	}
	written := []string{"compose.yaml"}
	if !keepEnv {
		written = append(written, ".env", ".env.age")
	}
	for _, l := range held.Links {
		if slices.Contains(written, l.File) {
			m.reportHeldLinks(context.Background(), held)
			return held
		}
	}
	return nil
}

// findConflict compares the files on disk with the versions the caller
// loaded. A file that already holds what is being saved is no conflict.
func (m *Manager) findConflict(name string, in SaveInput) (*ConflictError, error) {
	if in.ComposeVersion == "" && in.EnvVersion == "" {
		return nil, nil
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	recorded, err := m.recordedSums(name)
	if err != nil {
		return nil, err
	}
	raw, err := readStackFile(dir, "compose.yaml", recorded)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if !in.Force {
			return nil, err
		}
		slog.Warn("forced stack save: read current compose.yaml", "stack", name, "err", err)
	}
	compose := string(raw)
	current := &Detail{Name: name, Compose: compose, ComposeVersion: contentVersion(compose)}
	var files []string
	if in.ComposeVersion != "" && in.ComposeVersion != current.ComposeVersion && compose != in.Compose {
		files = append(files, "compose.yaml")
	}
	if in.EnvVersion != "" {
		env, err := m.readEnvWith(dir, recorded)
		switch {
		case err == nil:
			current.Env, current.EnvVersion = env, contentVersion(env)
			if in.EnvVersion != current.EnvVersion && env != in.Env {
				files = append(files, ".env")
			}
		case !in.Force:
			return nil, err
		default:
			// A .env.age that no longer decrypts must not block the save
			// that replaces it.
			slog.Warn("forced stack save: read current .env", "stack", name, "err", err)
			files = append(files, ".env")
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	return &ConflictError{Files: files, Current: current}, nil
}
