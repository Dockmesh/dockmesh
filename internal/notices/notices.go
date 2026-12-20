// Package notices holds action-required notices: conditions that need a
// person to do something (typically after an upgrade), shown as a banner or
// in Needs attention until the condition is gone.
//
// Unlike notifications, a notice is one row per condition, keyed by a stable
// string. Producers Raise it while the condition holds and Resolve it once it
// doesn't; raising an open key again is a no-op. The audience is evaluated
// when a user reads, so it follows role changes and new accounts.
package notices

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/i18n"
	"github.com/dockmesh/dockmesh/internal/rbac"
)

type Severity string

const (
	SevInfo     Severity = "info"
	SevWarning  Severity = "warning"
	SevCritical Severity = "critical"
)

type AudienceKind string

const (
	AudienceAll        AudienceKind = "all"
	AudienceAdmins     AudienceKind = "admins"
	AudienceUsers      AudienceKind = "users"
	AudiencePermission AudienceKind = "permission"
)

// Audience selects who sees a notice. UserIDs is used with AudienceUsers,
// Permission with AudiencePermission. AudienceAdmins means "may change
// system settings" (AdminPermission), so custom roles holding it count and
// a role merely named "admin" without it doesn't.
type Audience struct {
	Kind       AudienceKind
	UserIDs    []string
	Permission string
}

// AdminPermission defines the admins audience.
const AdminPermission = string(rbac.PermSystemUpdate)

func All() Audience                    { return Audience{Kind: AudienceAll} }
func Admins() Audience                 { return Audience{Kind: AudienceAdmins} }
func Users(ids ...string) Audience     { return Audience{Kind: AudienceUsers, UserIDs: ids} }
func WithPermission(p string) Audience { return Audience{Kind: AudiencePermission, Permission: p} }

type Notice struct {
	ID          int64      `json:"id"`
	Key         string     `json:"key"`
	Severity    Severity   `json:"severity"`
	Title       string     `json:"title"`
	Body        string     `json:"body,omitempty"`
	Link        string     `json:"link,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
	Blocking    bool       `json:"blocking"`
	Dismissible bool       `json:"dismissible"`
	Dismissed   bool       `json:"dismissed"`
	HiddenUntil *time.Time `json:"hidden_until,omitempty"`

	audience  Audience
	titleI18n string
	bodyI18n  string
}

// RaiseInput describes a notice. Body renders to plain text: the UI keeps
// its line breaks and shows lines starting with "- " as a list (see Bullets). Link
// is an in-app path ("/stacks/foo") the UI turns into a button.
//
// Blocking marks a critical notice about something that no longer works
// until someone acts; only blocking notices are shown as a banner.
type RaiseInput struct {
	Key      string
	Audience Audience
	Severity Severity
	Title    i18n.Text
	Body     i18n.Text
	Link     string
	Blocking bool
}

// Bullets makes items a list argument for a notice text.
func Bullets[T string | i18n.Text](items []T) i18n.Bullets {
	out := make(i18n.Bullets, 0, len(items))
	for _, it := range items {
		out = append(out, it)
	}
	return out
}

// Viewer is the reading user. Allowed answers permission checks for the
// viewer's current access; Lang is the language notices are rendered in.
type Viewer struct {
	UserID  string
	Allowed func(perm string) bool
	Lang    string
}

var (
	ErrNotFound       = errors.New("notice not found")
	ErrNotDismissible = errors.New("critical notices that are not blocking cannot be dismissed")
)

// HideFor is how long a dismissed blocking notice stays out of the banner
// before it comes back.
const HideFor = 24 * time.Hour

// Check is a condition evaluated at startup, after migrations and service
// wiring. It raises or resolves its notices through the service.
type Check func(ctx context.Context, s *Service) error

type Service struct {
	db  *sql.DB
	now func() time.Time

	mu     sync.Mutex
	checks []namedCheck
	// refreshes re-evaluate a time-limited notice while it is listed.
	refreshes map[string]Check
}

type namedCheck struct {
	name string
	fn   Check
}

func NewService(db *sql.DB) *Service { return &Service{db: db, now: time.Now} }

func (in RaiseInput) validate() error {
	if strings.TrimSpace(in.Key) == "" {
		return errors.New("notice key is required")
	}
	if strings.TrimSpace(in.Title.Key) == "" {
		return errors.New("notice title is required")
	}
	switch in.Severity {
	case SevInfo, SevWarning, SevCritical:
	default:
		return fmt.Errorf("invalid notice severity %q", in.Severity)
	}
	if in.Blocking && in.Severity != SevCritical {
		return errors.New("only critical notices can be blocking")
	}
	switch in.Audience.Kind {
	case AudienceAll, AudienceAdmins:
	case AudienceUsers:
		if len(in.Audience.UserIDs) == 0 {
			return errors.New("users audience needs at least one user id")
		}
	case AudiencePermission:
		if in.Audience.Permission == "" {
			return errors.New("permission audience needs a permission")
		}
	default:
		return fmt.Errorf("invalid notice audience %q", in.Audience.Kind)
	}
	// Only in-app paths: an absolute or protocol-relative URL here would
	// turn a notice into an off-site link.
	if in.Link != "" && (!strings.HasPrefix(in.Link, "/") || strings.HasPrefix(in.Link, "//") || strings.ContainsAny(in.Link, "\\\r\n")) {
		return fmt.Errorf("notice link must be an in-app path, got %q", in.Link)
	}
	return nil
}

func encodeAudienceValue(a Audience) (string, error) {
	switch a.Kind {
	case AudienceUsers:
		b, err := json.Marshal(a.UserIDs)
		return string(b), err
	case AudiencePermission:
		return a.Permission, nil
	}
	return "", nil
}

func decodeAudience(kind, value string) Audience {
	a := Audience{Kind: AudienceKind(kind)}
	switch a.Kind {
	case AudienceUsers:
		_ = json.Unmarshal([]byte(value), &a.UserIDs)
	case AudiencePermission:
		a.Permission = value
	}
	return a
}

// Raise opens the notice for in.Key. An open notice with that key is left
// untouched; a resolved one is reopened with the new content and its
// dismissals cleared, since the condition came back.
func (s *Service) Raise(ctx context.Context, in RaiseInput) error {
	if err := in.validate(); err != nil {
		return err
	}
	value, err := encodeAudienceValue(in.Audience)
	if err != nil {
		return err
	}
	title, body := in.Title.In(i18n.Default), in.Body.In(i18n.Default)
	titleI18n, bodyI18n := in.Title.Encode(), in.Body.Encode()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// The first statement is a write: a transaction that reads first and
	// upgrades later fails at once with SQLITE_BUSY when another writer
	// committed in between, without waiting for busy_timeout.
	res, err := tx.ExecContext(ctx, `
		UPDATE notices SET audience = ?, audience_value = ?, severity = ?, title = ?, body = ?, title_i18n = ?, body_i18n = ?, link = ?,
		       blocking = ?, created_at = CURRENT_TIMESTAMP, resolved_at = NULL
		 WHERE key = ? AND resolved_at IS NOT NULL`,
		string(in.Audience.Kind), value, string(in.Severity), title, body, titleI18n, bodyI18n, in.Link, in.Blocking, in.Key)
	if err != nil {
		return err
	}
	reopened, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if reopened > 0 {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM notice_dismissals WHERE notice_id = (SELECT id FROM notices WHERE key = ?)`, in.Key); err != nil {
			return err
		}
	} else {
		res, err = tx.ExecContext(ctx, `
			INSERT INTO notices (key, audience, audience_value, severity, title, body, title_i18n, body_i18n, link, blocking)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(key) DO NOTHING`,
			in.Key, string(in.Audience.Kind), value, string(in.Severity), title, body, titleI18n, bodyI18n, in.Link, in.Blocking)
		if err != nil {
			return err
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 0 {
			return nil
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("notice raised", "key", in.Key, "severity", in.Severity)
	return nil
}

// Resolve closes the open notice for key. Unknown or already resolved keys
// are fine, so producers can call it unconditionally.
func (s *Service) Resolve(ctx context.Context, key string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE notices SET resolved_at = CURRENT_TIMESTAMP WHERE key = ? AND resolved_at IS NULL`, key)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Info("notice resolved", "key", key)
	}
	return nil
}

// ResolveOlderThan closes the open notice for key if it was raised at least
// age ago; a younger one stays open.
func (s *Service) ResolveOlderThan(ctx context.Context, key string, age time.Duration) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE notices SET resolved_at = CURRENT_TIMESTAMP
		  WHERE key = ? AND resolved_at IS NULL AND datetime(created_at) <= datetime(?, 'unixepoch')`,
		key, s.now().Add(-age).Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Info("notice resolved", "key", key)
	}
	return nil
}

// OpenWithBody reports whether the notice for key is open with body, so a
// producer can tell an unchanged condition from a new one without
// reopening the notice, which clears its dismissals. Rows from before
// stored text keys match on their English body.
func (s *Service) OpenWithBody(ctx context.Context, key string, body i18n.Text) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notices
		  WHERE key = ? AND resolved_at IS NULL AND (body_i18n = ? OR (body_i18n = '' AND body = ?))`,
		key, body.Encode(), body.In(i18n.Default)).Scan(&n)
	return n > 0, err
}

// OpenWithTitle is OpenWithBody for producers whose body carries detail
// that may change while the condition itself stays the same.
func (s *Service) OpenWithTitle(ctx context.Context, key string, title i18n.Text) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notices
		  WHERE key = ? AND resolved_at IS NULL AND (title_i18n = ? OR (title_i18n = '' AND title = ?))`,
		key, title.Encode(), title.In(i18n.Default)).Scan(&n)
	return n > 0, err
}

// Set raises or resolves key depending on whether the condition holds.
func (s *Service) Set(ctx context.Context, active bool, in RaiseInput) error {
	if active {
		return s.Raise(ctx, in)
	}
	return s.Resolve(ctx, in.Key)
}

// OpenKeys returns the keys of the open notices that start with prefix.
func (s *Service) OpenKeys(ctx context.Context, prefix string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT key FROM notices WHERE resolved_at IS NULL AND substr(key, 1, ?) = ? ORDER BY key`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Open returns every unresolved notice in English, without audience
// filtering.
func (s *Service) Open(ctx context.Context) ([]Notice, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, key, audience, audience_value, severity, title, body, title_i18n, body_i18n, link, blocking, created_at
		  FROM notices WHERE resolved_at IS NULL
		 ORDER BY CASE severity WHEN 'critical' THEN 0 WHEN 'warning' THEN 1 ELSE 2 END, created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Notice, 0)
	for rows.Next() {
		var n Notice
		var kind, value, sev string
		if err := rows.Scan(&n.ID, &n.Key, &kind, &value, &sev, &n.Title, &n.Body, &n.titleI18n, &n.bodyI18n, &n.Link, &n.Blocking, &n.CreatedAt); err != nil {
			return nil, err
		}
		n.Severity = Severity(sev)
		n.Dismissible = n.Blocking || n.Severity != SevCritical
		n.audience = decodeAudience(kind, value)
		out = append(out, n)
	}
	return out, rows.Err()
}

func (a Audience) includes(v Viewer) bool {
	switch a.Kind {
	case AudienceAll:
		return true
	case AudienceAdmins:
		return v.Allowed != nil && v.Allowed(AdminPermission)
	case AudienceUsers:
		for _, id := range a.UserIDs {
			if id != "" && id == v.UserID {
				return true
			}
		}
	case AudiencePermission:
		return v.Allowed != nil && v.Allowed(a.Permission)
	}
	return false
}

// ForViewer returns the open notices v is in the audience of, with
// Dismissed set from v's dismissals. A blocking notice counts as dismissed
// only until its HiddenUntil has passed.
func (s *Service) ForViewer(ctx context.Context, v Viewer) ([]Notice, error) {
	s.refreshOpen(ctx)
	open, err := s.Open(ctx)
	if err != nil {
		return nil, err
	}
	dismissed := map[int64]sql.NullTime{}
	if v.UserID != "" {
		rows, err := s.db.QueryContext(ctx, `SELECT notice_id, hidden_until FROM notice_dismissals WHERE user_id = ?`, v.UserID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var until sql.NullTime
			if err := rows.Scan(&id, &until); err != nil {
				return nil, err
			}
			dismissed[id] = until
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]Notice, 0, len(open))
	for _, n := range open {
		if !n.audience.includes(v) {
			continue
		}
		n.Title = i18n.Stored(n.titleI18n, v.Lang, n.Title)
		n.Body = i18n.Stored(n.bodyI18n, v.Lang, n.Body)
		if until, ok := dismissed[n.ID]; ok {
			switch {
			case !n.Blocking:
				n.Dismissed = true
			case until.Valid && until.Time.After(s.now()):
				n.Dismissed = true
				t := until.Time
				n.HiddenUntil = &t
			}
		}
		out = append(out, n)
	}
	return out, nil
}

// Dismiss hides an open notice for v. A blocking notice is hidden from the
// banner for HideFor and then comes back while it is open; other notices
// stay dismissed until resolved.
func (s *Service) Dismiss(ctx context.Context, v Viewer, id int64) error {
	if v.UserID == "" {
		return ErrNotFound
	}
	visible, err := s.ForViewer(ctx, v)
	if err != nil {
		return err
	}
	for _, n := range visible {
		if n.ID != id {
			continue
		}
		if !n.Dismissible {
			return ErrNotDismissible
		}
		var until any
		if n.Blocking {
			until = s.now().Add(HideFor).UTC()
		}
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO notice_dismissals (notice_id, user_id, hidden_until) VALUES (?, ?, ?)
			ON CONFLICT(notice_id, user_id) DO UPDATE SET dismissed_at = CURRENT_TIMESTAMP, hidden_until = excluded.hidden_until`,
			id, v.UserID, until)
		return err
	}
	return ErrNotFound
}

// RegisterRefresh adds a check that runs whenever notices are listed and
// one with key is open, for notices that end on their own (a deadline
// passing) rather than through an event.
func (s *Service) RegisterRefresh(key string, fn Check) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshes == nil {
		s.refreshes = map[string]Check{}
	}
	s.refreshes[key] = fn
}

func (s *Service) refreshOpen(ctx context.Context) {
	s.mu.Lock()
	refreshes := make(map[string]Check, len(s.refreshes))
	for k, fn := range s.refreshes {
		refreshes[k] = fn
	}
	s.mu.Unlock()
	for key, fn := range refreshes {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM notices WHERE key = ? AND resolved_at IS NULL`, key).Scan(&n); err != nil || n == 0 {
			continue
		}
		if err := fn(ctx, s); err != nil {
			slog.Warn("notice refresh failed", "key", key, "err", err)
		}
	}
}

// Register adds a startup check. Call before RunChecks.
func (s *Service) Register(name string, fn Check) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks = append(s.checks, namedCheck{name: name, fn: fn})
}

// RunChecks runs every registered check. A failing check is logged and the
// rest still run; one broken condition must not keep the server from
// starting.
func (s *Service) RunChecks(ctx context.Context) {
	s.mu.Lock()
	checks := append([]namedCheck(nil), s.checks...)
	s.mu.Unlock()
	for _, c := range checks {
		if err := c.fn(ctx, s); err != nil {
			slog.Warn("notice check failed", "check", c.name, "err", err)
		}
	}
}
