package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/docker"
	"github.com/dockmesh/dockmesh/internal/operations"
	"github.com/dockmesh/dockmesh/internal/safepath"
	"github.com/dockmesh/dockmesh/internal/spool"
	"github.com/dockmesh/dockmesh/internal/stackhelper"
	"github.com/dockmesh/dockmesh/internal/stacks"
)

// stackRestoreFileSizeCap protects against a malicious or corrupted
// archive trying to write huge files into the stacks directory. 32 MiB
// per file is generous for compose / .env / supplemental config files
// (the original tar wrote them straight from disk, so anything larger
// than this should never have been there in the first place).
const stackRestoreFileSizeCap = 32 * 1024 * 1024

// stackRestoreMaxEntries caps the number of tar entries we'll process,
// guarding against zip-bomb-style inflation.
const stackRestoreMaxEntries = 50_000

// Steps of a restore, in order, as reported to its operation.
const (
	StepRestoreDownload = "download"
	StepRestoreVerify   = "verify"
	StepRestoreCheck    = "check_free"
	StepRestoreWrite    = "restore"
)

// RestoreSteps lists the steps Restore reports.
var RestoreSteps = []operations.StepSpec{
	{Key: StepRestoreDownload, Label: "Download archive"},
	{Key: StepRestoreVerify, Label: "Verify archive"},
	{Key: StepRestoreCheck, Label: "Check the volumes are not in use"},
	{Key: StepRestoreWrite, Label: "Restore files and volumes"},
}

// RestoreOptions picks where and how a run is restored.
type RestoreOptions struct {
	// Target is the volume (volume runs) or stack (stack runs) to restore
	// into; empty means the one the backup was taken from.
	Target string
	// HostID is the Docker host the volumes go to; empty means the host
	// the backup was taken on.
	HostID string
	// Replace empties each volume before extracting. Otherwise the
	// archive is merged: its files overwrite, other files stay.
	Replace bool
	// AcceptUnverified restores a run without a recorded checksum, which
	// is refused with ErrUnverified otherwise.
	AcceptUnverified bool
	// CheckVolume, when set, may refuse a destination volume before
	// anything is written to it.
	CheckVolume func(ctx context.Context, hostID, volume string) error
	// Cluster picks copy and node per volume of a cluster run.
	Cluster []ClusterVolumeChoice
	// LockStack, when set, holds a stack on a cluster for the restore of
	// a cluster run.
	LockStack func(clusterID, stack string) (func(), error)
}

// RestoreReport says what a restore did.
type RestoreReport struct {
	Kind            string   `json:"kind"` // "volume" | "stack"
	StackName       string   `json:"stack_name,omitempty"`
	HostID          string   `json:"host_id"`
	ClusterID       string   `json:"cluster_id,omitempty"`
	Mode            string   `json:"mode"` // "replace" | "merge"
	FilesRestored   []string `json:"files_restored"`
	VolumesRestored []string `json:"volumes_restored"`
	// Copies says, for a cluster run, which node each volume went to.
	Copies   []RestoredCopy `json:"copies,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
}

// ErrArchiveInvalid is returned when the pre-restore check of the archive
// fails; nothing was changed.
var ErrArchiveInvalid = errors.New("backup archive failed verification, nothing was restored")

var (
	// ErrRestoreBusy refuses a restore while another one writes the same
	// volume or stack, or too many restores run.
	ErrRestoreBusy = errors.New("another restore is in progress")
	// ErrUnverified refuses restoring a run with no recorded checksum
	// until the caller confirms it.
	ErrUnverified = errors.New("this backup has no recorded checksum, so Dockmesh can't tell whether its archive was changed or damaged since; confirm to restore it anyway")
	// ErrUnverifiedReplace refuses emptying volumes for a run with no
	// recorded checksum: nothing ties its archive to what was backed up.
	ErrUnverifiedReplace = errors.New("this backup has no recorded checksum, so it can only be merged, not replace the volume's contents")
)

const (
	maxConcurrentRestores = 2
	restoreTimeout        = 6 * time.Hour
)

// VolumeInUseError refuses replacing a volume that running containers use.
type VolumeInUseError struct {
	Volume     string
	Containers []string
}

func (e *VolumeInUseError) Error() string {
	return fmt.Sprintf("volume %s is used by running containers (%s); stop them before replacing its contents",
		e.Volume, strings.Join(e.Containers, ", "))
}

// Restore restores a volume or stack run. The archive is downloaded once,
// checked against the recorded size and hash, verified completely and
// then extracted from that same copy, so a damaged or swapped backup
// never overwrites anything.
func (s *Service) Restore(ctx context.Context, runID int64, opts RestoreOptions) (*RestoreReport, error) {
	ctx, cancel := context.WithTimeout(ctx, restoreTimeout)
	defer cancel()
	run, err := s.store.getRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if HasSystemSource(run.Sources) {
		return nil, ErrSystemRestore
	}
	if !run.Restorable() {
		return nil, ErrNotRestorable
	}
	if len(run.Sources) == 0 {
		return nil, errors.New("run has no sources")
	}
	kind := run.Sources[0].Type
	if kind != "volume" && kind != "stack" {
		return nil, fmt.Errorf("cannot restore a %q backup into a volume or stack", kind)
	}
	if run.Unverified() {
		if opts.Replace {
			return nil, ErrUnverifiedReplace
		}
		if !opts.AcceptUnverified {
			return nil, ErrUnverified
		}
	}
	source := run.Sources[0].Name
	if opts.Target == "" {
		opts.Target = source
	}
	if kind == "volume" {
		if err := docker.CheckVolumeName(opts.Target); err != nil {
			return nil, err
		}
	} else if err := stacks.ValidateName(opts.Target); err != nil {
		return nil, fmt.Errorf("invalid stack name: %w", err)
	}
	job, err := s.jobOfRun(ctx, run)
	if err != nil {
		return nil, err
	}
	if run.ClusterID != "" {
		return s.restoreCluster(ctx, run, job, kind, opts)
	}
	if opts.HostID == "" {
		opts.HostID = RunHostOf(run, job)
	}
	host, err := s.exec.resolveHost(opts.HostID)
	if err != nil {
		return nil, fmt.Errorf("restore host: %w", err)
	}
	freeSlot, err := s.restoreSlot()
	if err != nil {
		return nil, err
	}
	defer freeSlot()
	op := operations.FromContext(ctx)
	// Download and verify only read; a user may stop the restore until
	// the first byte is written.
	readCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	op.AllowCancel(stop)
	stored, check, err := s.fetchVerified(readCtx, run, job, kind)
	op.DisallowCancel(readCtx)
	if cause := stopCause(readCtx); cause != nil {
		if stored != nil {
			_ = stored.Close()
		}
		return nil, fmt.Errorf("restore stopped before anything was written: %w", cause)
	}
	if err != nil {
		return nil, err
	}
	defer stored.Close()

	report := &RestoreReport{Kind: kind, HostID: opts.HostID, Mode: "merge", FilesRestored: []string{}, VolumesRestored: []string{}}
	if opts.Replace {
		report.Mode = "replace"
	}
	if run.Unverified() {
		report.Warnings = append(report.Warnings, "the backup has no recorded checksum; its archive was only checked for being complete and readable")
	}
	// Volumes the verified archive holds, mapped onto the target. A volume
	// with a fixed name belongs to whatever else uses that name, so a
	// restore under another stack name leaves it alone.
	plan := map[string]string{}
	if kind == "volume" {
		plan[source] = opts.Target
	} else {
		for _, v := range check.Counts.Volumes {
			dest := stackVolumeName(source, opts.Target, v)
			if dest == v && source != opts.Target {
				report.Warnings = append(report.Warnings, fmt.Sprintf("volume %s has a fixed name and was not restored into the copy %s", v, opts.Target))
				continue
			}
			plan[v] = dest
		}
	}
	if opts.CheckVolume != nil {
		for _, dest := range plan {
			if err := opts.CheckVolume(ctx, opts.HostID, dest); err != nil {
				return nil, err
			}
		}
	}
	keys := []string{"stack:" + opts.Target}
	for _, dest := range plan {
		keys = append(keys, "volume:"+opts.HostID+"/"+dest)
	}
	release, err := s.claimRestore(keys)
	if err != nil {
		return nil, err
	}
	defer release()
	if opts.Replace {
		op.StepStart(StepRestoreCheck, "")
		for _, dest := range plan {
			if err := checkVolumeFree(ctx, host, dest); err != nil {
				return nil, err
			}
		}
		op.StepDone(StepRestoreCheck, "")
	} else {
		op.StepSkip(StepRestoreCheck, "merge keeps existing data")
	}
	op.StepStart(StepRestoreWrite, "")

	plain, err := s.plaintext(stored, run)
	if err != nil {
		return nil, err
	}
	if kind == "volume" {
		if err := host.VolumeImport(ctx, opts.Target, plain, opts.Replace, check.diskNeed[""]); err != nil {
			return report, fmt.Errorf("restore volume %s: %w", opts.Target, err)
		}
		report.VolumesRestored = append(report.VolumesRestored, opts.Target)
		return report, nil
	}
	report.StackName = opts.Target
	dests := map[string]restoreDest{}
	for v, dest := range plan {
		dests[v] = restoreDest{Name: dest, Host: host}
	}
	return report, s.restoreStackInto(ctx, opts.Target, plain, dests, check.diskNeed, opts.Replace, report)
}

// restoreDest is the volume and host one volume entry of an archive is
// restored into.
type restoreDest struct {
	Name string
	Host hostBackupTarget
	// Node names the Swarm node of a cluster restore. Such volumes are
	// checked for running containers in merge mode too.
	Node string
}

// fetchVerified downloads a run's archive into a temp copy and verifies
// it completely. The copy comes back seeked to its start.
func (s *Service) fetchVerified(ctx context.Context, run *Run, job *Job, kind string) (_ *spool.File, _ *VerifyResult, err error) {
	op := operations.FromContext(ctx)
	op.StepStart(StepRestoreDownload, "")
	stored, err := spool.Create(spool.RestoreArchive, run.SizeBytes)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = stored.Close()
		}
	}()
	src, err := s.openRunArchive(ctx, run, job)
	if err != nil {
		return nil, nil, err
	}
	if err := fetchArchive(ctx, src, run, stored); err != nil {
		return nil, nil, err
	}
	op.StepDone(StepRestoreDownload, "")

	op.StepStart(StepRestoreVerify, "")
	check := &VerifyResult{RunID: run.ID, Type: kind, Passed: true}
	plain, err := s.plaintext(ctxReader{ctx: ctx, r: stored}, run)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case run.ClusterID != "":
		verifyClusterArchive(check, plain, kind == "stack")
	case kind == "stack":
		verifyStackArchive(check, plain)
	default:
		verifyVolumeArchive(check, plain)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if !check.Passed {
		return nil, nil, fmt.Errorf("%w: %s", ErrArchiveInvalid, failedChecks(check))
	}
	op.StepDone(StepRestoreVerify, "")
	if _, err := stored.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	return stored, check, nil
}

// ctxReader fails reads once ctx has ended.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// plaintext reads a fetched archive, decrypting encrypted runs. The
// returned reader doesn't close stored.
func (s *Service) plaintext(stored io.Reader, run *Run) (io.Reader, error) {
	if !run.Encrypted {
		return stored, nil
	}
	return wrapDecrypt(io.NopCloser(stored), s.secrets)
}

// checkVolumeFree refuses replacing a volume that containers use.
func checkVolumeFree(ctx context.Context, host hostBackupTarget, volume string) error {
	users, err := host.VolumeInUse(ctx, volume)
	if err != nil {
		return fmt.Errorf("check volume %s: %w", volume, err)
	}
	if len(users) > 0 {
		return &VolumeInUseError{Volume: volume, Containers: users}
	}
	return nil
}

// restoreSlot takes one of the few restores that may run at once; each
// holds a temp copy of its archive.
func (s *Service) restoreSlot() (func(), error) {
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	if s.restoreSlots >= maxConcurrentRestores {
		return nil, fmt.Errorf("%w: %d restores are already running", ErrRestoreBusy, s.restoreSlots)
	}
	s.restoreSlots++
	return func() {
		s.restoreMu.Lock()
		defer s.restoreMu.Unlock()
		s.restoreSlots--
	}, nil
}

// claimRestore takes the named volumes and stack for one restore.
func (s *Service) claimRestore(keys []string) (func(), error) {
	s.restoreMu.Lock()
	defer s.restoreMu.Unlock()
	if s.restoring == nil {
		s.restoring = map[string]bool{}
	}
	for _, k := range keys {
		if s.restoring[k] {
			return nil, fmt.Errorf("%w: %s", ErrRestoreBusy, strings.TrimPrefix(strings.TrimPrefix(k, "stack:"), "volume:"))
		}
	}
	for _, k := range keys {
		s.restoring[k] = true
	}
	return func() {
		s.restoreMu.Lock()
		defer s.restoreMu.Unlock()
		for _, k := range keys {
			delete(s.restoring, k)
		}
	}, nil
}

// stackVolumeName maps a backed-up volume onto the target stack. Compose
// names a stack's volumes <stack>_<key>, so restoring as another stack
// must not write into the original's volumes. Explicitly named volumes
// keep their name.
func stackVolumeName(source, target, vol string) string {
	if source == target || !strings.HasPrefix(vol, source+"_") {
		return vol
	}
	return target + "_" + strings.TrimPrefix(vol, source+"_")
}

func failedChecks(r *VerifyResult) string {
	var out []string
	for _, c := range r.Checks {
		if c.Status == "fail" {
			out = append(out, c.Name+": "+c.Message)
		}
	}
	return strings.Join(out, "; ")
}

// restoreStackInto extracts a stack archive (layout in tarStackWithVolumes
// and tarCluster): stack/<rel> goes to the stack directory on the server,
// each volumes/<name>.tar.gz named in dests is streamed into its volume on
// its host. With stackName empty (volumes of a cluster volume run) the
// archive holds no stack files. Links in the archive are skipped; writes
// go through an os.Root.
func (s *Service) restoreStackInto(ctx context.Context, stackName string, src io.Reader, dests map[string]restoreDest, need map[string]int64, replace bool, report *RestoreReport) error {
	var root *os.Root
	stackDir := ""
	if stackName != "" {
		if s.stacks == nil {
			return errors.New("stacks manager not configured")
		}
		var err error
		if stackDir, err = s.stacks.Dir(stackName); err != nil {
			return fmt.Errorf("resolve stack dir: %w", err)
		}
		if err := os.MkdirAll(stackDir, 0o755); err != nil {
			return fmt.Errorf("create stack dir: %w", err)
		}
		if root, err = os.OpenRoot(stackDir); err != nil {
			return fmt.Errorf("open stack dir: %w", err)
		}
		defer root.Close()
	}

	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("decompress: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	var composeContent, envContent string
	var sealedEnv []byte
	hasSealedEnv := false
	var restored []string
	var manifest *stackManifest
	owned := &ownedRestore{}
	if stackName != "" {
		owned = newOwnedRestore(ctx, stackFiles(s.docker), stackDir)
	}
	defer owned.abort()
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("tar read: %w", err)
		}
		entries++
		if entries > stackRestoreMaxEntries {
			return fmt.Errorf("archive has too many entries (>%d)", stackRestoreMaxEntries)
		}
		name := filepath.ToSlash(hdr.Name)
		switch {
		case name == stackManifestName && hdr.Typeflag == tar.TypeReg:
			if m, err := readStackManifest(tr); err == nil {
				manifest = m
			}
		case strings.HasPrefix(name, "stack/"):
			rel := strings.TrimPrefix(name, "stack/")
			if rel == "" || stackName == "" {
				continue
			}
			if !safeRelPath(rel) {
				report.Warnings = append(report.Warnings, fmt.Sprintf("skipped path traversal attempt: %s", name))
				continue
			}
			if foreign(manifest, hdr) && hdr.Uid == *manifest.OwnerUID {
				// Same as the system restore: the group bits stay, world-write does not.
				hdr.Mode &^= 0o002
			}
			if owned.wants(manifest, hdr, rel) {
				if err := owned.write(hdr, rel, tr); err != nil {
					return fmt.Errorf("restore %s: %w", rel, err)
				}
				if hdr.Typeflag == tar.TypeReg {
					report.FilesRestored = append(report.FilesRestored, rel)
				}
				continue
			}
			if owned.unavailable(manifest, hdr, rel) {
				owned.lostOwners++
			}
			hasSealedEnv = hasSealedEnv || rel == ".env.age"
			if (rel == ".env" || rel == ".env.age") && hdr.Typeflag == tar.TypeReg && hdr.Size <= stackRestoreFileSizeCap {
				// The manager writes the environment below, sealed or plain
				// as this server keeps it.
				buf, err := io.ReadAll(tr)
				if err != nil {
					return fmt.Errorf("read %s: %w", rel, err)
				}
				if rel == ".env" {
					envContent = string(buf)
				} else {
					sealedEnv = buf
				}
				continue
			}
			buf, err := restoreStackEntry(root, tr, hdr, rel, report)
			if err != nil {
				return err
			}
			if rel == "compose.yaml" {
				composeContent = string(buf)
			} else if hdr.Typeflag == tar.TypeReg && buf != nil {
				restored = append(restored, rel)
			}
		case strings.HasPrefix(name, "volumes/") && strings.HasSuffix(name, ".tar.gz"):
			volName := strings.TrimSuffix(strings.TrimPrefix(name, "volumes/"), ".tar.gz")
			if hdr.Typeflag != tar.TypeReg {
				return fmt.Errorf("archive entry %s is not a regular file", name)
			}
			dest, ok := dests[volName]
			if !ok {
				continue
			}
			if replace || dest.Node != "" {
				if err := checkVolumeFree(ctx, dest.Host, dest.Name); err != nil {
					return err
				}
			}
			if dest.Node != "" {
				operations.FromContext(ctx).Logf("info", "restoring volume %s on node %s", dest.Name, dest.Node)
			} else {
				operations.FromContext(ctx).Logf("info", "restoring volume %s", dest.Name)
			}
			if err := dest.Host.VolumeImport(ctx, dest.Name, io.LimitReader(tr, hdr.Size), replace, need[volName]); err != nil {
				return fmt.Errorf("restore volume %s: %w", dest.Name, err)
			}
			report.VolumesRestored = append(report.VolumesRestored, dest.Name)
		}
	}
	if err := owned.finish(); err != nil {
		return fmt.Errorf("restore files of other owners: %w", err)
	}
	if stackName == "" {
		return nil
	}
	if owned.lostOwners > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf(
			"%d entries of other owners were restored as the server's own files, since Docker is unavailable", owned.lostOwners))
	}
	if composeContent == "" {
		return errors.New("archive does not contain stack/compose.yaml")
	}
	envReadable := true
	if hasSealedEnv {
		envContent, err = "", errors.New("empty or skipped")
		if len(sealedEnv) > 0 {
			envContent, err = s.stacks.OpenEnv(sealedEnv)
		}
		if err != nil {
			slog.Warn("restore: stack environment can't be decrypted", "stack", stackName, "err", err)
			envReadable = false
			report.Warnings = append(report.Warnings,
				"This server can't decrypt the environment in the backup (.env.age), so the stack keeps the one it has. Check the stack's environment before you deploy it.")
		}
	}
	// This rewrites the same compose bytes but refreshes the manager's
	// cache and the recorded checksums.
	var d *stacks.Detail
	if envReadable {
		special, derr := dropLooseEnv(root)
		if derr != nil {
			return fmt.Errorf("replace the stack's environment: %w", derr)
		}
		for _, l := range special {
			report.Warnings = append(report.Warnings, replacedLinkWarning(l))
		}
		d, err = s.stacks.Update(stackName, composeContent, envContent) //nolint:contextcheck // the notice about replaced links outlives the request
	} else {
		d, err = s.stacks.UpdateCompose(stackName, composeContent) //nolint:contextcheck // as above
	}
	if err != nil {
		return fmt.Errorf("register restored stack with manager: %w", err)
	}
	for _, l := range d.ReplacedLinks {
		report.Warnings = append(report.Warnings, replacedLinkWarning(l))
	}
	if envReadable && envContent != "" {
		// Named as the archive names it, whichever form is on disk now.
		file := ".env"
		if hasSealedEnv {
			file = ".env.age"
		}
		report.FilesRestored = append(report.FilesRestored, file)
	}
	for _, rel := range restored {
		if err := s.stacks.RecordFile(stackName, rel); err != nil {
			return fmt.Errorf("record restored %s: %w", rel, err)
		}
	}
	slog.Info("stack restored from backup", "stack", stackName, "files", len(report.FilesRestored),
		"volumes", len(report.VolumesRestored), "warnings", len(report.Warnings))
	return nil
}

func replacedLinkWarning(l safepath.Replaced) string {
	return fmt.Sprintf("replaced a link or special file in the stack folder with the restored file: %s", l)
}

// dropLooseEnv removes environment files the manager's write would leave
// readable for others or could not replace. Links are left to that write,
// which reports them; removed special files are returned.
func dropLooseEnv(root *os.Root) ([]safepath.Replaced, error) {
	var special []safepath.Replaced
	for _, name := range []string{".env", ".env.age"} {
		st, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if l := safepath.Link(root, name); l != nil {
			special = append(special, *l)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
			if err := root.Remove(name); err != nil {
				return nil, err
			}
		}
	}
	return special, nil
}

// ownedRestore streams the stack entries that belong to another owner
// than the server into the stack directory through the helper, which gives
// them back their owner, mode and times. The helper starts with the first
// such entry; entries below a directory it wrote go to it as well.
type ownedRestore struct {
	files      *stackhelper.Helper
	w          *stackhelper.Writer
	dirs       []string
	lostOwners int
}

func newOwnedRestore(ctx context.Context, files *stackhelper.Helper, stackDir string) *ownedRestore {
	o := &ownedRestore{files: files}
	if files != nil {
		o.w = files.NewWriter(ctx, filepath.Dir(stackDir), stackDir)
	}
	return o
}

// foreign reports whether hdr belongs to another owner than the server
// that wrote the archive: another uid, or another gid where the archive
// records one. Archives without an owner have none.
func foreign(m *stackManifest, hdr *tar.Header) bool {
	if m == nil || m.OwnerUID == nil {
		return false
	}
	return hdr.Uid != *m.OwnerUID || (m.OwnerGID != nil && hdr.Gid != *m.OwnerGID)
}

func (o *ownedRestore) wants(manifest *stackManifest, hdr *tar.Header, rel string) bool {
	if o.files == nil || (hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg) || stacks.ManagerFile(rel) {
		return false
	}
	if foreign(manifest, hdr) {
		return true
	}
	for _, d := range o.dirs {
		if strings.HasPrefix(rel, d+"/") {
			return true
		}
	}
	return false
}

func (o *ownedRestore) unavailable(manifest *stackManifest, hdr *tar.Header, rel string) bool {
	return o.files == nil && (hdr.Typeflag == tar.TypeDir || hdr.Typeflag == tar.TypeReg) && !stacks.ManagerFile(rel) && foreign(manifest, hdr)
}

func (o *ownedRestore) write(hdr *tar.Header, rel string, r io.Reader) error {
	if hdr.Typeflag == tar.TypeDir {
		o.dirs = append(o.dirs, rel)
	}
	return o.w.WriteEntry(hdr, rel, r)
}

// finish ends the archive and waits for the helper.
func (o *ownedRestore) finish() error {
	if o.w == nil {
		return nil
	}
	return o.w.Close()
}

// abort stops a helper that a failed restore left running.
func (o *ownedRestore) abort() {
	if o.w != nil {
		o.w.Abort()
	}
}

// restoreStackEntry writes one stack/<rel> entry and returns the content
// of regular files.
func restoreStackEntry(root *os.Root, tr *tar.Reader, hdr *tar.Header, rel string, report *RestoreReport) ([]byte, error) {
	dst := filepath.FromSlash(rel)
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(dst, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", rel, err)
		}
	case tar.TypeReg:
		if hdr.Size > stackRestoreFileSizeCap {
			report.Warnings = append(report.Warnings, fmt.Sprintf("skipped oversize file (%d bytes): %s", hdr.Size, rel))
			return nil, nil
		}
		if err := root.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir parent for %s: %w", rel, err)
		}
		buf, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		link, err := safepath.WriteFile(root, dst, buf, 0o644)
		if link != nil {
			report.Warnings = append(report.Warnings, replacedLinkWarning(*link))
		}
		if err != nil {
			return nil, fmt.Errorf("write %s: %w", rel, err)
		}
		report.FilesRestored = append(report.FilesRestored, rel)
		return buf, nil
	case tar.TypeSymlink, tar.TypeLink:
		report.Warnings = append(report.Warnings, fmt.Sprintf("skipped symlink: %s", rel))
	}
	return nil, nil
}

// safeRelPath rejects paths that try to escape the stack directory via
// .. or absolute prefixes. Only "stack/<simple-rel>" entries are
// accepted; the caller has already trimmed "stack/" before calling.
func safeRelPath(rel string) bool {
	if rel == "" {
		return false
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
		return false
	}
	cleaned := filepath.Clean(rel)
	if cleaned == "." || cleaned == ".." {
		return false
	}
	if strings.HasPrefix(cleaned, "..") {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

// RunHost is the host a run's backup was taken on ("local" for the
// central server).
func (s *Service) RunHost(ctx context.Context, runID int64) (string, error) {
	run, err := s.store.getRun(ctx, runID)
	if err != nil {
		return "", err
	}
	job, err := s.jobOfRun(ctx, run)
	if err != nil {
		return "", err
	}
	return RunHostOf(run, job), nil
}

// RunHostOf is the host run was taken on; runs recorded before hosts were
// stored on the run fall back to the job's host, if it still exists.
func RunHostOf(run *Run, job *Job) string {
	if run.HostID != "" {
		return run.HostID
	}
	if run.ClusterID != "" {
		return ""
	}
	if job == nil {
		return "local"
	}
	return defaultStr(job.HostID, "local")
}
