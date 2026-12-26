// Package sqlite is a coordinator for transactions that all run on one machine.
package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // pure Go, so the binary stays static

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

//go:embed schema.sql
var schema string

// schemaVersion is stored in PRAGMA user_version.
const schemaVersion = 5

// migrations lead from an older schema version to the next one.
var migrations = map[int]string{
	2: "ALTER TABLE tx_events ADD COLUMN action TEXT",
	// What the rates of DESIGN.md 13.9 are computed from. A row from before
	// has zeros: it did not record them.
	3: `ALTER TABLE verifications ADD COLUMN checked INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE verifications ADD COLUMN config_differences INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE verifications ADD COLUMN skipped INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE verifications ADD COLUMN by_transaction INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE verifications ADD COLUMN by_outside INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE verifications ADD COLUMN by_unknown INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE verifications ADD COLUMN transactions TEXT NOT NULL DEFAULT '[]'`,
	// How each run ended, for the same rates. Nobody recorded earlier ones.
	4: `CREATE TABLE attempts (
		  id          TEXT PRIMARY KEY,
		  tx_id       TEXT NOT NULL,
		  kind        TEXT NOT NULL CHECK (kind IN ('change','rollback','repair')),
		  actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('human','agent','system')),
		  began_at    TEXT NOT NULL,
		  ended_at    TEXT NOT NULL,
		  outcome     TEXT NOT NULL CHECK (outcome IN ('committed','partial','needs_attention','blocked',
		                'plan_changed','stale','nothing_to_do','error')),
		  queued_ns   INTEGER NOT NULL,
		  replans     INTEGER NOT NULL,
		  planning_ns INTEGER NOT NULL,
		  applying_ns INTEGER NOT NULL,
		  claims      INTEGER NOT NULL,
		  writes      INTEGER NOT NULL
		)`,
}

// store is a log that is open. One that was opened only to read is at the
// schema version that it had then, which may be an older one.
type store struct {
	db       *sql.DB
	readOnly bool
	version  int
	made     bool // this process made the log
}

var _ coord.Coordinator = (*store)(nil)

// Open opens the log at path and creates it if needed. The file must be on a
// local disk: SQLite locking is not reliable on network file systems.
func Open(ctx context.Context, path string) (coord.Coordinator, error) {
	s, err := openToWrite(ctx, path, true)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// openToWrite opens the log at path, creates it if needed, and makes sure
// that it has the key for digests. An older log is brought to the newest
// schema only with migrate; without, it must not be used for anything else.
func openToWrite(ctx context.Context, path string, migrate bool) (*store, error) {
	// Create the file here to restrict its mode and to get a clear error.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	q := url.Values{
		// Writers take the lock when they begin, so a transaction never fails
		// halfway because another one wrote first.
		"_txlock": {"immediate"},
		"_pragma": {
			"busy_timeout(10000)",
			// Not WAL: switching a new file to WAL fails with SQLITE_BUSY,
			// ignoring the timeout, when processes start together. WAL is
			// about throughput, which this log does not need.
			"journal_mode(DELETE)",
			// Intent must survive a power loss before any API is called. In
			// DELETE mode only EXTRA promises that for a finished commit.
			"synchronous(EXTRA)",
			"foreign_keys(ON)",
		},
	}
	db, err := sql.Open("sqlite", dsn(path, q))
	if err != nil {
		return nil, err
	}
	s := &store{db: db, version: schemaVersion}
	if err := s.init(ctx, migrate); err != nil {
		return nil, errors.Join(errtext.Errorf("open %s: %w", errtext.Name(path), err), db.Close())
	}
	return s, nil
}

func dsn(path string, q url.Values) string {
	return "file:" + url.PathEscape(filepath.ToSlash(path)) + "?" + q.Encode()
}

// oldestRead is the oldest schema version that a command which only reads
// takes: the oldest that Open migrates from.
const oldestRead = 2

// OpenReadOnly opens the log at path for a command that only reads (DESIGN.md
// 13.6). Nothing is written, by this package or by SQLite: no file is made,
// the log keeps the schema that it has, and every call that would write
// returns coord.ErrReadOnly.
//
// Where nothing was ever recorded, because there is no file or because a plan
// made one only to hold the key for its digest, the error is coord.ErrNoLog.
// The coordinator is returned with that error all the same, for a command
// that goes on without a log. It reads as empty until another process
// records something, and has that from then on.
//
// A log of an older schema is read as it is. What that schema does not have
// is an error of the call that asks for it (needs).
func OpenReadOnly(ctx context.Context, path string) (coord.Coordinator, error) {
	s, err := openToRead(ctx, path)
	switch {
	case s != nil:
		return s, err
	case errors.Is(err, coord.ErrNoLog):
		return &unwritten{path: path}, err
	}
	return nil, err
}

// openToRead returns the log at path, with coord.ErrNoLog if nothing was ever
// recorded in it. Without a log to read, the store is nil.
func openToRead(ctx context.Context, path string) (*store, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errtext.Errorf("open %s: %w", errtext.Name(path), coord.ErrNoLog)
	}
	if err != nil {
		return nil, err
	}
	q := url.Values{
		// SQLite refuses every write on this connection, and makes no journal.
		"mode": {"ro"},
		// Another process may be in its commit, which locks readers out for a
		// moment. While it only holds the log for writing, readers go on.
		"_pragma": {"busy_timeout(10000)", "query_only(ON)"},
	}
	db, err := sql.Open("sqlite", dsn(path, q))
	if err != nil {
		return nil, err
	}
	s := &store{db: db, readOnly: true}
	if err := s.look(ctx); err != nil {
		return nil, errors.Join(errtext.Errorf("open %s: %w", errtext.Name(path), err), db.Close())
	}
	used, err := s.used(ctx)
	if err != nil {
		return nil, errors.Join(errtext.Errorf("open %s: %w", errtext.Name(path), err), db.Close())
	}
	if !used {
		return s, errtext.Errorf("open %s: %w", errtext.Name(path), coord.ErrNoLog)
	}
	return s, nil
}

// used reports whether anything was ever recorded in the log. A new log has
// version 1 of the registry, in every schema, and every swap adds one. A run
// that was refused, and a reconciliation that found nothing to repair, record
// a row without a swap. None of these goes back, so where all are as in a
// new log, nothing was recorded when the first of them was read.
func (s *store) used(ctx context.Context) (bool, error) {
	queries := []string{
		"SELECT coalesce(max(version), 1) <> 1 FROM registry",
		"SELECT EXISTS (SELECT 1 FROM verifications)",
	}
	if s.version >= 5 { // an older tfbraid recorded no attempts
		queries = append(queries, "SELECT EXISTS (SELECT 1 FROM attempts)")
	}
	for _, q := range queries {
		var yes bool
		if err := scanned(s.db.QueryRowContext(ctx, q).Scan(&yes)); err != nil || yes {
			return yes, err
		}
	}
	return false, nil
}

// openForKey is openToWrite; a test puts a file system in its place that
// cannot be written.
var openForKey = openToWrite

// OpenForPlan is OpenReadOnly with the one write that a plan is allowed
// (DESIGN.md 13.6): the key for digests, without which there is nothing to
// approve before something was applied. A log that has none gets it, whatever
// its schema, which stays. Where there is no log, one is made to hold the key,
// and made says that this call made it. If the plan may not write, it goes on
// with what OpenReadOnly returns, and DigestKey says that there is no key.
func OpenForPlan(ctx context.Context, path string) (c coord.Coordinator, made bool, err error) {
	c, err = OpenReadOnly(ctx, path)
	if err != nil && !errors.Is(err, coord.ErrNoLog) {
		return nil, false, err
	}
	_, keyErr := c.DigestKey(ctx)
	if keyErr == nil {
		return c, false, err
	}
	if !errors.Is(keyErr, coord.ErrReadOnly) {
		return nil, false, errors.Join(keyErr, c.Close())
	}
	w, writeErr := openForKey(ctx, path, false)
	if writeErr != nil {
		if MayNotWrite(writeErr) {
			return c, false, err
		}
		return nil, false, errors.Join(writeErr, c.Close())
	}
	if err := errors.Join(w.Close(), c.Close()); err != nil {
		return nil, false, err
	}
	// Look again: another process may have recorded something meanwhile.
	c, err = OpenReadOnly(ctx, path)
	return c, w.made, err
}

// MayNotWrite reports whether a file could not be written, or not be made,
// because this process may not: for want of a permission, or on a file system
// that is read-only. A directory that is not there is another matter.
func MayNotWrite(err error) bool {
	return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) || readOnlyFile(err)
}

// look finds out which schema a log has that is only read. Without a log,
// the error is coord.ErrNoLog.
func (s *store) look(ctx context.Context) error {
	var tables int
	err := scanned(s.db.QueryRowContext(ctx, "SELECT user_version, (SELECT count(*) FROM sqlite_master) FROM pragma_user_version").Scan(&s.version, &tables))
	if err != nil {
		return hot(err)
	}
	switch {
	case s.version == 0 && tables == 0:
		// A file without content: what Open leaves when it is stopped before
		// its first transaction, and what a first command that writes is
		// about to fill.
		return coord.ErrNoLog
	case s.version == 0:
		return errors.New("not a tfbraid log")
	case s.version < oldestRead || s.version > schemaVersion:
		return fmt.Errorf("schema version %d is not supported by this tfbraid", s.version)
	}
	return nil
}

// hot adds what to do to the error of a log that a process left in the middle
// of a write: the next process that opens it for writing puts it right, and
// one that only reads may not.
func hot(err error) error {
	if readOnlyFile(err) {
		return fmt.Errorf("%w. A process stopped while it wrote to the log, and a command that only reads does not repair it: "+
			"run a command that writes, such as the one that was stopped", err)
	}
	return err
}

// readOnlyFile reports whether SQLite refused a write because of how the
// file is opened or may be used: SQLITE_READONLY, the primary result code.
func readOnlyFile(err error) bool {
	var code interface{ Code() int }
	return errors.As(err, &code) && code.Code()&0xff == 8
}

// needs refuses to read what came with a later schema version than a log has
// that is only read. A log that is open for writing has all of it.
func (s *store) needs(version int, what string) error {
	if s.version >= version {
		return nil
	}
	return fmt.Errorf("the log has schema version %d, and %s came with version %d; this tfbraid writes version %d. "+
		"A command that only reads leaves the log as it is. To go on, run a command that writes with this version, "+
		"which brings the log to version %d, after which an older tfbraid refuses it; or read it with the version that wrote it",
		s.version, what, version, schemaVersion, schemaVersion)
}

func (s *store) init(ctx context.Context, migrate bool) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var version, tables int
		if err := scanned(tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)); err != nil {
			return err
		}
		if err := scanned(tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables)); err != nil {
			return err
		}
		if !migrate && version >= oldestRead && version < schemaVersion {
			return ensureDigestKey(ctx, tx) // every schema has the table for it
		}
		for ; migrations[version] != ""; version++ {
			if _, err := tx.ExecContext(ctx, migrations[version]); err != nil {
				return fmt.Errorf("migrate from schema version %d: %w", version, err)
			}
			if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version+1)); err != nil {
				return err
			}
		}
		switch {
		case version == schemaVersion:
			return ensureDigestKey(ctx, tx)
		case version != 0:
			return fmt.Errorf("schema version %d is not supported by this tfbraid", version)
		case tables != 0:
			return errors.New("not a tfbraid log")
		}
		body, err := json.Marshal(registry.New())
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO registry VALUES (1, 1, ?)", string(body)); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
			return err
		}
		s.made = true
		return ensureDigestKey(ctx, tx)
	})
}

// ensureDigestKey creates the key for digests if the log has none. Every
// command that opens the log to write leaves one behind, for those after it
// that may only read.
func ensureDigestKey(ctx context.Context, tx *sql.Tx) error {
	fresh := make([]byte, 32)
	rand.Read(fresh)
	_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO secrets VALUES ('digest_key', ?)", fresh)
	return err
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) write(ctx context.Context, f func(*sql.Tx) error) error {
	if s.readOnly {
		return coord.ErrReadOnly
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // no effect after Commit
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func decode(body string) (registry.Registry, error) {
	var reg registry.Registry
	if err := json.Unmarshal([]byte(body), &reg); err != nil {
		return reg, fmt.Errorf("decode registry: %w", err)
	}
	if !registry.Supported(reg.Version) {
		return reg, fmt.Errorf("registry format %d is not supported by this tfbraid", reg.Version)
	}
	if err := reg.CheckForm(); err != nil {
		return reg, fmt.Errorf("the registry is damaged: %w", err)
	}
	return reg, nil
}

func (s *store) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	// One statement, so that the registry and the leases belong together. The
	// leases of transactions that have ended say nothing, and there is one for
	// each that ever renewed: they are not read.
	var version int64
	var body, leasesJSON string
	err := scanned(s.db.QueryRowContext(ctx, `
		SELECT version, body, (
			SELECT json_group_object(tx_id, json_object('epoch', epoch, 'until', until)) FROM leases
			WHERE tx_id IN (SELECT id FROM transactions WHERE released_seq IS NULL)
		) FROM registry`).Scan(&version, &body, &leasesJSON))
	if err != nil {
		return registry.Registry{}, "", err
	}
	reg, err := decode(body)
	if err != nil {
		return registry.Registry{}, "", err
	}
	var leases map[string]coord.Lease
	if err := json.Unmarshal([]byte(leasesJSON), &leases); err != nil {
		return registry.Registry{}, "", fmt.Errorf("decode leases: %w", err)
	}
	for i, tx := range reg.Txs {
		reg.Txs[i] = leases[tx.ID].Renew(tx)
	}
	return reg, coord.Version(strconv.FormatInt(version, 10)), nil
}

func (s *store) Swap(ctx context.Context, v coord.Version, next registry.Registry) error {
	version, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil {
		return fmt.Errorf("invalid version %q", v)
	}
	if err := next.CheckForm(); err != nil {
		return err
	}
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var current int64
		var oldBody string
		if err := scanned(tx.QueryRowContext(ctx, "SELECT version, body FROM registry").Scan(&current, &oldBody)); err != nil {
			return err
		}
		if current != version {
			return coord.ErrConflict
		}
		old, err := decode(oldBody)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE registry SET version = version + 1, body = ?", string(body)); err != nil {
			return err
		}
		for _, t := range next.Txs {
			prev, known := old.Find(t.ID)
			if known && reflect.DeepEqual(prev, t) {
				continue
			}
			if err := record(ctx, tx, t, !known || !reflect.DeepEqual(prev.Claims, t.Claims)); err != nil {
				return fmt.Errorf("record transaction %s: %w", t.ID, err)
			}
		}
		return nil
	})
}

// record updates the history tables for one transaction.
func record(ctx context.Context, tx *sql.Tx, t registry.Tx, claims bool) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO transactions (
			id, kind, status, epoch, actor_kind, actor, pr_ref, base_sha, head_sha, lineage,
			base_serial, snapshot_seq, committed_seq, released_seq, plan_digest, engine,
			reverts, created_at, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (id) DO UPDATE SET
			status = excluded.status, epoch = excluded.epoch, base_sha = excluded.base_sha,
			head_sha = excluded.head_sha, lineage = excluded.lineage, base_serial = excluded.base_serial,
			snapshot_seq = excluded.snapshot_seq, committed_seq = excluded.committed_seq,
			released_seq = excluded.released_seq, plan_digest = excluded.plan_digest,
			kind = excluded.kind, actor_kind = excluded.actor_kind, actor = excluded.actor,
			pr_ref = excluded.pr_ref, reverts = excluded.reverts,
			engine = excluded.engine, updated_at = excluded.updated_at`,
		t.ID, t.Kind, t.Status, t.Epoch, t.Actor.Kind, t.Actor.Name, orNull(t.PRRef), t.BaseSHA, t.HeadSHA, t.Lineage,
		t.BaseSerial, t.SnapshotSeq, orNull(t.CommittedSeq), orNull(t.ReleasedSeq), t.PlanDigest, t.Engine,
		orNull(t.Reverts), stamp(t.CreatedAt), stamp(t.UpdatedAt))
	if err != nil || !claims {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tx_keys WHERE tx_id = ?", t.ID); err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO tx_keys (tx_id, key, mode, changed, reason) VALUES (?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, c := range t.Claims {
		changed, err := json.Marshal(append([]string{}, c.Changed...))
		if err != nil {
			return err
		}
		if _, err := insert.ExecContext(ctx, t.ID, string(c.Key), string(c.Mode), string(changed), c.Reason); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) Heartbeat(ctx context.Context, txID string, epoch int64, until time.Time) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var previous sql.NullString
		err := scanned(tx.QueryRowContext(ctx, `
			SELECT l.until FROM transactions t LEFT JOIN leases l ON l.tx_id = t.id AND l.epoch = t.epoch
			WHERE t.id = ? AND t.epoch = ? AND t.status IN ('RESERVED','APPLYING','APPLIED')`,
			txID, epoch).Scan(&previous))
		if errors.Is(err, sql.ErrNoRows) {
			return coord.ErrStaleEpoch
		}
		if err != nil {
			return err
		}
		if previous.Valid {
			p, err := time.Parse(time.RFC3339Nano, previous.String)
			if err != nil {
				return err
			}
			if !until.After(p) {
				return nil
			}
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO leases (tx_id, epoch, until) VALUES (?,?,?)
			ON CONFLICT (tx_id) DO UPDATE SET epoch = excluded.epoch, until = excluded.until`,
			txID, epoch, stamp(until))
		return err
	})
}

func (s *store) DigestKey(ctx context.Context) ([]byte, error) {
	var key []byte
	if s.readOnly {
		// A log has no key if older versions only listed or landed with it.
		err := scanned(s.db.QueryRowContext(ctx, digestKey).Scan(&key))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("create the digest key: %w", coord.ErrReadOnly)
		}
		return key, err
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := ensureDigestKey(ctx, tx); err != nil {
			return err
		}
		return scanned(tx.QueryRowContext(ctx, digestKey).Scan(&key))
	})
	return key, err
}

const digestKey = "SELECT value FROM secrets WHERE name = 'digest_key'"

func (s *store) AppendEvent(ctx context.Context, txID string, e coord.Event) error {
	if err := registry.CheckIDs(txID); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO tx_events (tx_id, n, at, type, address, action, id_key, id_value)
			SELECT ?, coalesce(max(n), 0) + 1, ?, ?, ?, ?, ?, ? FROM tx_events WHERE tx_id = ?`,
			txID, stamp(e.At), e.Type, orNull(e.Address), orNull(e.Action), orNull(e.IDKey), orNull(e.IDValue), txID)
		return err
	})
}

func (s *store) Events(ctx context.Context, txID string) ([]coord.Event, error) {
	journal, err := s.Journal(ctx, txID)
	if err != nil || len(journal) == 0 {
		return nil, err
	}
	events := make([]coord.Event, len(journal))
	for i, e := range journal {
		events[i] = e.Event
	}
	return events, nil
}

func (s *store) Journal(ctx context.Context, txID string) ([]coord.Numbered, error) {
	if err := s.needs(3, "the action of an event in the journal"); err != nil {
		return nil, err
	}
	if !registry.ValidID(txID) {
		return nil, nil // nothing was recorded for what is no ID
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT n, at, type, coalesce(address, ''), coalesce(action, ''), coalesce(id_key, ''), coalesce(id_value, '')
		FROM tx_events WHERE tx_id = ? ORDER BY n`, txID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []coord.Numbered
	for rows.Next() {
		var e coord.Numbered
		var at string
		if err := scanned(rows.Scan(&e.N, &at, &e.Type, &e.Address, &e.Action, &e.IDKey, &e.IDValue)); err != nil {
			return nil, err
		}
		if e.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, fmt.Errorf("%w: event %d of transaction %s: %w", coord.ErrDamaged, e.N, txID, err)
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *store) RecordWrites(ctx context.Context, txID string, epoch int64, writes []coord.Write) error {
	if err := coord.CheckWrites(writes); err != nil {
		return fmt.Errorf("record the writes of transaction %s: %w", txID, err)
	}
	if err := registry.CheckIDs(txID); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		// The epoch is compared in the transaction that writes, so a take-over
		// cannot get in between. The row outlives the registry's memory of the
		// transaction, and keeps its last epoch.
		var current int64
		err := scanned(tx.QueryRowContext(ctx, "SELECT epoch FROM transactions WHERE id = ?", txID).Scan(&current))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("transaction %s is not known", txID)
		}
		if err != nil {
			return err
		}
		if current != epoch {
			return fmt.Errorf("record the writes of transaction %s, which has epoch %d, at epoch %d: %w", txID, current, epoch, coord.ErrStaleEpoch)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM tx_writes WHERE tx_id = ?", txID); err != nil {
			return err
		}
		insert, err := tx.PrepareContext(ctx, `
			INSERT INTO tx_writes (tx_id, address, action, before_digest, after_digest, changed_paths, rollback_class, outcome)
			VALUES (?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer insert.Close()
		for _, w := range writes {
			paths, err := json.Marshal(append([]string{}, w.ChangedPaths...))
			if err != nil {
				return err
			}
			if _, err := insert.ExecContext(ctx, txID, w.Address, w.Action, orNull(w.BeforeDigest), orNull(w.AfterDigest),
				string(paths), w.RollbackClass, orNull(w.Outcome)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *store) Writes(ctx context.Context, txID string) ([]coord.Write, error) {
	if !registry.ValidID(txID) {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT address, action, coalesce(before_digest, ''), coalesce(after_digest, ''), changed_paths, rollback_class, coalesce(outcome, '')
		FROM tx_writes WHERE tx_id = ? ORDER BY address`, txID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var writes []coord.Write
	for rows.Next() {
		var w coord.Write
		var paths string
		if err := scanned(rows.Scan(&w.Address, &w.Action, &w.BeforeDigest, &w.AfterDigest, &paths, &w.RollbackClass, &w.Outcome)); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(paths), &w.ChangedPaths); err != nil {
			return nil, errtext.Errorf("decode the changed paths of %s: %w", errtext.Name(w.Address), err)
		}
		if len(w.ChangedPaths) == 0 {
			w.ChangedPaths = nil
		}
		writes = append(writes, w)
	}
	return writes, rows.Err()
}

func (s *store) RecordVerification(ctx context.Context, v coord.Verification) error {
	if err := v.Check(); err != nil {
		return err
	}
	ids, err := json.Marshal(append([]string{}, v.Transactions...))
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO verifications (seq, serial, commit_sha, drifted, repaired, at,
				checked, config_differences, skipped, by_transaction, by_outside, by_unknown, transactions)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (seq) DO NOTHING`, v.Seq, v.Serial, v.CommitSHA, v.Drifted, v.Repaired, stamp(v.At),
			v.Checked, v.ConfigDifferences, v.Skipped, v.ByTransaction, v.ByOutside, v.ByUnknown, string(ids))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 1 {
			return err
		}
		rows, err := tx.QueryContext(ctx, verifications+" WHERE seq = ?", v.Seq)
		if err != nil {
			return err
		}
		old, err := scanVerifications(rows)
		if err != nil {
			return err
		}
		if len(old) != 1 || !old[0].Same(v) {
			return fmt.Errorf("position %d has another verification already", v.Seq)
		}
		return nil
	})
}

const verifications = `SELECT seq, serial, commit_sha, drifted, repaired, at,
	checked, config_differences, skipped, by_transaction, by_outside, by_unknown, transactions FROM verifications`

func (s *store) Verifications(ctx context.Context) ([]coord.Verification, error) {
	if err := s.needs(4, "the counts of a verification"); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, verifications+" ORDER BY seq")
	if err != nil {
		return nil, err
	}
	return scanVerifications(rows)
}

func scanVerifications(rows *sql.Rows) ([]coord.Verification, error) {
	defer rows.Close()
	var out []coord.Verification
	var damaged error // the first one: the others are returned with it
	for rows.Next() {
		var v coord.Verification
		var at, ids string
		err := scanned(rows.Scan(&v.Seq, &v.Serial, &v.CommitSHA, &v.Drifted, &v.Repaired, &at,
			&v.Checked, &v.ConfigDifferences, &v.Skipped, &v.ByTransaction, &v.ByOutside, &v.ByUnknown, &ids))
		if err == nil {
			v.At, err = time.Parse(time.RFC3339Nano, at)
		}
		if err == nil {
			err = json.Unmarshal([]byte(ids), &v.Transactions)
		}
		if err == nil {
			err = registry.CheckIDs(v.Transactions...)
		}
		if err != nil {
			if damaged == nil {
				damaged = fmt.Errorf("%w: decode the verification of position %d: %w", coord.ErrDamaged, v.Seq, err)
			}
			continue
		}
		if len(v.Transactions) == 0 {
			v.Transactions = nil
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, damaged
}

const attempts = `SELECT id, tx_id, kind, actor_kind, began_at, ended_at, outcome,
	queued_ns, replans, planning_ns, applying_ns, claims, writes FROM attempts`

func (s *store) RecordAttempt(ctx context.Context, a coord.Attempt) error {
	if err := a.Check(); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO attempts (id, tx_id, kind, actor_kind, began_at, ended_at, outcome,
				queued_ns, replans, planning_ns, applying_ns, claims, writes)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (id) DO NOTHING`, a.ID, a.TxID, a.Kind, a.ActorKind, stamp(a.BeganAt), stamp(a.EndedAt), a.Outcome,
			int64(a.Queued), a.Replans, int64(a.Planning), int64(a.Applying), a.Claims, a.Writes)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 1 {
			return err
		}
		rows, err := tx.QueryContext(ctx, attempts+" WHERE id = ?", a.ID)
		if err != nil {
			return err
		}
		old, err := scanAttempts(rows)
		if err != nil {
			return err
		}
		if len(old) != 1 || !old[0].Same(a) {
			return fmt.Errorf("the ID %s has another attempt already", a.ID)
		}
		return nil
	})
}

func (s *store) Attempts(ctx context.Context, since time.Time) ([]coord.Attempt, error) {
	if err := s.needs(5, "the record of how each run ended"); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, attempts+" WHERE id >= ? ORDER BY id", coord.IDTime(since))
	if err != nil {
		return nil, err
	}
	return scanAttempts(rows)
}

func scanAttempts(rows *sql.Rows) ([]coord.Attempt, error) {
	defer rows.Close()
	var out []coord.Attempt
	var damaged error
	for rows.Next() {
		var a coord.Attempt
		var began, ended string
		err := scanned(rows.Scan(&a.ID, &a.TxID, &a.Kind, &a.ActorKind, &began, &ended, &a.Outcome,
			&a.Queued, &a.Replans, &a.Planning, &a.Applying, &a.Claims, &a.Writes))
		if err == nil {
			a.BeganAt, err = time.Parse(time.RFC3339Nano, began)
		}
		if err == nil {
			a.EndedAt, err = time.Parse(time.RFC3339Nano, ended)
		}
		if err == nil {
			err = registry.CheckIDs(a.ID, a.TxID)
		}
		if err != nil {
			if damaged == nil {
				damaged = errtext.Errorf("%w: decode the attempt %s: %w", coord.ErrDamaged, idText(a.ID), err)
			}
			continue
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, damaged
}

// transactions selects from the history tables: they have every transaction,
// with its claims as it reserved them last, written in the same step as each
// change of the registry. The claims are part of the statement, so that they
// belong to the row they come with.
const transactions = `SELECT id, kind, status, epoch, actor_kind, actor, coalesce(pr_ref, ''), base_sha, head_sha, lineage,
	base_serial, snapshot_seq, coalesce(committed_seq, 0), coalesce(released_seq, 0), plan_digest, engine,
	coalesce(reverts, ''), created_at, updated_at, (
		SELECT json_group_array(json_object('key', key, 'mode', mode, 'changed', json(changed), 'reason', reason) ORDER BY k.rowid)
		FROM tx_keys k WHERE k.tx_id = transactions.id
	) FROM transactions`

func (s *store) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	// The texts of times have the same length up to the second only, so that
	// is what they are compared by here. The rest is compared below.
	rows, err := s.db.QueryContext(ctx, transactions+" WHERE substr(updated_at, 1, 19) >= ? ORDER BY id", since.UTC().Format("2006-01-02T15:04:05"))
	if err != nil {
		return nil, err
	}
	all, err := scanTransactions(rows)
	return slices.DeleteFunc(all, func(t registry.Tx) bool { return t.UpdatedAt.Before(since) }), err
}

func (s *store) Transaction(ctx context.Context, txID string) (registry.Tx, error) {
	if !registry.ValidID(txID) {
		return registry.Tx{}, fmt.Errorf("transaction %q: %w", txID, registry.ErrNotFound)
	}
	rows, err := s.db.QueryContext(ctx, transactions+" WHERE id = ?", txID)
	if err != nil {
		return registry.Tx{}, err
	}
	found, err := scanTransactions(rows)
	if err == nil && len(found) == 0 {
		err = fmt.Errorf("transaction %s: %w", txID, registry.ErrNotFound)
	}
	if err != nil {
		return registry.Tx{}, err
	}
	return found[0], nil
}

// scanTransactions returns the transactions that can be decoded, and
// coord.ErrDamaged with them if there are others.
func scanTransactions(rows *sql.Rows) ([]registry.Tx, error) {
	defer rows.Close()
	var out []registry.Tx
	var damaged error
	for rows.Next() {
		var t registry.Tx
		var created, updated, claims string
		err := scanned(rows.Scan(&t.ID, &t.Kind, &t.Status, &t.Epoch, &t.Actor.Kind, &t.Actor.Name, &t.PRRef, &t.BaseSHA, &t.HeadSHA, &t.Lineage,
			&t.BaseSerial, &t.SnapshotSeq, &t.CommittedSeq, &t.ReleasedSeq, &t.PlanDigest, &t.Engine,
			&t.Reverts, &created, &updated, &claims))
		if err == nil {
			t.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		}
		if err == nil {
			t.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
		}
		if err == nil {
			err = json.Unmarshal([]byte(claims), &t.Claims)
		}
		if err == nil {
			err = t.CheckForm()
		}
		if err != nil {
			if damaged == nil {
				damaged = errtext.Errorf("%w: decode transaction %s: %w", coord.ErrDamaged, idText(t.ID), err)
			}
			continue
		}
		for i, c := range t.Claims {
			if len(c.Changed) == 0 {
				t.Claims[i].Changed = nil // as the registry has it
			}
		}
		out = append(out, coord.History(t))
	}
	if err := rows.Err(); err != nil {
		return nil, err // the list is not whole for another reason
	}
	return out, damaged
}

// scanned is the error of reading a row. That of a value which does not fit
// into its column has the value.
func scanned(err error) error {
	var code interface{ Code() int }
	if err == nil || errors.As(err, &code) || errors.Is(err, sql.ErrNoRows) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errtext.Hide("a row of the log has a value of another type than its column", err)
}

// idText is an ID in an error: one that has not the form is for the log.
func idText(id string) errtext.Text {
	if registry.ValidID(id) {
		return errtext.Own(id)
	}
	return errtext.Name(id)
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// orNull stores a zero value as NULL.
func orNull[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}
