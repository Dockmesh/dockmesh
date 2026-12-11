//go:build linux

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

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/dockmesh/dockmesh/internal/layout"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// adoptResult lists what adoptStackData did per stack.
type adoptResult struct {
	adopted []string
	// kept are stacks with data in both places; nothing was moved.
	kept []string
	// otherFS are stacks whose two dirs are on different file systems.
	otherFS []string
}

// adoptFrom runs adoptStackData for the agent agent.env describes.
func adoptFrom(envFile, from string) error {
	from = filepath.Clean(from)
	if !filepath.IsAbs(from) || !serverDataDir(from) {
		return fmt.Errorf("%s is not a Dockmesh server's data directory", from)
	}
	env, err := layout.ReadEnvFile(envFile)
	if err != nil {
		return err
	}
	dataDir := env["DOCKMESH_DATA_DIR"]
	if !filepath.IsAbs(dataDir) || filepath.Clean(dataDir) == from {
		return nil
	}
	fi, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: no owner", dataDir)
	}
	current := resolveStackDirs(env["DOCKMESH_STACKS_DIR"], "", dataDir).current
	res, err := adoptStackData(from, dataDir, current, int(st.Uid), int(st.Gid))
	if err != nil {
		return fmt.Errorf("move stack data from %s: %w", from, err)
	}
	old := func(n string) string { return filepath.Join(from, "stacks", n) }
	for _, n := range res.adopted {
		fmt.Printf("moved the stack data of %s from %s to %s\n", n, old(n), filepath.Join(current, n))
	}
	for _, n := range res.kept {
		fmt.Fprintf(os.Stderr, "warning: stack %s has data in %s and in %s; the agent keeps using %s, the old data stays in %s\n",
			n, old(n), filepath.Join(current, n), filepath.Join(current, n), old(n))
	}
	for _, n := range res.otherFS {
		fmt.Fprintf(os.Stderr, "warning: the stack data of %s in %s is on another file system than %s; move it there by hand with the stack stopped\n",
			n, old(n), filepath.Join(current, n))
	}
	return nil
}

// adoptStackData moves the stack data that an agent of the old layout left
// in the server's data dir from into stacksDir: up to 0.5.x an agent on
// the server's host kept its stack copies in from/stacks, which is also the
// server's own stacks dir. Only the stacks the server deployed to this
// agent, only what Dockmesh doesn't write itself (the data of relative
// bind mounts), and only into a stack dir without such data.
//
// Containers can change that data while this runs, so it is never opened
// or copied: each entry is renamed between two directory handles opened
// once, which moves the entry itself, whatever it is by then, and never
// replaces one in the target.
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
		if err := adoptStack(srcRoot, dstRoot, name, uid, gid, &res); err != nil {
			return res, fmt.Errorf("stack %s: %w", name, err)
		}
	}
	return res, nil
}

func adoptStack(srcRoot, dstRoot *os.Root, name string, uid, gid int, res *adoptResult) error {
	src, err := openDir(srcRoot, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	data, err := dataEntries(src)
	if err != nil || len(data) == 0 {
		return err
	}
	if err := dstRoot.Mkdir(name, 0o750); err == nil {
		if err := dstRoot.Lchown(name, uid, gid); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	dst, err := openDir(dstRoot, name)
	if err != nil {
		return err
	}
	defer dst.Close()
	have, err := dataEntries(dst)
	if err != nil {
		return err
	}
	if len(have) > 0 {
		res.kept = append(res.kept, name)
		return nil
	}
	for _, e := range data {
		err := unix.Renameat2(int(src.Fd()), e, int(dst.Fd()), e, unix.RENAME_NOREPLACE)
		if errors.Is(err, unix.EXDEV) {
			res.otherFS = append(res.otherFS, name)
			return nil
		}
		if err != nil {
			return fmt.Errorf("move %s: %w", e, err)
		}
	}
	res.adopted = append(res.adopted, name)
	return nil
}

// openDir opens directory name below root without following a link.
func openDir(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
}

// dataEntries lists the entries of a stack dir that Dockmesh doesn't write.
func dataEntries(dir *os.File) ([]string, error) {
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		if !stacks.ManagerFile(n) {
			out = append(out, n)
		}
	}
	return out, nil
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

// deployedToAgent reads the stacks the server in serverDir has deployed to
// the agent id from its database.
func deployedToAgent(serverDir, id string) ([]string, error) {
	var path string
	for _, f := range []string{filepath.Join("data", "dockmesh.db"), "dockmesh.db"} {
		if fi, err := os.Lstat(filepath.Join(serverDir, f)); err == nil && fi.Mode().IsRegular() {
			path = filepath.Join(serverDir, f)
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
		err := copyRegular(path+suffix, filepath.Join(tmp, "dockmesh.db"+suffix))
		if err != nil && !(suffix != "" && errors.Is(err, fs.ErrNotExist)) {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(tmp, "dockmesh.db")}).String())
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
	in, err := os.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- the server's database, read by root
	if err != nil {
		return err
	}
	defer in.Close()
	if fi, err := in.Stat(); err != nil {
		return err
	} else if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", from)
	}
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
