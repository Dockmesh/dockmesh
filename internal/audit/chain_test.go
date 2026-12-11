package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dockmesh/dockmesh/internal/db/dbtest"
)

type chainEnv struct {
	t   *testing.T
	dir string
	db  *sql.DB
	s   *Service
}

func newChainEnv(t *testing.T) *chainEnv {
	t.Helper()
	dir := t.TempDir()
	database, err := dbtest.Open(filepath.Join(dir, "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return &chainEnv{t: t, dir: dir, db: database}
}

// start is a server start: a new service on the same files.
func (e *chainEnv) start() {
	e.t.Helper()
	e.s = NewService(e.db, filepath.Join(e.dir, "genesis"))
	if err := e.s.EnsureGenesis(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *chainEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *chainEnv) count() int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM audit_log`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *chainEnv) write(n int) {
	for i := range n {
		e.s.Write(context.Background(), "u1", ActionStackDeploy, fmt.Sprintf("app%d", i), map[string]any{"note": "a|b"})
	}
}

// loadV054 fills the log with entries the v0.5.4 code wrote.
func (e *chainEnv) loadV054(name string) {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec(string(b))
	genesis, err := os.ReadFile(filepath.Join("testdata", "v0.5.4-genesis.sha256"))
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, "genesis"), genesis, 0o400); err != nil {
		e.t.Fatal(err)
	}
}

func (e *chainEnv) verify() *VerifyReport {
	e.t.Helper()
	rep, err := e.s.Verify(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return rep
}

func (e *chainEnv) wantIntact() {
	e.t.Helper()
	if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 0 || rep.Verified != e.count() {
		e.t.Fatalf("report = %+v for %d entries", rep, e.count())
	}
}

func (e *chainEnv) retention(days int) *RetentionResult {
	e.t.Helper()
	r := NewRetention(e.db, e.s, mapSettings{RetentionModeKey: "days", RetentionDaysKey: fmt.Sprint(days)}, nil, e.dir)
	res, err := r.Run(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func TestUpgradeFromV054(t *testing.T) {
	tests := []struct {
		file string
		rows int
	}{
		{"v0.5.4-forever.sql", 11},
		{"v0.5.4-retention.sql", 43},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			e := newChainEnv(t)
			e.loadV054(tt.file)
			e.start()
			if got := e.count(); got != tt.rows+1 {
				t.Fatalf("entries after the first start = %d, want %d and a seal", got, tt.rows)
			}
			e.wantIntact()

			e.start()
			if got := e.count(); got != tt.rows+1 {
				t.Fatalf("second start changed the log: %d entries", got)
			}
			e.write(3)
			e.wantIntact()

			var unsigned int
			if err := e.db.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE id > ? AND row_hash NOT LIKE 'hmac:%'`, e.s.lastID-4).Scan(&unsigned); err != nil || unsigned != 0 {
				t.Fatalf("%d unsigned entries after the upgrade, %v", unsigned, err)
			}

			// The v0.5.4 entries are weeks old; everything up to them goes.
			if res := e.retention(1); res.Pruned != tt.rows {
				t.Fatalf("pruned %d entries, want %d", res.Pruned, tt.rows)
			}
			e.wantIntact()
			e.start()
			e.wantIntact()
		})
	}
}

// rehash recomputes the unsigned hashes of the entries with id >= from, like
// someone with write access to the database but without the key.
func (e *chainEnv) rehash(from int64) {
	e.t.Helper()
	rows, err := e.db.Query(`SELECT id, ts, COALESCE(user_id, ''), action, COALESCE(target, ''), COALESCE(details, ''), prev_hash, row_hash FROM audit_log ORDER BY id`)
	if err != nil {
		e.t.Fatal(err)
	}
	type change struct {
		id        int64
		prev, row string
	}
	var changes []change
	prev := ""
	for rows.Next() {
		var r chainRow
		var hash string
		if err := rows.Scan(&r.id, &r.ts, &r.userID, &r.action, &r.target, &r.details, &r.prev, &hash); err != nil {
			e.t.Fatal(err)
		}
		if r.id >= from {
			if prev != "" {
				r.prev = prev
			}
			hash = r.legacyHash()
			changes = append(changes, change{r.id, r.prev, hash})
		}
		prev = hash
	}
	rows.Close()
	for _, c := range changes {
		e.exec(`UPDATE audit_log SET prev_hash = ?, row_hash = ? WHERE id = ?`, c.prev, c.row, c.id)
	}
}

func TestVerifyFindsTampering(t *testing.T) {
	signed := func(e *chainEnv) { e.start(); e.write(9) }
	upgraded := func(e *chainEnv) { e.loadV054("v0.5.4-forever.sql"); e.start(); e.write(5) }
	upgradedPruned := func(e *chainEnv) { e.loadV054("v0.5.4-retention.sql"); e.start(); e.write(5) }
	pruned := func(e *chainEnv) {
		e.loadV054("v0.5.4-forever.sql")
		e.start()
		e.write(5)
		e.retention(1)
		e.write(5)
	}
	tests := []struct {
		name   string
		setup  func(*chainEnv)
		change func(*chainEnv)
		at     int64
		reason string
	}{
		{"entry without a hash", signed, func(e *chainEnv) { e.exec(`UPDATE audit_log SET prev_hash = NULL, row_hash = NULL WHERE id = 4`) }, 4, "no hash"},
		{"entry without a hash added", signed, func(e *chainEnv) {
			e.exec(`INSERT INTO audit_log (id, ts, action) VALUES (-1, ?, 'auth.login')`, time.Now().UTC())
		}, -1, "never writes"},
		{"entry changed", signed, func(e *chainEnv) { e.exec(`UPDATE audit_log SET target = 'x' WHERE id = 4`) }, 4, "row_hash mismatch"},
		{"entry moved to another id", signed, func(e *chainEnv) { e.exec(`UPDATE audit_log SET id = 99 WHERE id = 10`) }, 99, "row_hash mismatch"},
		{"entry removed", signed, func(e *chainEnv) { e.exec(`DELETE FROM audit_log WHERE id = 4`) }, 5, "prev_hash mismatch"},
		{"first entries removed", signed, func(e *chainEnv) { e.exec(`DELETE FROM audit_log WHERE id <= 3`) }, 4, "genesis"},
		{"newest entries removed", signed, func(e *chainEnv) { e.exec(`DELETE FROM audit_log WHERE id > 7`) }, 7, "missing"},
		{"all entries removed", signed, func(e *chainEnv) { e.exec(`DELETE FROM audit_log`) }, 0, "missing"},
		{"rewritten without the key", signed, func(e *chainEnv) {
			e.exec(`UPDATE audit_log SET target = 'x' WHERE id = 4`)
			e.rehash(4)
		}, 4, "aren't signed"},
		{"rewritten from the start without the key", signed, func(e *chainEnv) { e.rehash(1) }, 1, "aren't signed"},
		{"forged bridge hides removed entries", signed, func(e *chainEnv) {
			e.exec(`DELETE FROM audit_log WHERE id <= 5`)
			e.exec(`INSERT INTO audit_log (id, ts, action, target, details, prev_hash, row_hash)
				SELECT 11, ts, ?, 'audit_log', json_object('last_pruned_row_id', 5, 'last_pruned_row_hash', (SELECT prev_hash FROM audit_log WHERE id = 6)), row_hash, '' FROM audit_log WHERE id = 10`, ActionChainBridge)
			e.rehash(11)
		}, 11, "aren't signed"},
		{"entry of v0.5.4 rewritten", upgraded, func(e *chainEnv) {
			e.exec(`UPDATE audit_log SET target = 'x' WHERE id = 5`)
			e.exec(`DELETE FROM audit_log WHERE id > 11`)
			e.rehash(5)
		}, 1, "aren't signed"},
		{"entry of v0.5.4 rewritten below the seal", upgraded, func(e *chainEnv) {
			var seal, rest [2]string
			if err := e.db.QueryRow(`SELECT prev_hash, row_hash FROM audit_log WHERE id = 12`).Scan(&seal[0], &seal[1]); err != nil {
				e.t.Fatal(err)
			}
			if err := e.db.QueryRow(`SELECT prev_hash, row_hash FROM audit_log WHERE id = 13`).Scan(&rest[0], &rest[1]); err != nil {
				e.t.Fatal(err)
			}
			e.exec(`UPDATE audit_log SET target = 'x' WHERE id = 5`)
			e.rehash(5)
			e.exec(`UPDATE audit_log SET prev_hash = ?, row_hash = ? WHERE id = 12`, seal[0], seal[1])
			e.exec(`UPDATE audit_log SET prev_hash = ?, row_hash = ? WHERE id = 13`, rest[0], rest[1])
		}, 12, "prev_hash mismatch"},
		{"entries after a v0.5.4 retention run removed", upgradedPruned, func(e *chainEnv) {
			e.exec(`DELETE FROM audit_log WHERE id IN (SELECT id FROM audit_log WHERE action != ? ORDER BY id LIMIT 2)`, ActionChainBridge)
		}, 0, "prev_hash mismatch"},
		{"entries after a retention run removed", pruned, func(e *chainEnv) {
			e.exec(`DELETE FROM audit_log WHERE id = (SELECT MIN(id) FROM audit_log)`)
		}, 13, "retention removed"},
		{"entry added below a retention run", pruned, func(e *chainEnv) {
			r := chainRow{id: 3, ts: time.Now(), action: ActionLogin, prev: "x"}
			e.exec(`INSERT INTO audit_log (id, ts, action, prev_hash, row_hash) VALUES (3, ?, ?, 'x', ?)`, r.ts.UTC(), r.action, r.legacyHash())
		}, 12, "prev_hash mismatch"},
		{"entry 0 added after a retention run", pruned, func(e *chainEnv) {
			r := chainRow{id: 0, ts: time.Now().UTC(), action: ActionLogin, prev: "x"}
			e.exec(`INSERT INTO audit_log (id, ts, action, prev_hash, row_hash) VALUES (0, ?, ?, 'x', ?)`, r.ts, r.action, r.legacyHash())
		}, 0, "never writes"},
		{"entry added below the last v0.5.4 retention run", upgradedPruned, func(e *chainEnv) {
			r := chainRow{id: 2, ts: time.Now().UTC(), action: ActionUserDelete, prev: "x"}
			e.exec(`INSERT INTO audit_log (id, ts, action, prev_hash, row_hash) VALUES (2, ?, ?, 'x', ?)`, r.ts, r.action, r.legacyHash())
		}, 0, "retention kept were changed"},
		{"bridge of v0.5.4 removed", upgradedPruned, func(e *chainEnv) {
			e.exec(`DELETE FROM audit_log WHERE id = (SELECT MIN(id) FROM audit_log)`)
		}, 0, "retention kept were changed"},
		{"same time written with another offset", signed, func(e *chainEnv) {
			var ts time.Time
			if err := e.db.QueryRow(`SELECT ts FROM audit_log WHERE id = 4`).Scan(&ts); err != nil {
				e.t.Fatal(err)
			}
			e.exec(`UPDATE audit_log SET ts = ? WHERE id = 4`, ts.In(time.FixedZone("XYZ", -23*3600)).Format(storedTime))
		}, 4, "timestamp was rewritten"},
		{"action stored as a BLOB", signed, func(e *chainEnv) { e.exec(`UPDATE audit_log SET action = CAST(action AS BLOB) WHERE id = 4`) }, 4, "column type"},
		{"user stored as a BLOB", signed, func(e *chainEnv) { e.exec(`UPDATE audit_log SET user_id = CAST(user_id AS BLOB) WHERE id = 4`) }, 4, "column type"},
		{"same time of a v0.5.4 entry written with another offset", upgraded, func(e *chainEnv) {
			var ts time.Time
			if err := e.db.QueryRow(`SELECT ts FROM audit_log WHERE id = 4`).Scan(&ts); err != nil {
				e.t.Fatal(err)
			}
			e.exec(`UPDATE audit_log SET ts = ? WHERE id = 4`, ts.In(time.FixedZone("XYZ", -23*3600)).Format(storedTime))
		}, 4, "timestamp was rewritten"},
		{"unreadable timestamp", signed, func(e *chainEnv) { e.exec(`UPDATE audit_log SET ts = 'x' WHERE id = 4`) }, 4, "timestamp"},
		{"bridge changed", pruned, func(e *chainEnv) {
			e.exec(`UPDATE audit_log SET details = json_set(details, '$.last_pruned_row_id', 13) WHERE action = ?`, ActionChainBridge)
		}, 0, "retention removed up to #13"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newChainEnv(t)
			tt.setup(e)
			e.wantIntact()
			tt.change(e)
			rep := e.verify()
			if rep.Broken == 0 || !strings.Contains(rep.BreakReason, tt.reason) || (tt.at != 0 && rep.FirstBreak != tt.at) {
				t.Fatalf("report = %+v, want a break at #%d with %q", rep, tt.at, tt.reason)
			}
		})
	}
}

// A restart seals a log that lost its signatures, but says so.
func TestRestartAfterUnsignedEntries(t *testing.T) {
	tests := []struct {
		name    string
		change  func(*chainEnv)
		warning string
	}{
		{"replaced by unsigned entries", func(e *chainEnv) { e.rehash(4) }, "unsigned ones"},
		{"downgraded and upgraded again", func(e *chainEnv) {
			e.s.key = nil
			e.write(2)
		}, "unsigned ones"},
		{"emptied", func(e *chainEnv) { e.exec(`DELETE FROM audit_log`) }, "log was empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newChainEnv(t)
			e.start()
			e.write(5)
			tt.change(e)
			for range 2 {
				e.start()
				if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], tt.warning) {
					t.Fatalf("report = %+v, want one warning with %q", rep, tt.warning)
				}
			}
		})
	}
}

func TestLostKey(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.write(2)
	if err := os.Remove(filepath.Join(e.dir, KeyFile)); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.write(2)
	if rep := e.verify(); rep.Broken == 0 || !strings.Contains(rep.BreakReason, "key this server doesn't have") {
		t.Fatalf("report = %+v", rep)
	}
}

func TestDamagedKeyStopsTheStart(t *testing.T) {
	e := newChainEnv(t)
	if err := os.WriteFile(filepath.Join(e.dir, KeyFile), []byte("abc\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	s := NewService(e.db, filepath.Join(e.dir, "genesis"))
	if err := s.EnsureGenesis(context.Background()); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("err = %v", err)
	}
	if n := e.count(); n != 0 {
		t.Fatalf("%d entries written without a key", n)
	}
}

func TestMissingGenesisFileIsAWarning(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.write(2)
	if err := os.Remove(filepath.Join(e.dir, "genesis")); err != nil {
		t.Fatal(err)
	}
	e.start()
	if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

// insertAged stores entries with the given ages, as a clock that jumps
// would leave them.
func (e *chainEnv) insertAged(days ...int) {
	e.t.Helper()
	for _, d := range days {
		r := chainRow{id: e.s.lastID + 1, ts: time.Now().UTC().AddDate(0, 0, -d), action: ActionLogin, prev: e.s.lastRowHash}
		hash := e.s.key.sign(r)
		e.exec(`INSERT INTO audit_log (id, ts, action, prev_hash, row_hash) VALUES (?, ?, ?, ?, ?)`, r.id, r.ts, r.action, r.prev, hash)
		e.s.lastID, e.s.lastRowHash = r.id, hash
	}
}

func TestRetentionKeepsTheChain(t *testing.T) {
	tests := []struct {
		name   string
		ages   []int
		pruned []int
	}{
		{"nothing old", []int{3, 2, 1}, []int{0, 0}},
		{"two runs", []int{30, 29, 5, 2}, []int{2, 0}},
		{"everything old", []int{30, 29, 28}, []int{3, 0}},
		{"old timestamp between new ones", []int{30, 1, 20000, 1}, []int{1, 0}},
		{"new timestamp between old ones", []int{30, 1, 29, 28}, []int{1, 0}},
		{"future timestamp between old ones", []int{30, -900, 29, 2}, []int{3, 0}},
		{"future timestamp after old ones", []int{30, 29, -900}, []int{2, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newChainEnv(t)
			e.start()
			// The genesis entry is from today and would hold everything back.
			e.exec(`DELETE FROM audit_log`)
			e.s.lastID, e.s.lastRowHash = 0, e.genesis()
			e.insertAged(tt.ages...)
			e.wantIntact()
			for _, want := range tt.pruned {
				if res := e.retention(7); res.Pruned != want {
					t.Fatalf("pruned %d, want %d", res.Pruned, want)
				}
				e.wantIntact()
				e.start()
				e.write(1)
				e.wantIntact()
			}
		})
	}
}

func TestShorterRetentionKeepsTheChain(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.exec(`DELETE FROM audit_log`)
	e.s.lastID, e.s.lastRowHash = 0, e.genesis()
	e.insertAged(30, 29, 20, 19, 10, 9, 2)
	for _, days := range []int{25, 15, 5} {
		if res := e.retention(days); res.Pruned != 2 {
			t.Fatalf("%d days: pruned %d, want 2", days, res.Pruned)
		}
		e.wantIntact()
	}
}

func (e *chainEnv) genesis() string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, "genesis"))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b[:64])
}

// A run that stopped between writing the bridge and removing the last
// entry leaves a log that still verifies.
func TestInterruptedRetention(t *testing.T) {
	for removed := range 11 {
		t.Run(fmt.Sprintf("%d of 11 removed", removed), func(t *testing.T) {
			e := newChainEnv(t)
			e.loadV054("v0.5.4-forever.sql")
			e.start()
			e.s.Write(context.Background(), "", ActionChainBridge, "audit_log", map[string]any{
				"last_pruned_row_id": 11, "last_pruned_row_hash": e.hash(11)})
			e.exec(`DELETE FROM audit_log WHERE id <= ?`, removed)
			e.wantIntact()
		})
	}
}

func (e *chainEnv) hash(id int) string {
	e.t.Helper()
	var h string
	if err := e.db.QueryRow(`SELECT row_hash FROM audit_log WHERE id = ?`, id).Scan(&h); err != nil {
		e.t.Fatal(err)
	}
	return h
}

// Verify reads a log that is written and pruned at the same time.
func TestVerifyDuringWrites(t *testing.T) {
	e := newChainEnv(t)
	e.loadV054("v0.5.4-forever.sql")
	e.start()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 10 {
			e.write(5)
			_, _ = NewRetention(e.db, e.s, mapSettings{RetentionModeKey: "days", RetentionDaysKey: "1"}, nil, e.dir).Run(context.Background())
		}
	}()
	for {
		if rep := e.verify(); rep.Broken != 0 {
			t.Errorf("report = %+v", rep)
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

// A cancelled request doesn't keep its entry out of the log.
func TestWriteOutlivesCancelledRequest(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.s.WriteErr(ctx, "u1", ActionLogin, "", nil); err != nil {
		t.Fatal(err)
	}
	e.wantIntact()
}

// A retention run can't be used to get rid of evidence: a break it
// finds stays as a warning, also in later runs.
func TestRetentionKeepsEvidence(t *testing.T) {
	backdate := func(e *chainEnv, where string) {
		e.exec(`UPDATE audit_log SET ts = ? WHERE `+where, time.Now().UTC().AddDate(0, 0, -90))
	}
	// decoy plants an entry that draws the reported break away from the
	// entries retention is about to remove.
	decoy := func(e *chainEnv, details string) {
		r := chainRow{id: 1000000, ts: time.Now().UTC(), action: ActionChainBridge, details: details, prev: "x"}
		e.exec(`INSERT INTO audit_log (id, ts, action, details, prev_hash, row_hash) VALUES (?, ?, ?, ?, ?, ?)`, r.id, r.ts, r.action, r.details, r.prev, r.legacyHash())
	}
	tests := []struct {
		name   string
		change func(*chainEnv)
	}{
		{"broken decoy bridge", func(e *chainEnv) {
			e.exec(`DELETE FROM audit_log WHERE id <= 4`)
			backdate(e, "id = 5")
			decoy(e, "{}")
		}},
		{"decoy bridge that allows gaps", func(e *chainEnv) {
			backdate(e, "id <= 5")
			e.exec(`DELETE FROM audit_log WHERE id IN (2, 3)`)
			decoy(e, `{"last_pruned_row_id": 4, "last_pruned_row_hash": "x"}`)
		}},
		{"backdated entries", func(e *chainEnv) {
			backdate(e, "id <= 5")
		}},
		{"removed entries and one backdated", func(e *chainEnv) {
			e.exec(`DELETE FROM audit_log WHERE id <= 4`)
			backdate(e, "id = 5")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newChainEnv(t)
			e.start()
			e.write(9)
			tt.change(e)
			if res := e.retention(30); res.Pruned == 0 {
				t.Fatal("nothing pruned, the test shows nothing")
			}
			e.exec(`DELETE FROM audit_log WHERE id = 1000000`)
			for range 2 {
				if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "although the chain was broken") {
					t.Fatalf("report = %+v", rep)
				}
				e.start()
			}
		})
	}
}

func TestRetentionCarriesSealWarnings(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.exec(`DELETE FROM audit_log`)
	e.s.lastID, e.s.lastRowHash = 0, e.genesis()
	e.insertAged(30, 30)
	r := chainRow{id: 3, ts: time.Now().UTC().AddDate(0, 0, -29), action: ActionChainSeal, prev: e.s.lastRowHash, details: sealDetails{Reason: sealUnsigned}.json()}
	hash := e.s.key.sign(r)
	e.exec(`INSERT INTO audit_log (id, ts, action, details, prev_hash, row_hash) VALUES (?, ?, ?, ?, ?, ?)`, r.id, r.ts, r.action, r.details, r.prev, hash)
	e.s.lastID, e.s.lastRowHash = r.id, hash
	e.insertAged(10, 1)
	for _, days := range []int{20, 5} {
		if res := e.retention(days); res.Pruned == 0 {
			t.Fatalf("%d days: nothing pruned", days)
		}
		if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "unsigned ones") {
			t.Fatalf("%d days: report = %+v", days, rep)
		}
	}
}

// A start that stopped after creating the key, before the seal, is repeated
// as the same upgrade.
func TestInterruptedUpgrade(t *testing.T) {
	e := newChainEnv(t)
	e.loadV054("v0.5.4-forever.sql")
	if _, err := loadOrCreateChainKey(filepath.Join(e.dir, KeyFile)); err != nil {
		t.Fatal(err)
	}
	e.start()
	e.wantIntact()
}

// Going back to v0.5.4 with the same database keeps the log usable: its
// retention leaves signed bridges standing among removed entries.
func TestDowngradeWithRetention(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	for range 3 {
		e.write(2)
		e.s.Write(context.Background(), "", ActionChainBridge, "audit_log", map[string]any{"last_pruned_row_id": 1, "last_pruned_row_hash": e.hash(1)})
	}
	e.s.key = nil
	e.write(2)
	last := e.s.lastID - 1
	e.s.Write(context.Background(), "", ActionChainBridge, "audit_log", map[string]any{"last_pruned_row_id": last, "last_pruned_row_hash": e.hash(int(last))})
	e.exec(`DELETE FROM audit_log WHERE id <= ? AND action != ?`, last, ActionChainBridge)
	e.start()
	if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 1 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestOverlappingRetention(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	r := NewRetention(e.db, e.s, mapSettings{RetentionModeKey: "days", RetentionDaysKey: "1"}, nil, e.dir)
	r.running.Lock()
	if _, err := r.Run(context.Background()); !errors.Is(err, ErrRetentionRunning) {
		t.Fatalf("err = %v", err)
	}
}

// Entries the database refuses show up in the report.
func TestLostWritesAreReported(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.exec(`CREATE TRIGGER hide BEFORE INSERT ON audit_log WHEN NEW.action = 'user.delete' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	e.s.Write(context.Background(), "u1", ActionUserDelete, "x", nil)
	e.write(1)
	if rep := e.verify(); rep.Broken != 0 || len(rep.Warnings) != 2 || !strings.Contains(rep.Warnings[0], "trigger hide") || !strings.Contains(rep.Warnings[1], "could not be written") {
		t.Fatalf("report = %+v", rep)
	}
}

// Keeping entries longer than v0.5.4 did leaves its bridges alone until a
// run reaches past them.
func TestLongerRetentionAfterV054(t *testing.T) {
	e := newChainEnv(t)
	e.loadV054("v0.5.4-retention.sql")
	e.start()
	var first, last time.Time
	if err := e.db.QueryRow(`SELECT ts, (SELECT ts FROM audit_log WHERE id < (SELECT MAX(id) FROM audit_log) ORDER BY id DESC LIMIT 1) FROM audit_log ORDER BY id LIMIT 1`).Scan(&first, &last); err != nil {
		t.Fatal(err)
	}
	newest := int(time.Since(last).Hours() / 24)
	for days := int(time.Since(first).Hours() / 24); days >= newest; days-- {
		e.retention(days)
		e.wantIntact()
	}
	if n := e.count(); n > 20 {
		t.Fatalf("%d entries left, retention never got past the bridges", n)
	}
}

// A log that stays broken gets one note about it.
func TestRetentionNotesDontPileUp(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.exec(`DELETE FROM audit_log`)
	e.s.lastID, e.s.lastRowHash = 0, e.genesis()
	e.insertAged(50, 40, 30, 20, 10, 1)
	e.exec(`UPDATE audit_log SET target = 'x' WHERE id = 6`)
	for _, days := range []int{45, 35, 25, 15} {
		e.retention(days)
	}
	notes, err := e.s.notesUpTo(context.Background(), e.db, e.s.lastID)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "row 6") {
		t.Fatalf("notes = %q, %v", notes, err)
	}
}

func TestHighestIDIsIgnored(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.exec(`INSERT INTO audit_log (id, ts, action, prev_hash, row_hash) VALUES (9223372036854775807, ?, 'x', 'x', 'x')`, time.Now().UTC())
	e.start()
	e.write(1)
	if e.s.lastID != 2 {
		t.Fatalf("last id = %d", e.s.lastID)
	}
	if rep := e.verify(); rep.Broken == 0 {
		t.Fatal("planted entry not reported")
	}
}

// What a run removes is decided on the state it checked. Changes that
// arrive while it runs stay visible as a break.
func TestRetentionIgnoresLaterChanges(t *testing.T) {
	const backdate = `UPDATE audit_log SET ts = '2000-01-01 00:00:00 +0000 UTC' WHERE id = 8`
	t.Run("trigger on the removal", func(t *testing.T) {
		e := newChainEnv(t)
		e.start()
		e.exec(`DELETE FROM audit_log`)
		e.s.lastID, e.s.lastRowHash = 0, e.genesis()
		e.insertAged(30, 29, 5, 4, 3, 2, 1, 1, 1)
		// The state an interrupted run leaves behind, with a trigger waiting
		// for its completion.
		e.s.Write(context.Background(), "", ActionChainBridge, "audit_log", map[string]any{"last_pruned_row_id": 2, "last_pruned_row_hash": e.hash(2)})
		e.exec(`DELETE FROM audit_log WHERE id = 1`)
		e.exec(`CREATE TRIGGER t AFTER DELETE ON audit_log WHEN OLD.id = 2 BEGIN DELETE FROM audit_log WHERE id BETWEEN 4 AND 7; ` + backdate + `; END`)
		e.retention(15)
		e.exec(`DROP TRIGGER t`)
		if rep := e.verify(); rep.Broken == 0 {
			t.Fatalf("report = %+v", rep)
		}
		e.retention(15)
		if rep := e.verify(); len(rep.Warnings) == 0 && rep.Broken == 0 {
			t.Fatalf("report after the next run = %+v", rep)
		}
	})
	t.Run("while the plan is made", func(t *testing.T) {
		e := newChainEnv(t)
		e.start()
		e.write(9)
		var p prunable
		err := e.s.withSnapshot(context.Background(), func(snap logSnapshot) error {
			if rep, err := e.s.verify(context.Background(), snap); err != nil || rep.Broken != 0 {
				t.Fatalf("report = %+v, %v", rep, err)
			}
			e.exec(backdate)
			r := NewRetention(e.db, e.s, mapSettings{}, nil, e.dir)
			var err error
			p, err = r.prunable(context.Background(), snap, time.Now().AddDate(0, 0, -30))
			return err
		})
		if err != nil || p.count != 0 {
			t.Fatalf("prunable = %+v, %v; want nothing", p, err)
		}
	})
}

func TestAddNote(t *testing.T) {
	day := func(d, why string) string { return "Retention removed entries on " + d + brokenNote + why }
	var notes []string
	for _, n := range []string{day("2026-01-01", "row 9: x."), day("2026-01-02", "row 9: x."), "seal", day("2026-01-03", "row 1: y."), "seal"} {
		notes = addNote(notes, n)
	}
	want := []string{day("2026-01-01", "row 9: x."), "seal", day("2026-01-03", "row 1: y.")}
	if !slices.Equal(notes, want) {
		t.Fatalf("notes = %q, want %q", notes, want)
	}
}

// An index can hold other values than the table, and SQLite may answer a
// query from it.
func TestVerifyReadsTheTable(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.write(300)
	const columns = "id, ts, user_id, action, target, details, prev_hash, row_hash"
	var target string
	if err := e.db.QueryRow(`SELECT target FROM audit_log WHERE id = 200`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE audit_log SET target = 'TAMPERED' WHERE id = 200`)
	e.exec(`CREATE INDEX forged ON audit_log(id, ts, user_id, action, CASE WHEN id = 200 THEN '` + target + `' ELSE target END, details, prev_hash, row_hash)`)

	// The schema change has to happen on one connection; a new pool reads it.
	conn, err := e.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`PRAGMA writable_schema = ON`,
		`UPDATE sqlite_schema SET sql = 'CREATE INDEX forged ON audit_log(` + columns + `)' WHERE name = 'forged'`,
		`PRAGMA writable_schema = RESET`,
	} {
		if _, err := conn.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	conn.Close()
	e.db.Close()
	if e.db, err = dbtest.Open(filepath.Join(e.dir, "audit.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.db.Close() })
	var fromIndex string
	if err := e.db.QueryRow(`SELECT target FROM audit_log INDEXED BY forged WHERE id = 200`).Scan(&fromIndex); err != nil || fromIndex != target {
		t.Fatalf("the index isn't forged: %q, %v", fromIndex, err)
	}

	e.start()
	rep := e.verify()
	if rep.FirstBreak != 200 || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "index forged") {
		t.Fatalf("report = %+v", rep)
	}
}

// An index of the expected name can leave entries out.
func TestListReadsTheTable(t *testing.T) {
	e := newChainEnv(t)
	e.start()
	e.write(20)
	e.exec(`DROP INDEX idx_audit_ts`)
	e.exec(`CREATE INDEX idx_audit_ts ON audit_log(ts) WHERE id <> 10`)
	conn, err := e.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`PRAGMA writable_schema = ON`,
		`UPDATE sqlite_schema SET sql = 'CREATE INDEX idx_audit_ts ON audit_log(ts)' WHERE name = 'idx_audit_ts'`,
		`PRAGMA writable_schema = RESET`,
	} {
		if _, err := conn.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	conn.Close()
	e.db.Close()
	if e.db, err = dbtest.Open(filepath.Join(e.dir, "audit.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.db.Close() })
	e.start()
	entries, err := e.s.List(context.Background(), 100)
	if err != nil || len(entries) != e.count() {
		t.Fatalf("%d of %d entries listed, %v", len(entries), e.count(), err)
	}
}
