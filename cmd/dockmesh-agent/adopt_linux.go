//go:build linux

package main

import (
	"context"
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
	"slices"
	"strings"
	"syscall"

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"github.com/dockmesh/dockmesh/internal/layout"
	"github.com/dockmesh/dockmesh/internal/stackfiles"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// adoptResult lists what adoptStackData did per stack.
type adoptResult struct {
	adopted []string
	// kept are stacks with data in both places; nothing was moved.
	kept []string
	// otherFS are stacks whose two dirs are on different file systems.
	otherFS []string
	// mixed are moved folders (stack/folder) that also hold files of the
	// stack's git repository, which a sync no longer reaches.
	mixed []string
	// failed are stacks that could not be moved, with the reason.
	failed []string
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
	res, err := adoptStackData(context.Background(), from, dataDir, current, int(st.Uid), int(st.Gid), dockerBindSources)
	if err != nil {
		return fmt.Errorf("move stack data from %s: %w", from, err)
	}
	old := func(n string) string { return filepath.Join(from, "stacks", n) }
	for _, n := range res.adopted {
		fmt.Printf("moved the stack data of %s: %s → %s\n", n, old(n), filepath.Join(current, n))
	}
	for _, n := range res.kept {
		fmt.Fprintf(os.Stderr, "warning: stack %s has data in %s and in %s; the agent keeps using %s, the old data stays in %s\n",
			n, old(n), filepath.Join(current, n), filepath.Join(current, n), old(n))
	}
	for _, f := range res.mixed {
		fmt.Fprintf(os.Stderr, "warning: %s holds files from the stack's git repository next to other data and was moved with both; git syncs no longer update it, keep the repository's files in a folder of their own\n", f)
	}
	for _, f := range res.failed {
		fmt.Fprintf(os.Stderr, "warning: stack data not moved: %s\n", f)
	}
	for _, n := range res.otherFS {
		fmt.Fprintf(os.Stderr, "warning: the stack data of %s in %s is on another file system than %s; move it there by hand with the stack stopped\n",
			n, old(n), filepath.Join(current, n))
	}
	return nil
}

// bindSources lists the host paths that containers of compose project
// name bind-mount.
type bindSources func(ctx context.Context, name string) ([]string, error)

func dockerBindSources(ctx context.Context, name string) ([]string, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	defer cli.Close()
	list, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "com.docker.compose.project="+name)})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range list.Items {
		if c.Labels["com.docker.compose.project"] != name {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type == mount.TypeBind {
				out = append(out, m.Source)
			}
		}
	}
	return out, nil
}

// adoptStackData moves, for each stack the server deployed to this agent,
// the directories directly in from/stacks/<stack> that the stack's
// containers bind-mount (found by their old or new path) into stacksDir,
// unless the agent's stack dir already has one of them. Up to 0.5.x an
// agent on the server's host kept its stack copies in from/stacks, the
// server's own stacks dir. Files next to compose.yaml stay, and so do
// folders that hold nothing but files the server writes or has sent: the
// server sends them on deploy.
//
// Containers can change that data while this runs, so it is never opened
// or copied: each directory is renamed between two directory handles
// opened once, which moves it whatever it is by then and never replaces an
// entry in the target. A link to the new place is left at the old one, so
// containers restarted before their next deploy still find their data.
func adoptStackData(ctx context.Context, from, dataDir, stacksDir string, uid, gid int, binds bindSources) (adoptResult, error) {
	var res adoptResult
	id, err := agentIDFromCert(dataDir)
	if err != nil {
		return res, err
	}
	deployed, err := deployedToAgent(from, id)
	if err != nil {
		return res, err
	}
	srcStacks := filepath.Join(from, "stacks")
	srcRoot, err := unix.Open(srcStacks, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return res, nil
	}
	if err != nil {
		return res, &os.PathError{Op: "open", Path: srcStacks, Err: err}
	}
	defer unix.Close(srcRoot)
	if err := ensureOwnedDir(stacksDir, uid, gid); err != nil {
		return res, err
	}
	dstRoot, err := unix.Open(stacksDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return res, &os.PathError{Op: "open", Path: stacksDir, Err: err}
	}
	defer unix.Close(dstRoot)
	for _, st := range deployed {
		name := st.name
		if stacks.ValidateName(name) != nil {
			continue
		}
		sources, err := binds(ctx, name)
		if err != nil {
			res.failed = append(res.failed, fmt.Sprintf("%s: list its containers: %v", name, err))
			continue
		}
		// Containers created by a deploy after an earlier move bind the new
		// place; their dirs are checked at the old place too, so data left
		// there is reported.
		dirs := bindDirs(filepath.Join(srcStacks, name), sources)
		for _, d := range bindDirs(filepath.Join(stacksDir, name), sources) {
			if !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
		if len(dirs) == 0 {
			continue
		}
		sent, err := readStackFilesManifest(filepath.Join(dataDir, stackFilesDir), name)
		if err != nil {
			res.failed = append(res.failed, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		own := serverFiles{sent: sent}
		if st.gitPath != "" {
			if own.repo, err = openGitFolder(st.gitCache, name, st.gitPath); err != nil {
				res.failed = append(res.failed, fmt.Sprintf("%s: its git repository can't be read (%v); sync the stack and run the installer again", name, err))
				continue
			}
		}
		moved, err := adoptStack(srcRoot, dstRoot, name, dirs, filepath.Join(stacksDir, name), own, uid, gid, &res)
		own.close()
		if err != nil {
			msg := fmt.Sprintf("%s: %v", name, err)
			if len(moved) > 0 {
				msg += fmt.Sprintf(" (already moved: %s)", strings.Join(moved, ", "))
			}
			res.failed = append(res.failed, msg)
		}
	}
	return res, nil
}

// bindDirs are the entries directly in stackDir that are bind sources
// themselves. A source deeper down is not counted: its top-level parent
// may hold files the server sends to the agent.
func bindDirs(stackDir string, sources []string) []string {
	var out []string
	for _, src := range sources {
		rel, err := filepath.Rel(stackDir, filepath.Clean(src))
		if err != nil || rel == "." || rel == ".." || strings.Contains(rel, "/") {
			continue
		}
		if !slices.Contains(out, rel) {
			out = append(out, rel)
		}
	}
	slices.Sort(out)
	return out
}

// serverFiles knows which files of a stack folder come from the server:
// those of its git repository and those it has sent to the agent.
type serverFiles struct {
	repo *os.Root // folder the stack is synced from, nil without one
	sent *stackfiles.Manifest
}

func (f serverFiles) close() {
	if f.repo != nil {
		_ = f.repo.Close()
	}
}

func (f serverFiles) inRepo(rel string) bool {
	if f.repo == nil {
		return false
	}
	fi, err := f.repo.Stat(rel)
	return err == nil && fi.Mode().IsRegular()
}

func (f serverFiles) wasSent(rel string) bool {
	return f.sent != nil && f.sent.Files[rel] != ""
}

// openGitFolder opens the folder a sync copies into stack name, nil when
// the sync copies only the compose file.
func openGitFolder(cache, name, pathInRepo string) (*os.Root, error) {
	clone, err := os.OpenRoot(filepath.Join(cache, name))
	if err != nil {
		return nil, err
	}
	defer clone.Close()
	rel := filepath.Clean(filepath.FromSlash(pathInRepo))
	fi, err := clone.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, nil
	}
	return clone.OpenRoot(rel)
}

// checkDir looks through the directory d of the stack dir open as dirfd.
// own reports that it holds files of the server and nothing else, git that
// it holds files of the git repository.
func (f serverFiles) checkDir(dirfd int, d string) (own, git bool, err error) {
	if f.repo == nil && f.sent == nil {
		return false, false, nil
	}
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", dirfd))
	if err != nil {
		return false, false, err
	}
	defer root.Close()
	others := false
	err = fs.WalkDir(root.FS(), d, func(p string, e fs.DirEntry, err error) error {
		// A container may change the directory meanwhile.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
		case e.Type().IsRegular() && f.inRepo(p):
			own, git = true, true
		case e.Type().IsRegular() && f.wasSent(p):
			own = true
		default:
			others = true
		}
		if others && (git || f.repo == nil) {
			return fs.SkipAll
		}
		return nil
	})
	return own && !others, git, err
}

// adoptStack moves the directories dirs of stack name, except those that
// hold only files of the server, and returns those it moved.
func adoptStack(srcRoot, dstRoot int, name string, dirs []string, newDir string, own serverFiles, uid, gid int, res *adoptResult) ([]string, error) {
	src, err := unix.Openat(srcRoot, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer unix.Close(src)
	var srcSt unix.Stat_t
	if err := unix.Fstat(src, &srcSt); err != nil {
		return nil, err
	}
	// Only real directories on the stack dir's own file system: a link
	// (moved already, or planted) or a mount point stays.
	var move, mixed []string
	for _, d := range dirs {
		var st unix.Stat_t
		if err := unix.Fstatat(src, d, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Dev != srcSt.Dev {
			continue
		}
		stays, git, err := own.checkDir(src, d)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", d, err)
		}
		if stays {
			continue
		}
		move = append(move, d)
		if git {
			mixed = append(mixed, d)
		}
	}
	if len(move) == 0 {
		return nil, nil
	}
	if err := unix.Mkdirat(dstRoot, name, 0o750); err == nil {
		if err := unix.Fchownat(dstRoot, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, unix.EEXIST) {
		return nil, err
	}
	dst, err := unix.Openat(dstRoot, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dst)
	// Even an empty directory there may be bind-mounted by a container
	// already; replacing it would hide what the container writes next.
	for _, d := range move {
		if err := unix.Fstatat(dst, d, new(unix.Stat_t), unix.AT_SYMLINK_NOFOLLOW); err == nil {
			res.kept = append(res.kept, name)
			return nil, nil
		}
	}
	var moved []string
	for _, d := range move {
		err := unix.Renameat2(src, d, dst, d, unix.RENAME_NOREPLACE)
		if errors.Is(err, unix.EXDEV) && len(moved) == 0 {
			res.otherFS = append(res.otherFS, name)
			return nil, nil
		}
		if err != nil {
			return moved, fmt.Errorf("move %s: %w", d, err)
		}
		moved = append(moved, d)
		if slices.Contains(mixed, d) {
			res.mixed = append(res.mixed, name+"/"+d)
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dst, d, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil && st.Uid == srcSt.Uid && int(st.Uid) != uid {
			if err := unix.Fchownat(dst, d, uid, gid, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return moved, err
			}
		}
		if err := unix.Symlinkat(filepath.Join(newDir, d), src, d); err != nil {
			return moved, fmt.Errorf("link %s to its new place: %w", d, err)
		}
	}
	res.adopted = append(res.adopted, name)
	return moved, nil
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

// deployedStack is a stack the server has deployed to this agent.
type deployedStack struct {
	name string
	// gitPath is the path in the repository the stack is synced from,
	// empty when it never was. gitCache holds the server's clones.
	gitPath, gitCache string
}

// deployedToAgent reads the stacks the server in serverDir has deployed to
// the agent id from its database.
func deployedToAgent(serverDir, id string) ([]deployedStack, error) {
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
		if err != nil && (suffix == "" || !errors.Is(err, fs.ErrNotExist)) {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(tmp, "dockmesh.db")}).String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`
		SELECT d.stack_name, CASE
			WHEN COALESCE(g.last_sync_sha, '') = '' THEN ''
			WHEN g.path_in_repo = '' THEN '.'
			ELSE g.path_in_repo END
		FROM stack_deployments d LEFT JOIN stack_git_sources g ON g.stack_name = d.stack_name
		WHERE d.host_id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("read the server's deployments: %w", err)
	}
	defer rows.Close()
	var out []deployedStack
	for rows.Next() {
		st := deployedStack{gitCache: filepath.Join(filepath.Dir(path), "git-cache")}
		if err := rows.Scan(&st.name, &st.gitPath); err != nil {
			return nil, err
		}
		out = append(out, st)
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
