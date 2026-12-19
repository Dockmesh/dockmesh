package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	dmdb "github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/proxy"
	"github.com/dockmesh/dockmesh/internal/restore"
	"github.com/dockmesh/dockmesh/internal/scanner"
	"github.com/dockmesh/dockmesh/internal/spool"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
)

// DefaultSystemJobName is the well-known name of the auto-created daily
// system backup job. Used by defaults.go to detect existence and by the
// handler to expose its status to the sidebar pill.
const DefaultSystemJobName = "dockmesh-system"

// tarSystem snapshots the Dockmesh server's own state into a single
// gzipped tar:
//
//	dockmesh.db    — consistent snapshot via SQLite VACUUM INTO
//	stacks/…       — recursive tar of the on-disk /stacks root
//	data/…         — recursive tar of the data dir (secrets keys,
//	                 jwt secret, audit genesis), EXCLUDING the live DB
//	                 to avoid an inconsistent raw copy alongside the
//	                 VACUUM snapshot
//
// Restoring this archive + pointing DOCKMESH_DB_PATH / DOCKMESH_STACKS_ROOT
// at the extracted contents is enough to bring a new server back up.
//
// Stack data a container wrote as another user is read through files, so
// it is part of the archive with its owner and mode.
func tarSystem(ctx context.Context, db *sql.DB, paths SystemPaths, files *stackhelper.Helper, w io.Writer) (int64, error) {
	if db == nil {
		return 0, fmt.Errorf("system backup: db handle unavailable")
	}
	if paths.DBPath == "" || paths.StacksRoot == "" || paths.DataDir == "" {
		return 0, fmt.Errorf("system backup: paths not configured")
	}

	// Snapshot the DB first so any failure short-circuits before we
	// start streaming tar bytes to the caller.
	var size int64
	for _, suffix := range []string{"", "-wal"} {
		if fi, err := os.Stat(paths.DBPath + suffix); err == nil {
			size += fi.Size()
		}
	}
	snapFile, err := spool.Create(spool.DatabaseCopy, size)
	if err != nil {
		return 0, fmt.Errorf("system backup: temp db: %w", err)
	}
	defer snapFile.Close()
	// VACUUM INTO accepts an empty file, which keeps its mode 0600.
	snapPath := snapFile.Name()

	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", snapPath); err != nil {
		return 0, fmt.Errorf("system backup: vacuum into: %w", err)
	}
	snapFile.Filled()

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	var total int64
	add := func(src, archivePath string, info fs.FileInfo) error {
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(archivePath)

		if info.IsDir() {
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			return nil
		}

		// Re-stat through the open fd to lock in the size we're about to
		// copy. Without this, `info.Size()` is whatever the walker saw
		// earlier; by the time we stream bytes a live file (audit log,
		// DB-WAL) can have grown, and tar fails with "write too long"
		// when io.Copy emits more bytes than the header declared.
		//
		// With this pattern the tar entry is a consistent at-open-time
		// snapshot: subsequent growth is ignored (fine for logs), and a
		// shrunk file gets zero-padded by io.CopyN returning EOF early.
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()

		st, err := f.Stat()
		if err != nil {
			return err
		}
		hdr.Size = st.Size()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}

		n, copyErr := io.CopyN(tw, f, st.Size())
		total += n
		if copyErr != nil && copyErr != io.EOF {
			return copyErr
		}
		// Zero-pad if the file shrank after we recorded its size in the
		// header. tar.Writer requires exactly hdr.Size bytes between
		// WriteHeader calls; without padding the next WriteHeader would
		// fail with "wrote too little data".
		if n < st.Size() {
			pad := make([]byte, st.Size()-n)
			if _, err := tw.Write(pad); err != nil {
				return err
			}
		}
		return nil
	}

	// 1. DB snapshot → dockmesh.db
	info, err := os.Stat(snapPath)
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return 0, fmt.Errorf("system backup: stat snapshot: %w", err)
	}
	if err := add(snapPath, "dockmesh.db", info); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return total, fmt.Errorf("system backup: tar db: %w", err)
	}

	// 2. Stacks root → stacks/…
	if err := tarStacks(ctx, files, paths.StacksRoot, tw, add, &total); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return total, fmt.Errorf("system backup: tar stacks: %w", err)
	}

	// 3. Data dir → data/…, excluding the live DB (plus WAL/SHM siblings)
	// since VACUUM INTO already gave us a consistent copy, the
	// pre-migration snapshots, which hold old secrets and revoked tokens,
	// and <data>/backups, the default system job target: every archive
	// would otherwise contain all earlier ones.
	liveDB, _ := filepath.Abs(paths.DBPath)
	liveDir, liveBase := filepath.Split(liveDB)
	dataAbs, _ := filepath.Abs(paths.DataDir)
	// Earlier backups, a staged or replaced restore, image archives being
	// scanned, spooled archives (this one, for a WebDAV target), the
	// database snapshots, the proxy's admin socket and the plain DNS
	// credential files, which the server writes again from the database,
	// must not end up inside a system backup.
	excluded := map[string]bool{
		filepath.Join(dataAbs, "backups"):                true,
		filepath.Join(dataAbs, restore.StagingDir):       true,
		filepath.Join(dataAbs, restore.PreRestoreDir):    true,
		filepath.Join(dataAbs, scanner.ArchiveDirName):   true,
		filepath.Join(dataAbs, scanner.DBDirName):        true,
		filepath.Join(dataAbs, spool.DirName):            true,
		filepath.Join(dataAbs, proxy.AdminSocketDirName): true,
		filepath.Join(dataAbs, proxy.SecretsDirName):     true,
		filepath.Join(liveDir, proxy.SecretsDirName):     true,
	}
	skip := func(abs string) bool {
		switch abs {
		case liveDB, liveDB + "-wal", liveDB + "-shm", liveDB + "-journal":
			return true
		}
		if excluded[abs] {
			return true
		}
		dir, name := filepath.Split(abs)
		return dir == liveDir && dmdb.IsSnapshotName(liveBase, name)
	}
	if err := walkInto(paths.DataDir, "data", skip, add); err != nil {
		_ = tw.Close()
		_ = gz.Close()
		return total, fmt.Errorf("system backup: tar data: %w", err)
	}

	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return total, err
	}
	if err := gz.Close(); err != nil {
		return total, err
	}
	return total, nil
}

// tarStacks writes every stack directory below root as stacks/<stack>/….
// Each directory is read through files, which reads it directly when the
// service can and falls back to the helper for data of other users.
func tarStacks(ctx context.Context, files *stackhelper.Helper, root string, tw *tar.Writer, add func(src, archivePath string, info fs.FileInfo) error, total *int64) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return err
		}
		src := filepath.Join(root, e.Name())
		archivePath := "stacks/" + e.Name()
		switch {
		case info.Mode().IsRegular():
			if err := add(src, archivePath, info); err != nil {
				return err
			}
			continue
		case !info.IsDir():
			continue
		}
		if err := add(src, archivePath, info); err != nil {
			return err
		}
		err = files.Walk(ctx, root, src, func(hdr *tar.Header, r io.Reader) error {
			hdr.Name = archivePath + "/" + hdr.Name
			if hdr.Typeflag == tar.TypeLink {
				hdr.Linkname = archivePath + "/" + hdr.Linkname
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if r == nil || hdr.Size == 0 {
				return nil
			}
			n, err := io.CopyN(tw, r, hdr.Size)
			*total += n
			return err
		})
		if err != nil {
			return fmt.Errorf("%s: %w", e.Name(), err)
		}
	}
	return nil
}

// walkInto walks root and emits each entry under prefix/<rel> via add,
// skipping absolute paths for which skip returns true (a skipped directory
// with everything below it). Missing root is
// treated as an empty set (first-boot installs may not have the dir yet).
func walkInto(root, prefix string, skip func(abs string) bool, add func(src, archivePath string, info fs.FileInfo) error) error {
	if _, err := os.Stat(root); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		abs, _ := filepath.Abs(p)
		if skip != nil && skip(abs) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		return add(p, filepath.ToSlash(filepath.Join(prefix, rel)), info)
	})
}
