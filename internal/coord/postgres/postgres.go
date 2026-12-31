// Package postgres is a coordinator in a Postgres database, for many applies
// at the same time and for teams without object storage (DESIGN.md 13.6, ADR
// 0016). Processes connect to the database themselves: there is no server of
// tfbraid.
//
// Every statement has its arguments apart from its text. The one name that
// is written into a statement is that of the schema, when it is created, and
// Parse allows nothing in it but lower-case letters, digits, and '_'.
package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Schema is the file that makes the tables, for the owner of a schema whose
// other roles may not (docs/usage/coordinator.md).
//
//go:embed schema.sql
var Schema string

// schemaVersion is the value of schema_version in the table meta.
const schemaVersion = 1

// keptSwaps is how many rows registry_swaps keeps. A test has fewer.
var keptSwaps int64 = 1024

// How long one call may take, with the connection that it may need first; and
// how long a swap whose commit was not answered waits for the lock of the
// registry when it looks for what became of it: longer than the server lets
// the session of the swap stand (idleInTransaction). Connecting comes before
// that wait, and has its own time. Tests shorten them.
var (
	callTimeout   = time.Minute
	settleTimeout = 45 * time.Second
)

// endTimeout is for what ends a connection that is no longer needed.
const endTimeout = 5 * time.Second

// store is a log that is open.
type store struct {
	at       Address
	cfg      *pgx.ConnConfig
	db       *sql.DB
	readOnly bool
}

var _ coord.Coordinator = (*store)(nil)

func connect(at Address, readOnly bool) (*store, error) {
	cfg, err := at.config(readOnly)
	if err != nil {
		return nil, err
	}
	db := stdlib.OpenDB(*cfg)
	// A process renews leases, appends events, and swaps at the same time,
	// and no more than that.
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(time.Minute)
	return &store{at: at, cfg: cfg, db: db, readOnly: readOnly}, nil
}

// Open opens the log at an address to write. Where the schema has no tables
// of tfbraid, it makes them, and the schema too if there is none: the role
// then needs the right to create in the schema, or in the database. A role
// with the least rights opens what the owner of the schema has made with
// Schema.
func Open(ctx context.Context, at Address) (coord.Coordinator, error) {
	s, err := connect(at, false)
	if err != nil {
		return nil, err
	}
	if err := s.init(ctx); err != nil {
		return nil, errors.Join(err, s.db.Close())
	}
	return s, nil
}

// OpenReadOnly opens the log for a command that only reads (DESIGN.md 13.6).
// The server refuses every write of its sessions, and every call that would
// write returns coord.ErrReadOnly.
//
// Where nothing was ever recorded, because the schema or its tables are not
// there or because nothing but a key for digests is in them, the error is
// coord.ErrNoLog. The coordinator is returned with that error all the same,
// for a command that goes on without a log. It reads as empty until another
// process records something, and has that from then on.
func OpenReadOnly(ctx context.Context, at Address) (coord.Coordinator, error) {
	s, err := connect(at, true)
	if err != nil {
		return nil, err
	}
	r := &reader{log: s}
	if _, err := r.now(ctx); err != nil {
		return nil, errors.Join(err, s.db.Close())
	}
	used := r.found
	if used {
		used, err = s.used(ctx)
		if err != nil {
			return nil, errors.Join(err, s.db.Close())
		}
	}
	if !used {
		return r, errtext.Errorf("open %s: %w", errtext.Plain("postgres://"+at.String()), coord.ErrNoLog)
	}
	return r, nil
}

// OpenForPlan is OpenReadOnly with the one write that a plan is allowed
// (DESIGN.md 13.6): the key for digests, without which there is nothing to
// approve before something was applied. Where the schema has no tables, the
// plan makes them to hold the key, and made says that this call made them.
// It does so only in a schema that is there and that its role owns: whoever
// makes tables owns them, and tables that the role of a plan owns are tables
// that the least trusted job can rewrite, and that the other roles have no
// rights on. So that is for the setup in which one role does everything. A
// plan never makes the schema.
//
// Where the role does not own the schema, may not insert the key, or the
// server only reads, as a standby does, the plan goes on with what
// OpenReadOnly returns, and DigestKey says that there is no key.
func OpenForPlan(ctx context.Context, at Address) (c coord.Coordinator, made bool, err error) {
	c, err = OpenReadOnly(ctx, at)
	if err != nil && !errors.Is(err, coord.ErrNoLog) {
		return nil, false, err
	}
	r := c.(*reader)
	if _, keyErr := c.DigestKey(ctx); keyErr == nil {
		return c, false, err
	} else if !errors.Is(keyErr, coord.ErrReadOnly) {
		return nil, false, errors.Join(keyErr, c.Close())
	}
	// A server in recovery takes no transaction that writes, and says so
	// with a code that means many things.
	if standby, askErr := r.log.inRecovery(ctx); askErr != nil {
		return nil, false, errors.Join(askErr, c.Close())
	} else if standby {
		return c, false, err
	}
	if !r.found {
		var writeErr error
		switch made, writeErr = r.log.create(ctx, true); {
		case errors.Is(writeErr, errNotOwner), mayNot(writeErr):
			return c, false, err
		case writeErr != nil:
			return nil, false, errors.Join(writeErr, c.Close())
		}
	}
	if writeErr := r.log.makeKey(ctx); writeErr != nil && !mayNot(writeErr) {
		return nil, false, errors.Join(writeErr, c.Close())
	}
	// Look again: another process may have recorded something meanwhile.
	if _, err := r.now(ctx); err != nil {
		return nil, false, errors.Join(err, c.Close())
	}
	if used, usedErr := r.log.used(ctx); usedErr != nil && r.found {
		return nil, false, errors.Join(usedErr, c.Close())
	} else if used {
		err = nil
	}
	return c, made, err
}

// mayNot reports whether the server refused a write because of who asks or
// of what the server is: a right that is missing, a session or a server that
// only reads, or a server in recovery, which does not let a transaction be
// set to write (0A000 is its answer to that statement).
func mayNot(err error) bool {
	switch state(err) {
	case "42501", "25006", "0A000":
		return true
	}
	return false
}

// errNotOwner is why a plan made no tables.
var errNotOwner = errors.New("the schema is not there, or the role of this plan does not own it")

// inRecovery reports whether the server is a standby, or is recovering.
func (s *store) inRecovery(ctx context.Context) (bool, error) {
	read, cancel := s.read(ctx, "open the log in Postgres")
	defer cancel()
	var yes bool
	err := read.one([]any{&yes}, "SELECT pg_is_in_recovery()")
	return yes, err
}

// session runs statements for one call, on the pool or in a transaction, and
// says for every error what the call was doing.
type session struct {
	ctx    context.Context
	what   string
	schema string
	on     interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

// exec returns how many rows a statement changed.
func (s session) exec(query string, args ...any) (int64, error) {
	res, err := s.on.ExecContext(s.ctx, query, args...)
	if err != nil {
		return 0, failed(s.what, err)
	}
	n, err := res.RowsAffected()
	return n, failed(s.what, err)
}

// one reads the one row of a query into dest. Without a row, the error is
// sql.ErrNoRows as it is.
func (s session) one(dest []any, query string, args ...any) error {
	err := s.on.QueryRowContext(s.ctx, query, args...).Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return failed(s.what, err)
}

// each calls row for every row of a query. An error of row ends it, and is
// returned as it is.
func (s session) each(row func(scan func(...any) error) error, query string, args ...any) error {
	rows, err := s.on.QueryContext(s.ctx, query, args...)
	if err != nil {
		return failed(s.what, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(func(dest ...any) error { return failed(s.what, rows.Scan(dest...)) }); err != nil {
			return err
		}
	}
	return failed(s.what, rows.Err())
}

// read is a session for a call that only reads, and the function that ends it.
func (s *store) read(ctx context.Context, what string) (session, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	return session{ctx: ctx, what: what, schema: s.at.Schema, on: s.db}, cancel
}

// beforeCommit and afterCommit are for a test that cuts the connection around
// the commit of a transaction.
var beforeCommit, afterCommit = func(what string) {}, func(what string) {}

// write runs f in one database transaction, at the isolation level READ
// COMMITTED whatever the default of the server is: every statement sees what
// was committed before it began, and a statement that waited for a lock sees
// the row as the holder of the lock left it. The statements of this package
// count on both (ADR 0016).
//
// An error of f, and of anything before the commit was sent, means that
// nothing was stored. An error of the commit is in doubt: it wraps ErrInDoubt.
func (s *store) write(ctx context.Context, what string, f func(session) error) error {
	if s.readOnly {
		return coord.ErrReadOnly
	}
	return s.transaction(ctx, what, f)
}

func (s *store) transaction(ctx context.Context, what string, f func(session) error) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return failed(what, err)
	}
	defer tx.Rollback() // no effect after Commit
	if err := f(session{ctx: ctx, what: what, schema: s.at.Schema, on: tx}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return failed(what, err) // before anything of the commit was sent
	}
	beforeCommit(what)
	err = tx.Commit()
	afterCommit(what)
	if err != nil {
		return &failure{what: what, err: &unanswered{err}}
	}
	return nil
}

// version reads which schema the tables have. found is false where there is
// no table meta in the schema, or no schema.
func version(s session) (v int64, found bool, err error) {
	// Asked of the catalog, and not by the name alone: a session that began
	// before the schema was made would not find it by its search path until
	// its next transaction.
	if err := s.one([]any{&found}, `SELECT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = 'meta' AND c.relkind = 'r')`, s.schema); err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, nil
	}
	err = s.one([]any{&v}, "SELECT value FROM meta WHERE name = 'schema_version'")
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, true, errors.New("the schema has a table meta that is not of tfbraid: give tfbraid a schema of its own")
	case err != nil:
		return 0, true, err
	case v > schemaVersion:
		return v, true, fmt.Errorf("the log has schema version %d, and this tfbraid knows version %d: a newer tfbraid wrote it. Use that version", v, schemaVersion)
	case v != schemaVersion:
		return v, true, fmt.Errorf("schema version %d is not supported by this tfbraid", v)
	}
	return v, true, nil
}

// init makes the tables if there are none, and what every log has that was
// opened to write: the row of the registry and the key for digests.
func (s *store) init(ctx context.Context) error {
	const what = "open the log in Postgres"
	read, cancel := s.read(ctx, what)
	_, found, err := version(read)
	cancel()
	if err != nil {
		return err
	}
	if !found {
		if _, err := s.create(ctx, false); err != nil {
			return err
		}
	}
	body, err := json.Marshal(registry.New())
	if err != nil {
		return err
	}
	return s.write(ctx, what, func(tx session) error {
		if _, err := tx.exec("INSERT INTO registry (id, version, body) VALUES (1, 1, $1) ON CONFLICT (id) DO NOTHING", string(body)); err != nil {
			return err
		}
		return ensureDigestKey(tx)
	})
}

// create makes the schema, if there is none, and the tables. Processes that
// start together do it one after the other, and all but the first find it
// done. For a plan it makes the tables only, and only in a schema that the
// role of the session owns; else the error is errNotOwner.
func (s *store) create(ctx context.Context, plan bool) (made bool, err error) {
	const what = "make the tables of the log in Postgres"
	err = s.transaction(ctx, what, func(tx session) error {
		// Also for a plan, whose session only reads otherwise.
		if _, err := tx.exec("SET TRANSACTION READ WRITE"); err != nil {
			return err
		}
		if _, err := tx.exec("SELECT pg_advisory_xact_lock($1)", s.at.lockKey()); err != nil {
			return err
		}
		if _, found, err := version(tx); err != nil || found {
			return err
		}
		var there bool
		if err := tx.one([]any{&there}, "SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", s.at.Schema); err != nil {
			return err
		}
		if plan {
			var owns bool
			err := tx.one([]any{&owns}, "SELECT pg_catalog.pg_get_userbyid(nspowner) = current_user FROM pg_namespace WHERE nspname = $1", s.at.Schema)
			if errors.Is(err, sql.ErrNoRows) || err == nil && !owns {
				return errNotOwner
			} else if err != nil {
				return err
			}
		} else if !there {
			if _, err := tx.exec(s.at.fmt("CREATE SCHEMA %s")); err != nil {
				return err
			}
		}
		// The file has several statements and no argument: the driver sends
		// it as it is.
		_, err := tx.exec(Schema)
		made = err == nil
		return err
	})
	if state(err) == "42501" {
		return false, fmt.Errorf("%w. The schema has no tables of tfbraid, and the role of this command may not make them: "+
			"its owner makes them once, with schema.sql (docs/usage/coordinator.md, \"A coordinator in Postgres\")", err)
	}
	return made && err == nil, err
}

// used reports whether anything was ever recorded in the log: as in SQLite, a
// swap, a verification, or an attempt. None of these goes back.
func (s *store) used(ctx context.Context) (bool, error) {
	read, cancel := s.read(ctx, "read the log in Postgres")
	defer cancel()
	var yes bool
	err := read.one([]any{&yes}, `SELECT coalesce((SELECT version FROM registry WHERE id = 1), 1) <> 1
		OR EXISTS (SELECT 1 FROM verifications) OR EXISTS (SELECT 1 FROM attempts)`)
	return yes, err
}

// ensureDigestKey creates the key for digests if the log has none. Of
// processes that do so together, one inserts and the others wait for it.
func ensureDigestKey(tx session) error {
	fresh := make([]byte, 32)
	rand.Read(fresh)
	_, err := tx.exec("INSERT INTO secrets (name, value) VALUES ('digest_key', $1) ON CONFLICT (name) DO NOTHING", fresh)
	return err
}

// makeKey is the write of a plan: in a session that only reads, one
// transaction that may write.
func (s *store) makeKey(ctx context.Context) error {
	return s.transaction(ctx, "create the key for digests", func(tx session) error {
		if _, err := tx.exec("SET TRANSACTION READ WRITE"); err != nil {
			return err
		}
		return ensureDigestKey(tx)
	})
}

func (s *store) Close() error { return s.db.Close() }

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
	read, cancel := s.read(ctx, "load the registry")
	defer cancel()
	// One statement, so that the registry and the leases belong together.
	var version int64
	var body, leasesJSON string
	err := read.one([]any{&version, &body, &leasesJSON}, `
		SELECT version, body, (
			SELECT coalesce(json_object_agg(tx_id, json_build_object('epoch', epoch, 'until', "until")), '{}')::text FROM leases
			WHERE tx_id IN (SELECT id FROM transactions WHERE released_seq IS NULL)
		) FROM registry WHERE id = 1`)
	if errors.Is(err, sql.ErrNoRows) {
		if s.readOnly {
			// The owner made the tables, and nothing wrote to them yet.
			return registry.New(), "", nil
		}
		return registry.Registry{}, "", errors.New("the table registry has no row: it was deleted")
	}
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
	if s.readOnly {
		return coord.ErrReadOnly
	}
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
	id := rand.Text()
	const what = "store the registry"
	err = s.write(ctx, what, func(tx session) error {
		// The lock on the one row puts all swaps in a line. Whoever waited
		// for it reads the row as the swap before left it.
		var current int64
		var oldBody string
		if err := tx.one([]any{&current, &oldBody}, "SELECT version, body FROM registry WHERE id = 1 FOR UPDATE"); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("the table registry has no row: it was deleted")
			}
			return err
		}
		if current != version {
			return coord.ErrConflict
		}
		old, err := decode(oldBody)
		if err != nil {
			return err
		}
		n, err := tx.exec("UPDATE registry SET version = $1, body = $2 WHERE id = 1 AND version = $3", version+1, string(body), version)
		if err != nil {
			return err
		}
		if n != 1 {
			return coord.ErrConflict // not reached while the lock is held
		}
		// The primary key refuses a version that was made already.
		if _, err := tx.exec("INSERT INTO registry_swaps (version, id) VALUES ($1, $2)", version+1, id); err != nil {
			return err
		}
		if _, err := tx.exec("DELETE FROM registry_swaps WHERE version <= $1", version+1-keptSwaps); err != nil {
			return err
		}
		for _, t := range next.Txs {
			prev, known := old.Find(t.ID)
			if known && reflect.DeepEqual(prev, t) {
				continue
			}
			if err := record(tx, t, !known || !reflect.DeepEqual(prev.Claims, t.Claims)); err != nil {
				return fmt.Errorf("record transaction %s: %w", t.ID, err)
			}
		}
		return nil
	})
	if errors.Is(err, ErrInDoubt) {
		return s.settle(ctx, version, id, err)
	}
	return err
}

// settle finds out what became of a swap whose commit was not answered, on a
// connection of its own, which it has ten seconds to make (connectTimeout).
// It then waits for the lock on the row of the registry for up to
// settleTimeout,
// which the transaction of the swap held: once it has the lock, that
// transaction has ended, one way or the other. The row that the swap
// inserted with its ID then tells which way.
//
// It returns nil if the swap was stored, coord.ErrConflict if another swap
// made the version instead, an error that does not wrap ErrInDoubt if the
// registry is still at the version that the swap began with, and doubt itself
// where it cannot tell: the server cannot be asked, or so many swaps followed
// that the row is gone.
func (s *store) settle(ctx context.Context, version int64, id string, doubt error) error {
	// Also for a command that was interrupted: it still records what it did.
	// The time is for connecting, for the wait, and for the few statements
	// around it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectTimeout+settleTimeout+endTimeout)
	defer cancel()
	ended := func(end func(context.Context) error) {
		ctx, cancel := context.WithTimeout(context.Background(), endTimeout)
		defer cancel()
		end(ctx)
	}
	unknown := func(err error) error {
		return fmt.Errorf("%w; and looking for what became of it failed: %w", doubt, err)
	}
	const what = "look for a swap whose answer did not come"
	conn, err := pgx.ConnectConfig(ctx, s.cfg)
	if err != nil {
		return unknown(failed(what, err))
	}
	defer ended(conn.Close)
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return unknown(failed(what, err))
	}
	defer ended(tx.Rollback) // it wrote nothing
	// The session of the swap can hold the lock for as long as the server
	// lets a transaction wait for its next statement, which is what a commit
	// that never arrived leaves behind. This waits for longer than that: so
	// for this transaction neither the wait for a lock nor the statement
	// that waits ends at the time that a session has otherwise.
	wait := strconv.FormatInt(settleTimeout.Milliseconds(), 10)
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true), set_config('statement_timeout', $1, true)", wait); err != nil {
		return unknown(failed(what, err))
	}
	var current int64
	if err := tx.QueryRow(ctx, "SELECT version FROM registry WHERE id = 1 FOR UPDATE").Scan(&current); err != nil {
		return unknown(failed(what, err))
	}
	if current == version {
		var commit *unanswered
		errors.As(doubt, &commit)
		return &failure{what: "store the registry: the commit did not arrive, and nothing was stored", err: commit.cause}
	}
	var by string
	err = tx.QueryRow(ctx, "SELECT id FROM registry_swaps WHERE version = $1", version+1).Scan(&by)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return unknown(fmt.Errorf("more than %d swaps followed", keptSwaps))
	case err != nil:
		return unknown(failed(what, err))
	case by == id:
		return nil
	}
	return coord.ErrConflict
}

// record updates the history tables for one transaction.
func record(tx session, t registry.Tx, claims bool) error {
	_, err := tx.exec(`
		INSERT INTO transactions (
			id, kind, status, epoch, actor_kind, actor, pr_ref, base_sha, head_sha, lineage,
			base_serial, snapshot_seq, committed_seq, released_seq, plan_digest, engine,
			reverts, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)
		ON CONFLICT (id) DO UPDATE SET
			status = excluded.status, epoch = excluded.epoch, base_sha = excluded.base_sha,
			head_sha = excluded.head_sha, lineage = excluded.lineage, base_serial = excluded.base_serial,
			snapshot_seq = excluded.snapshot_seq, committed_seq = excluded.committed_seq,
			released_seq = excluded.released_seq, plan_digest = excluded.plan_digest,
			kind = excluded.kind, actor_kind = excluded.actor_kind, actor = excluded.actor,
			pr_ref = excluded.pr_ref, reverts = excluded.reverts,
			engine = excluded.engine, updated_at = excluded.updated_at`,
		t.ID, string(t.Kind), string(t.Status), t.Epoch, string(t.Actor.Kind), t.Actor.Name, orNull(t.PRRef), t.BaseSHA, t.HeadSHA, t.Lineage,
		t.BaseSerial, t.SnapshotSeq, orNull(t.CommittedSeq), orNull(t.ReleasedSeq), t.PlanDigest, t.Engine,
		orNull(t.Reverts), stamp(t.CreatedAt), stamp(t.UpdatedAt))
	if err != nil || !claims {
		return err
	}
	if _, err := tx.exec("DELETE FROM tx_keys WHERE tx_id = $1", t.ID); err != nil {
		return err
	}
	for i, c := range t.Claims {
		changed, err := json.Marshal(append([]string{}, c.Changed...))
		if err != nil {
			return err
		}
		if _, err := tx.exec("INSERT INTO tx_keys (tx_id, n, key, mode, changed, reason) VALUES ($1,$2,$3,$4,$5,$6)",
			t.ID, i, string(c.Key), string(c.Mode), string(changed), c.Reason); err != nil {
			return err
		}
	}
	return nil
}

// held locks the row of a transaction in the history for the rest of the
// database transaction, and returns its epoch: sql.ErrNoRows if the history
// does not have it. What is compared with the row and written under the lock
// is one step: a swap that changes the transaction, such as a take-over,
// waits for it, and so does every other call that writes for the transaction.
// Nothing here ever locks a second row of the table, and a swap, which may,
// holds the row of the registry: so no two of them wait for each other.
func held(tx session, txID string) (epoch int64, status string, err error) {
	err = tx.one([]any{&epoch, &status}, "SELECT epoch, status FROM transactions WHERE id = $1 FOR NO KEY UPDATE", txID)
	return epoch, status, err
}

func (s *store) Heartbeat(ctx context.Context, txID string, epoch int64, until time.Time) error {
	if err := registry.CheckIDs(txID); err != nil {
		return err
	}
	return s.write(ctx, "renew the lease of a transaction", func(tx session) error {
		current, status, err := held(tx, txID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (current != epoch || !slices.Contains(leased, status)) {
			return coord.ErrStaleEpoch
		}
		if err != nil {
			return err
		}
		var lease int64
		var previous string
		err = tx.one([]any{&lease, &previous}, `SELECT epoch, "until" FROM leases WHERE tx_id = $1`, txID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && lease == epoch {
			p, err := time.Parse(time.RFC3339Nano, previous)
			if err != nil {
				return err
			}
			if !until.After(p) {
				return nil // an older renewal that arrives late
			}
		}
		_, err = tx.exec(`
			INSERT INTO leases (tx_id, epoch, "until") VALUES ($1,$2,$3)
			ON CONFLICT (tx_id) DO UPDATE SET epoch = excluded.epoch, "until" = excluded."until"`,
			txID, epoch, stamp(until))
		return err
	})
}

// leased are the statuses in which a transaction has a lease to renew.
var leased = []string{string(registry.Reserved), string(registry.Applying), string(registry.Applied)}

const digestKey = "SELECT value FROM secrets WHERE name = 'digest_key'"

func (s *store) DigestKey(ctx context.Context) ([]byte, error) {
	const what = "read the key for digests"
	var key []byte
	if s.readOnly {
		read, cancel := s.read(ctx, what)
		defer cancel()
		err := read.one([]any{&key}, digestKey)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("create the digest key: %w", coord.ErrReadOnly)
		}
		return key, err
	}
	err := s.write(ctx, what, func(tx session) error {
		if err := ensureDigestKey(tx); err != nil {
			return err
		}
		return tx.one([]any{&key}, digestKey)
	})
	if errors.Is(err, ErrInDoubt) {
		// It only made sure of a key, and whether the answer came or not
		// changes nothing of what the key is.
		read, cancel := s.read(ctx, what)
		defer cancel()
		if again := read.one([]any{&key}, digestKey); again != nil {
			return nil, err
		}
		return key, nil
	}
	return key, err
}

func (s *store) AppendEvent(ctx context.Context, txID string, e coord.Event) error {
	if err := registry.CheckIDs(txID); err != nil {
		return err
	}
	return s.write(ctx, "append to the journal of a transaction", func(tx session) error {
		// Under the lock, the number is the next one: no other call adds to
		// this journal meanwhile.
		if _, _, err := held(tx, txID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("transaction %s is not known", txID)
			}
			return err
		}
		_, err := tx.exec(`
			INSERT INTO tx_events (tx_id, n, at, type, address, action, id_key, id_value)
			SELECT $1, coalesce(max(n), 0) + 1, $2, $3, $4, $5, $6, $7 FROM tx_events WHERE tx_id = $1`,
			txID, stamp(e.At), e.Type, orNull(e.Address), orNull(e.Action), orNull(e.IDKey), orNull(e.IDValue))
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
	if !registry.ValidID(txID) {
		return nil, nil // nothing was recorded for what is no ID
	}
	read, cancel := s.read(ctx, "read the journal of a transaction")
	defer cancel()
	var events []coord.Numbered
	err := read.each(func(scan func(...any) error) error {
		var e coord.Numbered
		var at string
		if err := scan(&e.N, &at, &e.Type, &e.Address, &e.Action, &e.IDKey, &e.IDValue); err != nil {
			return err
		}
		var err error
		if e.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return fmt.Errorf("%w: event %d of transaction %s: %w", coord.ErrDamaged, e.N, txID, err)
		}
		events = append(events, e)
		return nil
	}, `SELECT n, at, type, coalesce(address, ''), coalesce(action, ''), coalesce(id_key, ''), coalesce(id_value, '')
		FROM tx_events WHERE tx_id = $1 ORDER BY n`, txID)
	return events, err
}

func (s *store) RecordWrites(ctx context.Context, txID string, epoch int64, writes []coord.Write) error {
	if err := coord.CheckWrites(writes); err != nil {
		return fmt.Errorf("record the writes of transaction %s: %w", txID, err)
	}
	if err := registry.CheckIDs(txID); err != nil {
		return err
	}
	return s.write(ctx, "record the writes of a transaction", func(tx session) error {
		// The epoch is compared under the lock, so a take-over cannot get in
		// between. The row outlives the registry's memory of the transaction,
		// and keeps its last epoch.
		current, _, err := held(tx, txID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("transaction %s is not known", txID)
		}
		if err != nil {
			return err
		}
		if current != epoch {
			return fmt.Errorf("record the writes of transaction %s, which has epoch %d, at epoch %d: %w", txID, current, epoch, coord.ErrStaleEpoch)
		}
		if _, err := tx.exec("DELETE FROM tx_writes WHERE tx_id = $1", txID); err != nil {
			return err
		}
		for _, w := range writes {
			paths, err := json.Marshal(append([]string{}, w.ChangedPaths...))
			if err != nil {
				return err
			}
			if _, err := tx.exec(`
				INSERT INTO tx_writes (tx_id, address, action, before_digest, after_digest, changed_paths, rollback_class, outcome)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, txID, w.Address, w.Action, orNull(w.BeforeDigest), orNull(w.AfterDigest),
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
	read, cancel := s.read(ctx, "read the writes of a transaction")
	defer cancel()
	var writes []coord.Write
	err := read.each(func(scan func(...any) error) error {
		var w coord.Write
		var paths string
		if err := scan(&w.Address, &w.Action, &w.BeforeDigest, &w.AfterDigest, &paths, &w.RollbackClass, &w.Outcome); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(paths), &w.ChangedPaths); err != nil {
			return errtext.Errorf("decode the changed paths of %s: %w", errtext.Name(w.Address), err)
		}
		if len(w.ChangedPaths) == 0 {
			w.ChangedPaths = nil
		}
		writes = append(writes, w)
		return nil
	}, `SELECT address, action, coalesce(before_digest, ''), coalesce(after_digest, ''), changed_paths, rollback_class, coalesce(outcome, '')
		FROM tx_writes WHERE tx_id = $1 ORDER BY address`, txID)
	return writes, err
}

const verifications = `SELECT seq, serial, commit_sha, drifted, repaired, at,
	checked, config_differences, skipped, by_transaction, by_outside, by_unknown, transactions FROM verifications`

func (s *store) RecordVerification(ctx context.Context, v coord.Verification) error {
	if err := v.Check(); err != nil {
		return err
	}
	ids, err := json.Marshal(append([]string{}, v.Transactions...))
	if err != nil {
		return err
	}
	return s.write(ctx, "record a verification", func(tx session) error {
		// Of two that insert the same position together, the second waits for
		// the first, inserts nothing, and then reads what the first stored.
		n, err := tx.exec(`
			INSERT INTO verifications (seq, serial, commit_sha, drifted, repaired, at,
				checked, config_differences, skipped, by_transaction, by_outside, by_unknown, transactions)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (seq) DO NOTHING`, v.Seq, v.Serial, v.CommitSHA, v.Drifted, v.Repaired, stamp(v.At),
			v.Checked, v.ConfigDifferences, v.Skipped, v.ByTransaction, v.ByOutside, v.ByUnknown, string(ids))
		if err != nil || n == 1 {
			return err
		}
		old, err := scanVerifications(tx, verifications+" WHERE seq = $1", v.Seq)
		if err != nil {
			return err
		}
		if len(old) != 1 || !old[0].Same(v) {
			return fmt.Errorf("position %d has another verification already", v.Seq)
		}
		return nil
	})
}

func (s *store) Verifications(ctx context.Context) ([]coord.Verification, error) {
	read, cancel := s.read(ctx, "read the verifications")
	defer cancel()
	return scanVerifications(read, verifications+" ORDER BY seq")
}

func scanVerifications(s session, query string, args ...any) ([]coord.Verification, error) {
	var out []coord.Verification
	var damaged error // the first one: the others are returned with it
	err := s.each(func(scan func(...any) error) error {
		var v coord.Verification
		var at, ids string
		err := scan(&v.Seq, &v.Serial, &v.CommitSHA, &v.Drifted, &v.Repaired, &at,
			&v.Checked, &v.ConfigDifferences, &v.Skipped, &v.ByTransaction, &v.ByOutside, &v.ByUnknown, &ids)
		if err != nil {
			return err
		}
		if v.At, err = time.Parse(time.RFC3339Nano, at); err == nil {
			err = json.Unmarshal([]byte(ids), &v.Transactions)
		}
		if err == nil {
			err = registry.CheckIDs(v.Transactions...)
		}
		if err != nil {
			if damaged == nil {
				damaged = fmt.Errorf("%w: decode the verification of position %d: %w", coord.ErrDamaged, v.Seq, err)
			}
			return nil
		}
		if len(v.Transactions) == 0 {
			v.Transactions = nil
		}
		out = append(out, v)
		return nil
	}, query, args...)
	if err != nil {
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
	return s.write(ctx, "record an attempt", func(tx session) error {
		n, err := tx.exec(`
			INSERT INTO attempts (id, tx_id, kind, actor_kind, began_at, ended_at, outcome,
				queued_ns, replans, planning_ns, applying_ns, claims, writes)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
			ON CONFLICT (id) DO NOTHING`, a.ID, a.TxID, a.Kind, a.ActorKind, stamp(a.BeganAt), stamp(a.EndedAt), a.Outcome,
			int64(a.Queued), a.Replans, int64(a.Planning), int64(a.Applying), a.Claims, a.Writes)
		if err != nil || n == 1 {
			return err
		}
		old, err := scanAttempts(tx, attempts+" WHERE id = $1", a.ID)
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
	read, cancel := s.read(ctx, "read the attempts")
	defer cancel()
	return scanAttempts(read, attempts+" WHERE id >= $1 ORDER BY id", coord.IDTime(since))
}

func scanAttempts(s session, query string, args ...any) ([]coord.Attempt, error) {
	var out []coord.Attempt
	var damaged error
	err := s.each(func(scan func(...any) error) error {
		var a coord.Attempt
		var began, ended string
		var queued, planning, applying int64
		err := scan(&a.ID, &a.TxID, &a.Kind, &a.ActorKind, &began, &ended, &a.Outcome,
			&queued, &a.Replans, &planning, &applying, &a.Claims, &a.Writes)
		if err != nil {
			return err
		}
		a.Queued, a.Planning, a.Applying = time.Duration(queued), time.Duration(planning), time.Duration(applying)
		if a.BeganAt, err = time.Parse(time.RFC3339Nano, began); err == nil {
			a.EndedAt, err = time.Parse(time.RFC3339Nano, ended)
		}
		if err == nil {
			err = registry.CheckIDs(a.ID, a.TxID)
		}
		if err != nil {
			if damaged == nil {
				damaged = errtext.Errorf("%w: decode the attempt %s: %w", coord.ErrDamaged, idText(a.ID), err)
			}
			return nil
		}
		out = append(out, a)
		return nil
	}, query, args...)
	if err != nil {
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
	coalesce(reverts, ''), created_at, updated_at, coalesce((
		SELECT json_agg(json_build_object('key', key, 'mode', mode, 'changed', changed::json, 'reason', reason) ORDER BY k.n)
		FROM tx_keys k WHERE k.tx_id = transactions.id
	), '[]')::text FROM transactions`

func (s *store) Transactions(ctx context.Context, since time.Time) ([]registry.Tx, error) {
	read, cancel := s.read(ctx, "read the transactions")
	defer cancel()
	// The texts of times have the same length up to the second only, so that
	// is what they are compared by here. The rest is compared below.
	all, err := scanTransactions(read, transactions+" WHERE substr(updated_at, 1, 19) >= $1 ORDER BY id", since.UTC().Format("2006-01-02T15:04:05"))
	return slices.DeleteFunc(all, func(t registry.Tx) bool { return t.UpdatedAt.Before(since) }), err
}

func (s *store) Transaction(ctx context.Context, txID string) (registry.Tx, error) {
	if !registry.ValidID(txID) {
		return registry.Tx{}, fmt.Errorf("transaction %q: %w", txID, registry.ErrNotFound)
	}
	read, cancel := s.read(ctx, "read a transaction")
	defer cancel()
	found, err := scanTransactions(read, transactions+" WHERE id = $1", txID)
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
func scanTransactions(s session, query string, args ...any) ([]registry.Tx, error) {
	var out []registry.Tx
	var damaged error
	err := s.each(func(scan func(...any) error) error {
		var t registry.Tx
		var kind, status, actorKind, created, updated, claims string
		err := scan(&t.ID, &kind, &status, &t.Epoch, &actorKind, &t.Actor.Name, &t.PRRef, &t.BaseSHA, &t.HeadSHA, &t.Lineage,
			&t.BaseSerial, &t.SnapshotSeq, &t.CommittedSeq, &t.ReleasedSeq, &t.PlanDigest, &t.Engine,
			&t.Reverts, &created, &updated, &claims)
		if err != nil {
			return err
		}
		t.Kind, t.Status, t.Actor.Kind = kind, registry.Status(status), actorKind
		if t.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err == nil {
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
			return nil
		}
		for i, c := range t.Claims {
			if len(c.Changed) == 0 {
				t.Claims[i].Changed = nil // as the registry has it
			}
		}
		out = append(out, coord.History(t))
		return nil
	}, query, args...)
	if err != nil {
		return nil, err // the list is not whole for another reason
	}
	return out, damaged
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
