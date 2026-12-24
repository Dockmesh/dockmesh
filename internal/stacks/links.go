package stacks

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/notices"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/dockmesh/dockmesh/internal/safepath"
)

// Link is a stack file that is a link.
type Link struct {
	File string `json:"file"`
	// Target is the file the link leads to, with every link on the way
	// resolved.
	Target string `json:"target"`
	// Stack is the other stack whose folder holds the target.
	Stack string `json:"stack,omitempty"`
	// Blocked marks a link that is never followed: it leads to Dockmesh's
	// own files, or stands for a file only Dockmesh writes.
	Blocked bool `json:"blocked,omitempty"`

	target string // as the kernel names it
	sum    string
}

func (l Link) String() string { return l.File + " → " + l.Target }

// ErrLinkHeld refuses to use stack files that are links into another
// stack's folder nobody confirmed, or into Dockmesh's own.
var ErrLinkHeld = errors.New("stack files are links Dockmesh doesn't follow")

// LinkError is the ErrLinkHeld of one read. It never carries content.
type LinkError struct {
	Stack string
	Links []Link
}

func (e *LinkError) Error() string {
	names := make([]string, 0, len(e.Links))
	for _, l := range e.Links {
		names = append(names, l.String())
	}
	return fmt.Sprintf("%v: %s", ErrLinkHeld, strings.Join(names, ", "))
}

func (e *LinkError) Unwrap() error { return ErrLinkHeld }

// Token names exactly these links and what they lead to, for the request
// that confirms them. It is "" when one of them can't be confirmed.
func (e *LinkError) Token() string {
	parts := []string{"links", e.Stack}
	for _, l := range e.Links {
		if l.Blocked {
			return ""
		}
		parts = append(parts, l.File, l.target, l.sum)
	}
	return ConfirmToken(parts...)
}

// linkRow prefixes the sum rows with the confirmed target of a stack file
// that is a link; the rest of the row name is the file.
const linkRow = "@link:"

// mountRow prefixes the rows with the confirmed target of a path the
// stack's containers mount through a link.
const mountRow = "@mount:"

// linkScanStack and linkScanRow mark that CheckLinks has done its first
// run. "@" can't start a stack name.
const (
	linkScanStack = "@links"
	linkScanRow   = "scanned"
)

func linkHeldNoticeKey(stack string) string { return "stacks.link-held:" + stack }

// HeldLinks lists the links among the stack's files that keep it from being
// read or deployed, nil when there are none.
func (m *Manager) HeldLinks(name string) (*LinkError, error) {
	dir, err := m.safeDir(name)
	if err != nil {
		return nil, err
	}
	recorded, err := m.recordedSums(name)
	if err != nil {
		return nil, err
	}
	files, err := filesOf(dir, recorded)
	if err != nil {
		return nil, err
	}
	var held []Link
	for _, f := range files {
		t, err := readTracked(dir, f, recorded)
		if err != nil {
			return nil, err
		}
		if t.held {
			held = append(held, *t.link)
		}
	}
	if len(held) == 0 {
		return nil, nil
	}
	return &LinkError{Stack: name, Links: held}, nil
}

// ConfirmLinks records the links of held and the content they lead to as
// confirmed. The caller has checked that the user may read the environment
// of every stack they lead into.
func (m *Manager) ConfirmLinks(ctx context.Context, held *LinkError) error {
	if m.sums == nil {
		return errors.New("stack file checksums are not enabled")
	}
	for _, l := range held.Links {
		if l.Blocked {
			return held
		}
	}
	for _, l := range held.Links {
		if err := m.sums.setLinked(held.Stack, l.File, l.sum, l.target); err != nil {
			return err
		}
	}
	m.resolveNotice(ctx, linkHeldNoticeKey(held.Stack))
	return nil
}

// CheckLinks looks through every stack at start. The first run records the
// links that are there with their targets, so only later ones need a
// confirmation; those the rules hold back are named in a notice.
func (m *Manager) CheckLinks(ctx context.Context) error {
	if m.sums == nil {
		return nil
	}
	scan, err := m.sums.get(linkScanStack)
	if err != nil {
		return err
	}
	_, scanned := scan[linkScanRow]
	var errs []error
	for _, s := range m.List() {
		if !scanned {
			if err := m.recordLinks(s.Name); err != nil {
				errs = append(errs, fmt.Errorf("stack %s: %w", s.Name, err))
				continue
			}
		}
		held, err := m.HeldLinks(s.Name)
		if err != nil {
			slog.Warn("check the links of a stack", "stack", s.Name, "err", err)
			continue
		}
		if held == nil {
			m.resolveNotice(ctx, linkHeldNoticeKey(s.Name))
			continue
		}
		m.reportHeldLinks(ctx, held)
	}
	if len(errs) > 0 || scanned {
		return errors.Join(errs...)
	}
	return m.sums.set(linkScanStack, linkScanRow, "1")
}

// recordLinks records the target of every link whose content is the one
// Dockmesh knows. A link that is held stays unrecorded.
func (m *Manager) recordLinks(name string) error {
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
		// Too many override files: the stack is refused as changed anyway.
		return nil //nolint:nilerr // see above
	}
	for _, f := range files {
		t, err := readTracked(dir, f, recorded)
		if err != nil {
			slog.Warn("record the links of a stack", "stack", name, "file", f, "err", err)
			continue
		}
		if t.link == nil || t.held || t.sum == unreadableSum || t.sum != recorded[f] {
			continue
		}
		if err := m.sums.setLinked(name, f, t.sum, t.link.target); err != nil {
			return err
		}
	}
	return nil
}

// reportHeldLinks tells the stack's deployers which links it holds back
// and what to do about them.
func (m *Manager) reportHeldLinks(ctx context.Context, held *LinkError) {
	if m.notices == nil {
		return
	}
	names := nameLinks(held.Links)
	if err := m.notices.Raise(ctx, notices.RaiseInput{
		Key:      linkHeldNoticeKey(held.Stack),
		Audience: notices.WithPermission(string(rbac.PermStacksDeploy)),
		Severity: notices.SevWarning,
		Title:    i18n.Msg("notice.link_held.title", held.Stack),
		Body:     i18n.Msg("notice.link_held.body", strings.Join(names, ", ")),
		Link:     "/stacks/" + held.Stack,
	}); err != nil {
		slog.Warn("held links notice", "stack", held.Stack, "err", err)
	}
}

func (m *Manager) recordedSums(name string) (map[string]string, error) {
	if m.sums == nil {
		return nil, nil
	}
	return m.sums.get(name)
}

// MountLink describes the path file of a stack folder that a container
// mounts through a link to target.
func MountLink(file, target string) Link { return *newLink(file, target) }

// AddMountLinks adds the paths a deploy of snap mounts through links to
// it. A link that is new or leads elsewhere than confirmed is in Changed.
func (m *Manager) AddMountLinks(snap *Snapshot, links []Link) error {
	recorded, err := m.recordedSums(snap.Name)
	if err != nil {
		return err
	}
	for _, l := range links {
		snap.sums[mountRow+l.File] = l.target
		if !slices.ContainsFunc(snap.links, func(k Link) bool { return k.File == l.File }) {
			snap.links = append(snap.links, l)
		}
		if m.sums != nil && recorded[mountRow+l.File] != l.target {
			snap.Changed = append(snap.Changed, l.File)
		}
	}
	slices.Sort(snap.Changed)
	return nil
}

// newLink describes a link from file to target in the terms users see.
func newLink(file, target string) *Link {
	return &Link{File: safepath.Printable(file), Target: safepath.Printable(filepath.ToSlash(target)), target: target}
}

// ChangedLinks are the files of Changed that are links, with their targets,
// for the question that lists them.
func (s *Snapshot) ChangedLinks() []Link {
	var out []Link
	for _, l := range s.links {
		if slices.Contains(s.Changed, l.File) {
			out = append(out, l)
		}
	}
	return out
}

// tokenKey keys the confirm tokens, so a token can't be used to test
// guesses of a file's content.
var tokenKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}()

// ConfirmToken is a keyed checksum over parts, for a 409 whose retry must
// confirm exactly what it listed.
func ConfirmToken(parts ...string) string {
	h := hmac.New(sha256.New, tokenKey)
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(p))
		_, _ = io.WriteString(h, p)
	}
	return hex.EncodeToString(h.Sum(nil))
}
