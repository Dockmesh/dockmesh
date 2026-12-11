package audit

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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

type chainKey struct {
	id     string
	secret []byte
}

func newChainKey(secret []byte) *chainKey {
	sum := sha256.Sum256(append([]byte("dockmesh audit key id\n"), secret...))
	return &chainKey{id: hex.EncodeToString(sum[:4]), secret: secret}
}

// loadOrCreateChainKey also reports whether the key file was there.
func loadOrCreateChainKey(path string) (key *chainKey, existed bool, err error) {
	if path == "" {
		return nil, false, errors.New("audit key path not configured")
	}
	b, err := os.ReadFile(path) // #nosec G304 -- operator-configured data directory
	switch {
	case err == nil:
		secret, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(secret) != sha256.Size {
			return nil, true, fmt.Errorf("%s is damaged; restore it from a backup", path)
		}
		return newChainKey(secret), true, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, false, err
	}
	secret := make([]byte, sha256.Size)
	if _, err := rand.Read(secret); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	if err := pki.WriteFileAtomic(path, []byte(hex.EncodeToString(secret)+"\n"), 0o400); err != nil {
		return nil, false, err
	}
	return newChainKey(secret), false, nil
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
	want := ""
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

	key, existed, err := loadOrCreateChainKey(s.keyPath)
	if err != nil {
		return fmt.Errorf("audit key: %w", err)
	}
	s.key = key

	var id int64
	var latest string
	err = s.db.QueryRowContext(ctx,
		`SELECT id, row_hash FROM audit_log WHERE row_hash IS NOT NULL ORDER BY id DESC LIMIT 1`).Scan(&id, &latest)
	if errors.Is(err, sql.ErrNoRows) {
		return s.startChain(ctx, existed)
	}
	if err != nil {
		return err
	}
	s.lastID, s.lastRowHash = id, latest
	if key.owns(latest) {
		return nil
	}

	reason := sealUpgrade
	switch {
	case isSigned(latest):
		reason = sealOtherKey
	case existed:
		reason = sealUnsigned
	}
	if reason == sealUpgrade {
		slog.Info("audit log sealed: entries are signed from now on", "key_file", s.keyPath)
	} else {
		slog.Warn("audit log sealed: earlier entries can't be proven unchanged", "reason", reason, "last_entry", id)
	}
	_, err = s.insert(ctx, chainRow{action: ActionChainSeal, target: "audit_log", details: sealDetails(reason)})
	return err
}

func (s *Service) startChain(ctx context.Context, keyExisted bool) error {
	genesis, err := s.loadOrCreateGenesisHash()
	if err != nil {
		return err
	}
	details := ""
	if keyExisted {
		details = sealDetails(sealEmptyLog)
	}
	s.lastRowHash = genesis
	if _, err := s.insert(ctx, chainRow{action: ActionGenesis, details: details}); err != nil {
		s.lastRowHash = ""
		return fmt.Errorf("insert genesis: %w", err)
	}
	slog.Warn("audit genesis established — save this hash externally for tamper verification",
		"genesis", genesis, "file", s.genesisPath)
	return nil
}

func sealDetails(reason string) string {
	b, _ := json.Marshal(map[string]string{"reason": reason})
	return string(b)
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
	var newest sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM audit_log`).Scan(&newest); err != nil {
		return r, err
	}
	r.id = max(newest.Int64, s.lastID) + 1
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

func parseBridge(id sql.NullInt64, details, rowHash sql.NullString) (*bridge, error) {
	if !id.Valid {
		return nil, nil
	}
	var d struct {
		ID   int64  `json:"last_pruned_row_id"`
		Hash string `json:"last_pruned_row_hash"`
	}
	if err := json.Unmarshal([]byte(details.String), &d); err != nil || d.Hash == "" || d.ID <= 0 || d.ID >= id.Int64 {
		return nil, errors.New("chain bridge doesn't name the removed entries")
	}
	return &bridge{id: id.Int64, signed: isSigned(rowHash.String), lastID: d.ID, lastHash: d.Hash}, nil
}

// chainWalk follows the entries in id order.
type chainWalk struct {
	key    *chainKey
	bridge *bridge

	expected     string // row_hash of the entry before, at first the genesis hash
	last         int64  // id of the entry before
	lastLegacyBr bool   // it is an unsigned chain bridge
	pastBridge   bool   // an entry after the removed ones was seen
	unsignedFrom int64  // first entry of the current unsigned run, 0 if none
}

// next checks one entry and returns why it breaks the chain, or "", and a
// warning about the entries before it, if any.
func (w *chainWalk) next(r chainRow, prev, rowHash sql.NullString) (reason, warning string) {
	if !prev.Valid || !rowHash.Valid {
		return "entry has no hash", ""
	}
	r.prev = prev.String
	if why := w.key.check(r, rowHash.String); why != "" {
		return why, ""
	}
	if why := w.link(r); why != "" {
		return why, ""
	}
	signed := isSigned(rowHash.String)
	switch {
	case !signed && w.unsignedFrom == 0:
		w.unsignedFrom = r.id
	case signed && w.unsignedFrom != 0:
		if r.action != ActionChainSeal {
			return fmt.Sprintf("entries from #%d on aren't signed", w.unsignedFrom), ""
		}
		w.unsignedFrom = 0
	}
	if signed && (r.action == ActionChainSeal || r.action == ActionGenesis) {
		warning = sealWarning(r)
	}
	w.expected, w.last = rowHash.String, r.id
	w.lastLegacyBr = !signed && r.action == ActionChainBridge
	return "", warning
}

// link returns why r doesn't follow the entry before it, or "".
//
// A gap is allowed only where retention removed entries: before the first
// entry left, and after a bridge of versions up to 0.5, which removed the
// entries around older bridges but kept those.
func (w *chainWalk) link(r chainRow) string {
	linked := r.prev == w.expected
	if w.bridge == nil {
		if linked || (w.last == 0 && w.expected == "") {
			return ""
		}
		if w.last == 0 {
			return "first entry doesn't follow the genesis hash; earlier entries are missing"
		}
		return "prev_hash mismatch (expected " + short(w.expected) + ")"
	}
	gap := w.last == 0 || w.lastLegacyBr
	if r.id > w.bridge.lastID && !w.pastBridge {
		w.pastBridge = true
		if r.prev != w.bridge.lastHash {
			return fmt.Sprintf("doesn't follow the entries retention removed up to #%d", w.bridge.lastID)
		}
		if !linked && !gap {
			return "prev_hash mismatch (expected " + short(w.expected) + ")"
		}
		return ""
	}
	if linked || (gap && r.id <= w.bridge.lastID) {
		return ""
	}
	return "prev_hash mismatch (expected " + short(w.expected) + ")"
}

func sealWarning(r chainRow) string {
	var d struct {
		Reason string `json:"reason"`
	}
	if r.details != "" {
		_ = json.Unmarshal([]byte(r.details), &d)
	}
	switch d.Reason {
	case sealUnsigned:
		return fmt.Sprintf("Entries before #%d include unsigned ones although this server already had a signing key. That happens after a downgrade or a restored backup; otherwise someone replaced them.", r.id)
	case sealOtherKey:
		return fmt.Sprintf("Entries before #%d were signed with another key.", r.id)
	case sealEmptyLog:
		return fmt.Sprintf("The log was empty when entry #%d started it, although this server already had a signing key.", r.id)
	}
	return ""
}

// Verify walks the log from the genesis hash, or from the newest chain
// bridge when retention removed entries, recomputes every hash and stops
// at the first entry that doesn't fit. It also compares the newest entry
// with the last one this process wrote.
func (s *Service) Verify(ctx context.Context) (*VerifyReport, error) {
	report := &VerifyReport{}
	if b, err := os.ReadFile(s.genesisPath); err == nil && len(b) >= 64 {
		report.Genesis = string(b[:64])
	}

	// The statement reads one snapshot, taken by the first Next. Writes wait
	// for it, so head belongs to the same state of the log.
	s.mu.Lock()
	head := s.lastRowHash
	rows, err := s.db.QueryContext(ctx,
		`WITH b AS (SELECT id, details, row_hash FROM audit_log WHERE action = ? ORDER BY id DESC LIMIT 1)
		 SELECT a.id, a.ts, a.user_id, a.action, a.target, a.details, a.prev_hash, a.row_hash, b.id, b.details, b.row_hash
		   FROM audit_log a LEFT JOIN b ON TRUE
		  ORDER BY a.id ASC`, ActionChainBridge)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	defer rows.Close()
	more := rows.Next()
	s.mu.Unlock()

	fail := func(id int64, reason string) (*VerifyReport, error) {
		report.Broken++
		report.FirstBreak = id
		report.BreakReason = reason
		if id != 0 {
			report.BreakReason = fmt.Sprintf("row %d: %s", id, reason)
		}
		return report, nil
	}
	walk := chainWalk{key: s.key, expected: report.Genesis}
	for first := true; more; first, more = false, rows.Next() {
		var (
			r                         chainRow
			userID, target, details   sql.NullString
			prevHash, rowHash         sql.NullString
			bridgeID                  sql.NullInt64
			bridgeDetails, bridgeHash sql.NullString
		)
		if err := rows.Scan(&r.id, &r.ts, &userID, &r.action, &target, &details, &prevHash, &rowHash, &bridgeID, &bridgeDetails, &bridgeHash); err != nil {
			return nil, err
		}
		r.userID, r.target, r.details = nullStr(userID), nullStr(target), nullStr(details)
		if first {
			if walk.bridge, err = parseBridge(bridgeID, bridgeDetails, bridgeHash); err != nil {
				return fail(bridgeID.Int64, err.Error())
			}
			if walk.bridge == nil && report.Genesis == "" {
				report.Genesis = nullStr(prevHash)
				report.Warnings = append(report.Warnings, "The genesis file is missing, so the start of the log can't be checked.")
			}
		}
		reason, warning := walk.next(r, prevHash, rowHash)
		if reason != "" {
			return fail(r.id, reason)
		}
		if warning != "" {
			report.Warnings = append(report.Warnings, warning)
		}
		report.Verified++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if s.key != nil && walk.unsignedFrom != 0 {
		return fail(walk.unsignedFrom, "entries from here on aren't signed")
	}
	if head != "" && walk.expected != head {
		return fail(walk.last, "the entries after this one are missing")
	}
	return report, nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func short(hash string) string {
	if len(hash) > 24 {
		return hash[:24]
	}
	return hash
}
