// Package swarmobjects keeps the secrets and configs created on a
// cluster's page. Dockmesh stores their values sealed, so it can push them
// into the Swarm again after the Swarm lost them or was rebuilt.
package swarmobjects

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/agents"
	"github.com/dockmesh/dockmesh/internal/secrets"
)

const (
	KindSecret = agents.SwarmObjectSecret
	KindConfig = agents.SwarmObjectConfig
)

// Version states: the active version is what stacks get; a retiring one
// was replaced by a rotation and stays until no service uses it; a gone
// one has left the Swarm and its value is erased.
const (
	StateActive   = "active"
	StateRetiring = "retiring"
	StateGone     = "gone"
)

var (
	ErrNotFound = errors.New("secret or config not found")
	ErrExists   = errors.New("a secret or config with this name exists on the cluster")
	// ErrEncryptionOff refuses a secret while values would be stored as
	// plaintext.
	ErrEncryptionOff = errors.New("secrets on the cluster page need secrets encryption (DOCKMESH_SECRETS_ENCRYPT_ENV)")
	ErrBadKind       = errors.New("kind must be secret or config")
	ErrNoCluster     = errors.New("the cluster was removed from Dockmesh")
	// ErrChanged: another rotation or a delete changed the object since it
	// was read.
	ErrChanged = errors.New("the secret or config changed meanwhile; reload and try again")
)

// Version is one value of an object, under its own Swarm name.
type Version struct {
	Version   int
	SwarmName string
	SwarmID   string
	State     string
	CreatedBy string
	CreatedAt time.Time
}

// Object is a secret or config of one cluster, with its versions that are
// not gone, newest first.
type Object struct {
	ID        int64
	ClusterID string
	Kind      string
	Name      string
	CreatedBy string
	CreatedAt time.Time
	Versions  []Version
}

// Active is the version stacks use.
func (o Object) Active() (Version, bool) {
	for _, v := range o.Versions {
		if v.State == StateActive {
			return v, true
		}
	}
	return Version{}, false
}

type Store struct {
	db  *sql.DB
	sec *secrets.Service
}

func NewStore(db *sql.DB, sec *secrets.Service) *Store { return &Store{db: db, sec: sec} }

// SealsSecrets reports whether secrets can be stored: only sealed.
func (s *Store) SealsSecrets() bool { return s.sec != nil && s.sec.Enabled() }

func validKind(kind string) bool { return kind == KindSecret || kind == KindConfig }

// List returns the objects of kind on cluster, by name.
func (s *Store) List(ctx context.Context, clusterID, kind string) ([]Object, error) {
	if !validKind(kind) {
		return nil, ErrBadKind
	}
	return s.query(ctx, `o.cluster_id = ? AND o.kind = ?`, clusterID, kind)
}

// Get returns the object of kind named name on cluster, or ErrNotFound.
func (s *Store) Get(ctx context.Context, clusterID, kind, name string) (Object, error) {
	if !validKind(kind) {
		return Object{}, ErrBadKind
	}
	list, err := s.query(ctx, `o.cluster_id = ? AND o.kind = ? AND o.name = ?`, clusterID, kind, name)
	if err != nil {
		return Object{}, err
	}
	if len(list) == 0 {
		return Object{}, ErrNotFound
	}
	return list[0], nil
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Object, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT o.id, o.cluster_id, o.kind, o.name, o.created_by, o.created_at,
		       v.version, v.swarm_name, v.swarm_id, v.state, v.created_by, v.created_at
		FROM swarm_objects o
		LEFT JOIN swarm_object_versions v ON v.object_id = o.id AND v.state != 'gone'
		WHERE o.deleted_at IS NULL AND `+where+`
		ORDER BY o.name, v.version DESC`, args...) // #nosec G202 -- where is a fixed string of this file
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Object{}
	for rows.Next() {
		var (
			o                              Object
			ver                            sql.NullInt64
			swarmName, swarmID, state, vBy sql.NullString
			vAt                            sql.NullTime
		)
		if err := rows.Scan(&o.ID, &o.ClusterID, &o.Kind, &o.Name, &o.CreatedBy, &o.CreatedAt,
			&ver, &swarmName, &swarmID, &state, &vBy, &vAt); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != o.ID {
			o.Versions = []Version{}
			out = append(out, o)
		}
		if ver.Valid {
			last := &out[len(out)-1]
			last.Versions = append(last.Versions, Version{
				Version: int(ver.Int64), SwarmName: swarmName.String, SwarmID: swarmID.String,
				State: state.String, CreatedBy: vBy.String, CreatedAt: vAt.Time,
			})
		}
	}
	return out, rows.Err()
}

// seal turns a value into what value_sealed stores. A secret is refused
// unless it can be sealed; a config is stored plain while encryption is
// off, as anyone with Docker access can read it anyway.
func (s *Store) seal(kind string, value []byte) (string, error) {
	enc := base64.StdEncoding.EncodeToString(value)
	if kind == KindSecret && !s.SealsSecrets() {
		return "", ErrEncryptionOff
	}
	sealed, err := s.sec.SealString(enc)
	if err != nil {
		return "", fmt.Errorf("seal value: %w", err)
	}
	if kind == KindSecret && !secrets.IsSealed(sealed) {
		return "", ErrEncryptionOff
	}
	return sealed, nil
}

// Create stores a new object with value as its version 1, active. The
// Swarm id is set once the manager created it. ErrNoCluster means the
// cluster was removed meanwhile, whose delete erases every stored value.
func (s *Store) Create(ctx context.Context, clusterID, kind, name, actor string, value []byte) (Object, error) {
	if !validKind(kind) {
		return Object{}, ErrBadKind
	}
	sealed, err := s.seal(kind, value)
	if err != nil {
		return Object{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Object{}, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `INSERT INTO swarm_objects (cluster_id, kind, name, created_by)
		SELECT id, ?, ?, ? FROM clusters WHERE id = ?`, kind, name, actor, clusterID)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return Object{}, ErrExists
		}
		return Object{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return Object{}, err
	} else if n == 0 {
		return Object{}, ErrNoCluster
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Object{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO swarm_object_versions (object_id, version, swarm_name, value_sealed, state, created_by)
		VALUES (?, 1, ?, ?, ?, ?)`, id, agents.UIObjectSwarmName(name, 1), sealed, StateActive, actor); err != nil {
		return Object{}, err
	}
	if err := tx.Commit(); err != nil {
		return Object{}, err
	}
	return s.Get(ctx, clusterID, kind, name)
}

// Value opens the stored value of one version.
func (s *Store) Value(ctx context.Context, o Object, version int) ([]byte, error) {
	var stored string
	err := s.db.QueryRowContext(ctx, `SELECT value_sealed FROM swarm_object_versions WHERE object_id = ? AND version = ? AND state != 'gone'`,
		o.ID, version).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.sec.OpenString(stored)
	if err != nil {
		return nil, err
	}
	out, err := base64.StdEncoding.DecodeString(plain)
	if err != nil || len(out) == 0 {
		return nil, errors.New("the stored value is damaged")
	}
	return out, nil
}

// Retiring is the versions a rotation replaced, newest first.
func (o Object) Retiring() []Version {
	var out []Version
	for _, v := range o.Versions {
		if v.State == StateRetiring {
			out = append(out, v)
		}
	}
	return out
}

// Rotate stores value as the next version of o and makes it the active
// one; the version that was active retires. Version numbers are never
// reused, gone ones included, so a Swarm name never comes back with
// another value. Refused with ErrChanged when o's active version is no
// longer the one o was read with.
func (s *Store) Rotate(ctx context.Context, o Object, actor string, value []byte) (Version, error) {
	cur, ok := o.Active()
	if !ok {
		return Version{}, ErrChanged
	}
	sealed, err := s.seal(o.Kind, value)
	if err != nil {
		return Version{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Version{}, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE swarm_object_versions SET state = ? WHERE object_id = ? AND version = ? AND state = ?`,
		StateRetiring, o.ID, cur.Version, StateActive)
	if err != nil {
		return Version{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return Version{}, ErrChanged
	}
	var last int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM swarm_object_versions WHERE object_id = ?`, o.ID).Scan(&last); err != nil {
		return Version{}, err
	}
	next := last + 1
	name := agents.UIObjectSwarmName(o.Name, next)
	if _, err := tx.ExecContext(ctx, `INSERT INTO swarm_object_versions (object_id, version, swarm_name, value_sealed, state, created_by)
		VALUES (?, ?, ?, ?, ?, ?)`, o.ID, next, name, sealed, StateActive, actor); err != nil {
		return Version{}, err
	}
	if err := tx.Commit(); err != nil {
		return Version{}, err
	}
	return Version{Version: next, SwarmName: name, State: StateActive, CreatedBy: actor}, nil
}

// NextVersion is the version number the next rotation of o takes.
func (s *Store) NextVersion(ctx context.Context, o Object) (int, error) {
	var last int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM swarm_object_versions WHERE object_id = ?`, o.ID).Scan(&last)
	return last + 1, err
}

// UndoRotate drops version v, which never reached the Swarm, and makes the
// version it replaced active again.
func (s *Store) UndoRotate(ctx context.Context, o Object, v, prev int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM swarm_object_versions WHERE object_id = ? AND version = ? AND state = ?`, o.ID, v, StateActive); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE swarm_object_versions SET state = ? WHERE object_id = ? AND version = ? AND state = ?`,
		StateActive, o.ID, prev, StateRetiring); err != nil {
		return err
	}
	return tx.Commit()
}

// Gone marks a retiring version as left the Swarm and erases its value.
func (s *Store) Gone(ctx context.Context, o Object, version int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE swarm_object_versions SET state = ?, value_sealed = '' WHERE object_id = ? AND version = ? AND state = ?`,
		StateGone, o.ID, version, StateRetiring)
	return err
}

// SetSwarmID records the id the Swarm gave a version.
func (s *Store) SetSwarmID(ctx context.Context, o Object, version int, swarmID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE swarm_object_versions SET swarm_id = ? WHERE object_id = ? AND version = ?`, swarmID, o.ID, version)
	return err
}

// Drop erases an object that never reached the Swarm.
func (s *Store) Drop(ctx context.Context, o Object) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM swarm_objects WHERE id = ?`, o.ID)
	return err
}

// Delete marks an object deleted and its versions gone, erasing their
// values. Its name is free again afterwards.
func (s *Store) Delete(ctx context.Context, o Object) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE swarm_object_versions SET state = 'gone', value_sealed = '' WHERE object_id = ?`, o.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE swarm_objects SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`, o.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// ActiveNames maps the names of the cluster's objects of kind to the Swarm
// name of their active version.
func (s *Store) ActiveNames(ctx context.Context, clusterID, kind string) (map[string]string, error) {
	list, err := s.List(ctx, clusterID, kind)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(list))
	for _, o := range list {
		if v, ok := o.Active(); ok {
			out[o.Name] = v.SwarmName
		}
	}
	return out, nil
}
