// Package secretsdb rotates the secrets key: it seals everything encrypted
// with it again, in the database and in the stacks' .env.age files.
package secretsdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/backup/targets"
	dockdb "github.com/dockmesh/dockmesh/internal/db"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

// kind is a group of stored secrets that is sealed again in one
// transaction.
type kind struct {
	name    string
	table   string
	columns []string
	where   string
	reseal  func(value []byte, oldSvc, newSvc *secrets.Service) ([]byte, error)
}

// kinds lists every column sealed with the secrets key. A new one belongs
// here and in newRotateEnv; TestRotateKnowsEveryPackage only notices
// packages that are new.
var kinds = []kind{
	{"backup targets", "backup_targets", []string{"config_json"}, "", resealConfig},
	{"backup jobs", "backup_jobs", []string{"target_config"}, "", resealConfig},
	{"global variables", "global_env", []string{"value"}, "encrypted = 1", resealValue},
	{"registry passwords", "registries", []string{"password_encrypted"}, "", resealValue},
	{"OIDC client secrets", "oidc_providers", []string{"client_secret"}, "", resealValue},
	{"OAuth2 client secrets", "oauth2_providers", []string{"client_secret"}, "", resealValue},
	{"LDAP bind passwords", "ldap_providers", []string{"bind_password"}, "", resealValue},
	{"SAML encryption keys", "saml_providers", []string{"encryption_key"}, "", resealValue},
	{"Git credentials and webhook secrets", "stack_git_sources", []string{"password_encrypted", "ssh_key_encrypted", "webhook_secret"}, "", resealValue},
	{"proxy DNS provider credentials", "proxy_dns_providers", []string{"secret"}, "", resealValue},
	{"proxy certificate keys", "proxy_certificates", []string{"private_key"}, "", resealValue},
	{"Swarm secret naming key", "settings", []string{"value"}, "key = 'swarm_secret_naming_key'", resealValue},
	{"Swarm secrets and configs", "swarm_object_versions", []string{"value_sealed"}, "", resealValue},
}

// Result is what a rotation did.
type Result struct {
	// Stacks and Secrets count the .env.age files and database values
	// sealed with the new key.
	Stacks  int
	Secrets int
	// Left names values no known key opens. They are as unreadable as
	// before the rotation.
	Left []string
	// Late is set when secrets saved while the rotation ran may still need
	// the previous key.
	Late         bool
	OldRecipient string
}

const (
	latePasses = 6
	latePause  = 500 * time.Millisecond
)

// EnvReencrypter is the part of stacks.Manager a rotation needs.
type EnvReencrypter interface {
	ReencryptAllBetween(oldSvc, newSvc *secrets.Service) (n int, unreadable []string, err error)
}

// Rotate replaces live's key with a new one and seals every stored secret
// with it. The key changes only when all kinds succeeded. After an error
// the old key stays current; what was already sealed again stays readable,
// because the new key is in the key history, and the next rotation seals it
// once more.
func Rotate(ctx context.Context, live *secrets.Service, env EnvReencrypter, db *sql.DB) (*Result, error) {
	unlock, err := live.LockRotation()
	if err != nil {
		return nil, err
	}
	defer unlock()
	newSvc, err := live.RotateInMemory()
	if err != nil {
		return nil, fmt.Errorf("generate new key: %w", err)
	}
	if err := live.PrepareRotation(newSvc); err != nil {
		return nil, err
	}
	res := &Result{}
	pass := func() (changed int, err error) {
		envs, envLeft, envErr := env.ReencryptAllBetween(live, newSvc)
		if envErr != nil {
			envErr = fmt.Errorf("stack .env files: %w", envErr)
		}
		values, dbLeft, dbErr := resealAll(ctx, db, live, newSvc)
		res.Stacks += envs
		res.Secrets += values
		res.Left = slices.Concat(envLeft, dbLeft)
		return envs + values, errors.Join(envErr, dbErr)
	}
	if _, err := pass(); err != nil {
		return nil, fmt.Errorf("the previous key stays in use, not everything could be re-encrypted: %w", err)
	}
	if res.OldRecipient, err = live.AdoptAndPersist(newSvc); err != nil {
		return nil, fmt.Errorf("persist new key: %w", err)
	}
	// Secrets saved meanwhile were still sealed with the old key, the last of
	// them by requests that waited for the database. So look again until a
	// pass after a pause finds nothing.
	for i := range latePasses {
		if i > 0 {
			time.Sleep(latePause)
		}
		changed, err := pass()
		if err != nil {
			slog.Warn("key rotation: secrets saved during the rotation may still need the previous key", "err", err)
		}
		res.Late = err != nil || changed > 0
		if i > 0 && !res.Late {
			break
		}
	}
	// The values replaced above can survive in freed pages of the file.
	if err := dockdb.MarkCompactPending(ctx, db); err != nil {
		slog.Warn("key rotation: marking the database for compaction", "err", err)
	}
	return res, nil
}

// resealAll seals every stored secret that newSvc can't open with newSvc, one
// transaction per kind. It returns how many values it rewrote and names
// those oldSvc can't open either; they stay as they are. A failing kind is
// rolled back and reported, the others are still sealed again.
func resealAll(ctx context.Context, db *sql.DB, oldSvc, newSvc *secrets.Service) (n int, left []string, err error) {
	var errs []error
	for _, k := range kinds {
		count, unreadable, err := k.run(ctx, db, oldSvc, newSvc)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k.name, err))
			continue
		}
		n += count
		left = append(left, unreadable...)
	}
	if err := dockdb.Sync(ctx, db); err != nil {
		errs = append(errs, err)
	}
	return n, left, errors.Join(errs...)
}

func (k kind) run(ctx context.Context, db *sql.DB, oldSvc, newSvc *secrets.Service) (n int, left []string, err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	for _, column := range k.columns {
		cells, err := readCells(ctx, tx, k.table, column, k.where)
		if err != nil {
			return 0, nil, err
		}
		for _, c := range cells {
			out, err := k.reseal(c.value, oldSvc, newSvc)
			if errors.Is(err, errEncrypt) {
				return 0, nil, err
			}
			if err != nil {
				slog.Warn("key rotation: no known key opens a stored secret", "table", k.table, "column", column, "row", c.rowid, "err", err)
				left = append(left, fmt.Sprintf("%s (%s, row %d)", k.name, column, c.rowid))
			}
			if bytes.Equal(out, c.value) {
				continue
			}
			var arg any = string(out)
			if c.blob {
				arg = out
			}
			if _, err := tx.ExecContext(ctx, `UPDATE `+k.table+` SET `+column+` = ? WHERE rowid = ?`, arg, c.rowid); err != nil { // #nosec G202 -- fixed table and column names
				return 0, nil, err
			}
			n++
		}
	}
	return n, left, tx.Commit()
}

type cell struct {
	rowid int64
	value []byte
	blob  bool
}

func readCells(ctx context.Context, tx *sql.Tx, table, column, where string) ([]cell, error) {
	if where != "" {
		where = " AND " + where
	}
	rows, err := tx.QueryContext(ctx, `SELECT rowid, CAST(`+column+` AS BLOB), typeof(`+column+`) = 'blob' FROM `+table+` WHERE `+column+` IS NOT NULL`+where+` ORDER BY rowid`) // #nosec G202 -- fixed table and column names
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []cell
	for rows.Next() {
		var c cell
		if err := rows.Scan(&c.rowid, &c.value, &c.blob); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// resealValue handles the three ways a single secret is stored: the age
// file itself, its base64, and base64 after secrets.SealedPrefix. Anything
// else is plaintext from a time without encryption and stays as it is.
func resealValue(value []byte, oldSvc, newSvc *secrets.Service) ([]byte, error) {
	if secrets.IsCiphertext(value) {
		return resealCiphertext(value, oldSvc, newSvc)
	}
	enc, sealed := strings.CutPrefix(string(value), secrets.SealedPrefix)
	ct, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || !secrets.IsCiphertext(ct) {
		return value, nil //nolint:nilerr // not base64, so plaintext
	}
	out, err := resealCiphertext(ct, oldSvc, newSvc)
	if err != nil || bytes.Equal(out, ct) {
		return value, err
	}
	text := base64.StdEncoding.EncodeToString(out)
	if sealed {
		text = secrets.SealedPrefix + text
	}
	return []byte(text), nil
}

// errEncrypt fails the whole kind: the value is readable, so leaving it
// under the previous key would go unnoticed.
var errEncrypt = errors.New("encrypt with the new key")

func resealCiphertext(ct []byte, oldSvc, newSvc *secrets.Service) ([]byte, error) {
	if _, err := newSvc.Decrypt(ct); err == nil {
		return ct, nil
	}
	plain, err := oldSvc.Decrypt(ct)
	if err != nil {
		return ct, err
	}
	out, err := newSvc.Encrypt(plain)
	if err != nil {
		return ct, fmt.Errorf("%w: %w", errEncrypt, err)
	}
	return out, nil
}

func resealConfig(value []byte, oldSvc, newSvc *secrets.Service) ([]byte, error) {
	out, err := targets.MapCredentials(string(value), func(v string) (string, error) {
		sealed, err := resealValue([]byte(v), oldSvc, newSvc)
		return string(sealed), err
	})
	return []byte(out), err
}
