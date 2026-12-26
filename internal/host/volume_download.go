package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// OpenVolumeFileOnHost opens a regular file inside the volume for a full
// download, directly when this process may read the mountpoint and
// through a helper container when not. The caller closes the reader.
func OpenVolumeFileOnHost(ctx context.Context, cli *client.Client, volumeName, mountpoint, sub string) (io.ReadCloser, error) {
	if _, err := SanitizeVolumePath(mountpoint, sub); err != nil {
		return nil, err
	}
	if directAccessible(mountpoint) {
		rc, err := openVolumeFile(mountpoint, sub)
		if !errors.Is(err, fs.ErrPermission) {
			return rc, err
		}
	}
	return openFileViaHelper(ctx, cli, volumeName, sub)
}

type rootedFile struct {
	*os.File
	root *os.Root
}

func (f *rootedFile) Close() error {
	err := f.File.Close()
	_ = f.root.Close()
	return err
}

func openVolumeFile(mountpoint, sub string) (io.ReadCloser, error) {
	root, _, f, err := openInVolume(mountpoint, sub)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = ErrVolumeNotFile
	}
	if err != nil {
		f.Close()
		root.Close()
		return nil, err
	}
	return &rootedFile{File: f, root: root}, nil
}

func downloadFileScript(target string) string {
	return helperResolveScript(target) + fmt.Sprintf(`[ -f "$r" ] || exit %d
exec cat "$r"
`, helperExitNotFile)
}

// openFileViaHelper streams the file out of a helper container. A failed
// check or read ends the stream with its error.
func openFileViaHelper(ctx context.Context, cli *client.Client, volumeName, sub string) (io.ReadCloser, error) {
	target, err := helperTarget(sub)
	if err != nil {
		return nil, err
	}
	id, attach, err := startVolumeHelper(ctx, cli, volumeName, downloadFileScript(target))
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		defer docker.RemoveHelper(ctx, cli, id)
		stderr := &cappedBuffer{max: 4096}
		// Reads of the stream don't end with the context.
		stop := context.AfterFunc(ctx, attach.Close)
		_, copyErr := stdcopy.StdCopy(pw, stderr, attach.Reader)
		stop()
		attach.Close()
		if err := ctx.Err(); err != nil {
			copyErr = err
		}
		if copyErr != nil {
			pw.CloseWithError(copyErr)
			return
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		wait := cli.ContainerWait(wctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
		select {
		case err := <-wait.Error:
			pw.CloseWithError(fmt.Errorf("volume helper: wait: %w", err))
		case st := <-wait.Result:
			pw.CloseWithError(helperExitError(helperResult{exitCode: st.StatusCode, stderr: stderr.String()}, target))
		}
	}()
	return pr, nil
}

func ensureBrowseHelperImage(ctx context.Context, cli *client.Client) error {
	if _, err := cli.ImageInspect(ctx, helperImage); err == nil {
		return nil
	}
	if err := docker.PullAnonymous(ctx, cli, helperImage); err != nil {
		return fmt.Errorf("volume helper: pull %s: %w", helperImage, err)
	}
	return nil
}

type cappedBuffer struct {
	buf []byte
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - len(b.buf); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		b.buf = append(b.buf, p[:room]...)
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string { return string(b.buf) }
