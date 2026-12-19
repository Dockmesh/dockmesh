package proxyimage

import (
	"crypto/sha256"
	"encoding/binary"
	"strconv"
	"strings"
)

// Bucket is the fixed number 0–99 of an install for one digest. An
// install updates once the rollout percentage is above it; a new digest
// gives every install a new place in the rollout.
func Bucket(rolloutID, digest string) int {
	h := sha256.Sum256([]byte(rolloutID + "\x00" + digest))
	return int(binary.BigEndian.Uint64(h[:8]) % 100)
}

// plan is what an install should do with the release of its channel.
type plan struct {
	// offered is the release this install doesn't run yet; nil when it is
	// up to date or the release is skipped or older.
	offered *Release
	// reached means the staged rollout has come to this install, or the
	// install runs a withdrawn digest and must leave it at once.
	reached   bool
	withdrawn bool
}

// decide compares what runs (digest and version, either may be empty)
// with the channel's release.
func decide(tr Track, channel, curDigest, curVersion string, skipped map[string]bool, bucket func(digest string) int) plan {
	rel := tr.release(channel)
	if rel == nil || rel.Digest == curDigest || tr.withdrawn(rel.Digest) {
		return plan{}
	}
	// Leaving a withdrawn digest beats a skip: the target is the release
	// the kill switch went back to.
	if curDigest != "" && tr.withdrawn(curDigest) {
		return plan{offered: rel, reached: true, withdrawn: true}
	}
	if skipped[rel.Digest] {
		return plan{}
	}
	// Only the kill switch moves an install to an older version, and it
	// does so by withdrawing the newer digest.
	if olderVersion(rel.Version, curVersion) {
		return plan{}
	}
	return plan{offered: rel, reached: bucket(rel.Digest) < rel.Rollout.Percent}
}

// olderVersion reports whether a is a lower MAJOR.MINOR.PATCH than b;
// false when either doesn't parse.
func olderVersion(a, b string) bool {
	pa, okA := parseVersion(a)
	pb, okB := parseVersion(b)
	if !okA || !okB {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return pa[i] < pb[i]
		}
	}
	return false
}

func parseVersion(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}
