//go:build unix

package main

import (
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"syscall"

	_ "modernc.org/sqlite"

	"github.com/dockmesh/dockmesh/internal/stacks"
)

// adoptResult lists what adoptStackData did per stack.
type adoptResult struct {
	adopted []string
	// kept are stacks with data in both places; the agent's copy stays.
	kept []string
}

// adoptStackData copies the stack data that an agent of the old layout
// left in the server's data dir from into stacksDir: up to 0.5.x an agent
// on the server's host kept its stack copies in from/stacks, which is also
// the server's own stacks dir. Only the stacks the server deployed to this
// agent are copied, only what Dockmesh doesn't write itself (the data of
// relative bind mounts), and only into a stack dir without such data. The
// originals stay where they are.
func adoptStackData(from, dataDir, stacksDir string, uid, gid int) (adoptResult, error) {
	var res adoptResult
	id, err := agentIDFromCert(dataDir)
	if err != nil {
		return res, err
	}
	names, err := deployedToAgent(from, id)
	if err != nil {
		return res, err
	}
	srcRoot, err := os.OpenRoot(filepath.Join(from, "stacks"))
	if errors.Is(err, fs.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	defer srcRoot.Close()
	if err := ensureOwnedDir(stacksDir, uid, gid); err != nil {
		return res, err
	}
	dstRoot, err := os.OpenRoot(stacksDir)
	if err != nil {
		return res, err
	}
	defer dstRoot.Close()
	for _, name := range names {
		if stacks.ValidateName(name) != nil {
			continue
		}
		if fi, err := srcRoot.Lstat(name); err != nil || !fi.IsDir() {
			continue
		}
		src, err := hasStackData(srcRoot, name)
		if err != nil {
			return res, fmt.Errorf("stack %s: %w", name, err)
		}
		if !src {
			continue
		}
		if dst, err := hasStackData(dstRoot, name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return res, fmt.Errorf("stack %s: %w", name, err)
		} else if dst {
			if !holdsAll(srcRoot, dstRoot, name) {
				res.kept = append(res.kept, name)
			}
			continue
		}
		if err := copyStackData(srcRoot, dstRoot, name, uid, gid); err != nil {
			return res, fmt.Errorf("stack %s: %w", name, err)
		}
		res.adopted = append(res.adopted, name)
	}
	return res, nil
}

func agentIDFromCert(dataDir string) (string, error) {
	for _, f := range []string{"agent.crt", "agent.crt.next"} {
		b, err := os.ReadFile(filepath.Join(dataDir, f)) // #nosec G304 -- the agent's own data dir, read by root
		if err != nil {
			continue
		}
		block, _ := pem.Decode(b)
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err == nil && cert.Subject.CommonName != "" {
			return cert.Subject.CommonName, nil
		}
	}
	return "", errors.New("no agent certificate in " + dataDir)
}

// deployedToAgent reads the stacks the server in dataDir has deployed to
// the agent id, from its database, read-only.
func deployedToAgent(dataDir, id string) ([]string, error) {
	var path string
	for _, f := range []string{filepath.Join("data", "dockmesh.db"), "dockmesh.db"} {
		if fi, err := os.Lstat(filepath.Join(dataDir, f)); err == nil && fi.Mode().IsRegular() {
			path = filepath.Join(dataDir, f)
			break
		}
	}
	if path == "" {
		return nil, nil
	}
	// Opened by root in place, SQLite could leave root-owned -wal and -shm
	// files the server can't open; a copy is read instead.
	tmp, err := os.MkdirTemp("", "dockmesh-agent-adopt-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	for _, suffix := range []string{"", "-wal"} {
		if err := copyRegular(path+suffix, filepath.Join(tmp, "dockmesh.db"+suffix)); err != nil && !(suffix != "" && errors.Is(err, fs.ErrNotExist)) {
			return nil, err
		}
	}
	dsn := (&url.URL{Scheme: "file", Path: filepath.Join(tmp, "dockmesh.db")}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT stack_name FROM stack_deployments WHERE host_id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("read the server's deployments: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func copyRegular(from, to string) error {
	in, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- the server's database, read by root
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- in a fresh temp dir
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// hasStackData reports whether stack dir name below root holds anything
// besides the files Dockmesh writes into a stack dir.
func hasStackData(root *os.Root, name string) (bool, error) {
	f, err := root.Open(name)
	if err != nil {
		return false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if !stacks.ManagerFile(e.Name()) {
			return true, nil
		}
	}
	return false, nil
}

// holdsAll reports whether stack dir name in dst has every data entry,
// at any depth, that the one in src has, as after an earlier copy.
func holdsAll(src, dst *os.Root, name string) bool {
	all := true
	err := fs.WalkDir(src.FS(), name, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == name {
			return nil
		}
		if filepath.Dir(p) == name && stacks.ManagerFile(d.Name()) {
			return nil
		}
		if _, err := dst.Lstat(p); err != nil {
			all = false
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && all
}

// copyStackData copies the data entries of stack name from src to dst with
// owner, mode and times; links are copied as links, never followed. It
// copies into a temporary dir first, so a failed copy leaves no half of it
// in the stack dir.
func copyStackData(src, dst *os.Root, name string, uid, gid int) error {
	if err := dst.Mkdir(name, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if fi, err := dst.Lstat(name); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", name)
	} else if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid == 0 && uid != 0 {
		if err := dst.Lchown(name, uid, gid); err != nil {
			return err
		}
	}
	tmp := ".adopt-" + name
	if err := dst.RemoveAll(tmp); err != nil {
		return err
	}
	if err := dst.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	entries, err := fs.ReadDir(src.FS(), name)
	if err != nil {
		return err
	}
	var moved []string
	for _, e := range entries {
		if stacks.ManagerFile(e.Name()) {
			continue
		}
		if err := copyTree(src, dst, filepath.Join(name, e.Name()), filepath.Join(tmp, e.Name())); err != nil {
			_ = dst.RemoveAll(tmp)
			return err
		}
		moved = append(moved, e.Name())
	}
	for _, n := range moved {
		if err := dst.Rename(filepath.Join(tmp, n), filepath.Join(name, n)); err != nil {
			return err
		}
	}
	return dst.Remove(tmp)
}

func copyTree(src, dst *os.Root, from, to string) error {
	fi, err := src.Lstat(from)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no owner", from)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		target, err := src.Readlink(from)
		if err != nil {
			return err
		}
		if err := dst.Symlink(target, to); err != nil {
			return err
		}
		return dst.Lchown(to, int(st.Uid), int(st.Gid))
	case fi.IsDir():
		if err := dst.Mkdir(to, 0o700); err != nil {
			return err
		}
		entries, err := fs.ReadDir(src.FS(), from)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyTree(src, dst, filepath.Join(from, e.Name()), filepath.Join(to, e.Name())); err != nil {
				return err
			}
		}
	case fi.Mode().IsRegular():
		in, err := src.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := dst.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	default:
		// Sockets, FIFOs and devices are runtime state, not data.
		return nil
	}
	if err := dst.Lchown(to, int(st.Uid), int(st.Gid)); err != nil {
		return err
	}
	if err := dst.Chmod(to, fi.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
		return err
	}
	return dst.Chtimes(to, fi.ModTime(), fi.ModTime())
}

// ensureOwnedDir creates dir for the agent account if it is missing.
func ensureOwnedDir(dir string, uid, gid int) error {
	if _, err := os.Lstat(dir); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		return err
	}
	return os.Lchown(dir, uid, gid)
}
