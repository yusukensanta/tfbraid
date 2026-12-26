package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
)

// oldest makes a log as tfbraid made it at schema version 2, the oldest that
// has a migration, and returns its path. testdata/schema_v2.sql is the schema
// of that time, unchanged.
func oldest(t *testing.T) string {
	t.Helper()
	old, err := os.ReadFile("testdata/schema_v2.sql")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(string(old) + "; PRAGMA user_version = 2"); err != nil {
		t.Fatal(err)
	}
	if migrations[2] == "" || migrations[1] != "" {
		t.Fatal("version 2 is not the oldest schema with a migration any more: this test needs the schema of the oldest")
	}
	return path
}

var checkIn = regexp.MustCompile(`(?i)CHECK\s*\(\s*(\w+)\s+IN\s*\(([^()]*)\)\s*\)`)

// allowed returns, for each column of a table that a CHECK limits to a list
// of words, that list, from the definition that SQLite has of the table.
func allowed(t *testing.T, db *sql.DB, table string) map[string][]string {
	t.Helper()
	var definition string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&definition); err != nil {
		t.Fatal(table, err)
	}
	out := map[string][]string{}
	for _, m := range checkIn.FindAllStringSubmatch(definition, -1) {
		for word := range strings.SplitSeq(m[2], ",") {
			out[m[1]] = append(out[m[1]], strings.Trim(strings.TrimSpace(word), "'"))
		}
	}
	return out
}

// same reports whether two lists have the same words, each once.
func same(a, b []string) bool {
	a, b = slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(a, b) && len(slices.Compact(a)) == len(a)
}

// The words that the log allows for the kind of a transaction, the kind of an
// actor, and the outcome of an attempt are those of the lists in Go, in a log
// that is made now and in one that was migrated from the oldest schema. A
// word that is added to one of them alone fails here: in Go alone, every log
// would refuse the row, and the rates of 13.9 would count less than there was.
func TestTheLogAllowsTheWordsOfTheLists(t *testing.T) {
	lists := map[string]map[string][]string{
		"transactions": {"kind": coord.Kinds, "actor_kind": coord.ActorKinds},
		"attempts":     {"kind": coord.Kinds, "actor_kind": coord.ActorKinds, "outcome": coord.Outcomes},
	}
	for name, path := range map[string]string{
		"a new log":      filepath.Join(t.TempDir(), "new.db"),
		"a migrated log": oldest(t),
	} {
		c := open(t, path)
		db := c.(*store).db
		for table, columns := range lists {
			got := allowed(t, db, table)
			for column, want := range columns {
				if !same(got[column], want) {
					t.Errorf("%s: %s.%s allows %q, and the list in Go is %q", name, table, column, got[column], want)
				}
			}
		}
		// The constraints are in force, and they are all there is: the log
		// takes an attempt with every word, and with no other. Past Check of
		// the attempt, which a newer tfbraid would have changed.
		at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
		insert := func(kind, actor, outcome string) error {
			a := coordtest.Attempt(at, 1)
			_, err := db.Exec(`INSERT OR REPLACE INTO attempts (id, tx_id, kind, actor_kind, began_at, ended_at, outcome,
				queued_ns, replans, planning_ns, applying_ns, claims, writes) VALUES (?,?,?,?,?,?,?,0,0,0,0,0,0)`,
				a.ID, a.TxID, kind, actor, stamp(a.BeganAt), stamp(a.EndedAt), outcome)
			return err
		}
		for _, kind := range coord.Kinds {
			for _, actor := range coord.ActorKinds {
				for _, outcome := range coord.Outcomes {
					if err := insert(kind, actor, outcome); err != nil {
						t.Errorf("%s refuses %s, %s, %s: %v", name, kind, actor, outcome, err)
					}
				}
			}
		}
		for _, other := range [][3]string{
			{"other", coord.ActorKinds[0], coord.Outcomes[0]},
			{coord.Kinds[0], "other", coord.Outcomes[0]},
			{coord.Kinds[0], coord.ActorKinds[0], "other"},
		} {
			if err := insert(other[0], other[1], other[2]); err == nil || !strings.Contains(err.Error(), "CHECK") {
				t.Errorf("%s takes %q: %v", name, other, err)
			}
		}
	}
}
