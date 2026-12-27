package stacks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/linkguard"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/safepath"
)

// MetaFileName holds a stack's scaling rules, migration hooks and default
// environment override.
const MetaFileName = ".dockmesh.meta.json"

// trackedFiles are the stack files a deploy reads, besides the
// compose.<env>.yaml override files.
var trackedFiles = []string{"compose.yaml", ".env", ".env.age", MetaFileName}

// overrideFile matches the compose.<env>.yaml override files.
var overrideFile = regexp.MustCompile(`^compose\.[a-z0-9][a-z0-9_-]*\.yaml$`)

// backfillRow marks a stack whose sums predate the tracking of the meta
// and override files; RecordUntrackedSums fills those in once.
const backfillRow = "@backfill"

// ErrModifiedOutside refuses a deploy from stack files that changed since
// Dockmesh last wrote them, for example through a container that mounts
// the stack directory.
var ErrModifiedOutside = errors.New("stack files changed outside Dockmesh; review the files and confirm the deploy")

// SumStore keeps the checksums of the stack files as Dockmesh last wrote
// them. It lives in the database so a container that can write the stack
// directory cannot update it.
type SumStore struct{ db *sql.DB }

func NewSumStore(db *sql.DB) *SumStore { return &SumStore{db: db} }

func (s *SumStore) set(stack, file, sum string) error {
	_, err := s.db.Exec(`
		INSERT INTO stack_file_sums (stack, file, sum) VALUES (?, ?, ?)
		ON CONFLICT (stack, file) DO UPDATE SET sum = excluded.sum, updated_at = CURRENT_TIMESTAMP`,
		stack, file, sum)
	return err
}

func (s *SumStore) get(stack string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT file, sum FROM stack_file_sums WHERE stack = ?`, stack)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var file, sum string
		if err := rows.Scan(&file, &sum); err != nil {
			return nil, err
		}
		out[file] = sum
	}
	return out, rows.Err()
}

func (s *SumStore) deleteRow(stack, file string) error {
	_, err := s.db.Exec(`DELETE FROM stack_file_sums WHERE stack = ? AND file = ?`, stack, file)
	return err
}

func (s *SumStore) deleteStack(stack string) error {
	_, err := s.db.Exec(`DELETE FROM stack_file_sums WHERE stack = ?`, stack)
	return err
}

// setLinked records a file with the target of the link it is, "" for a
// regular file.
func (s *SumStore) setLinked(stack, file, sum, target string) error {
	if err := s.set(stack, file, sum); err != nil {
		return err
	}
	if target == "" {
		return s.deleteRow(stack, linkRow+file)
	}
	return s.set(stack, linkRow+file, target)
}

// forgetLinksInto drops the confirmed links into the folder dir, so a new
// stack of that name is not read through one confirmed for the old stack.
func (s *SumStore) forgetLinksInto(dir string) error {
	prefix := dir + string(filepath.Separator)
	_, err := s.db.Exec(`DELETE FROM stack_file_sums
		WHERE substr(file, 1, length(?)) = ? AND substr(sum, 1, length(?)) = ?`, linkRow, linkRow, prefix, prefix)
	return err
}

// SetSumStore enables tracking of changes made outside Dockmesh.
func (m *Manager) SetSumStore(s *SumStore) { m.sums = s }

// SetNotices lets a held-back git deploy tell the stack's deployers.
func (m *Manager) SetNotices(n *notices.Service) { m.notices = n }

// GitDeployHeldNoticeKey is the notice raised while a git deploy of stack
// waits for its outside changes to be confirmed.
func GitDeployHeldNoticeKey(stack string) string { return "stacks.git-deploy-held:" + stack }

// CheckGitDeploy refuses an automatic deploy from stack files changed
// outside Dockmesh. Nobody is there to confirm them, so it raises a
// notice asking a deployer to review and deploy the stack by hand.
func (m *Manager) CheckGitDeploy(ctx context.Context, name string) error {
	changed, err := m.ModifiedOutside(name)
	if err != nil || len(changed) == 0 {
		return err
	}
	return m.HoldGitDeploy(ctx, name, changed)
}

// HoldGitDeploy refuses an automatic deploy because of the changed files,
// with the notice CheckGitDeploy raises.
func (m *Manager) HoldGitDeploy(ctx context.Context, name string, changed []string) error {
	files := strings.Join(changed, ", ")
	if m.notices != nil {
		if nerr := m.notices.Raise(ctx, notices.RaiseInput{
			Key:      GitDeployHeldNoticeKey(name),
			Audience: notices.WithPermission(string(rbac.PermStacksDeploy)),
			Severity: notices.SevWarning,
			Title:    i18n.Msg("notice.git_deploy_held.title", name),
			Body:     i18n.Msg("notice.git_deploy_held.body", files),
			Link:     "/stacks/" + name,
		}); nerr != nil {
			slog.Warn("git deploy held back notice", "stack", name, "err", nerr)
		}
	}
	return fmt.Errorf("%w: %s", ErrModifiedOutside, files)
}

// Deployed clears the held-back git deploy notice after a deploy, unless
// the stack files still differ from what Dockmesh recorded: a deploy that
// skipped the confirmation (a migration, for one) leaves git deploys held.
// changed reads the files with those compose.yaml names, as a deploy does.
func (m *Manager) Deployed(ctx context.Context, name string, changed func() ([]string, error)) {
	if m.notices == nil {
		return
	}
	files, err := changed()
	if err != nil {
		slog.Warn("check stack files after deploy", "stack", name, "err", err)
		return
	}
	if len(files) == 0 {
		m.resolveNotice(ctx, GitDeployHeldNoticeKey(name))
		m.resolveNotice(ctx, linkHeldNoticeKey(name))
	}
}

// maxNamedLinks bounds how many links a notice names; a container can plant
// any number.
const maxNamedLinks = 10

func nameLinks[T fmt.Stringer](links []T) []string {
	names := make([]string, 0, maxNamedLinks+1)
	for _, l := range links[:min(len(links), maxNamedLinks)] {
		names = append(names, l.String())
	}
	if more := len(links) - maxNamedLinks; more > 0 {
		names = append(names, fmt.Sprintf("… (+%d)", more))
	}
	return names
}

func linksReplacedNoticeKey(stack string) string { return "stacks.links-replaced:" + stack }

// ReportReplacedLinks tells the stack's deployers that a write replaced
// links in its folder with regular files: some people link .env on
// purpose, and the file behind the link no longer reaches the stack.
func (m *Manager) ReportReplacedLinks(ctx context.Context, name string, links []safepath.Replaced) {
	if len(links) == 0 {
		return
	}
	names := nameLinks(links)
	slog.Warn("replaced links in a stack folder with regular files", "stack", name, "links", names)
	if m.notices == nil {
		return
	}
	// An open notice is not raised again, so an earlier one goes first.
	key := linksReplacedNoticeKey(name)
	m.resolveNotice(ctx, key)
	if err := m.notices.Raise(ctx, notices.RaiseInput{
		Key:      key,
		Audience: notices.WithPermission(string(rbac.PermStacksDeploy)),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.links_replaced.title", name),
		Body:     i18n.Msg("notice.links_replaced.body", strings.Join(names, ", ")),
		Link:     "/stacks/" + name,
	}); err != nil {
		slog.Warn("replaced links notice", "stack", name, "err", err)
	}
}

func (m *Manager) resolveNotice(ctx context.Context, key string) {
	if m.notices == nil {
		return
	}
	if err := m.notices.Resolve(ctx, key); err != nil {
		slog.Warn("resolve notice", "key", key, "err", err)
	}
}

// maxTrackedSize caps how much of a stack file is read. Larger files and
// anything that isn't a regular file (a FIFO, a device, a directory) get a
// checksum that never matches, so they count as changed without being read.
const maxTrackedSize = 16 << 20

const unreadableSum = "unreadable"

// tracked is one read of a stack file.
type tracked struct {
	data []byte
	// sum is the hex SHA-256 of the content, "" for a missing file.
	sum string
	// link is set when the file is a link, or lies behind one.
	link *Link
	// held is set for a link that may not be used; data is nil then.
	held bool
}

// differs reports whether the file changed since recorded was written: its
// content, or where it leads.
func (t tracked) differs(file string, recorded map[string]string) bool {
	return t.sum != recorded[file] || t.sum == unreadableSum || t.target() != recorded[linkRow+file]
}

func (t tracked) target() string {
	if t.link == nil {
		return ""
	}
	return t.link.target
}

// readTracked reads the file name of the stack directory dir. A link is
// judged by where the opened file lies, so nothing can change between the
// check and the read. recorded holds the confirmed links, nil for none.
func readTracked(dir, name string, recorded map[string]string) (tracked, error) {
	for i := range maxMoved {
		// A rename in progress still leads to the old file, for as long as
		// a busy system keeps it waiting.
		time.Sleep(time.Duration(i) * 5 * time.Millisecond)
		t, err := readTrackedOnce(dir, name, recorded)
		if !errors.Is(err, linkguard.ErrMoved) {
			return t, err
		}
	}
	return tracked{}, &os.PathError{Op: "read", Path: filepath.Join(dir, name), Err: linkguard.ErrMoved}
}

// maxMoved bounds the retries when a file is replaced while it is read.
const maxMoved = 10

func readTrackedOnce(dir, name string, recorded map[string]string) (tracked, error) {
	path := filepath.Join(dir, name)
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return tracked{}, nil
	}
	if err != nil {
		return tracked{}, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > maxTrackedSize {
		return tracked{sum: unreadableSum}, nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return tracked{}, nil
	}
	if err != nil {
		return tracked{}, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return tracked{}, err
	} else if !fi.Mode().IsRegular() {
		return tracked{sum: unreadableSum}, nil
	}
	t := tracked{}
	if t.link, err = linkOf(f, dir, name); err != nil {
		return tracked{}, err
	}
	if t.link != nil && t.link.Blocked {
		t.sum, t.held = unreadableSum, true
		return t, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTrackedSize+1))
	if err != nil {
		return tracked{}, err
	}
	if len(b) > maxTrackedSize {
		t.sum = unreadableSum
		return t, nil
	}
	h := sha256.Sum256(b)
	t.sum = hex.EncodeToString(h[:])
	if t.link != nil && t.link.Stack != "" && recorded[linkRow+name] != t.link.target {
		t.link.sum, t.held = t.sum, true
		return t, nil
	}
	t.data = b
	return t, nil
}

// linkOf returns the link that led to f, opened as the file name of the
// stack directory dir, and nil when f is that file itself.
func linkOf(f *os.File, dir, name string) (*Link, error) {
	real, err := linkguard.RealPath(f, filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	if real == filepath.Join(dir, name) {
		return nil, nil
	}
	root, stack := filepath.Dir(dir), filepath.Base(dir)
	if r, err := filepath.EvalSymlinks(root); err == nil && real == filepath.Join(r, stack, name) {
		return nil, nil
	}
	l := newLink(name, real)
	place := linkguard.Locate(real, root)
	switch {
	case place.Own:
		l.Blocked = true
	case place.Stack == stack && place.Rel == name:
		return nil, nil
	case place.Stack != "" && place.Stack != stack:
		l.Stack = place.Stack
		// The meta file holds commands and is written by Dockmesh; there
		// is no reason to share another stack's. Compose files are shown
		// to more people than an environment.
		l.Blocked = name == MetaFileName || name != ".env" && strings.HasPrefix(filepath.Base(real), ".env")
	}
	// Only Dockmesh writes .env.age, so no link in its place is followed.
	if name == ".env.age" {
		l.Blocked = true
	}
	return l, nil
}

// ReadStackFile returns the content of a stack file. It fails for anything
// that isn't a regular file, without blocking on a FIFO, and with a
// *LinkError for a link into another stack's folder or Dockmesh's own.
func ReadStackFile(path string) ([]byte, error) {
	return readStackFile(filepath.Dir(path), filepath.Base(path), nil)
}

func readStackFile(dir, name string, recorded map[string]string) ([]byte, error) {
	var t tracked
	err := safepath.WaitLease(func() (err error) {
		t, err = readTracked(dir, name, recorded)
		return err
	})
	switch {
	case err != nil:
		return nil, err
	case t.held:
		return nil, &LinkError{Stack: filepath.Base(dir), Links: []Link{*t.link}}
	case t.sum == "":
		return nil, &os.PathError{Op: "read", Path: filepath.Join(dir, name), Err: os.ErrNotExist}
	case t.sum == unreadableSum:
		return nil, fmt.Errorf("%s is not a regular file or too large", name)
	}
	return t.data, nil
}

// recordSum stores the checksum of a tracked file Dockmesh just wrote or
// removed.
func (m *Manager) recordSum(path string) {
	m.record(path, func() (string, error) {
		t, err := readTracked(filepath.Dir(path), filepath.Base(path), nil)
		if err == nil && t.link != nil {
			err = errors.New("a link took the place of the file")
		}
		return t.sum, err
	})
}

// recordContent is recordSum for a file Dockmesh wrote data to: a file a
// container put in its place since then still counts as changed.
func (m *Manager) recordContent(path string, data []byte) {
	m.record(path, func() (string, error) {
		if len(data) > maxTrackedSize {
			return unreadableSum, nil
		}
		h := sha256.Sum256(data)
		return hex.EncodeToString(h[:]), nil
	})
}

func (m *Manager) record(path string, sumOf func() (string, error)) {
	if m.sums == nil {
		return
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return
	}
	name, file := filepath.Base(filepath.Dir(abs)), filepath.Base(abs)
	if !isTracked(file) {
		return
	}
	sum, err := sumOf()
	if err == nil {
		err = m.sums.setLinked(name, file, sum, "")
	}
	if err != nil {
		slog.Warn("record stack file checksum", "stack", name, "file", file, "err", err)
	}
}

func isTracked(file string) bool {
	return slices.Contains(trackedFiles, file) || overrideFile.MatchString(file)
}

// filesOf lists the tracked files of a stack: the fixed ones, every
// override file on disk and every one recorded before, so a removed or
// newly added override file counts as a change too.
func filesOf(dir string, recorded map[string]string) ([]string, error) {
	files := slices.Clone(trackedFiles)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() && overrideFile.MatchString(e.Name()) {
			files = append(files, e.Name())
		}
	}
	for f := range recorded {
		if overrideFile.MatchString(f) && !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	if len(files)-len(trackedFiles) > maxOverrideFiles {
		return nil, fmt.Errorf("%w: more than %d compose.<env>.yaml files", ErrModifiedOutside, maxOverrideFiles)
	}
	return files, nil
}

// maxOverrideFiles bounds how many override files a check reads. A stack
// with more is refused as changed outside Dockmesh until some are removed.
const maxOverrideFiles = 64

// ModifiedOutside lists the tracked files of a stack whose content differs
// from what Dockmesh last wrote. A stack without any recorded checksum
// (created before tracking, or by hand in the stacks directory) is
// recorded as it is now.
func (m *Manager) ModifiedOutside(name string) ([]string, error) {
	if m.sums == nil {
		return nil, nil
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	recorded, err := m.sums.get(name)
	if err != nil {
		return nil, err
	}
	if len(recorded) == 0 {
		return nil, m.recordSums(name)
	}
	files, err := filesOf(dir, recorded)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, f := range files {
		t, err := readTracked(dir, f, recorded)
		if err != nil {
			return nil, err
		}
		if t.differs(f, recorded) {
			changed = append(changed, f)
		}
	}
	sort.Strings(changed)
	return changed, nil
}

// AcceptExternal records the stack files as they are now, after an
// operator reviewed and confirmed them.
func (m *Manager) AcceptExternal(ctx context.Context, name string) error {
	if err := m.recordSums(name); err != nil {
		return err
	}
	m.resolveNotice(ctx, GitDeployHeldNoticeKey(name))
	return nil
}

func (m *Manager) recordSums(name string) error {
	if m.sums == nil {
		return nil
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return err
	}
	recorded, err := m.sums.get(name)
	if err != nil {
		return err
	}
	files, err := filesOf(dir, recorded)
	if err != nil {
		return err
	}
	for _, f := range files {
		t, err := readTracked(dir, f, recorded)
		if err != nil {
			return err
		}
		if t.held {
			continue
		}
		if err := m.sums.setLinked(name, f, t.sum, t.target()); err != nil {
			return err
		}
	}
	return nil
}

// RecordUntrackedSums records the current files of every stack that has
// no checksums yet, and the files without a checksum of every stack
// marked for the backfill, so stacks from before an upgrade start out
// trusted.
func (m *Manager) RecordUntrackedSums() {
	if m.sums == nil {
		return
	}
	for _, s := range m.List() {
		if err := m.backfillSums(s.Name); err != nil {
			slog.Warn("record stack file checksums", "stack", s.Name, "err", err)
			continue
		}
		if _, err := m.ModifiedOutside(s.Name); err != nil {
			slog.Warn("record stack file checksums", "stack", s.Name, "err", err)
		}
	}
}

// backfillSums records the files without a checksum as they are now, once,
// for a stack carrying the backfill marker. Files with a checksum keep it,
// so a change made before the upgrade is still reported.
func (m *Manager) backfillSums(name string) error {
	recorded, err := m.sums.get(name)
	if err != nil {
		return err
	}
	if _, ok := recorded[backfillRow]; !ok {
		return nil
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return err
	}
	files, err := filesOf(dir, recorded)
	if err != nil {
		return err
	}
	for _, f := range files {
		if _, ok := recorded[f]; ok {
			continue
		}
		t, err := readTracked(dir, f, recorded)
		if err != nil {
			return err
		}
		if t.held {
			continue
		}
		if err := m.sums.setLinked(name, f, t.sum, t.target()); err != nil {
			return err
		}
	}
	return m.sums.deleteRow(name, backfillRow)
}

// WriteFile runs write, which changes the tracked file of stack name, and
// records the new checksum when the file held what Dockmesh last recorded.
// A file already changed outside Dockmesh stays reported as changed, so
// writing it does not confirm the outside change.
func (m *Manager) WriteFile(name, file string, write func() error) error {
	if !isTracked(file) {
		return fmt.Errorf("%s is not a tracked stack file", file)
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	path := filepath.Join(dir, file)
	clean := true
	if m.sums != nil {
		recorded, err := m.sums.get(name)
		if err != nil {
			return err
		}
		if len(recorded) > 0 {
			before, err := readTracked(dir, file, recorded)
			if err != nil {
				return err
			}
			clean = !before.differs(file, recorded)
		}
	}
	m.markSelfWrite(path)
	if err := write(); err != nil {
		return err
	}
	if clean {
		m.recordSum(path)
	}
	return nil
}

// overrideRow is the sum row holding the environment override a manual
// deploy last used, with the checksum of its file.
const overrideRow = "@override"

// ErrOverrideUnconfirmed refuses a deploy without a request (git
// auto-deploy, migration) whose environment override is not the one the
// last manual deploy used. Override files and the meta file naming the
// default one are not written by Dockmesh, so only a manual deploy
// confirms them.
var ErrOverrideUnconfirmed = errors.New("environment override changed since the last manual deploy; deploy the stack once to confirm it")

var overrideName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (m *Manager) overrideSum(name, override string) (string, error) {
	if override == "" {
		return "", nil
	}
	if !overrideName.MatchString(override) {
		return "", fmt.Errorf("invalid environment name %q", override)
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return "", err
	}
	t, err := readTracked(dir, "compose."+override+".yaml", nil)
	if err != nil {
		return "", err
	}
	return override + ":" + t.sum, nil
}

// RecordOverride stores the override a manual deploy applied.
func (m *Manager) RecordOverride(name, override string) error {
	if m.sums == nil {
		return nil
	}
	sum, err := m.overrideSum(name, override)
	if err != nil {
		return err
	}
	return m.sums.set(name, overrideRow, sum)
}

// CheckOverride refuses override for a deploy without a request unless the
// last manual deploy used it with the same file content. No override is
// always fine.
func (m *Manager) CheckOverride(name, override string) error {
	if m.sums == nil || override == "" {
		return nil
	}
	sum, err := m.overrideSum(name, override)
	if err != nil {
		return err
	}
	recorded, err := m.sums.get(name)
	if err != nil {
		return err
	}
	if recorded[overrideRow] != sum {
		return fmt.Errorf("%w: %s", ErrOverrideUnconfirmed, override)
	}
	return nil
}

// Reasons the auto-scaler leaves a stack alone.
const (
	PauseModifiedOutside     = "modified_outside"
	PauseOverrideUnconfirmed = "override_unconfirmed"
	PauseInvalidRules        = "invalid_rules"
	PauseFileLimit           = "file_limit"
)

// ScalerPause is why the auto-scaler does not scale a stack: files changed
// outside Dockmesh, a default override no manual deploy confirmed, scaling
// rules that don't validate, or too many or too large referenced files.
type ScalerPause struct {
	Reason   string   `json:"reason"`
	Files    []string `json:"files,omitempty"`
	Override string   `json:"override,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// ScalerHeldNoticeKey is the notice raised while the auto-scaler leaves
// stack alone.
func ScalerHeldNoticeKey(stack string) string { return "stacks.scaler-held:" + stack }

// HoldScaler tells the stack's deployers that auto-scaling of name is
// paused and why.
func (m *Manager) HoldScaler(ctx context.Context, name string, p ScalerPause) {
	if m.notices == nil {
		return
	}
	var body i18n.Text
	switch p.Reason {
	case PauseModifiedOutside:
		body = i18n.Msg("notice.scaler_held.files", strings.Join(p.Files, ", "))
	case PauseOverrideUnconfirmed:
		body = i18n.Msg("notice.scaler_held.override", p.Override)
	case PauseFileLimit:
		body = i18n.Msg("notice.scaler_held.limit", p.Error)
	default:
		body = i18n.Msg("notice.scaler_held.rules", p.Error)
	}
	if err := m.notices.Raise(ctx, notices.RaiseInput{
		Key:      ScalerHeldNoticeKey(name),
		Audience: notices.WithPermission(string(rbac.PermStacksDeploy)),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.scaler_held.title", name),
		Body:     body,
		Link:     "/stacks/" + name,
	}); err != nil {
		slog.Warn("auto-scaling paused notice", "stack", name, "err", err)
	}
}

// ReleaseScaler resolves the auto-scaling paused notice of name.
func (m *Manager) ReleaseScaler(ctx context.Context, name string) {
	if m.notices == nil {
		return
	}
	if err := m.notices.Resolve(ctx, ScalerHeldNoticeKey(name)); err != nil {
		slog.Warn("resolve auto-scaling paused notice", "stack", name, "err", err)
	}
}

// RecordFile records the current checksum of a tracked file that
// Dockmesh wrote itself, such as a file restored from a backup.
func (m *Manager) RecordFile(name, file string) error {
	if !isTracked(file) {
		return nil
	}
	dir, err := m.safeDir(name)
	if err != nil {
		return err
	}
	m.recordSum(filepath.Join(dir, file))
	return nil
}

// ManagerFile reports the top-level files of a stack directory the manager
// reads and writes itself. A restore always writes them as the service's
// own, whoever owned them at backup time.
func ManagerFile(rel string) bool {
	if strings.Contains(rel, "/") {
		return false
	}
	switch rel {
	case "compose.yaml", ".env", ".env.age", MetaFileName:
		return true
	}
	return strings.HasPrefix(rel, "compose.") && (strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml"))
}
