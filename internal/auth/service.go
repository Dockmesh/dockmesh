package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/ratelimit"
	"github.com/dockmesh/dockmesh/internal/rbac"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// busyRetry is how long a sign-in keeps trying a write while another
// connection holds the database's write lock.
const busyRetry = 20 * time.Second

var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrInvalidToken       = errors.New("invalid token")
	ErrTokenReused        = errors.New("refresh token reused")
	ErrUserExists         = errors.New("user already exists")
	ErrUsernameTaken      = errors.New("username already in use")
	ErrEmailTaken         = errors.New("email already in use")
	ErrAlreadySetUp       = errors.New("this installation already has user accounts")

	// ErrSessionOutdated marks a refresh token from before per-kind token
	// keys; the user has to sign in again and the UI says why.
	ErrSessionOutdated = errors.New("session predates the current token format")
)

type User struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name,omitempty"`
	Email       string `json:"email,omitempty"`
	// Source is "sso" when sign-in replaces the account's identity
	// provider assignments from its groups, "manual" otherwise.
	Source     string `json:"source"`
	MFAEnabled bool   `json:"mfa_enabled"`
	// Profile timestamps surfaced in the Account page.
	LastLoginAt       *time.Time `json:"last_login_at,omitempty"`
	PasswordChangedAt *time.Time `json:"password_changed_at,omitempty"`
	// LockedUntil is set by ListUsers while the account is blocked by the
	// policy lockout or the per-account login limit.
	LockedUntil *time.Time `json:"locked_until,omitempty"`
	// HasAvatar indicates whether the user has uploaded an avatar.
	// The actual bytes are served from a separate endpoint
	// (GET /users/{id}/avatar) so we don't bloat every list response.
	HasAvatar bool `json:"has_avatar,omitempty"`
	// Permissions the caller holds anywhere; set by /me and /login for
	// UI gating.
	Permissions []string `json:"permissions,omitempty"`
}

type LoginResult struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	User         *User  `json:"user,omitempty"`
	// When MFA is required, the backend returns MFARequired=true plus a
	// short-lived MFAToken. The client then calls /auth/mfa with the
	// MFAToken and the 6-digit code to obtain the full session.
	MFARequired bool   `json:"mfa_required,omitempty"`
	MFAToken    string `json:"mfa_token,omitempty"`
}

type Service struct {
	db         *sql.DB
	keys       *TokenKeys
	tickets    *ticketStore
	refreshTTL time.Duration
	settings   SettingsReader // optional; nil = skip policy checks
	// unknownLimit is the per-account sign-in limit for names that match
	// no user.
	unknownLimit *ratelimit.Limiter
	// busyWaiters bounds the sign-ins that wait for a busy database.
	busyWaiters chan struct{}
	// lockoutMu serializes policy-lockout updates so a lockout starts once.
	lockoutMu sync.Mutex
	// afterAcquire runs once an attempt is counted; tests use it to hang up
	// mid-request.
	afterAcquire func()

	onAccessChange func(ctx context.Context)
	syncIdP        func(ctx context.Context, userID string, want []rbac.Assignment) error
}

// NewService panics if secret is shorter than 32 bytes; config always
// generates 32.
func NewService(db *sql.DB, secret []byte) *Service {
	keys, err := NewTokenKeys(secret)
	if err != nil {
		panic(fmt.Sprintf("auth: %v", err))
	}
	return &Service{
		db:           db,
		keys:         keys,
		tickets:      newTicketStore(),
		refreshTTL:   30 * 24 * time.Hour,
		unknownLimit: newUnknownNameLimiter(),
		busyWaiters:  make(chan struct{}, 32),
	}
}

// TokenKeys exposes the per-kind signing keys for tokens minted outside
// this package (SSO state cookies).
func (s *Service) TokenKeys() *TokenKeys { return s.keys }

// SetSettings wires the settings store for password-policy + lockout
// lookups. Nil is fine — policy checks default to "no policy".
func (s *Service) SetSettings(r SettingsReader) { s.settings = r }

// policy returns the current policy or zero-value when no settings
// store is attached.
func (s *Service) policy() PolicyConfig {
	if s.settings == nil {
		return PolicyConfig{MinLength: MinPasswordLength, LockoutMaxAttempts: 5, LockoutDurationMins: 15}
	}
	return LoadPolicy(s.settings)
}

// signInConfig returns the current sign-in flow settings, falling back
// to the default snapshot when no store is attached. Used by login,
// refresh, and the cleanup worker so all three see the same numbers.
func (s *Service) signInConfig() SignInConfig {
	if s.settings == nil {
		return SignInConfig{
			AutoCreateOnSSO:       true,
			SessionIdleTTLMin:     60,
			SessionAbsoluteTTLHr:  24,
			SessionRememberMeDays: 14,
			SessionMaxPerUser:     20,
		}
	}
	return LoadSignInConfig(s.settings)
}

// enforceSessionCap revokes the oldest active sessions for `userID` so
// the count stays at most `cap-1` — leaving room for the one we're
// about to insert. cap=0 means "unlimited" and is a no-op. Ordering is
// by last_seen_at then created_at: a session that's still receiving
// refresh hits should be the last one to die, even if it's an old
// family. SQLite's lack of UPDATE+ORDER+LIMIT forces the sub-select.
func (s *Service) enforceSessionCap(ctx context.Context, userID string, cap int) error {
	if cap <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE sessions
		   SET revoked_at = CURRENT_TIMESTAMP
		 WHERE family_id IN (
		   SELECT family_id FROM sessions
		    WHERE user_id = ?
		      AND revoked_at IS NULL
		      AND expires_at > CURRENT_TIMESTAMP
		    ORDER BY COALESCE(last_seen_at, created_at) ASC, created_at ASC
		    LIMIT MAX(0, (
		      SELECT COUNT(*) FROM sessions
		       WHERE user_id = ?
		         AND revoked_at IS NULL
		         AND expires_at > CURRENT_TIMESTAMP
		    ) - ? + 1)
		 )`, userID, userID, cap)
	return err
}

// CreateUser adds a local account. A non-empty role is assigned on
// everything; pass "" to add assignments separately.
func (s *Service) CreateUser(ctx context.Context, username, email, password, role string) (*User, error) {
	return s.createUser(ctx, username, email, password, role, false)
}

// CreateFirstUser is CreateUser for the setup wizard: the insert only
// happens while the users table is empty, in the same statement, so an
// account created meanwhile (CLI, a second wizard tab) makes it fail with
// ErrAlreadySetUp instead of adding a second admin.
func (s *Service) CreateFirstUser(ctx context.Context, username, email, password, role string) (*User, error) {
	return s.createUser(ctx, username, email, password, role, true)
}

// CreateFirstUserHashed is CreateFirstUser for a password the setup
// wizard already checked and hashed, so the plaintext never reaches disk.
func (s *Service) CreateFirstUserHashed(ctx context.Context, username, email, hash, role string) (*User, error) {
	if !strings.HasPrefix(hash, "$argon2id$") {
		return nil, errors.New("not an argon2id password hash")
	}
	return s.insertUser(ctx, username, email, hash, role, true)
}

func (s *Service) createUser(ctx context.Context, username, email, password, role string, onlyFirst bool) (*User, error) {
	if err := ValidatePassword(s.policy(), password); err != nil {
		return nil, err
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	return s.insertUser(ctx, username, email, hash, role, onlyFirst)
}

func (s *Service) insertUser(ctx context.Context, username, email, hash, role string, onlyFirst bool) (*User, error) {
	id := uuid.NewString()
	var emailNullable any
	if email != "" {
		emailNullable = email
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	insert := `INSERT INTO users (id, username, email, password, password_changed_at)
		 VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)`
	if onlyFirst {
		insert = `INSERT INTO users (id, username, email, password, password_changed_at)
		 SELECT ?, ?, ?, ?, CURRENT_TIMESTAMP WHERE NOT EXISTS (SELECT 1 FROM users)`
	}
	res, err := tx.ExecContext(ctx, insert, id, username, emailNullable, hash)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: users.username") {
			return nil, ErrUsernameTaken
		}
		if strings.Contains(err.Error(), "UNIQUE constraint failed: users.email") {
			return nil, ErrEmailTaken
		}
		return nil, fmt.Errorf("insert user: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, ErrAlreadySetUp
	}
	if role != "" {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO role_assignments (user_id, role_name, scope_type) VALUES (?, ?, 'global')`, id, role); err != nil {
			return nil, fmt.Errorf("assign role: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.accessChanged(ctx)
	return &User{ID: id, Username: username, Email: email, Source: RoleSourceManual}, nil
}

// StartSessionForSSO mints a token pair for an SSO-authenticated user,
// bypassing password + MFA checks. Callers are responsible for having
// actually verified the SSO flow before calling this.
func (s *Service) StartSessionForSSO(ctx context.Context, u User, userAgent, ip string) (*LoginResult, error) {
	return s.startSession(ctx, u, userAgent, ip)
}

// StartSessionForDirectory is StartSessionForSSO for a directory that only
// checked a password: a user with a second factor in Dockmesh gets the MFA
// challenge of a password login instead of a session.
func (s *Service) StartSessionForDirectory(ctx context.Context, u User, userAgent, ip string) (*LoginResult, error) {
	enabled, err := s.HasMFA(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	if enabled {
		return s.mfaChallenge(u.ID)
	}
	return s.startSession(ctx, u, userAgent, ip)
}

func (s *Service) GetUser(ctx context.Context, id string) (*User, error) {
	var u User
	var email, displayName, avatarMime sql.NullString
	var totpVerified int
	var lastLoginAt, pwChangedAt sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, email, role_source, totp_verified,
		        display_name, last_login_at, password_changed_at, avatar_mime
		   FROM users WHERE id = ?`, id).
		Scan(&u.ID, &u.Username, &email, &u.Source, &totpVerified,
			&displayName, &lastLoginAt, &pwChangedAt, &avatarMime)
	if err != nil {
		return nil, err
	}
	if email.Valid {
		u.Email = email.String
	}
	if displayName.Valid {
		u.DisplayName = displayName.String
	}
	if lastLoginAt.Valid {
		t := lastLoginAt.Time
		u.LastLoginAt = &t
	}
	if pwChangedAt.Valid {
		t := pwChangedAt.Time
		u.PasswordChangedAt = &t
	}
	u.MFAEnabled = totpVerified == 1
	u.HasAvatar = avatarMime.Valid && avatarMime.String != ""
	return &u, nil
}

// SetAvatar stores the avatar bytes + mime type for a user, replacing
// any existing avatar. ClearAvatar with mime == "" wipes the column
// (used when the user removes their avatar).
func (s *Service) SetAvatar(ctx context.Context, id string, mime string, data []byte) error {
	if mime == "" {
		_, err := s.db.ExecContext(ctx,
			`UPDATE users SET avatar_blob = NULL, avatar_mime = NULL,
			                  updated_at = CURRENT_TIMESTAMP
			   WHERE id = ?`, id)
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET avatar_blob = ?, avatar_mime = ?,
		                  updated_at = CURRENT_TIMESTAMP
		   WHERE id = ?`,
		data, mime, id)
	return err
}

// GetAvatar returns the avatar bytes + mime type for a user.
// Returns (nil, "", nil) when no avatar is set — callers serve a
// placeholder or 404 depending on context.
func (s *Service) GetAvatar(ctx context.Context, id string) ([]byte, string, error) {
	var blob []byte
	var mime sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT avatar_blob, avatar_mime FROM users WHERE id = ?`, id).
		Scan(&blob, &mime)
	if err != nil {
		return nil, "", err
	}
	if !mime.Valid || mime.String == "" {
		return nil, "", nil
	}
	return blob, mime.String, nil
}

// ListActiveUserIDs returns just the ids of currently-known users.
// Used by notifications fan-out so the producer doesn't pay for the
// full User struct + scope-tag parsing on every emit. "Active" here
// means "row exists in the users table" — we don't have a suspended-
// account concept yet, so the filter is degenerate. If/when we add
// one (last_login_at-based or explicit), narrow this query.
func (s *Service) ListActiveUserIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM users`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *Service) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, username, email, role_source, totp_verified,
		        display_name, last_login_at, password_changed_at, avatar_mime,
		        locked_until, login_limit_until
		   FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	now := time.Now()
	for rows.Next() {
		var u User
		var email, displayName, avatarMime sql.NullString
		var totp int
		var lastLoginAt, pwChangedAt, lockedUntil sql.NullTime
		var limitUntil int64
		if err := rows.Scan(&u.ID, &u.Username, &email, &u.Source, &totp,
			&displayName, &lastLoginAt, &pwChangedAt, &avatarMime,
			&lockedUntil, &limitUntil); err != nil {
			return nil, err
		}
		u.LockedUntil = activeLockEnd(now, lockedUntil, limitUntil)
		if email.Valid {
			u.Email = email.String
		}
		if displayName.Valid {
			u.DisplayName = displayName.String
		}
		if lastLoginAt.Valid {
			t := lastLoginAt.Time
			u.LastLoginAt = &t
		}
		if pwChangedAt.Valid {
			t := pwChangedAt.Time
			u.PasswordChangedAt = &t
		}
		u.MFAEnabled = totp == 1
		u.HasAvatar = avatarMime.Valid && avatarMime.String != ""
		out = append(out, u)
	}
	return out, rows.Err()
}

// activeLockEnd returns the later of the two block ends that are still in
// the future, or nil when the account is not blocked.
func activeLockEnd(now time.Time, lockedUntil sql.NullTime, limitUntil int64) *time.Time {
	var end time.Time
	if lockedUntil.Valid && lockedUntil.Time.After(now) {
		end = lockedUntil.Time
	}
	if t := time.Unix(limitUntil, 0); limitUntil > 0 && t.After(now) && t.After(end) {
		end = t
	}
	if end.IsZero() {
		return nil
	}
	return &end
}

// UpdateUser edits email and display name.
func (s *Service) UpdateUser(ctx context.Context, id, email, displayName string) (*User, error) {
	var emailNullable any
	if email != "" {
		emailNullable = email
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE users SET email = ?, display_name = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		emailNullable, displayName, id)
	if err != nil {
		return nil, err
	}
	return s.GetUser(ctx, id)
}

// SetSource switches whether sign-in replaces the account's identity
// provider assignments ("sso") or leaves its access alone ("manual").
func (s *Service) SetSource(ctx context.Context, id, source string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET role_source = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, source, id)
	return err
}

func (s *Service) DeleteUser(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	// The user's assignments went with it.
	s.accessChanged(ctx)
	return nil
}

// CheckPassword reports whether password meets the current policy.
func (s *Service) CheckPassword(password string) error {
	return ValidatePassword(s.policy(), password)
}

func (s *Service) ChangePassword(ctx context.Context, id, newPassword string) error {
	if err := ValidatePassword(s.policy(), newPassword); err != nil {
		return err
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE users SET password = ?, password_changed_at = CURRENT_TIMESTAMP,
		                  updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		hash, id)
	return err
}

// VerifyUserPassword checks if the supplied plaintext matches the
// stored hash for the given user id. Used by self-password-change to
// require the caller prove they know the current password before
// accepting a new one, so a stolen access token alone can't take
// over the account.
func (s *Service) VerifyUserPassword(ctx context.Context, id, password string) (bool, error) {
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT password FROM users WHERE id = ?`, id).Scan(&hash)
	if err != nil {
		return false, err
	}
	return VerifyPassword(password, hash)
}

// Unlock clears the per-user lockout and sign-in limit. Admin-only —
// called from the Users settings page when an operator is locked out after
// too many bad passwords.
func (s *Service) Unlock(ctx context.Context, id string) error {
	_, err := ClearLockout(ctx, s.db, id)
	return err
}

// ErrAccountLocked is returned by Login when the account is within
// its lockout window. Handlers should surface this as HTTP 423 Locked
// so the UI can show a distinct message from "bad password".
var ErrAccountLocked = errors.New("account locked after too many failed attempts")

// LockoutError carries the unlock timestamp alongside the sentinel so
// the HTTP layer can tell the user how long to wait instead of telling
// them to contact an admin. This matters most for homelab + single-admin
// installs where there IS no second admin to unlock you — the lockout
// is auto-expiring by design (see policy.LockoutDurationMins), the
// previous message was just scaring people.
type LockoutError struct {
	Until time.Time
}

func (e *LockoutError) Error() string { return ErrAccountLocked.Error() }
func (e *LockoutError) Is(target error) bool {
	return target == ErrAccountLocked
}

// recordFailedLogin bumps the counter and — if the threshold is hit —
// sets locked_until to (now + LockoutDurationMins) and returns that lockout.
// When the lockout config is zero, it never sets locked_until.
func (s *Service) recordFailedLogin(ctx context.Context, userID, key string) *Block {
	s.lockoutMu.Lock()
	defer s.lockoutMu.Unlock()
	var count int
	if err := s.db.QueryRowContext(ctx,
		`UPDATE users SET failed_login_attempts = failed_login_attempts + 1
		  WHERE id = ? RETURNING failed_login_attempts`, userID).Scan(&count); err != nil {
		slog.Warn("auth: count failed login", "user", userID, "err", err)
		return nil
	}
	policy := s.policy()
	if policy.LockoutMaxAttempts <= 0 || count < policy.LockoutMaxAttempts {
		return nil
	}
	// A request that passed the lockout check before the lock was set can
	// fail after it; that must not restart the lock.
	var lockedUntil sql.NullTime
	if err := s.db.QueryRowContext(ctx,
		`SELECT locked_until FROM users WHERE id = ?`, userID).Scan(&lockedUntil); err != nil {
		return nil
	}
	if lockedUntil.Valid && time.Now().Before(lockedUntil.Time) {
		return nil
	}
	lockUntil := time.Now().Add(time.Duration(policy.LockoutDurationMins) * time.Minute)
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET locked_until = ? WHERE id = ?`, lockUntil, userID); err != nil {
		return nil
	}
	return &Block{Reason: BlockLockout, Key: key, Until: lockUntil}
}

// clearFailures resets the lockout counters after a completed sign-in.
func (s *Service) clearFailures(ctx context.Context, userID string) {
	_ = db.RetryBusy(ctx, busyRetry, func() error {
		_, err := s.db.ExecContext(ctx,
			`UPDATE users SET failed_login_attempts = 0, locked_until = NULL,
			                  login_limit_count = 0, login_limit_since = 0, login_limit_until = 0
			  WHERE id = ?`, userID)
		return err
	})
}

func (s *Service) Login(ctx context.Context, username, password, userAgent, ip string) (*LoginResult, error) {
	key := NormalizeUsername(username)
	subject, err := s.limitSubject(ctx, username, key)
	if err != nil {
		return nil, err
	}
	var u User
	var email, displayName sql.NullString
	var hash string
	var totpVerified int
	var lockedUntil, pwChangedAt sql.NullTime
	err = s.db.QueryRowContext(ctx,
		`SELECT id, username, email, role_source, password, totp_verified,
		        locked_until, display_name, password_changed_at
		   FROM users WHERE username = ?`, username).
		Scan(&u.ID, &u.Username, &email, &u.Source, &hash, &totpVerified,
			&lockedUntil, &displayName, &pwChangedAt)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Per-user lockout: if the lockout window is active, refuse fast
	// without verifying the password (so a correct-password-too-late
	// attempt still gets rejected — matches what every competent auth
	// system does).
	if found && lockedUntil.Valid && time.Now().Before(lockedUntil.Time) {
		return nil, &LockoutError{Until: lockedUntil.Time}
	}
	att, ok, until, err := s.acquireAccount(ctx, subject, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &RateLimitError{Until: until}
	}
	// The attempt is counted; a client that hangs up must not keep the
	// outcome from being recorded.
	ctx = context.WithoutCancel(ctx)
	if s.afterAcquire != nil {
		s.afterAcquire()
	}
	if !found {
		// Same argon2 work as a wrong password, so response time doesn't
		// tell which usernames exist.
		_, _ = VerifyPassword(password, dummyHash())
		return nil, s.failedAttempt(ctx, att, nil)
	}
	if email.Valid {
		u.Email = email.String
	}
	if displayName.Valid {
		u.DisplayName = displayName.String
	}
	if pwChangedAt.Valid {
		t := pwChangedAt.Time
		u.PasswordChangedAt = &t
	}
	ok, err = VerifyPassword(password, hash)
	if err != nil || !ok {
		lockout := s.recordFailedLogin(ctx, u.ID, key)
		return nil, s.failedAttempt(ctx, att, lockout)
	}
	if totpVerified == 1 {
		// Password OK but MFA required — return a pending token. The
		// earlier failures stay counted until the second step succeeds,
		// so wrong codes add up with wrong passwords.
		s.refundAccount(ctx, att)
		return s.mfaChallenge(u.ID)
	}
	s.clearFailures(ctx, u.ID)
	return s.startSession(ctx, u, userAgent, ip)
}

// VerifyLoginMFA consumes a pending MFA token plus a TOTP (or recovery)
// code and, on success, issues the real session.
func (s *Service) VerifyLoginMFA(ctx context.Context, mfaToken, code, userAgent, ip string) (*LoginResult, error) {
	claims, err := s.parseMFAPending(mfaToken)
	if err != nil {
		return nil, ErrInvalidCredentials
	}
	var username string
	var lockedUntil sql.NullTime
	err = s.db.QueryRowContext(ctx,
		`SELECT username, locked_until FROM users WHERE id = ?`, claims.UserID).
		Scan(&username, &lockedUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if lockedUntil.Valid && time.Now().Before(lockedUntil.Time) {
		return nil, &LockoutError{Until: lockedUntil.Time}
	}
	key := NormalizeUsername(username)
	att, ok, until, err := s.acquireAccount(ctx, claims.UserID, key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &RateLimitError{Until: until}
	}
	ctx = context.WithoutCancel(ctx)
	if s.afterAcquire != nil {
		s.afterAcquire()
	}
	ok, err = s.verifyMFACode(ctx, claims.UserID, code)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.refundAccount(ctx, att)
		return nil, err
	}
	if err != nil || !ok {
		lockout := s.recordFailedLogin(ctx, claims.UserID, key)
		return nil, &MFACodeError{Username: key, Err: s.failedAttempt(ctx, att, lockout)}
	}
	s.clearFailures(ctx, claims.UserID)
	u, err := s.GetUser(ctx, claims.UserID)
	if err != nil {
		return nil, err
	}
	return s.startSession(ctx, *u, userAgent, ip)
}

// startSession inserts the sessions row and mints the token pair. Shared
// between password-only login and MFA-completed login.
//
// Session lifetime + concurrency are read from the SignInConfig settings
// (with the hardcoded refreshTTL as a fallback when no settings store is
// wired). Before inserting, sessions over the per-user cap are revoked
// so a runaway client (lost localStorage, repeated re-logins) can never
// pile up indefinitely — the oldest by last_seen_at gets evicted first.
func (s *Service) startSession(ctx context.Context, u User, userAgent, ip string) (*LoginResult, error) {
	cfg := s.signInConfig()
	absoluteTTL := s.refreshTTL
	if cfg.SessionAbsoluteTTLHr > 0 {
		absoluteTTL = time.Duration(cfg.SessionAbsoluteTTLHr) * time.Hour
	}
	if err := s.enforceSessionCap(ctx, u.ID, cfg.SessionMaxPerUser); err != nil {
		// Soft-fail: a cap-enforcement error shouldn't block a legitimate
		// login. Log via the error path and let the new session through.
		_ = err
	}
	familyID := uuid.NewString()
	expiresAt := time.Now().Add(absoluteTTL)
	if err := db.RetryBusy(ctx, busyRetry, func() error {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO sessions (family_id, user_id, current_seq, user_agent, ip, expires_at) VALUES (?, ?, 0, ?, ?, ?)`,
			familyID, u.ID, nullable(userAgent), nullable(ip), expiresAt)
		return err
	}); err != nil {
		return nil, err
	}
	// Stamp last_login_at on the user row so the Account header can
	// surface it without the brittle sessions-lookup workaround. Best-
	// effort: a failure here doesn't fail the login.
	now := time.Now().UTC()
	if _, err := s.db.ExecContext(ctx,
		`UPDATE users SET last_login_at = ? WHERE id = ?`, now, u.ID); err == nil {
		u.LastLoginAt = &now
	}
	return s.mintPair(u, familyID, 0, expiresAt)
}

func (s *Service) issueMFAPending(userID string) (string, error) {
	return s.keys.Sign(KindMFAPending, 5*time.Minute, &Claims{UserID: userID})
}

func (s *Service) mfaChallenge(userID string) (*LoginResult, error) {
	token, err := s.issueMFAPending(userID)
	if err != nil {
		return nil, err
	}
	return &LoginResult{MFARequired: true, MFAToken: token}, nil
}

func (s *Service) parseMFAPending(token string) (*Claims, error) {
	c := &Claims{}
	if err := s.keys.Parse(KindMFAPending, token, c); err != nil {
		return nil, err
	}
	return c, nil
}

// refreshGrace is how long after a rotation the token it replaced still gets
// the same successor. It covers a client whose answer got lost and a second
// browser tab that took over the refresh lease (20 s) of a suspended one; a
// longer window would only help whoever copied the token.
const refreshGrace = 30 * time.Second

// maxReplayStreak is how many rotations in a row may be followed by a use of
// the spent token. Lost answers are sporadic; two holders of one session
// need a replay after every rotation.
const maxReplayStreak = 3

// Refresh exchanges a refresh token for a new pair and rotates the session.
// Within refreshGrace the token spent last gets a pair for the current
// sequence without another rotation; any other spent token ends the session.
func (s *Service) Refresh(ctx context.Context, refreshToken string) (*LoginResult, error) {
	claims, err := s.parseRefresh(refreshToken)
	if err != nil {
		if isPreUpgradeRefresh(refreshToken) {
			return nil, ErrSessionOutdated
		}
		return nil, ErrInvalidToken
	}
	res, err := s.refreshFamily(ctx, claims)
	if errors.Is(err, errRotatedMeanwhile) {
		res, err = s.refreshFamily(ctx, claims)
	}
	if errors.Is(err, errRotatedMeanwhile) {
		return nil, ErrInvalidToken
	}
	return res, err
}

// errRotatedMeanwhile means a parallel request rotated or ended the session
// between refreshFamily's read and its write.
var errRotatedMeanwhile = errors.New("session rotated meanwhile")

func (s *Service) refreshFamily(ctx context.Context, claims *refreshClaims) (*LoginResult, error) {
	var (
		userID     string
		currentSeq int
		revokedAt  sql.NullTime
		expiresAt  time.Time
		lastSeenAt sql.NullTime
		rotatedAt  sql.NullTime
		replayed   bool
		streak     int
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, current_seq, revoked_at, expires_at, last_seen_at, rotated_at, replayed, replay_streak FROM sessions WHERE family_id = ?`,
		claims.FamilyID).Scan(&userID, &currentSeq, &revokedAt, &expiresAt, &lastSeenAt, &rotatedAt, &replayed, &streak)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	if revokedAt.Valid {
		return nil, ErrInvalidToken
	}
	if time.Now().After(expiresAt) {
		return nil, ErrInvalidToken
	}
	// Idle timeout: if the session hasn't seen a refresh hit within the
	// configured window, revoke it now and force a fresh login. Catches
	// the "browser tab left open for a week, then resumed" case without
	// waiting for the absolute TTL to run out. 0 = disabled.
	cfg := s.signInConfig()
	if cfg.SessionIdleTTLMin > 0 {
		anchor := expiresAt.Add(-time.Duration(cfg.SessionAbsoluteTTLHr) * time.Hour)
		if lastSeenAt.Valid {
			anchor = lastSeenAt.Time
		}
		idleCutoff := time.Now().Add(-time.Duration(cfg.SessionIdleTTLMin) * time.Minute)
		if anchor.Before(idleCutoff) {
			s.endFamily(ctx, claims.FamilyID)
			return nil, ErrInvalidToken
		}
	}
	if claims.Seq == currentSeq-1 && rotatedAt.Valid && time.Since(rotatedAt.Time).Abs() <= refreshGrace && (replayed || streak < maxReplayStreak) {
		if !replayed {
			slog.Warn("auth: spent refresh token used again, repeating the answer", "session", claims.FamilyID, "user", userID, "in_a_row", streak+1)
		}
		if err := db.RetryBusy(ctx, busyRetry, func() error {
			_, err := s.db.ExecContext(ctx,
				`UPDATE sessions SET replayed = 1, replay_streak = replay_streak + 1 WHERE family_id = ? AND current_seq = ? AND replayed = 0`,
				claims.FamilyID, currentSeq)
			return err
		}); err != nil {
			return nil, err
		}
		u, err := s.GetUser(ctx, userID)
		if err != nil {
			return nil, err
		}
		return s.mintPair(*u, claims.FamilyID, currentSeq, expiresAt)
	}
	if claims.Seq != currentSeq {
		// Reuse of an older refresh token → revoke the whole family.
		slog.Warn("auth: refresh token reuse, session ended", "session", claims.FamilyID, "user", userID)
		s.endFamily(ctx, claims.FamilyID)
		return nil, ErrTokenReused
	}
	newSeq := currentSeq + 1
	// Sliding window: bump expires_at on every refresh so an active user
	// never hits the absolute cap unless they go idle long enough to be
	// killed by the idle check above. New deadline = now + absolute TTL.
	newExpires := expiresAt
	if cfg.SessionAbsoluteTTLHr > 0 {
		newExpires = time.Now().Add(time.Duration(cfg.SessionAbsoluteTTLHr) * time.Hour)
	}
	// Conditional on the sequence we read, so of two parallel refreshes with
	// the same token only one rotates the session.
	var upd sql.Result
	if err := db.RetryBusy(ctx, busyRetry, func() (err error) {
		upd, err = s.db.ExecContext(ctx,
			`UPDATE sessions SET current_seq = ?, expires_at = ?, rotated_at = ?, replayed = 0,
			        replay_streak = CASE WHEN replayed THEN replay_streak ELSE 0 END
			  WHERE family_id = ? AND current_seq = ? AND revoked_at IS NULL`,
			newSeq, newExpires, time.Now().UTC(), claims.FamilyID, currentSeq)
		return err
	}); err != nil {
		return nil, err
	}
	if n, err := upd.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, errRotatedMeanwhile
	}
	u, err := s.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.mintPair(*u, claims.FamilyID, newSeq, newExpires)
}

func (s *Service) Logout(ctx context.Context, refreshToken string) error {
	claims, err := s.parseRefresh(refreshToken)
	if err != nil {
		return nil // idempotent
	}
	return s.revokeFamily(ctx, claims.FamilyID)
}

// revokeFamily ends one session. A client that hangs up must not keep it
// alive.
func (s *Service) revokeFamily(ctx context.Context, id string) error {
	ctx = context.WithoutCancel(ctx)
	if err := db.RetryBusy(ctx, busyRetry, func() error {
		_, err := s.db.ExecContext(ctx,
			`UPDATE sessions SET revoked_at = CURRENT_TIMESTAMP WHERE family_id = ? AND revoked_at IS NULL`, id)
		return err
	}); err != nil {
		return err
	}
	return db.Sync(ctx, s.db)
}

// endFamily is revokeFamily for a caller that refuses the token either way.
func (s *Service) endFamily(ctx context.Context, id string) {
	if err := s.revokeFamily(ctx, id); err != nil {
		slog.Error("auth: end session", "session", id, "err", err)
	}
}

// Validate parses an access token and checks that its session is still
// live. Access is not part of the token: callers evaluate the user's
// current assignments on every request.
func (s *Service) Validate(ctx context.Context, token string) (*Claims, error) {
	c := &Claims{}
	if err := s.keys.Parse(KindAccess, token, c); err != nil {
		return nil, err
	}
	if err := s.SessionLive(ctx, c.UserID, c.SessionID); err != nil {
		return nil, err
	}
	return c, nil
}

// SessionLive returns nil if sessionID is one of userID's live sessions,
// ErrInvalidToken otherwise.
func (s *Service) SessionLive(ctx context.Context, userID, sessionID string) error {
	if userID == "" || sessionID == "" {
		return ErrInvalidToken
	}
	var (
		revokedAt sql.NullTime
		expiresAt time.Time
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT s.revoked_at, s.expires_at
		  FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.family_id = ? AND s.user_id = ?`, sessionID, userID).
		Scan(&revokedAt, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidToken
	}
	if err != nil {
		return err
	}
	if revokedAt.Valid || time.Now().After(expiresAt) {
		return ErrInvalidToken
	}
	return nil
}

// RevokeUserSessions ends every live session of userID except
// keepSessionID (pass "" to end all). Access tokens of those sessions stop
// working on their next request because Validate checks the session.
func (s *Service) RevokeUserSessions(ctx context.Context, userID, keepSessionID string) (int64, error) {
	// The password may be changed already: a client that gives up must not
	// keep the old sessions alive.
	ctx = context.WithoutCancel(ctx)
	var res sql.Result
	if err := db.RetryBusy(ctx, busyRetry, func() (err error) {
		res, err = s.db.ExecContext(ctx, `
			UPDATE sessions SET revoked_at = CURRENT_TIMESTAMP
			 WHERE user_id = ? AND family_id != ? AND revoked_at IS NULL`, userID, keepSessionID)
		return err
	}); err != nil {
		return 0, err
	}
	if err := db.Sync(ctx, s.db); err != nil {
		slog.Warn("sync database log", "err", err)
	}
	return res.RowsAffected()
}

type refreshClaims struct {
	FamilyID string `json:"fam"`
	Seq      int    `json:"seq"`
	TypedClaims
}

func (s *Service) mintPair(u User, familyID string, seq int, expiresAt time.Time) (*LoginResult, error) {
	access, err := s.keys.Sign(KindAccess, accessTTL, &Claims{UserID: u.ID, SessionID: familyID})
	if err != nil {
		return nil, err
	}
	refresh, err := s.issueRefresh(familyID, seq, expiresAt)
	if err != nil {
		return nil, err
	}
	// Bump the session's last_seen_at so the "active 12m ago" column
	// in the Account / Sessions panel stays meaningful. We do this on
	// the refresh path (every ~15 min) rather than on every API call
	// to keep the write rate sane. Best-effort.
	_, _ = s.db.Exec(`UPDATE sessions SET last_seen_at = CURRENT_TIMESTAMP WHERE family_id = ?`, familyID)
	return &LoginResult{AccessToken: access, RefreshToken: refresh, User: &u}, nil
}

func (s *Service) issueRefresh(familyID string, seq int, expiresAt time.Time) (string, error) {
	c := &refreshClaims{FamilyID: familyID, Seq: seq}
	c.ExpiresAt = jwt.NewNumericDate(expiresAt)
	return s.keys.Sign(KindRefresh, 0, c)
}

func (s *Service) parseRefresh(token string) (*refreshClaims, error) {
	c := &refreshClaims{}
	if err := s.keys.Parse(KindRefresh, token, c); err != nil {
		return nil, err
	}
	return c, nil
}

// GeneratePassword returns n random characters from an alphabet without
// look-alikes (0/O, 1/l/I).
func GeneratePassword(n int) (string, error) {
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, n)
	for i := range out {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		out[i] = alphabet[k.Int64()]
	}
	return string(out), nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SetAccessHooks wires the role store: changed reloads it after this
// package wrote assignments, syncIdP replaces a user's identity provider
// assignments at sign-in.
func (s *Service) SetAccessHooks(changed func(ctx context.Context), syncIdP func(ctx context.Context, userID string, want []rbac.Assignment) error) {
	s.onAccessChange = changed
	s.syncIdP = syncIdP
}

func (s *Service) accessChanged(ctx context.Context) {
	if s.onAccessChange != nil {
		s.onAccessChange(ctx)
	}
}
