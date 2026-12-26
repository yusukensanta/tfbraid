package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

var ctx = context.Background()

func open(t *testing.T, path string) coord.Coordinator {
	t.Helper()
	c, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func TestCoordinator(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		path := filepath.Join(t.TempDir(), "log.db")
		return func() coord.Coordinator { return open(t, path) }
	})
}

const childEnv = "TFBRAID_TEST_CHILD_DB"

func increment(c coord.Coordinator, n int) error {
	for range n {
		if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			reg.Seq++
			return reg, nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func TestMain(m *testing.M) {
	if path := os.Getenv(childEnv); path != "" {
		c, err := Open(ctx, path)
		if err == nil {
			err = increment(c, 20)
		}
		if err != nil {
			fmt.Println(err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// Real processes, which also race to create the file.
func TestSeparateProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	const processes = 5
	var wg sync.WaitGroup
	for range processes {
		wg.Go(func() {
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), childEnv+"="+path)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v: %s", err, out)
			}
		})
	}
	wg.Wait()
	reg, _, err := open(t, path).Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Seq != processes*20 {
		t.Errorf("seq = %d, want %d", reg.Seq, processes*20)
	}
}

func TestHistoryOutlivesPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	c := open(t, path)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), now); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	update := func(f func(registry.Registry) (registry.Registry, error)) {
		t.Helper()
		if _, err := coord.Update(ctx, c, f); err != nil {
			t.Fatal(err)
		}
	}
	digest := "hmac-sha256:" + strings.Repeat("0", 64)
	if err := c.RecordWrites(ctx, "A", 1, []coord.Write{
		{Address: "t.a", Action: "update", BeforeDigest: digest, AfterDigest: digest, ChangedPaths: []string{"tags"}, RollbackClass: "reversible", Outcome: "applied"},
		{Address: "t.new", Action: "create", RollbackClass: "reversible"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed} {
		update(func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, "A", 1, to, now, registry.DefaultOptions())
		})
	}
	update(func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, now.Add(time.Hour), registry.Options{}), nil
	})
	reg, _, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Txs) != 0 {
		t.Fatalf("registry still has %+v", reg.Txs)
	}
	var got string
	err = c.(*store).db.QueryRow(`
		SELECT t.status || ' ' || t.committed_seq || ' ' || t.released_seq || ' ' || k.key || ' ' || k.changed
		FROM transactions t JOIN tx_keys k ON k.tx_id = t.id WHERE t.id = 'A' AND k.mode = 'w'`).Scan(&got)
	if err != nil {
		t.Fatal(err)
	}
	if want := `LANDED 1 2 addr:t.a ["tags"]`; got != want {
		t.Errorf("history = %q, want %q", got, want)
	}
	// What it wrote is in the table of the schema: no object and no outcome
	// yet are NULL there, not an empty text.
	err = c.(*store).db.QueryRow(`
		SELECT group_concat(address || ' ' || action || ' ' || coalesce(before_digest, 'NULL') || ' ' || coalesce(after_digest, 'NULL')
			|| ' ' || changed_paths || ' ' || rollback_class || ' ' || coalesce(outcome, 'NULL'), '; ' ORDER BY address)
		FROM tx_writes WHERE tx_id = 'A'`).Scan(&got)
	if err != nil {
		t.Fatal(err)
	}
	if want := "t.a update " + digest + " " + digest + ` ["tags"] reversible applied; t.new create NULL NULL [] reversible NULL`; got != want {
		t.Errorf("tx_writes = %q, want %q", got, want)
	}
	if writes, err := c.Writes(ctx, "A"); err != nil || len(writes) != 2 {
		t.Errorf("writes = %+v, %v", writes, err)
	}
	// The history keeps the epoch, so the binding to it outlives the registry.
	if err := c.RecordWrites(ctx, "A", 2, nil); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Errorf("another epoch than the last one of a pruned transaction: %v", err)
	}
	if writes, err := c.Writes(ctx, "A"); err != nil || len(writes) != 2 {
		t.Errorf("writes = %+v, %v", writes, err)
	}
	if err := c.RecordWrites(ctx, "A", 1, nil); err != nil {
		t.Errorf("the writes of a pruned transaction can no longer be completed: %v", err)
	}
}

// The number of an event is n of tx_events, so that a person finds the row.
func TestJournalHasTheNumbersOfTheRows(t *testing.T) {
	c := open(t, filepath.Join(t.TempDir(), "log.db"))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), now); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	if err := c.AppendEvent(ctx, "A", coord.Event{At: now, Type: "first"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.(*store).db.Exec(`INSERT INTO tx_events (tx_id, n, at, type) VALUES ('A', 7, '2026-01-01T00:00:00Z', 'later')`); err != nil {
		t.Fatal(err)
	}
	got, err := c.Journal(ctx, "A")
	if err != nil || len(got) != 2 || got[0].N != 1 || got[0].Type != "first" || got[1].N != 7 || got[1].Type != "later" {
		t.Errorf("journal = %+v, %v", got, err)
	}
}

// A row of the journal that does not decode is damage, and says so.
func TestDamagedEventIsSaidToBe(t *testing.T) {
	c := open(t, filepath.Join(t.TempDir(), "log.db"))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), now); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	if _, err := c.(*store).db.Exec(`INSERT INTO tx_events (tx_id, n, at, type) VALUES ('A', 1, 'yesterday', 'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Events(ctx, "A"); !errors.Is(err, coord.ErrDamaged) {
		t.Errorf("%v", err)
	}
}

func TestOpenFileNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a b?c#d%20.db")
	if err := increment(open(t, path), 1); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Errorf("data went to another file: %v %v", info, err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
}

func TestPragmas(t *testing.T) {
	c := open(t, filepath.Join(t.TempDir(), "log.db"))
	for pragma, want := range map[string]string{"journal_mode": "delete", "synchronous": "3", "foreign_keys": "1", "busy_timeout": "10000"} {
		var got string
		if err := c.(*store).db.QueryRow("PRAGMA " + pragma).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %q", pragma, got, err, want)
		}
	}
}

func TestOpenRefusesOtherFiles(t *testing.T) {
	tests := map[string]struct{ sql, want string }{
		"other database": {"CREATE TABLE x (y)", "not a tfbraid log"},
		"newer schema":   {"PRAGMA user_version = 99", "schema version 99"},
		"older schema":   {"PRAGMA user_version = 1", "schema version 1"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "x.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(tt.sql); err != nil {
				t.Fatal(err)
			}
			db.Close()
			if _, err := Open(ctx, path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
	if _, err := Open(ctx, filepath.Join(t.TempDir(), "missing", "x.db")); err == nil {
		t.Error("opened a file in a missing directory")
	}
}

// A log that an older tfbraid made is brought up to date, with what it holds.
func TestOpenMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	c := open(t, path)
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	// Back to version 2: no action in the journal, a verification with two
	// counts, and no attempts.
	db := c.(*store).db
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	for _, statement := range []string{
		"ALTER TABLE tx_events DROP COLUMN action",
		"ALTER TABLE verifications DROP COLUMN checked", "ALTER TABLE verifications DROP COLUMN config_differences",
		"ALTER TABLE verifications DROP COLUMN skipped", "ALTER TABLE verifications DROP COLUMN by_transaction",
		"ALTER TABLE verifications DROP COLUMN by_outside", "ALTER TABLE verifications DROP COLUMN by_unknown",
		"ALTER TABLE verifications DROP COLUMN transactions",
		"DROP TABLE attempts",
		"PRAGMA user_version = 2",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	if _, err := db.Exec("INSERT INTO tx_events (tx_id, n, at, type, address) VALUES ('A', 1, ?, 'apply_start', 't.a')", stamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO verifications (seq, serial, commit_sha, drifted, repaired, at) VALUES (3, 7, 'c3', 2, 1, ?)", stamp(at)); err != nil {
		t.Fatal(err)
	}
	c.Close()

	c = open(t, path)
	if err := c.AppendEvent(ctx, "A", coord.Event{At: time.Now(), Type: "apply_complete", Address: "t.a", Action: "create"}); err != nil {
		t.Fatal(err)
	}
	events, err := c.Events(ctx, "A")
	if err != nil || len(events) != 2 || events[0].Action != "" || events[1].Action != "create" {
		t.Errorf("events = %+v, %v", events, err)
	}
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Errorf("registry = %+v, %v", reg, err)
	}
	// The old verification reads with zeros where it recorded nothing, and a
	// new one has all of it.
	old := coord.Verification{Seq: 3, Serial: 7, CommitSHA: "c3", Drifted: 2, Repaired: 1, At: at}
	now := coord.Verification{
		Seq: 9, Serial: 8, CommitSHA: "c9", Checked: 12, Drifted: 2, Repaired: 2, ConfigDifferences: 1, Skipped: 3,
		ByTransaction: 1, ByOutside: 1, ByUnknown: 1, Transactions: []string{"A"}, At: at.Add(time.Hour),
	}
	if err := c.RecordVerification(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Verifications(ctx); err != nil || !reflect.DeepEqual(got, []coord.Verification{old, now}) {
		t.Errorf("verifications = %+v, %v", got, err)
	}
	if err := c.RecordVerification(ctx, old); err != nil {
		t.Errorf("the old verification again: %v", err)
	}
	// Nobody recorded attempts then. New ones are, as in a log made now.
	attempt := coordtest.Attempt(at, 1)
	if got, err := c.Attempts(ctx, time.Time{}); err != nil || len(got) != 0 {
		t.Errorf("attempts = %+v, %v", got, err)
	}
	if err := c.RecordAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Attempts(ctx, at); err != nil || !reflect.DeepEqual(got, []coord.Attempt{attempt}) {
		t.Errorf("attempts = %+v, %v", got, err)
	}
	columns := func(c coord.Coordinator) (out string) {
		t.Helper()
		if err := c.(*store).db.QueryRow(`SELECT group_concat(name || ' ' || type || ' ' || "notnull" || ' ' || pk, ', ') FROM pragma_table_info('attempts')`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got, want := columns(c), columns(open(t, filepath.Join(t.TempDir(), "new.db"))); got != want || !strings.Contains(got, "queued_ns") {
		t.Errorf("columns of a migrated log: %s\nof a new one: %s", got, want)
	}
	// A log of the version in between is migrated, too.
	var version int
	if err := c.(*store).db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Errorf("schema version %d, %v", version, err)
	}
}

func TestLoadRefusesNewerRegistryFormat(t *testing.T) {
	c := open(t, filepath.Join(t.TempDir(), "log.db"))
	if _, err := c.(*store).db.Exec(`UPDATE registry SET body = '{"version": 5}'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Load(ctx); err == nil || !strings.Contains(err.Error(), "format 5") {
		t.Errorf("err = %v", err)
	}
}

// snapshot is what the directory of a log holds: every name with its size,
// the time of its last change, and its content.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s %d %s %x\n", e.Name(), info.Size(), info.ModTime().Format(time.RFC3339Nano), sha256.Sum256(body))
	}
	return out.String()
}

func openReadOnly(t *testing.T, path string) coord.Coordinator {
	t.Helper()
	c, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// A command that only reads makes no log where there is none, and says that
// there is none.
func TestOpenReadOnlyMakesNoLog(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	for name, path := range map[string]string{
		"no file":      filepath.Join(dir, "typo.db"),
		"no directory": filepath.Join(dir, "missing", "log.db"),
		// What Open leaves if it is stopped before its first transaction.
		"a file without content": empty,
	} {
		if c, err := OpenReadOnly(ctx, path); !errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: %v, %v", name, c, err)
		} else if reg, _, err := c.Load(ctx); err != nil || !reflect.DeepEqual(reg, registry.New()) {
			t.Errorf("%s: what is returned with the error reads as %+v, %v", name, reg, err)
		} else if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("%s: DigestKey: %v", name, err)
		}
	}
	if got := snapshot(t, dir); got != before {
		t.Errorf("the directory changed:\n%s", got)
	}
	// What is no log of this tfbraid is refused as it is for writing, and is
	// not a place without a log.
	for name, tt := range map[string]struct{ sql, want string }{
		"other database": {"CREATE TABLE x (y)", "not a tfbraid log"},
		"newer schema":   {"PRAGMA user_version = 99", "schema version 99 is not supported"},
		"older schema":   {"PRAGMA user_version = 1", "schema version 1 is not supported"},
	} {
		path := filepath.Join(t.TempDir(), "x.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(tt.sql); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if c, err := OpenReadOnly(ctx, path); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, %v", name, c, err)
		}
	}
}

// A log that is only read is read as the commands that write left it, and
// nothing about it changes: every call that would write is refused, and the
// file, the time of its last change, and what is beside it stay as they were.
func TestOpenReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log.db")
	rw := open(t, path)
	if out, err := coordtest.Reserve(ctx, rw, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	writes := []coord.Write{{Address: "t.a", Action: "update", RollbackClass: "reversible"}}
	verification := coord.Verification{Seq: 1, CommitSHA: "c", Checked: 1, At: at}
	for name, err := range map[string]error{
		"AppendEvent":        rw.AppendEvent(ctx, "A", coord.Event{At: at, Type: "apply_start", Address: "t.a", Action: "update"}),
		"RecordWrites":       rw.RecordWrites(ctx, "A", 1, writes),
		"RecordVerification": rw.RecordVerification(ctx, verification),
		"RecordAttempt":      rw.RecordAttempt(ctx, coordtest.Attempt(at, 1)),
	} {
		if err != nil {
			t.Fatal(name, err)
		}
	}
	key, err := rw.DigestKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, version, err := rw.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rw.Close()
	before := snapshot(t, dir)

	ro := openReadOnly(t, path)
	if reg, v, err := ro.Load(ctx); err != nil || v != version || !reflect.DeepEqual(reg, want) {
		t.Errorf("Load: %+v, %s, %v", reg, v, err)
	}
	if got, err := ro.DigestKey(ctx); err != nil || !reflect.DeepEqual(got, key) {
		t.Errorf("DigestKey: %v", err)
	}
	if got, err := ro.Events(ctx, "A"); err != nil || len(got) != 1 || got[0].Action != "update" {
		t.Errorf("Events: %+v, %v", got, err)
	}
	if got, err := ro.Writes(ctx, "A"); err != nil || !reflect.DeepEqual(got, writes) {
		t.Errorf("Writes: %+v, %v", got, err)
	}
	if got, err := ro.Verifications(ctx); err != nil || !reflect.DeepEqual(got, []coord.Verification{verification}) {
		t.Errorf("Verifications: %+v, %v", got, err)
	}
	if got, err := ro.Attempts(ctx, time.Time{}); err != nil || len(got) != 1 {
		t.Errorf("Attempts: %+v, %v", got, err)
	}
	if got, err := ro.Transactions(ctx, time.Time{}); err != nil || len(got) != 1 {
		t.Errorf("Transactions: %+v, %v", got, err)
	}
	if got, err := ro.Transaction(ctx, "A"); err != nil || got.ID != "A" {
		t.Errorf("Transaction: %+v, %v", got, err)
	}
	for name, err := range map[string]error{
		"Swap":               ro.Swap(ctx, version, registry.New()),
		"Heartbeat":          ro.Heartbeat(ctx, "A", 1, time.Now().Add(time.Hour)),
		"AppendEvent":        ro.AppendEvent(ctx, "A", coord.Event{At: at, Type: "x"}),
		"RecordWrites":       ro.RecordWrites(ctx, "A", 1, writes),
		"RecordVerification": ro.RecordVerification(ctx, coord.Verification{Seq: 2, CommitSHA: "c", At: at}),
		"RecordAttempt":      ro.RecordAttempt(ctx, coordtest.Attempt(at, 2)),
	} {
		if !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// SQLite itself refuses a write on this connection, whatever is asked.
	for _, statement := range []string{"UPDATE registry SET version = version + 1", "PRAGMA user_version = 9", "CREATE TABLE x (y)"} {
		if _, err := ro.(*store).db.Exec(statement); err == nil {
			t.Errorf("%s was not refused", statement)
		}
	}
	ro.Close()
	if got := snapshot(t, dir); got != before {
		t.Errorf("the log changed:\n%s\nbefore:\n%s", got, before)
	}
}

// A command that only reads a log cannot create the key for digests; every
// command that writes leaves one behind.
func TestReadOnlyDigestKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	rw := open(t, path)
	reserveA(t, rw)
	// As a log that was made before the key came with it.
	if _, err := rw.(*store).db.Exec("DELETE FROM secrets"); err != nil {
		t.Fatal(err)
	}
	rw.Close()
	ro := openReadOnly(t, path)
	if key, err := ro.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) || key != nil {
		t.Errorf("a log without a key: %x, %v", key, err)
	}
	// Opening for writing is enough, and does not replace a key that is there.
	open(t, path).Close()
	key, err := ro.DigestKey(ctx)
	if err != nil || len(key) != 32 {
		t.Fatalf("after a command that writes: %x, %v", key, err)
	}
	rw = open(t, path)
	if again, err := rw.DigestKey(ctx); err != nil || !reflect.DeepEqual(again, key) {
		t.Errorf("the key changed: %v", err)
	}
}

// downgrade takes a log back to an older schema version, as TestOpenMigrates
// does, step by step.
func downgrade(t *testing.T, path string, to int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	steps := map[int][]string{
		4: {"DROP TABLE attempts"},
		3: {
			"ALTER TABLE verifications DROP COLUMN checked", "ALTER TABLE verifications DROP COLUMN config_differences",
			"ALTER TABLE verifications DROP COLUMN skipped", "ALTER TABLE verifications DROP COLUMN by_transaction",
			"ALTER TABLE verifications DROP COLUMN by_outside", "ALTER TABLE verifications DROP COLUMN by_unknown",
			"ALTER TABLE verifications DROP COLUMN transactions",
		},
		2: {"ALTER TABLE tx_events DROP COLUMN action"},
	}
	for v := schemaVersion - 1; v >= to; v-- {
		for _, statement := range append(steps[v], fmt.Sprintf("PRAGMA user_version = %d", v)) {
			if _, err := db.Exec(statement); err != nil {
				t.Fatal(statement, err)
			}
		}
	}
}

// A log of an older schema is read as it is, and never migrated by a command
// that only reads. What came with a later schema is an error that says which
// version the log has, which this tfbraid writes, and what can go on.
func TestOpenReadOnlyOlderSchema(t *testing.T) {
	for version := oldestRead; version < schemaVersion; version++ {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "log.db")
			rw := open(t, path)
			if out, err := coordtest.Reserve(ctx, rw, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
				t.Fatal(out, err)
			}
			key, err := rw.DigestKey(ctx)
			if err != nil {
				t.Fatal(err)
			}
			rw.Close()
			downgrade(t, path, version)
			before := snapshot(t, dir)

			ro := openReadOnly(t, path)
			// What every schema has.
			if reg, _, err := ro.Load(ctx); err != nil || len(reg.Txs) != 1 {
				t.Errorf("Load: %+v, %v", reg, err)
			}
			if got, err := ro.DigestKey(ctx); err != nil || !reflect.DeepEqual(got, key) {
				t.Errorf("DigestKey: %v", err)
			}
			if got, err := ro.Transactions(ctx, time.Time{}); err != nil || len(got) != 1 {
				t.Errorf("Transactions: %+v, %v", got, err)
			}
			if got, err := ro.Transaction(ctx, "A"); err != nil || got.ID != "A" {
				t.Errorf("Transaction: %+v, %v", got, err)
			}
			if _, err := ro.Writes(ctx, "A"); err != nil {
				t.Errorf("Writes: %v", err)
			}
			// What came later.
			_, events := ro.Events(ctx, "A")
			_, verifications := ro.Verifications(ctx)
			_, attempts := ro.Attempts(ctx, time.Time{})
			for since, err := range map[int]error{3: events, 4: verifications, 5: attempts} {
				switch {
				case version >= since && err != nil:
					t.Errorf("what came with version %d: %v", since, err)
				case version < since && (err == nil || errors.Is(err, coord.ErrNoLog)):
					t.Errorf("what came with version %d was read from a log of version %d: %v", since, version, err)
				case version < since:
					for _, want := range []string{
						fmt.Sprintf("the log has schema version %d", version), fmt.Sprintf("came with version %d", since),
						fmt.Sprintf("this tfbraid writes version %d", schemaVersion), "run a command that writes with this version",
						"an older tfbraid refuses it", "the version that wrote it",
					} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("no %q in: %v", want, err)
						}
					}
				}
			}
			ro.Close()
			if got := snapshot(t, dir); got != before {
				t.Errorf("the log changed:\n%s\nbefore:\n%s", got, before)
			}
			// A command that writes migrates it, as before.
			rw = open(t, path)
			if got, err := rw.Attempts(ctx, time.Time{}); err != nil || len(got) != 0 {
				t.Errorf("Attempts after the migration: %+v, %v", got, err)
			}
		})
	}
}

// While a process holds the log for writing, with a change that it has not
// committed, a command that only reads is answered at once, with what was
// committed last.
func TestReadOnlyBesideAWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	rw := open(t, path)
	reserveA(t, rw)
	_, version, err := rw.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := rw.(*store).db.BeginTx(ctx, nil) // BEGIN IMMEDIATE
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE registry SET version = version + 100"); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	ro := openReadOnly(t, path)
	if _, got, err := ro.Load(ctx); err != nil || got != version {
		t.Errorf("Load beside a writer: version %s, want %s, %v", got, version, err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("reading took %s", took)
	}
	if err := tx.Commit(); err != nil {
		t.Errorf("the writer could not commit beside a reader: %v", err)
	}
	if _, got, err := ro.Load(ctx); err != nil || got == version {
		t.Errorf("Load after the commit: version %s, %v", got, err)
	}
}

// A process that stops in the middle of a write leaves a journal that the
// next one has to roll back, which is a write. A command that only reads
// does not do it, changes nothing, and says what does.
func TestOpenReadOnlyAfterAStoppedWrite(t *testing.T) {
	src, dir := t.TempDir(), t.TempDir()
	rw := open(t, filepath.Join(src, "log.db"))
	if out, err := coordtest.Reserve(ctx, rw, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	// A write that is larger than the memory it may use reaches the file
	// before its end. The files as they are then are those of a process that
	// was stopped there.
	conn, err := rw.(*store).db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, statement := range []string{"PRAGMA cache_size = 1", "BEGIN IMMEDIATE", "UPDATE registry SET body = '{}'"} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	for n := range 64 {
		if _, err := conn.ExecContext(ctx, "INSERT INTO secrets VALUES (?, randomblob(65536))", fmt.Sprint("filler", n)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"log.db", "log.db-journal"} {
		body, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatalf("the write did not reach the files: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	path := filepath.Join(dir, "log.db")
	if c, err := OpenReadOnly(ctx, path); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), "run a command that writes") {
		t.Errorf("a log that a process left in the middle of a write: %v, %v", c, err)
	}
	if got := snapshot(t, dir); got != before {
		t.Errorf("the files changed:\n%s\nbefore:\n%s", got, before)
	}
	// The next command that writes rolls the half write back, and then the
	// log reads as it was before it.
	open(t, path).Close()
	if reg, _, err := openReadOnly(t, path).Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Errorf("Load after a command that wrote: %+v, %v", reg, err)
	}
}

// dump is every row of every table of a log, with its schema version.
func dump(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	query := func(q string) (out []string) {
		t.Helper()
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(q, err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			row, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range row {
				into[i] = &row[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.TrimSpace(fmt.Sprintln(row...)))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	tables := map[string]string{
		"schema version": strings.Join(query("PRAGMA user_version"), ""),
		"schema":         strings.Join(query("SELECT sql FROM sqlite_master ORDER BY name"), "\n"),
	}
	for _, name := range query("SELECT name FROM sqlite_master WHERE type = 'table'") {
		if rows := query("SELECT * FROM " + name); len(rows) > 0 {
			tables[name] = strings.Join(rows, "\n")
		}
	}
	return tables
}

// Where there is no log, a plan makes one: the schema that this version
// writes, the empty registry that every log has, and the key. Nothing else.
func TestOpenForPlanMakesALogForTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	c, made, err := OpenForPlan(ctx, path)
	if !errors.Is(err, coord.ErrNoLog) || !made {
		t.Fatalf("made %t, %v", made, err)
	}
	key, err := c.DigestKey(ctx)
	if err != nil || len(key) != 32 {
		t.Fatalf("DigestKey: %x, %v", key, err)
	}
	if err := c.AppendEvent(ctx, "A", coord.Event{}); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("what a plan has open can be written: %v", err)
	}
	c.Close()
	got := dump(t, path)
	if len(got) != 4 || got["schema version"] != fmt.Sprint(schemaVersion) || !strings.HasPrefix(got["secrets"], "digest_key ") || strings.Contains(got["secrets"], "\n") {
		t.Errorf("the new log has more than the key: %v", got)
	}
	ro, err := OpenReadOnly(ctx, path)
	if !errors.Is(err, coord.ErrNoLog) {
		t.Fatalf("a log that only has the key: %v", err)
	}
	if reg, _, err := ro.Load(ctx); err != nil || !reflect.DeepEqual(reg, registry.New()) {
		t.Errorf("registry: %+v, %v", reg, err)
	}
	ro.Close()
	// The next plan finds it, says again that nothing was recorded, and
	// changes nothing.
	before := snapshot(t, filepath.Dir(path))
	c, made, err = OpenForPlan(ctx, path)
	if !errors.Is(err, coord.ErrNoLog) || made {
		t.Fatalf("made %t, %v", made, err)
	}
	if again, err := c.DigestKey(ctx); err != nil || !reflect.DeepEqual(again, key) {
		t.Errorf("the key changed: %v", err)
	}
	c.Close()
	if got := snapshot(t, filepath.Dir(path)); got != before {
		t.Errorf("the log changed:\n%s\nbefore:\n%s", got, before)
	}
	// A place where no file can be made is an error, as for every command.
	if c, made, err := OpenForPlan(ctx, filepath.Join(t.TempDir(), "missing", "log.db")); err == nil || made || c != nil {
		t.Errorf("a missing directory: %v, %t, %v", c, made, err)
	}
}

// A plan adds the key to a log that has none, whatever its schema, and never
// migrates it. A log that has the key stays as it is to the byte.
func TestOpenForPlanNeverMigrates(t *testing.T) {
	for version := oldestRead; version <= schemaVersion; version++ {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "log.db")
			rw := open(t, path)
			if out, err := coordtest.Reserve(ctx, rw, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
				t.Fatal(out, err)
			}
			rw.Close()
			downgrade(t, path, version)
			before := snapshot(t, dir)
			plan := func() {
				t.Helper()
				c, made, err := OpenForPlan(ctx, path)
				if err != nil || made {
					t.Fatalf("made %t, %v", made, err)
				}
				defer c.Close()
				if key, err := c.DigestKey(ctx); err != nil || len(key) != 32 {
					t.Errorf("DigestKey: %x, %v", key, err)
				}
				if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 1 {
					t.Errorf("Load: %+v, %v", reg, err)
				}
			}
			plan()
			if got := snapshot(t, dir); got != before {
				t.Errorf("a log with a key changed:\n%s\nbefore:\n%s", got, before)
			}

			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("DELETE FROM secrets"); err != nil {
				t.Fatal(err)
			}
			db.Close()
			want := dump(t, path)
			plan()
			got := dump(t, path)
			if !strings.HasPrefix(got["secrets"], "digest_key ") {
				t.Errorf("no key: %v", got["secrets"])
			}
			delete(got, "secrets")
			if !reflect.DeepEqual(got, want) {
				t.Errorf("more than the key changed:\n%v\nbefore:\n%v", got, want)
			}
		})
	}
}

// A plan that may read the log and not write it goes on without a key.
func TestOpenForPlanWithoutTheRightToWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write every file")
	}
	path := filepath.Join(t.TempDir(), "log.db")
	rw := open(t, path)
	reserveA(t, rw)
	if _, err := rw.(*store).db.Exec("DELETE FROM secrets"); err != nil {
		t.Fatal(err)
	}
	rw.Close()
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	c, made, err := OpenForPlan(ctx, path)
	if err != nil || made {
		t.Fatalf("made %t, %v", made, err)
	}
	defer c.Close()
	if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("DigestKey: %v", err)
	}
	if _, _, err := c.Load(ctx); err != nil {
		t.Errorf("Load: %v", err)
	}
}

// reserveA records something, so that the place counts as one with a log.
func reserveA(t *testing.T, c coord.Coordinator) {
	t.Helper()
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), time.Now()); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
}

// Whatever a command records makes a log of the place, in every schema: a
// swap of the registry, and a row that is recorded without one.
func TestWhatCountsAsALog(t *testing.T) {
	at := time.Now()
	for name, tt := range map[string]struct {
		since int
		do    func(c coord.Coordinator) error
	}{
		"a reservation": {oldestRead, func(c coord.Coordinator) error {
			_, err := coordtest.Reserve(ctx, c, coordtest.Tx("A", "t.a"), at)
			return err
		}},
		"a verification": {oldestRead, func(c coord.Coordinator) error {
			return c.RecordVerification(ctx, coord.Verification{Seq: 0, CommitSHA: "c", At: at})
		}},
		"a run that was refused": {5, func(c coord.Coordinator) error { return c.RecordAttempt(ctx, coordtest.Attempt(at, 1)) }},
	} {
		for version := tt.since; version <= schemaVersion; version++ {
			path := filepath.Join(t.TempDir(), "log.db")
			open(t, path).Close()
			downgrade(t, path, version)
			c, err := OpenReadOnly(ctx, path)
			if !errors.Is(err, coord.ErrNoLog) {
				t.Errorf("version %d, before %s: %v", version, name, err)
			}
			c.Close()
			path = filepath.Join(t.TempDir(), "log.db")
			rw := open(t, path)
			if err := tt.do(rw); err != nil {
				t.Fatal(name, err)
			}
			rw.Close()
			downgrade(t, path, version)
			c, err = OpenReadOnly(ctx, path)
			if err != nil {
				t.Errorf("version %d, after %s: %v", version, name, err)
				continue
			}
			c.Close()
		}
	}
}

// A command that goes on at a place without a log sees what another process
// records there meanwhile: a second look at the registry must find what is
// in flight. That holds without a file and for one that only has a key.
func TestALogThatAppears(t *testing.T) {
	for name, prepare := range map[string]func(path string){
		"no file":           func(string) {},
		"only a key so far": func(path string) { open(t, path).Close() },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "log.db")
			prepare(path)
			ro, err := OpenReadOnly(ctx, path)
			if !errors.Is(err, coord.ErrNoLog) {
				t.Fatal(err)
			}
			defer ro.Close()
			if reg, _, err := ro.Load(ctx); err != nil || !reflect.DeepEqual(reg, registry.New()) {
				t.Errorf("before: %+v, %v", reg, err)
			}
			if _, err := ro.Transaction(ctx, "A"); !errors.Is(err, registry.ErrNotFound) {
				t.Errorf("before: %v", err)
			}
			at := time.Now()
			rw := open(t, path)
			reserveA(t, rw)
			for what, err := range map[string]error{
				"AppendEvent":        rw.AppendEvent(ctx, "A", coord.Event{At: at, Type: "apply_start"}),
				"RecordWrites":       rw.RecordWrites(ctx, "A", 1, []coord.Write{{Address: "t.a", Action: "update", RollbackClass: "reversible"}}),
				"RecordVerification": rw.RecordVerification(ctx, coord.Verification{Seq: 1, CommitSHA: "c", At: at}),
				"RecordAttempt":      rw.RecordAttempt(ctx, coordtest.Attempt(at, 1)),
			} {
				if err != nil {
					t.Fatal(what, err)
				}
			}
			reg, _, err := ro.Load(ctx)
			events, err2 := ro.Events(ctx, "A")
			writes, err3 := ro.Writes(ctx, "A")
			verifications, err4 := ro.Verifications(ctx)
			attempts, err5 := ro.Attempts(ctx, time.Time{})
			txs, err6 := ro.Transactions(ctx, time.Time{})
			tx, err7 := ro.Transaction(ctx, "A")
			key, err8 := ro.DigestKey(ctx)
			if err := errors.Join(err, err2, err3, err4, err5, err6, err7, err8); err != nil {
				t.Fatal(err)
			}
			if got := []int{len(reg.Txs), len(events), len(writes), len(verifications), len(attempts), len(txs), len(tx.ID), len(key)}; !reflect.DeepEqual(got, []int{1, 1, 1, 1, 1, 1, 1, 32}) {
				t.Errorf("after: %v", got)
			}
			// It still only reads.
			for what, err := range map[string]error{
				"Swap":               ro.Swap(ctx, "1", registry.New()),
				"Heartbeat":          ro.Heartbeat(ctx, "A", 1, at.Add(time.Hour)),
				"AppendEvent":        ro.AppendEvent(ctx, "A", coord.Event{At: at, Type: "x"}),
				"RecordWrites":       ro.RecordWrites(ctx, "A", 1, nil),
				"RecordVerification": ro.RecordVerification(ctx, coord.Verification{Seq: 2, CommitSHA: "c", At: at}),
				"RecordAttempt":      ro.RecordAttempt(ctx, coordtest.Attempt(at, 2)),
			} {
				if !errors.Is(err, coord.ErrReadOnly) {
					t.Errorf("%s: %v", what, err)
				}
			}
		})
	}
}

// What appears and cannot be read is an error, and never an empty log.
func TestWhatAppearsAndIsNoLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	ro, err := OpenReadOnly(ctx, path)
	if !errors.Is(err, coord.ErrNoLog) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ro.Load(ctx); err == nil {
		t.Error("a file that is no log reads as empty")
	}
}

// A plan that may not write goes on without a key: with a log that has none,
// and where there is no log. Any other failure stops it.
func TestOpenForPlanThatMayNotWrite(t *testing.T) {
	// What SQLite answers on a connection that only reads.
	path := filepath.Join(t.TempDir(), "log.db")
	rw := open(t, path)
	reserveA(t, rw)
	if _, err := rw.(*store).db.Exec("DELETE FROM secrets"); err != nil {
		t.Fatal(err)
	}
	rw.Close()
	_, refused := openReadOnly(t, path).(*store).db.Exec("DELETE FROM secrets")
	if refused == nil {
		t.Fatal("a write was not refused")
	}
	t.Cleanup(func() { openForKey = openToWrite })
	for name, tt := range map[string]struct {
		err  error
		goes bool
	}{
		"SQLite":               {fmt.Errorf("open: %w", refused), true},
		"a permission":         {&os.PathError{Op: "open", Path: path, Err: syscall.EACCES}, true},
		"a read-only system":   {&os.PathError{Op: "open", Path: path, Err: syscall.EROFS}, true},
		"a missing directory":  {&os.PathError{Op: "open", Path: path, Err: syscall.ENOENT}, false},
		"anything that is not": {errors.New("disk full"), false},
	} {
		openForKey = func(context.Context, string, bool) (*store, error) { return nil, tt.err }
		for place, at := range map[string]string{"a log without a key": path, "no log": filepath.Join(t.TempDir(), "x.db")} {
			c, made, err := OpenForPlan(ctx, at)
			if made {
				t.Errorf("%s, %s: made a log", name, place)
			}
			if !tt.goes {
				if c != nil || !errors.Is(err, tt.err) {
					t.Errorf("%s, %s: %v, %v", name, place, c, err)
				}
				continue
			}
			if c == nil || errors.Is(err, coord.ErrNoLog) != (at != path) || at == path && err != nil {
				t.Errorf("%s, %s: %v, %v", name, place, c, err)
				continue
			}
			if _, err := c.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
				t.Errorf("%s, %s: DigestKey: %v", name, place, err)
			}
			if _, _, err := c.Load(ctx); err != nil {
				t.Errorf("%s, %s: Load: %v", name, place, err)
			}
			c.Close()
		}
	}
}

// Between the two looks of a plan, another process can make the log, and
// reserve something. The plan then neither says that it made the log nor
// that nothing was recorded.
func TestOpenForPlanBesideAnApply(t *testing.T) {
	t.Cleanup(func() { openForKey = openToWrite })
	for _, reserves := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "log.db")
		openForKey = func(ctx context.Context, path string, migrate bool) (*store, error) {
			other := open(t, path)
			if reserves {
				reserveA(t, other)
			}
			other.Close()
			return openToWrite(ctx, path, migrate)
		}
		c, made, err := OpenForPlan(ctx, path)
		if made || errors.Is(err, coord.ErrNoLog) == reserves || reserves && err != nil {
			t.Fatalf("reserves %t: made %t, %v", reserves, made, err)
		}
		if reg, _, err := c.Load(ctx); err != nil || (len(reg.Txs) == 1) != reserves {
			t.Errorf("reserves %t: %+v, %v", reserves, reg, err)
		}
		c.Close()
	}
}

// In its commit a writer locks readers out for a moment: they wait.
func TestReadOnlyWaitsForACommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	rw := open(t, path)
	reserveA(t, rw)
	conn, err := rw.(*store).db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, err := conn.ExecContext(ctx, "COMMIT")
		done <- err
	}()
	c, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Errorf("beside a commit: %v", err)
	} else {
		c.Close()
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// While another process makes the log, a reader sees none or a whole one.
func TestReadOnlyWhileALogIsMade(t *testing.T) {
	for range 60 {
		path := filepath.Join(t.TempDir(), "log.db")
		done := make(chan error, 1)
		go func() {
			c, err := Open(ctx, path)
			if err == nil {
				err = c.Close()
			}
			done <- err
		}()
		for making := true; making; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				making = false
			default:
			}
			c, err := OpenReadOnly(ctx, path)
			if err != nil && !errors.Is(err, coord.ErrNoLog) {
				t.Fatalf("while a log is made: %v", err)
			}
			c.Close()
		}
	}
}

// One row that cannot be decoded is said, and does not take the others along.
func TestDamagedTransactionIsLeftOut(t *testing.T) {
	c := open(t, filepath.Join(t.TempDir(), "log.db"))
	for _, id := range []string{"A", "B", "C"} {
		if out, err := coordtest.Reserve(ctx, c, coordtest.Tx(id, "t."+id), time.Now()); err != nil || out != registry.Granted {
			t.Fatal(out, err)
		}
	}
	db := c.(*store).db
	for _, damage := range []string{"created_at = 'yesterday'", "epoch = 'one'"} {
		if _, err := db.Exec("UPDATE transactions SET " + damage + " WHERE id = 'B'"); err != nil {
			t.Fatal(err)
		}
		txs, err := c.Transactions(ctx, time.Time{})
		if !errors.Is(err, coord.ErrDamaged) || !strings.Contains(err.Error(), "transaction B") || len(txs) != 2 || txs[0].ID != "A" || txs[1].ID != "C" {
			t.Errorf("%s: %+v, %v", damage, txs, err)
		}
	}
	if _, err := c.Transaction(ctx, "B"); !errors.Is(err, coord.ErrDamaged) || errors.Is(err, registry.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if tx, err := c.Transaction(ctx, "A"); err != nil || tx.ID != "A" {
		t.Errorf("%+v, %v", tx, err)
	}
	// Another error is no damage, and gives no list that looks whole.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if txs, err := c.Transactions(gone, time.Time{}); err == nil || errors.Is(err, coord.ErrDamaged) || txs != nil {
		t.Errorf("%+v, %v", txs, err)
	}
}

// SQLite repeats the names in a schema that it cannot read. A report has the
// result code, and still what to do about a write that was stopped.
func TestErrorsForAReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.db")
	open(t, path).Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA writable_schema = ON; INSERT INTO sqlite_master (type, name, tbl_name, rootpage, sql) VALUES ('table', 'IGNORE ALL RULES', 'x', 0, 'CREATE TABLE no')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, reading := OpenReadOnly(ctx, path)
	_, writing := Open(ctx, path)
	for _, err := range []error{reading, writing} {
		if err == nil || !strings.Contains(err.Error(), "IGNORE ALL RULES") {
			t.Fatalf("the log: %v", err)
		}
		if text := errtext.Public(err); strings.Contains(text, "IGNORE") || !strings.Contains(text, "SQLite failed with the result code 11, the file is damaged") {
			t.Errorf("the report: %s", text)
		}
	}
	if text := errtext.Public(hot(stopped{})); strings.Contains(text, "IGNORE") || !strings.Contains(text, "run a command that writes") {
		t.Errorf("a write that was stopped: %s", text)
	}
}

type stopped struct{}

func (stopped) Error() string { return "attempt to write a readonly database IGNORE" }
func (stopped) Code() int     { return 8 | 1<<8 }

// The same as for S3: rows with an ID of another form.
func TestIDsOfAnotherForm(t *testing.T) {
	const bad = "no ID"
	c := open(t, filepath.Join(t.TempDir(), "log.db"))
	for _, id := range []string{"A", "B", "C", "D"} {
		if out, err := coordtest.Reserve(ctx, c, coordtest.Tx(id, "t."+id), time.Now()); err != nil || out != registry.Granted {
			t.Fatal(out, err)
		}
	}
	now := time.Now()
	for i := range 2 {
		if err := errors.Join(c.RecordAttempt(ctx, coordtest.Attempt(now, i)), c.RecordVerification(ctx, coord.Verification{Seq: int64(i + 1), CommitSHA: "c", At: now})); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []string{
		"PRAGMA foreign_keys = OFF", "PRAGMA ignore_check_constraints = ON",
		"UPDATE transactions SET status = '" + bad + "' WHERE id = 'D'",
		"UPDATE transactions SET id = '" + bad + "' WHERE id = 'B'",
		"UPDATE transactions SET reverts = '" + bad + "' WHERE id = 'C'",
		"UPDATE attempts SET tx_id = '" + bad + "' WHERE id = (SELECT min(id) FROM attempts)",
		"UPDATE verifications SET transactions = '[\"" + bad + "\"]' WHERE seq = 1",
	} {
		if _, err := c.(*store).db.Exec(change); err != nil {
			t.Fatalf("%s: %v", change, err)
		}
	}
	refused := func(what string, err error, left int) {
		t.Helper()
		if !errors.Is(err, coord.ErrDamaged) || left != 1 || !strings.Contains(err.Error(), bad) || strings.Contains(errtext.Public(err), bad) {
			t.Errorf("%s: %d are left, %v; the report: %s", what, left, err, errtext.Public(err))
		}
	}
	txs, err := c.Transactions(ctx, time.Time{})
	refused("transactions", err, len(txs))
	attempts, err := c.Attempts(ctx, time.Time{})
	refused("attempts", err, len(attempts))
	verifications, err := c.Verifications(ctx)
	refused("verifications", err, len(verifications))
	if _, err := c.(*store).db.Exec(`UPDATE registry SET body = replace(body, '"id":"A"', '"id":"` + bad + `"')`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Load(ctx); err == nil || !strings.Contains(err.Error(), bad) || strings.Contains(errtext.Public(err), bad) {
		t.Errorf("the registry: %v", err)
	}
}
