package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
)

// clusterManifestFormat marks archives of cluster jobs: the volumes list
// names every copy and the node it came from.
const clusterManifestFormat = 2

type clusterManifest struct {
	Format    int              `json:"format"`
	Stack     string           `json:"stack,omitempty"`
	ClusterID string           `json:"cluster_id"`
	Volumes   []manifestVolume `json:"volumes"`
	Warnings  []string         `json:"warnings,omitempty"`
	OwnerUID  *int             `json:"owner_uid,omitempty"`
	OwnerGID  *int             `json:"owner_gid,omitempty"`
}

type manifestVolume struct {
	Name   string         `json:"name"`
	Class  string         `json:"class"`
	Copies []manifestCopy `json:"copies"`
}

type manifestCopy struct {
	Entry    string `json:"entry"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	HostID   string `json:"host_id,omitempty"`
}

func manifestOf(plan *ClusterPlan) clusterManifest {
	m := clusterManifest{Format: clusterManifestFormat, Stack: plan.Stack, ClusterID: plan.ClusterID, Volumes: []manifestVolume{}, Warnings: plan.Warnings}
	for _, pv := range plan.Volumes {
		mv := manifestVolume{Name: pv.Name, Class: pv.Class, Copies: []manifestCopy{}}
		for _, c := range pv.Copies {
			mv.Copies = append(mv.Copies, manifestCopy{Entry: c.Entry, NodeID: c.NodeID, NodeName: c.NodeName, HostID: c.HostID})
		}
		m.Volumes = append(m.Volumes, mv)
	}
	return m
}

// copyDone reports one archived copy: its entry, size and SHA-256.
type copyDone func(entry string, size int64, sum string)

// tarCluster writes the archive of a cluster job's run:
//
//	dockmesh-backup.json            (format 2: every volume with its copies)
//	stack/...                       (stack sources only)
//	volumes/<vol>@<node-id>.tar.gz  (one per node for a node-local volume)
//	volumes/<vol>.tar.gz            (shared storage, once)
//
// Each copy is read through the agent of its node, one after the other.
func tarCluster(ctx context.Context, plan *ClusterPlan, pick func(hostID string) (volumeTarSource, error), files *stackhelper.Helper, stackDir string, done copyDone, w io.Writer) (int64, error) {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	fail := func(total int64, err error) (int64, error) {
		_ = tw.Close()
		_ = gz.Close()
		return total, err
	}
	m := manifestOf(plan)
	if stackDir != "" {
		uid, gid := os.Getuid(), os.Getgid()
		m.OwnerUID, m.OwnerGID = &uid, &gid
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return 0, err
	}
	if err := tw.WriteHeader(&tar.Header{
		Name: stackManifestName, Mode: 0o600, Size: int64(len(raw)),
		ModTime: time.Now(), Format: tar.FormatPAX,
	}); err != nil {
		return fail(0, err)
	}
	if _, err := tw.Write(raw); err != nil {
		return fail(0, err)
	}
	var total int64
	if stackDir != "" {
		n, err := writeStackDir(ctx, tw, files, stackDir)
		total += n
		if err != nil {
			return fail(total, err)
		}
	}
	for _, pv := range plan.Volumes {
		for _, c := range pv.Copies {
			src, err := pick(c.HostID)
			if err != nil {
				return fail(total, fmt.Errorf("volume %s on node %s: %w", pv.Name, c.NodeName, err))
			}
			n, sum, err := appendVolume(ctx, src, tw, pv.Name, c.Entry)
			total += n
			if err != nil {
				var missing *docker.VolumeNotFoundError
				if errors.As(err, &missing) {
					return fail(total, fmt.Errorf("volume %s is gone from node %s since the backup started: %w", pv.Name, c.NodeName, err))
				}
				return fail(total, fmt.Errorf("volume %s on node %s: %w", pv.Name, c.NodeName, err))
			}
			if done != nil {
				done(c.Entry, n, sum)
			}
		}
	}
	if err := tw.Close(); err != nil {
		return total, err
	}
	return total, gz.Close()
}

// readClusterManifest decodes a format-2 manifest.
func readClusterManifest(r io.Reader) (*clusterManifest, error) {
	var m clusterManifest
	if err := json.NewDecoder(io.LimitReader(r, 1<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("decode %s: %w", stackManifestName, err)
	}
	if m.Format != clusterManifestFormat {
		return nil, fmt.Errorf("%s has format %d, want %d", stackManifestName, m.Format, clusterManifestFormat)
	}
	return &m, nil
}
