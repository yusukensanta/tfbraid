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
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // pure Go, so the binary stays static

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

//go:embed schema.sql
var schema string

// schemaVersion is stored in PRAGMA user_version.
const schemaVersion = 4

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
}

type store struct{ db *sql.DB }

var _ coord.Coordinator = (*store)(nil)

// Open opens the log at path and creates it if needed. The file must be on a
// local disk: SQLite locking is not reliable on network file systems.
func Open(ctx context.Context, path string) (coord.Coordinator, error) {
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
	dsn := "file:" + url.PathEscape(filepath.ToSlash(path)) + "?" + q.Encode()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &store{db}
	if err := s.init(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("open %s: %w", path, err), db.Close())
	}
	return s, nil
}

func (s *store) init(ctx context.Context) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var version, tables int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&tables); err != nil {
			return err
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
			return nil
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
		_, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
		return err
	})
}

func (s *store) Close() error { return s.db.Close() }

func (s *store) write(ctx context.Context, f func(*sql.Tx) error) error {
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
	if reg.Version != registry.FormatVersion {
		return reg, fmt.Errorf("registry format %d is not supported by this tfbraid", reg.Version)
	}
	return reg, nil
}

func (s *store) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	// One statement, so that the registry and the leases belong together.
	var version int64
	var body, leasesJSON string
	err := s.db.QueryRowContext(ctx, `
		SELECT version, body, (
			SELECT json_group_object(tx_id, json_object('epoch', epoch, 'until', until)) FROM leases
		) FROM registry`).Scan(&version, &body, &leasesJSON)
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
	body, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var current int64
		var oldBody string
		if err := tx.QueryRowContext(ctx, "SELECT version, body FROM registry").Scan(&current, &oldBody); err != nil {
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
		err := tx.QueryRowContext(ctx, `
			SELECT l.until FROM transactions t LEFT JOIN leases l ON l.tx_id = t.id AND l.epoch = t.epoch
			WHERE t.id = ? AND t.epoch = ? AND t.status IN ('RESERVED','APPLYING','APPLIED')`,
			txID, epoch).Scan(&previous)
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
	fresh := make([]byte, 32)
	rand.Read(fresh)
	var key []byte
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO secrets VALUES ('digest_key', ?)", fresh); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT value FROM secrets WHERE name = 'digest_key'").Scan(&key)
	})
	return key, err
}

func (s *store) AppendEvent(ctx context.Context, txID string, e coord.Event) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO tx_events (tx_id, n, at, type, address, action, id_key, id_value)
			SELECT ?, coalesce(max(n), 0) + 1, ?, ?, ?, ?, ?, ? FROM tx_events WHERE tx_id = ?`,
			txID, stamp(e.At), e.Type, orNull(e.Address), orNull(e.Action), orNull(e.IDKey), orNull(e.IDValue), txID)
		return err
	})
}

func (s *store) Events(ctx context.Context, txID string) ([]coord.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT at, type, coalesce(address, ''), coalesce(action, ''), coalesce(id_key, ''), coalesce(id_value, '')
		FROM tx_events WHERE tx_id = ? ORDER BY n`, txID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []coord.Event
	for rows.Next() {
		var e coord.Event
		var at string
		if err := rows.Scan(&at, &e.Type, &e.Address, &e.Action, &e.IDKey, &e.IDValue); err != nil {
			return nil, err
		}
		if e.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

func (s *store) RecordWrites(ctx context.Context, txID string, epoch int64, writes []coord.Write) error {
	if err := coord.CheckWrites(writes); err != nil {
		return fmt.Errorf("record the writes of transaction %s: %w", txID, err)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		// The epoch is compared in the transaction that writes, so a take-over
		// cannot get in between. The row outlives the registry's memory of the
		// transaction, and keeps its last epoch.
		var current int64
		err := tx.QueryRowContext(ctx, "SELECT epoch FROM transactions WHERE id = ?", txID).Scan(&current)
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
		if err := rows.Scan(&w.Address, &w.Action, &w.BeforeDigest, &w.AfterDigest, &paths, &w.RollbackClass, &w.Outcome); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(paths), &w.ChangedPaths); err != nil {
			return nil, fmt.Errorf("decode the changed paths of %s: %w", w.Address, err)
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
	rows, err := s.db.QueryContext(ctx, verifications+" ORDER BY seq")
	if err != nil {
		return nil, err
	}
	return scanVerifications(rows)
}

func scanVerifications(rows *sql.Rows) ([]coord.Verification, error) {
	defer rows.Close()
	var out []coord.Verification
	for rows.Next() {
		var v coord.Verification
		var at, ids string
		err := rows.Scan(&v.Seq, &v.Serial, &v.CommitSHA, &v.Drifted, &v.Repaired, &at,
			&v.Checked, &v.ConfigDifferences, &v.Skipped, &v.ByTransaction, &v.ByOutside, &v.ByUnknown, &ids)
		if err == nil {
			v.At, err = time.Parse(time.RFC3339Nano, at)
		}
		if err == nil {
			err = json.Unmarshal([]byte(ids), &v.Transactions)
		}
		if err != nil {
			return nil, fmt.Errorf("decode the verification of position %d: %w", v.Seq, err)
		}
		if len(v.Transactions) == 0 {
			v.Transactions = nil
		}
		out = append(out, v)
	}
	return out, rows.Err()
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
