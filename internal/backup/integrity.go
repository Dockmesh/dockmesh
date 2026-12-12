package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/dockmesh/dockmesh/internal/backup/targets"
)

// ErrArchiveMismatch means the archive on the target is not the one the
// run wrote.
var ErrArchiveMismatch = errors.New("archive does not match what the backup run wrote")

// readBack reads an uploaded archive back from the target and compares it
// with what was written. A target can accept every write and still fail
// or return other bytes on read, which otherwise only shows at restore.
// act, when set, is marked on every read, and the read is cut off when
// ctx ends.
func readBack(ctx context.Context, t targets.Target, path string, size int64, sum string, act *activity) error {
	rc, err := t.Read(ctx, path)
	if err != nil {
		return fmt.Errorf("read back %s: %w", path, err)
	}
	defer rc.Close()
	defer closeOnDone(ctx, func() error { return targets.Break(rc) })()
	h := sha256.New()
	n, err := io.Copy(h, touchReader{r: rc, act: act})
	if err != nil {
		return fmt.Errorf("read back %s: %w", path, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); n != size || got != sum {
		return fmt.Errorf("read back %s: %w: got %d bytes sha256 %s, wrote %d bytes sha256 %s",
			path, ErrArchiveMismatch, n, got, size, sum)
	}
	return nil
}

// fetchArchive copies a run's archive, opened as src, into tmp and checks
// it against the size and hash recorded at backup time, so a restore never
// starts extracting bytes that differ from what was written. A run without
// a hash is only checked for its size.
func fetchArchive(ctx context.Context, src io.ReadCloser, run *Run, tmp io.ReadWriteSeeker) error {
	defer src.Close()
	defer closeOnDone(ctx, func() error { return targets.Break(src) })()

	h := sha256.New()
	var r io.Reader = src
	if run.SizeBytes > 0 {
		// One byte more tells that the archive is too large.
		r = io.LimitReader(src, run.SizeBytes+1)
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	if err != nil {
		return fmt.Errorf("read archive %s: %w", run.TargetPath, err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	switch {
	case run.SHA256 != "" && (got != run.SHA256 || n != run.SizeBytes):
		return fmt.Errorf("%w: %s has %d bytes sha256 %s, run recorded %d bytes sha256 %s",
			ErrArchiveMismatch, run.TargetPath, n, got, run.SizeBytes, run.SHA256)
	case run.SHA256 == "" && run.SizeBytes > 0 && n != run.SizeBytes:
		return fmt.Errorf("%w: %s has %d bytes, run recorded %d bytes",
			ErrArchiveMismatch, run.TargetPath, n, run.SizeBytes)
	}
	_, err = tmp.Seek(0, io.SeekStart)
	return err
}
