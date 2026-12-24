package safepath

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Replaced is a link or special file that a write put a regular file in
// place of.
type Replaced struct {
	File string `json:"file"`
	// Target is where the link pointed, empty for a special file.
	Target string `json:"target,omitempty"`
}

func (r Replaced) String() string {
	if r.Target == "" {
		return r.File
	}
	return r.File + " → " + r.Target
}

// TempPrefix starts the name of a file that is written next to the one it
// replaces.
const TempPrefix = ".dockmesh-tmp-"

// writeAttempts bounds the retries when an entry changes during a write.
const writeAttempts = 10

var errNotRegular = errors.New("not a regular file")

// WriteFile is CopyFile with the content data.
func WriteFile(root *os.Root, name string, data []byte, perm fs.FileMode) (*Replaced, error) {
	return CopyFile(root, name, bytes.NewReader(data), perm)
}

// CopyFile writes src to the file name below root and never through a link
// at name itself. A regular file is rewritten in place, so its owner, its
// mode and a container's mount of the single file stay. A link or special
// file is replaced by a new file and returned; what the link points to is
// not touched. perm applies to new files only. Links in the directories
// above name are followed inside root, as os.Root does.
func CopyFile(root *os.Root, name string, src io.Reader, perm fs.FileMode) (*Replaced, error) {
	for range writeAttempts {
		f, err := openRegular(root, name)
		if err == nil {
			if err := f.Truncate(0); err != nil {
				f.Close()
				return nil, err
			}
			return nil, fill(f, src)
		}
		if errors.Is(err, fs.ErrNotExist) {
			// O_EXCL doesn't follow a link that appeared meanwhile.
			f, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			return nil, fill(f, src)
		}
		was, lerr := replaceable(root, name)
		if errors.Is(lerr, fs.ErrNotExist) {
			continue
		}
		if lerr != nil {
			return nil, lerr
		}
		if was == nil {
			if errors.Is(err, errNotRegular) {
				continue
			}
			return nil, err
		}
		if err := replace(root, name, src, perm); err != nil {
			return nil, err
		}
		return was, nil
	}
	return nil, &fs.PathError{Op: "write", Path: name, Err: errors.New("the file keeps changing")}
}

func fill(f *os.File, src io.Reader) error {
	_, err := io.Copy(f, src)
	return errors.Join(err, f.Close())
}

// Link describes the link or special file at name, nil when there is
// nothing, a regular file or a directory.
func Link(root *os.Root, name string) *Replaced {
	was, _ := replaceable(root, name)
	return was
}

func replaceable(root *os.Root, name string) (*Replaced, error) {
	fi, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() || fi.Mode().IsRegular() {
		return nil, nil
	}
	was := &Replaced{File: Printable(filepath.ToSlash(name))}
	if fi.Mode()&fs.ModeSymlink != 0 {
		if target, err := root.Readlink(name); err == nil {
			was.Target = Printable(target)
		}
	}
	return was, nil
}

// maxShown bounds a name or target shown to users.
const maxShown = 200

// Printable makes a file name or link target, which a container can choose,
// safe to show in one line.
func Printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxShown {
		return string(r[:maxShown]) + "…"
	}
	return s
}

func replace(root *os.Root, name string, src io.Reader, perm fs.FileMode) error {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(name), TempPrefix+hex.EncodeToString(rnd[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if err := fill(f, src); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

// leaseWait outlasts the time a kernel NFS server gives its clients to
// return a delegation (90 s by default).
const leaseWait = 2 * time.Minute

// WaitLease repeats try, a non-blocking open, while a file server that
// exports the folder still holds a lease on the file (an NFS delegation,
// an SMB oplock). A blocking open would wait for it by itself.
func WaitLease(try func() error) error {
	for deadline := time.Now().Add(leaseWait); ; time.Sleep(20 * time.Millisecond) {
		err := try()
		if !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another program, such as a file server, keeps the file in use: %w", err)
		}
	}
}

// openChecked opens name with open and refuses anything that isn't a
// regular file. Opening must not block on a FIFO nobody reads.
func openChecked(open func(flag int) (*os.File, error), name string) (*os.File, error) {
	var f *os.File
	if err := WaitLease(func() (err error) {
		f, err = open(os.O_WRONLY | syscall.O_NONBLOCK)
		return err
	}); err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	return f, nil
}
