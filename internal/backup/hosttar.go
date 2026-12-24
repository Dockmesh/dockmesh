package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/dockmesh/dockmesh/internal/compose"
	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/spool"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
)

// volumeTarSource is the minimum capability hosttar needs — a way to
// open a tar stream for one named volume. Satisfied by the executor's
// hostBackupTarget (via either local docker or a remote agent).
type volumeTarSource interface {
	VolumeTar(ctx context.Context, name string) (io.ReadCloser, error)
}

// stackEnv is what a deploy of the stack would use to load its compose
// files: the merged variables and the override.
type stackEnv struct {
	Env      string
	Override string
}

// tarStackWithVolumes writes a single gzipped tar containing both the
// stack directory AND every named docker volume referenced by the
// stack's compose file and override. Layout:
//
//	dockmesh-backup.json      (manifest: the volumes expected below)
//	stack/...                 (the stack directory with owners, modes and times)
//	volumes/<vol>.tar.gz      (each volume as a nested tar.gz stream)
func tarStackWithVolumes(ctx context.Context, vts volumeTarSource, files *stackhelper.Helper, stackDir, stackName string, env stackEnv, w io.Writer) (int64, error) {
	// Without the compose file there is no way to tell which volumes
	// belong to the stack, and an archive without them would look like a
	// complete backup.
	volumeNames, err := stackVolumeNames(ctx, stackDir, stackName, env)
	if err != nil {
		return 0, err
	}
	if len(volumeNames) > 0 && vts == nil {
		return 0, errors.New("stack has volumes but no host to read them from")
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	var total int64

	uid, gid := os.Getuid(), os.Getgid()
	manifest, err := json.Marshal(stackManifest{Format: 1, Stack: stackName, Volumes: volumeNames, OwnerUID: &uid, OwnerGID: &gid})
	if err != nil {
		return 0, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: stackManifestName, Mode: 0o600, Size: int64(len(manifest)),
		ModTime: time.Now(), Format: tar.FormatPAX,
	}); err != nil {
		return 0, err
	}
	if _, err := tw.Write(manifest); err != nil {
		return 0, err
	}

	n, walkErr := writeStackDir(ctx, tw, files, stackDir)
	total += n
	if walkErr != nil {
		_ = tw.Close()
		_ = gz.Close()
		return total, walkErr
	}

	// --- Each volume -> volumes/<name>.tar.gz ----------------------------
	// Buffered on disk one at a time for the outer tar header's size.
	for _, vn := range volumeNames {
		n, _, err := appendVolume(ctx, vts, tw, vn, "volumes/"+vn+".tar.gz")
		total += n
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			var missing *docker.VolumeNotFoundError
			if errors.As(err, &missing) {
				return total, fmt.Errorf("%w; is the stack deployed on this host?", err)
			}
			return total, fmt.Errorf("volume %s: %w", vn, err)
		}
	}

	if err := tw.Close(); err != nil {
		return total, err
	}
	if err := gz.Close(); err != nil {
		return total, err
	}
	return total, nil
}

// stackVolumeNames returns the Docker names of the volumes the stack's
// compose files declare.
func stackVolumeNames(ctx context.Context, stackDir, stackName string, env stackEnv) ([]string, error) {
	volumes, err := compose.LoadVolumes(ctx, stackDir, stackName, env.Env, env.Override)
	if err != nil {
		return nil, fmt.Errorf("parse compose to find the stack's volumes: %w", err)
	}
	var names []string
	for key, v := range volumes {
		// Default compose name is <stack>_<key>; respect explicit name.
		name := v.Name
		if name == "" {
			name = stackName + "_" + key
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// writeStackDir writes the stack directory as stack/<rel> entries.
func writeStackDir(ctx context.Context, tw *tar.Writer, files *stackhelper.Helper, stackDir string) (int64, error) {
	var total int64
	err := files.Walk(ctx, filepath.Dir(stackDir), stackDir, func(hdr *tar.Header, r io.Reader) error {
		hdr.Name = "stack/" + hdr.Name
		hdr.Format = tar.FormatPAX
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if r == nil {
			return nil
		}
		n, err := io.Copy(tw, r)
		total += n
		if err != nil {
			return err
		}
		// A file that shrank since it was opened is padded to the size
		// its header already promised.
		if n < hdr.Size {
			_, err = tw.Write(make([]byte, hdr.Size-n))
		}
		return err
	})
	return total, err
}

// appendVolume writes volume name as the nested tar.gz entry and returns
// its size and SHA-256.
func appendVolume(ctx context.Context, vts volumeTarSource, tw *tar.Writer, name, entry string) (int64, string, error) {
	rc, err := vts.VolumeTar(ctx, name)
	if err != nil {
		return 0, "", err
	}
	tmp, err := spool.Create(spool.VolumeArchive, 0)
	if err != nil {
		_ = rc.Close()
		return 0, "", err
	}
	defer func() { _ = tmp.Close() }()
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), rc)
	closeErr := rc.Close()
	if copyErr != nil {
		return 0, "", copyErr
	}
	if closeErr != nil {
		return 0, "", closeErr
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, "", err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:    entry,
		Mode:    0o600,
		Size:    n,
		ModTime: time.Now(),
		Format:  tar.FormatPAX,
	}); err != nil {
		return 0, "", err
	}
	written, err := io.CopyN(tw, tmp, n)
	return written, hex.EncodeToString(h.Sum(nil)), err
}

// stackManifestName is the first entry of a stack archive. It records the
// volumes the stack had at backup time, so verify can tell a complete
// archive from one that lost a volume.
const stackManifestName = "dockmesh-backup.json"

type stackManifest struct {
	Format  int      `json:"format"`
	Stack   string   `json:"stack"`
	Volumes []string `json:"volumes"`
	// OwnerUID is the uid the server ran as. Restore writes entries of
	// other owners through the helper so they keep their owner; archives
	// without it restore every file as the server's own.
	OwnerUID *int `json:"owner_uid,omitempty"`
	// OwnerGID is the server's gid; an entry with the server's uid but
	// another group keeps that group too. Older archives lack it.
	OwnerGID *int `json:"owner_gid,omitempty"`
}

func readStackManifest(r io.Reader) (*stackManifest, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", stackManifestName, err)
	}
	var head struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, fmt.Errorf("decode %s: %w", stackManifestName, err)
	}
	if head.Format == clusterManifestFormat {
		var cm clusterManifest
		if err := json.Unmarshal(raw, &cm); err != nil {
			return nil, fmt.Errorf("decode %s: %w", stackManifestName, err)
		}
		m := &stackManifest{Format: cm.Format, Stack: cm.Stack, OwnerUID: cm.OwnerUID, OwnerGID: cm.OwnerGID}
		for _, v := range cm.Volumes {
			m.Volumes = append(m.Volumes, v.Name)
		}
		return m, nil
	}
	var m stackManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode %s: %w", stackManifestName, err)
	}
	return &m, nil
}
