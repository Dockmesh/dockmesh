package audit

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dockmesh/dockmesh/internal/pki"
)

// KeyFile is the name of the file with the key that signs audit entries.
const KeyFile = "audit-chain.key"

// ActionChainSeal marks where signed entries start after unsigned ones.
// Its signature covers the hash of the entry before it, and through the
// chain every unsigned entry.
const ActionChainSeal = "audit.chain_seal"

// Why a seal or genesis entry was written, in its details.
const (
	sealUpgrade  = "upgrade"          // the log predates the key
	sealUnsigned = "unsigned_entries" // the key existed, the newest entry wasn't signed
	sealOtherKey = "other_key"        // the newest entry was signed with another key
	sealEmptyLog = "log_was_empty"    // the key existed, the log had no entries
)

// signedPrefix starts the row_hash of entries signed with the chain key,
// followed by the key's ID, a colon and the HMAC. Entries of versions
// without a key carry a bare SHA-256.
const signedPrefix = "hmac:"

// keyInUse is the second line of a key file that has signed an entry. A
// key without it comes from a first start that was cut short.
const keyInUse = "in use"

// storedTime is how the driver writes a UTC time.
const storedTime = "2006-01-02 15:04:05.999999999 -0700 MST"

type chainKey struct {
	id     string
	secret []byte
	inUse  bool
}

func newChainKey(secret []byte) *chainKey {
	sum := sha256.Sum256(append([]byte("dockmesh audit key id\n"), secret...))
	return &chainKey{id: hex.EncodeToString(sum[:4]), secret: secret}
}

func loadOrCreateChainKey(path string) (*chainKey, error) {
	if path == "" {
		return nil, errors.New("audit key path not configured")
	}
	b, err := os.ReadFile(path) // #nosec G304 -- operator-configured data directory
	switch {
	case err == nil:
		first, rest, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
		secret, err := hex.DecodeString(strings.TrimSpace(first))
		if err != nil || len(secret) != sha256.Size {
			return nil, fmt.Errorf("%s is damaged; restore it from a backup", path)
		}
		key := newChainKey(secret)
		key.inUse = strings.TrimSpace(rest) == keyInUse
		return key, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	secret := make([]byte, sha256.Size)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	key := newChainKey(secret)
	return key, key.save(path)
}

func (k *chainKey) save(path string) error {
	content := hex.EncodeToString(k.secret) + "\n"
	if k.inUse {
		content += keyInUse + "\n"
	}
	return pki.WriteFileAtomic(path, []byte(content), 0o400)
}

// markInUse records that the key has signed an entry.
func (k *chainKey) markInUse(path string) error {
	if k.inUse {
		return nil
	}
	k.inUse = true
	return k.save(path)
}

// chainRow is the content of an entry that its hash covers.
type chainRow struct {
	id                              int64
	ts                              time.Time
	userID, action, target, details string
	prev                            string
}

// legacyHash is the unkeyed hash of versions without a chain key. It
// doesn't cover the id.
func (r chainRow) legacyHash() string {
	return sha256Hex(strings.Join([]string{r.prev, r.ts.UTC().Format(time.RFC3339Nano), r.userID, r.action, r.target, r.details}, "|"))
}

func (k *chainKey) sign(r chainRow) string {
	mac := hmac.New(sha256.New, k.secret)
	for _, f := range []string{strconv.FormatInt(r.id, 10), r.prev, r.ts.UTC().Format(time.RFC3339Nano), r.userID, r.action, r.target, r.details} {
		// The length keeps a value from running into the next field.
		fmt.Fprintf(mac, "%d:%s", len(f), f)
	}
	return signedPrefix + k.id + ":" + hex.EncodeToString(mac.Sum(nil))
}

func isSigned(rowHash string) bool { return strings.HasPrefix(rowHash, signedPrefix) }

func (k *chainKey) owns(rowHash string) bool {
	return k != nil && strings.HasPrefix(rowHash, signedPrefix+k.id+":")
}

// check returns why rowHash is not the hash of r, or "".
func (k *chainKey) check(r chainRow, rowHash string) string {
	var want string
	switch {
	case !isSigned(rowHash):
		want = r.legacyHash()
	case !k.owns(rowHash):
		return "signed with a key this server doesn't have"
	default:
		want = k.sign(r)
	}
	if !hmac.Equal([]byte(want), []byte(rowHash)) {
		return "row_hash mismatch"
	}
	return ""
}

// EnsureGenesis loads the chain key, starts the chain in an empty log and
// seals a log whose newest entry isn't signed with the key. Call it once
// before the first Write; calling it again changes nothing.
func (s *Service) EnsureGenesis(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key, err := loadOrCreateChainKey(s.keyPath)
	if err != nil {
		return fmt.Errorf("audit key: %w", err)
	}
	s.key = key

	var id int64
	var latest string
	// An entry planted at the highest id would leave none for the next one.
	err = s.db.QueryRowContext(ctx,
		`SELECT id, row_hash FROM audit_log NOT INDEXED WHERE row_hash IS NOT NULL AND id < ? ORDER BY id DESC LIMIT 1`, int64(math.MaxInt64)).Scan(&id, &latest)
	if errors.Is(err, sql.ErrNoRows) {
		return s.startChain(ctx)
	}
	if err != nil {
		return err
	}
	s.lastID, s.lastRowHash = id, latest
	if key.owns(latest) {
		return key.markInUse(s.keyPath)
	}

	reason := sealUpgrade
	switch {
	case isSigned(latest):
		reason = sealOtherKey
	case key.inUse:
		reason = sealUnsigned
	}
	if reason == sealUpgrade {
		slog.Info("audit log sealed: entries are signed from now on", "key_file", s.keyPath)
	} else {
		slog.Warn("audit log sealed: earlier entries can't be proven unchanged", "reason", reason, "last_entry", id)
	}
	d := sealDetails{Reason: reason}
	if d.Kept, err = s.keptEntries(ctx); err != nil {
		return err
	}
	if _, err := s.insert(ctx, chainRow{action: ActionChainSeal, target: "audit_log", details: d.json()}); err != nil {
		return err
	}
	return key.markInUse(s.keyPath)
}

func (s *Service) startChain(ctx context.Context) error {
	genesis, err := s.loadOrCreateGenesisHash()
	if err != nil {
		return err
	}
	details := ""
	if s.key.inUse {
		details = sealDetails{Reason: sealEmptyLog}.json()
	}
	s.lastRowHash = genesis
	if _, err := s.insert(ctx, chainRow{action: ActionGenesis, details: details}); err != nil {
		s.lastRowHash = ""
		return fmt.Errorf("insert genesis: %w", err)
	}
	slog.Warn("audit genesis established — save this hash externally for tamper verification",
		"genesis", genesis, "file", s.genesisPath)
	return s.key.markInUse(s.keyPath)
}

// sealDetails are the details of a seal.
type sealDetails struct {
	Reason string       `json:"reason"`
	Kept   *keptEntries `json:"kept,omitempty"`
}

func (d sealDetails) json() string {
	b, _ := json.Marshal(d)
	return string(b)
}

// keptEntries pins down the entries that retention of versions up to 0.5
// left below its last bridge: old bridges and entries with a timestamp out
// of order. The chain has gaps around them, so the seal can't cover them
// through the hash of the entry before it.
type keptEntries struct {
	BridgeID int64  `json:"bridge_id"`
	Count    int    `json:"count"`
	Digest   string `json:"digest"`
}

type keptDigest struct {
	count int
	hash  hash.Hash
}

func newKeptDigest() keptDigest { return keptDigest{hash: sha256.New()} }

func (d *keptDigest) add(id int64, rowHash string) {
	d.count++
	fmt.Fprintf(d.hash, "%d:%s\n", id, rowHash)
}

func (d *keptDigest) entries(bridgeID int64) keptEntries {
	return keptEntries{BridgeID: bridgeID, Count: d.count, Digest: hex.EncodeToString(d.hash.Sum(nil))}
}

// queryer reads the log. Queries that check it or decide from it say NOT
// INDEXED: whoever can write to the database can fill an index with other
// values than the table has.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// logSnapshot is one unchanging state of the log.
type logSnapshot struct {
	queryer
	head         string // hash of the last entry this process had written
	failedWrites int
}

// withSnapshot runs fn on a snapshot. Whoever decides something from what
// Verify found has to read it from the same snapshot: the log can change
// right after the check.
func (s *Service) withSnapshot(ctx context.Context, fn func(snap logSnapshot) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// BeginTx would take the write lock, see db.Open.
	if _, err := conn.ExecContext(ctx, `BEGIN DEFERRED`); err != nil {
		return err
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	// The first read takes the snapshot. Writes wait for it, so head belongs
	// to the same state.
	s.mu.Lock()
	snap := logSnapshot{conn, s.lastRowHash, s.failedWrites}
	var n int
	err = conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM audit_log LIMIT 1)`).Scan(&n)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return fn(snap)
}

// newestBridge returns nil when there is none or it is damaged, which
// Verify reports.
func (s *Service) newestBridge(ctx context.Context, q queryer) (*bridge, error) {
	r, rowHash, err := scanChainRow(q.QueryRowContext(ctx,
		`SELECT id, ts, user_id, action, target, details, prev_hash, row_hash FROM audit_log NOT INDEXED WHERE action = ? ORDER BY id DESC LIMIT 1`,
		ActionChainBridge))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if s.key.check(r, rowHash) != "" {
		return nil, nil
	}
	b, err := parseBridge(r.id, r.details, rowHash)
	if err != nil {
		return nil, nil //nolint:nilerr // see above
	}
	return b, nil
}

// keptEntries returns nil unless the newest bridge is from a version up to 0.5.
func (s *Service) keptEntries(ctx context.Context) (*keptEntries, error) {
	b, err := s.newestBridge(ctx, s.db)
	if err != nil || b == nil || b.signed {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE(row_hash, '') FROM audit_log NOT INDEXED WHERE id <= ? ORDER BY id`, b.lastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	d := newKeptDigest()
	for rows.Next() {
		var id int64
		var rowHash string
		if err := rows.Scan(&id, &rowHash); err != nil {
			return nil, err
		}
		d.add(id, rowHash)
	}
	k := d.entries(b.id)
	return &k, rows.Err()
}

func (s *Service) loadOrCreateGenesisHash() (string, error) {
	if s.genesisPath == "" {
		return "", errors.New("genesis path not configured")
	}
	if b, err := os.ReadFile(s.genesisPath); err == nil {
		h := string(b)
		if len(h) >= 64 {
			return h[:64], nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Generate a new root-of-trust: hash("dockmesh-genesis-<install-ts>-<nonce>").
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	seed := fmt.Sprintf("dockmesh-genesis-%s-%s",
		time.Now().UTC().Format(time.RFC3339Nano),
		base64.RawStdEncoding.EncodeToString(nonce))
	genesis := sha256Hex(seed)

	if err := os.MkdirAll(filepath.Dir(s.genesisPath), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(s.genesisPath, []byte(genesis+"\n"), 0o400); err != nil {
		return "", err
	}
	return genesis, nil
}

// insert chains r to the newest entry and stores it. s.mu must be held.
// The write outlives a cancelled ctx: a statement cut off after its commit
// would leave the next entry chained to the wrong one.
func (s *Service) insert(ctx context.Context, r chainRow) (chainRow, error) {
	ctx = context.WithoutCancel(ctx)
	r.id = s.lastID + 1
	var taken bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_log WHERE id = ?)`, r.id).Scan(&taken); err != nil {
		return r, err
	}
	if taken {
		if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) + 1 FROM audit_log WHERE id < ?`, int64(math.MaxInt64)).Scan(&r.id); err != nil {
			return r, err
		}
	}
	r.ts = time.Now().UTC()
	r.prev = s.lastRowHash
	if r.prev == "" {
		// EnsureGenesis seeds it; without that the entry is kept, unchained.
		r.prev = "uninitialized"
	}
	rowHash := r.legacyHash()
	if s.key != nil {
		rowHash = s.key.sign(r)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log (id, ts, user_id, action, target, details, prev_hash, row_hash)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.id, r.ts, nullable(r.userID), r.action, nullable(r.target), nullable(r.details), r.prev, rowHash); err != nil {
		return r, err
	}
	s.lastID, s.lastRowHash = r.id, rowHash
	return r, nil
}

// VerifyReport summarises a chain verification run.
type VerifyReport struct {
	Verified    int      `json:"verified"`
	Broken      int      `json:"broken"`
	FirstBreak  int64    `json:"first_break,omitempty"`
	BreakReason string   `json:"break_reason,omitempty"`
	Genesis     string   `json:"genesis"`
	Warnings    []string `json:"warnings,omitempty"`
}

// bridge is what the newest chain bridge says about removed entries:
// everything up to lastID was removed, and the entry after it continues
// from lastHash.
type bridge struct {
	id       int64
	signed   bool
	lastID   int64
	lastHash string
}

func parseBridge(id int64, details, rowHash string) (*bridge, error) {
	var d struct {
		ID   int64  `json:"last_pruned_row_id"`
		Hash string `json:"last_pruned_row_hash"`
	}
	if err := json.Unmarshal([]byte(details), &d); err != nil || d.Hash == "" || d.ID <= 0 || d.ID >= id {
		return nil, errors.New("chain bridge doesn't name the removed entries")
	}
	return &bridge{id: id, signed: isSigned(rowHash), lastID: d.ID, lastHash: d.Hash}, nil
}

// bridgeNotes are the warnings a bridge carries on from removed entries.
type bridgeNotes struct {
	Notes []string `json:"notes"`
}

func parseSeal(details string) (d sealDetails) {
	if details != "" {
		_ = json.Unmarshal([]byte(details), &d)
	}
	return d
}

// signedNotes returns the warnings a signed seal, genesis or bridge entry
// stands for.
func signedNotes(r chainRow) []string {
	switch r.action {
	case ActionChainSeal, ActionGenesis:
		if text := sealWarning(r.id, parseSeal(r.details).Reason); text != "" {
			return []string{text}
		}
	case ActionChainBridge:
		var d bridgeNotes
		_ = json.Unmarshal([]byte(r.details), &d)
		return d.Notes
	}
	return nil
}

// maxNotes bounds the notes a bridge carries along; the oldest stay.
const maxNotes = 20

const (
	brokenNote  = " although the chain was broken: "
	droppedNote = "Further notes about removed entries were dropped."
)

// addNote appends text unless notes already say it. A log that stays broken
// gets a note per run that differs only in its date; the first one stays.
func addNote(notes []string, text string) []string {
	key := func(n string) string {
		if _, why, ok := strings.Cut(n, brokenNote); ok {
			return why
		}
		return n
	}
	if slices.ContainsFunc(notes, func(n string) bool { return key(n) == key(text) }) {
		return notes
	}
	return append(notes, text)
}

// notesUpTo collects the notes of the signed entries up to lastID. It goes
// by their signatures, not by the chain, so a break doesn't hide any.
func (s *Service) notesUpTo(ctx context.Context, q queryer, lastID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, ts, user_id, action, target, details, prev_hash, row_hash FROM audit_log NOT INDEXED
		  WHERE id <= ? AND action IN (?, ?, ?) ORDER BY id`, lastID, ActionGenesis, ActionChainSeal, ActionChainBridge)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		r, rowHash, err := scanChainRow(rows)
		if err != nil {
			return nil, err
		}
		if !s.key.owns(rowHash) || s.key.check(r, rowHash) != "" {
			continue
		}
		for _, text := range signedNotes(r) {
			out = addNote(out, text)
		}
	}
	return out, rows.Err()
}

// scanChainRow leaves the timestamp zero when it isn't readable.
func scanChainRow(row interface{ Scan(dest ...any) error }) (r chainRow, rowHash string, err error) {
	var ts any
	var userID, target, details, prev, hash sql.NullString
	if err := row.Scan(&r.id, &ts, &userID, &r.action, &target, &details, &prev, &hash); err != nil {
		return r, "", err
	}
	r.ts, _ = ts.(time.Time)
	r.userID, r.target, r.details, r.prev = nullStr(userID), nullStr(target), nullStr(details), nullStr(prev)
	return r, nullStr(hash), nil
}

// chainWalk follows the entries in id order.
type chainWalk struct {
	key    *chainKey
	bridge *bridge

	expected     string // row_hash of the entry before, at first the genesis hash
	started      bool   // an entry was checked
	last         int64  // id of the entry before
	pastBridge   bool   // an entry after the removed ones was seen
	unsigned     bool   // the entry before is unsigned
	unsignedFrom int64  // first entry of its unsigned run
	kept         keptDigest
	sealed       *keptEntries // what the newest seal says about the kept ones
}

// next checks one entry and returns why it breaks the chain, or "", and
// warnings about the entries before it.
func (w *chainWalk) next(r chainRow, prev, rowHash sql.NullString) (reason string, warnings []string) {
	if r.id <= 0 {
		return "the server never writes this entry number", nil
	}
	if !prev.Valid || !rowHash.Valid {
		return "entry has no hash", nil
	}
	r.prev = prev.String
	if why := w.key.check(r, rowHash.String); why != "" {
		return why, nil
	}
	if why := w.link(r); why != "" {
		return why, nil
	}
	if w.bridge != nil && r.id <= w.bridge.lastID {
		w.kept.add(r.id, rowHash.String)
	}
	signed := isSigned(rowHash.String)
	switch {
	case !signed && !w.unsigned:
		w.unsigned, w.unsignedFrom = true, r.id
	case signed && w.unsigned:
		if r.action != ActionChainSeal {
			return fmt.Sprintf("entries from #%d on aren't signed", w.unsignedFrom), nil
		}
		w.unsigned = false
	}
	if signed && (r.action == ActionChainSeal || r.action == ActionGenesis) {
		w.sealed = parseSeal(r.details).Kept
	}
	if signed {
		warnings = signedNotes(r)
	}
	w.started, w.expected, w.last = true, rowHash.String, r.id
	return "", warnings
}

// link returns why r doesn't follow the entry before it, or "".
//
// A gap is allowed only where retention removed entries. It removes them
// from the start of the log, so an interrupted run leaves a gap before the
// first entry. Versions up to 0.5 kept single entries among the
// removed ones; finish compares those with the seal.
func (w *chainWalk) link(r chainRow) string {
	linked := r.prev == w.expected
	mismatch := "prev_hash mismatch (expected " + short(w.expected) + ")"
	if w.bridge == nil {
		switch {
		case linked, !w.started && w.expected == "":
			return ""
		case !w.started:
			return "first entry doesn't follow the genesis hash; earlier entries are missing"
		}
		return mismatch
	}
	gap := !w.started || !w.bridge.signed
	if r.id > w.bridge.lastID && !w.pastBridge {
		w.pastBridge = true
		if r.prev != w.bridge.lastHash {
			return fmt.Sprintf("doesn't follow the entries retention removed up to #%d", w.bridge.lastID)
		}
		if !linked && !gap {
			return mismatch
		}
		return ""
	}
	if linked || (gap && r.id <= w.bridge.lastID) {
		return ""
	}
	return mismatch
}

// finish checks what needs the whole log; head is the hash of the last
// entry this process wrote. It returns the entry and why the chain is
// broken, or "".
func (w *chainWalk) finish(head string) (id int64, reason string) {
	if w.key != nil && w.unsigned {
		return w.unsignedFrom, "entries from here on aren't signed"
	}
	if w.key != nil && w.bridge != nil && !w.bridge.signed {
		if w.sealed == nil || *w.sealed != w.kept.entries(w.bridge.id) {
			return w.bridge.lastID, "the entries up to here that retention kept were changed, added or removed"
		}
	}
	if head != "" && w.expected != head {
		return w.last, "the entries after this one are missing"
	}
	return 0, ""
}

func sealWarning(id int64, reason string) string {
	switch reason {
	case sealUnsigned:
		return fmt.Sprintf("Entries before #%d include unsigned ones although this server already had a signing key. That happens after a downgrade, an update that was rolled back or a restored backup; otherwise someone replaced them.", id)
	case sealOtherKey:
		return fmt.Sprintf("Entries before #%d were signed with another key.", id)
	case sealEmptyLog:
		return fmt.Sprintf("The log was empty when entry #%d started it, although this server already had a signing key.", id)
	}
	return ""
}

// Verify walks the log from the genesis hash, or from the newest chain
// bridge when retention removed entries, recomputes every hash and stops
// at the first entry that doesn't fit. It also compares the newest entry
// with the last one this process wrote.
func (s *Service) Verify(ctx context.Context) (*VerifyReport, error) {
	var rep *VerifyReport
	err := s.withSnapshot(ctx, func(snap logSnapshot) (err error) {
		rep, err = s.verify(ctx, snap)
		return err
	})
	return rep, err
}

// foreignObjects names indexes and triggers on the log's table that the
// migrations don't create.
func foreignObjects(ctx context.Context, snap logSnapshot) ([]string, error) {
	rows, err := snap.QueryContext(ctx,
		`SELECT type || ' ' || name FROM sqlite_schema
		  WHERE tbl_name = 'audit_log' COLLATE NOCASE AND type <> 'table' AND NOT (name = 'idx_audit_ts' AND sql = 'CREATE INDEX idx_audit_ts ON audit_log(ts)')
		  ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

func (s *Service) verify(ctx context.Context, snap logSnapshot) (*VerifyReport, error) {
	report := &VerifyReport{}
	if b, err := os.ReadFile(s.genesisPath); err == nil && len(b) >= 64 {
		report.Genesis = string(b[:64])
	}
	rows, err := snap.QueryContext(ctx,
		`WITH b AS (SELECT id, details, row_hash FROM audit_log NOT INDEXED WHERE action = ? ORDER BY id DESC LIMIT 1)
		 SELECT a.id, a.ts, CAST(a.ts AS TEXT), a.user_id, a.action, a.target, a.details, a.prev_hash, a.row_hash, b.id, b.details, b.row_hash,
		        typeof(a.ts) = 'text' AND typeof(a.action) = 'text' AND typeof(a.user_id) IN ('text', 'null') AND typeof(a.target) IN ('text', 'null')
		        AND typeof(a.details) IN ('text', 'null') AND typeof(a.prev_hash) IN ('text', 'null') AND typeof(a.row_hash) IN ('text', 'null')
		   FROM audit_log a NOT INDEXED LEFT JOIN b ON TRUE
		  ORDER BY a.id ASC`, ActionChainBridge)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	foreign, err := foreignObjects(ctx, snap)
	if err != nil {
		return nil, err
	}
	if len(foreign) > 0 {
		report.Warnings = append(report.Warnings, "The log's table has parts Dockmesh didn't create, which can hide or change entries: "+strings.Join(foreign, ", ")+".")
	}
	if snap.failedWrites > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf("%d entries could not be written since the server started; see the server log.", snap.failedWrites))
	}
	fail := func(id int64, reason string) (*VerifyReport, error) {
		report.Broken++
		report.FirstBreak = id
		report.BreakReason = reason
		if id != 0 {
			report.BreakReason = fmt.Sprintf("row %d: %s", id, reason)
		}
		return report, nil
	}
	walk := chainWalk{key: s.key, expected: report.Genesis, kept: newKeptDigest()}
	for first := true; rows.Next(); first = false {
		var (
			r                         chainRow
			ts                        any
			tsText                    string
			typesOK                   bool
			userID, target, details   sql.NullString
			prevHash, rowHash         sql.NullString
			bridgeID                  sql.NullInt64
			bridgeDetails, bridgeHash sql.NullString
		)
		if err := rows.Scan(&r.id, &ts, &tsText, &userID, &r.action, &target, &details, &prevHash, &rowHash, &bridgeID, &bridgeDetails, &bridgeHash, &typesOK); err != nil {
			return nil, err
		}
		// A BLOB reads like the same text here but doesn't match it in SQL,
		// which would hide the entry from filters.
		if !typesOK {
			return fail(r.id, "stored with another column type")
		}
		var ok bool
		if r.ts, ok = ts.(time.Time); !ok {
			return fail(r.id, "timestamp isn't readable")
		}
		// Retention compares the stored text, so the same instant written
		// with another offset must not pass.
		if tsText != r.ts.UTC().Format(storedTime) {
			return fail(r.id, "timestamp was rewritten")
		}
		r.userID, r.target, r.details = nullStr(userID), nullStr(target), nullStr(details)
		if first {
			if bridgeID.Valid {
				if walk.bridge, err = parseBridge(bridgeID.Int64, nullStr(bridgeDetails), nullStr(bridgeHash)); err != nil {
					return fail(bridgeID.Int64, err.Error())
				}
			}
			if walk.bridge == nil && report.Genesis == "" {
				report.Genesis = nullStr(prevHash)
				report.Warnings = append(report.Warnings, "The genesis file is missing, so the start of the log can't be checked.")
			}
		}
		reason, warnings := walk.next(r, prevHash, rowHash)
		if reason != "" {
			return fail(r.id, reason)
		}
		for _, text := range warnings {
			report.Warnings = addNote(report.Warnings, text)
		}
		report.Verified++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id, reason := walk.finish(snap.head); reason != "" {
		return fail(id, reason)
	}
	return report, nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func short(rowHash string) string {
	if len(rowHash) > 24 {
		return rowHash[:24]
	}
	return rowHash
}
