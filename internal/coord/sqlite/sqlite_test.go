package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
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
	if _, err := c.(*store).db.Exec(`UPDATE registry SET body = '{"version": 4}'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Load(ctx); err == nil || !strings.Contains(err.Error(), "format 4") {
		t.Errorf("err = %v", err)
	}
}
