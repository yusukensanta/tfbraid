package s3

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

const day = 24 * time.Hour

// oldEnvelope is registry.json as tfbraid v0.2.2 to v0.2.7 read and wrote it:
// they do not know the field for the index, and leave it out when they write.
type oldEnvelope struct {
	Writes   []string          `json:"writes"`
	Registry registry.Registry `json:"registry"`
}

// oldUpdate changes the registry the way those versions did: the final record
// of each transaction that goes, under tx/ alone, and then the swap.
func oldUpdate(t *testing.T, s *store, change func(registry.Registry) registry.Registry) {
	t.Helper()
	for {
		var env oldEnvelope
		etag, err := s.getJSON(ctx, "registry.json", &env)
		if err != nil {
			t.Fatal(err)
		}
		next := change(env.Registry)
		for _, tx := range env.Registry.Txs {
			if _, kept := next.Find(tx.ID); !kept {
				if err := s.replace(ctx, recordKey(tx.ID), tx); err != nil {
					t.Fatal(err)
				}
			}
		}
		err = s.put(ctx, "registry.json", oldEnvelope{Writes: append(env.Writes, rand.Text()), Registry: next}, etag)
		if errors.Is(err, errCondition) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		return
	}
}

// forgetAt returns the change that forgets what ended before a time.
func forgetAt(at time.Time) func(registry.Registry) registry.Registry {
	return func(reg registry.Registry) registry.Registry { return registry.Prune(reg, at, registry.Options{}) }
}

// end reserves a transaction, gives it two events, and aborts it at a time.
func end(t *testing.T, c coord.Coordinator, id string, at time.Time) {
	t.Helper()
	reserve(t, c, id)
	for _, typ := range []string{"journal_begun", "journal_complete"} {
		if err := c.AppendEvent(ctx, id, coord.Event{At: at, Type: typ}); err != nil {
			t.Fatal(err)
		}
	}
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Advance(reg, id, 1, registry.Aborted, at, registry.DefaultOptions())
	})
}

// indexOf returns what the registry says about the index, and the keys of the
// entries, without the prefix of the coordinator.
func indexOf(t *testing.T, f *fake) (said string, entries []string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var env envelope
	if err := json.Unmarshal(f.objects[prefix+"/registry.json"], &env); err != nil {
		t.Fatal(err)
	}
	for key := range f.objects {
		if rest, ok := strings.CutPrefix(key, prefix+"/"+indexKey); ok {
			entries = append(entries, rest)
		}
	}
	slices.Sort(entries)
	return env.Index, entries
}

// history returns the IDs of the transactions since a time, and what the call
// asked of the store.
func history(t *testing.T, f *fake, c coord.Coordinator, since time.Time) (ids string, asked cost) {
	t.Helper()
	asked = f.measure(func() {
		txs, err := c.Transactions(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		for _, tx := range txs {
			ids += tx.ID + " "
		}
	})
	return ids, asked
}

func readOnly(t *testing.T, f *fake) coord.Coordinator {
	t.Helper()
	_, client := f.client(t)
	c, err := OpenReadOnly(ctx, client, "bucket", prefix)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// underTx counts the listed keys that are under tx/, where the events are.
func underTx(f *fake) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range f.listed {
		if strings.HasPrefix(key, prefix+"/tx/") {
			n++
		}
	}
	return n
}

// Issue 88: the history is found without listing the objects of the events,
// and what is older than the time that is asked for is not listed at all.
func TestTransactionsListsNoEvents(t *testing.T) {
	f, client := newFake(t)
	f.pageSize = 2
	c := open(t, client)
	const n = 12
	for i := range n {
		end(t, c, fmt.Sprintf("T%02d", i), t0.Add(time.Duration(i)*day))
	}
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		return forgetAt(t0.Add((n - 2) * day))(reg), nil
	})
	if said, entries := indexOf(t, f); said != indexComplete || len(entries) != n-2 {
		t.Fatalf("the index is %q with %d entries", said, len(entries))
	}
	for _, reader := range []coord.Coordinator{c, readOnly(t, f)} {
		for _, ignore := range []bool{false, true} {
			f.ignoreStart = ignore
			got, asked := history(t, f, reader, time.Time{})
			if len(strings.Fields(got)) != n || asked.events != 0 || underTx(f) != 0 || asked.listed != n-2 || asked.gets != 1+n-2 || asked.puts != 0 {
				t.Errorf("all: %s: %s", got, asked)
			}
			// Three of the forgotten ones ended at the time or later.
			got, asked = history(t, f, reader, t0.Add((n-5)*day))
			if got != "T07 T08 T09 T10 T11 " || underTx(f) != 0 || asked.gets != 1+3 || !ignore && asked.listed != 3 {
				t.Errorf("the last five, store ignores the start: %t: %s: %s", ignore, got, asked)
			}
		}
	}
}

// A coordinator that tfbraid v0.2.2 to v0.2.7 wrote has no index. It is read
// completely, the slow way, and the first process that may write builds the
// index from it.
func TestHistoryOfOlderVersionsIsReadAndIndexed(t *testing.T) {
	const n = 60
	now := t0.Add(400 * day)
	f, client := newFake(t)
	f.pageSize = 50
	oldHistory(t, f, n, now)
	sinces := []time.Time{{}, now.Add(-40 * time.Hour), now.Add(-30 * time.Hour), now.Add(-time.Hour), now}
	ro := readOnly(t, f)
	var want []string
	for i, since := range sinces {
		got, asked := history(t, f, ro, since)
		want = append(want, got)
		if count := len(strings.Fields(got)); count != []int{n, 40, 30, 1, 0}[i] {
			t.Errorf("since %s: %d transactions", since, count)
		}
		if asked.puts != 0 || asked.events == 0 {
			t.Errorf("a process that only reads: %s", asked)
		}
	}
	if said, entries := indexOf(t, f); said != "" || len(entries) != 0 {
		t.Fatalf("a process that only reads left an index: %q, %v", said, entries)
	}

	// It does not matter which time the first one asks for.
	rw := open(t, client)
	if got, _ := history(t, f, rw, sinces[3]); got != want[3] {
		t.Errorf("while the index is built: %s, want %s", got, want[3])
	}
	said, entries := indexOf(t, f)
	if said != indexComplete || len(entries) != n-costKept {
		t.Fatalf("the index is %q with %d entries, want one for each of the %d records", said, len(entries), n-costKept)
	}
	for _, reader := range []coord.Coordinator{ro, rw} {
		for i, since := range sinces {
			got, asked := history(t, f, reader, since)
			if got != want[i] || asked.events != 0 || underTx(f) != 0 || asked.puts != 0 {
				t.Errorf("with the index, since %s: %s\n got %s\nwant %s", since, asked, got, want[i])
			}
		}
	}
	// An older version still finds every record where it looks for it, and
	// reads the registry.
	var env oldEnvelope
	if _, err := rw.getJSON(ctx, "registry.json", &env); err != nil || len(env.Registry.Txs) != costKept {
		t.Errorf("the registry as an older version reads it: %d transactions, %v", len(env.Registry.Txs), err)
	}
}

// What this version forgets is where older versions look for it, too.
func TestForgottenTransactionHasBothObjects(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(day))(reg), nil })
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range []string{"/tx/A/record.json", "/records/20260101T000000.000000000Z-A.json"} {
		if _, ok := f.objects[prefix+key]; !ok {
			t.Errorf("%s is not where DESIGN.md 13.6 says: %v", key, f.puts)
		}
	}
	// The entry comes first: a record of this version never lacks one.
	entry, record := slices.Index(f.puts, prefix+"/records/20260101T000000.000000000Z-A.json"), slices.Index(f.puts, prefix+"/tx/A/record.json")
	if entry < 0 || record < entry {
		t.Errorf("the record was written before its entry: %v", f.puts)
	}
}

// An older version that forgets a transaction writes no entry for it. Its
// swap takes back what the registry said about the index, so the transaction
// is found all the same, and the index is completed again.
func TestOlderVersionForgetsAfterTheIndexWasComplete(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(2*day))
	end(t, c, "C", t0.Add(4*day))
	update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(day))(reg), nil })
	ro := readOnly(t, f)
	if got, asked := history(t, f, ro, t0); got != "A B C " || underTx(f) != 0 {
		t.Fatalf("%s: %s", got, asked)
	}

	oldUpdate(t, c, forgetAt(t0.Add(3*day)))
	said, entries := indexOf(t, f)
	if said != "" || len(entries) != 1 {
		t.Fatalf("after the swap of an older version the index is %q with %v: this tests nothing", said, entries)
	}
	for _, since := range []time.Time{t0, t0.Add(2 * day)} {
		if got, asked := history(t, f, ro, since); !strings.Contains(got, "B ") || asked.puts != 0 {
			t.Errorf("since %s, a process that only reads: %s: %s", since, got, asked)
		}
	}
	if got, _ := history(t, f, c, t0.Add(2*day)); got != "B C " {
		t.Errorf("a process that may write: %s", got)
	}
	if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 2 {
		t.Errorf("the index is %q with %v", said, entries)
	}
	if got, asked := history(t, f, ro, t0.Add(2*day)); got != "B C " || underTx(f) != 0 {
		t.Errorf("with the index again: %s: %s", got, asked)
	}

	// An older version that only changes something else does the same, as it
	// cannot say that it forgot nothing; and nothing is lost by it.
	oldUpdate(t, c, func(reg registry.Registry) registry.Registry { reg.Seq++; return reg })
	if said, _ := indexOf(t, f); said != "" {
		t.Errorf("the index is %q after a swap of an older version", said)
	}
	if got, _ := history(t, f, ro, t0); got != "A B C " {
		t.Errorf("after it: %s", got)
	}
}

// onFirstPut runs do once, when the first write of a key with the suffix
// arrives (before) or is stored (after).
func onFirstPut(f *fake, suffix string, before bool, do func()) {
	var done atomic.Bool
	hook := func(key string) {
		if strings.HasSuffix(key, suffix) && done.CompareAndSwap(false, true) {
			do()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if before {
		f.beforePut = hook
	} else {
		f.afterPut = hook
	}
}

func TestIndexIsCompletedBesideOtherProcesses(t *testing.T) {
	// A coordinator of an older version with A forgotten, and B and C ended.
	begin := func(t *testing.T) (*fake, *store, *store) {
		f, client := newFake(t)
		a, b := open(t, client), open(t, client)
		end(t, a, "A", t0)
		end(t, a, "B", t0.Add(2*day))
		end(t, a, "C", t0.Add(4*day))
		oldUpdate(t, a, forgetAt(t0.Add(day)))
		return f, a, b
	}
	all := func(t *testing.T, f *fake, want string) {
		t.Helper()
		ro := readOnly(t, f)
		for _, since := range []time.Time{{}, t0.Add(2 * day), t0.Add(4 * day)} {
			wanted := want
			if !since.IsZero() {
				wanted = want[strings.Index(want, map[time.Time]string{t0.Add(2 * day): "B", t0.Add(4 * day): "C"}[since]):]
			}
			if got, _ := history(t, f, ro, since); got != wanted {
				t.Errorf("since %s: %s, want %s", since, got, wanted)
			}
		}
	}

	t.Run("an older version forgets after the token is there", func(t *testing.T) {
		f, a, b := begin(t)
		// The listing that follows the token may or may not see the record of
		// B. Either way nobody may say that the index is complete.
		onFirstPut(f, "/registry.json", false, func() { oldUpdate(t, b, forgetAt(t0.Add(3*day))) })
		if got, _ := history(t, f, a, time.Time{}); got != "A B C " {
			t.Errorf("%s", got)
		}
		if said, _ := indexOf(t, f); said != "" {
			t.Fatalf("the index is %q although an older version forgot a transaction meanwhile", said)
		}
		all(t, f, "A B C ")
		if got, _ := history(t, f, a, time.Time{}); got != "A B C " {
			t.Errorf("%s", got)
		}
		if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 2 {
			t.Errorf("the index is %q with %v", said, entries)
		}
		all(t, f, "A B C ")
	})

	t.Run("an older version forgets before the token is there", func(t *testing.T) {
		f, a, b := begin(t)
		// The reader has the registry with B in it. B must get its entry
		// although the reader takes it from that registry.
		onFirstPut(f, "/registry.json", true, func() { oldUpdate(t, b, forgetAt(t0.Add(3*day))) })
		if got, _ := history(t, f, a, time.Time{}); got != "A B C " {
			t.Errorf("%s", got)
		}
		if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 2 {
			t.Fatalf("the index is %q with %v", said, entries)
		}
		all(t, f, "A B C ")
	})

	t.Run("this version forgets meanwhile", func(t *testing.T) {
		f, a, b := begin(t)
		onFirstPut(f, "/registry.json", false, func() {
			update(t, b, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(3 * day))(reg), nil })
		})
		if got, _ := history(t, f, a, time.Time{}); got != "A B C " {
			t.Errorf("%s", got)
		}
		// Its swap kept the token, and it wrote the entry of B itself.
		if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 2 {
			t.Fatalf("the index is %q with %v", said, entries)
		}
		all(t, f, "A B C ")
	})

	t.Run("the process stops before it is done", func(t *testing.T) {
		f, a, b := begin(t)
		f.next("-A.json", loseRequest, loseRequest, loseRequest)
		if got, _ := history(t, f, a, time.Time{}); got != "A B C " {
			t.Errorf("the answer depends on the index: %s", got)
		}
		said, entries := indexOf(t, f)
		if said == "" || said == indexComplete || len(entries) != 0 {
			t.Fatalf("the index is %q with %v: this tests nothing", said, entries)
		}
		all(t, f, "A B C ")
		// Another process continues under the token that is there.
		puts := f.count("/registry.json")
		if got, _ := history(t, f, b, time.Time{}); got != "A B C " {
			t.Errorf("%s", got)
		}
		if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 1 || f.count("/registry.json") != puts+1 {
			t.Errorf("the index is %q with %v", said, entries)
		}
		all(t, f, "A B C ")
	})

	t.Run("two processes at once, with faults", func(t *testing.T) {
		f, a, b := begin(t)
		flaky(f)
		var wg sync.WaitGroup
		for _, c := range []*store{a, b, a, b} {
			wg.Go(func() {
				txs, err := c.Transactions(ctx, time.Time{})
				if err != nil || len(txs) != 3 {
					t.Errorf("%d transactions, %v", len(txs), err)
				}
			})
		}
		wg.Wait()
		history(t, f, a, time.Time{}) // whoever lost the race for the registry gave up for this time
		if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 1 {
			t.Errorf("the index is %q with %v", said, entries)
		}
		all(t, f, "A B C ")
	})
}

// A swap of this version that loses leaves entries behind, and so does a
// process that dies between the entry and the record. Neither adds a
// transaction to the history or takes one away.
func TestEntriesOfSwapsThatFailed(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(2*day))
	reg, v, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The entry is stored, the record is not, and the registry keeps A.
	f.next("/tx/A/record.json", loseRequest, loseRequest, loseRequest)
	if err := c.Swap(ctx, v, forgetAt(t0.Add(day))(reg)); err == nil {
		t.Fatal("swap succeeded without the final record")
	}
	if _, entries := indexOf(t, f); len(entries) != 1 {
		t.Fatalf("entries %v: this tests nothing", entries)
	}
	ro := readOnly(t, f)
	if got, _ := history(t, f, ro, time.Time{}); got != "A B " {
		t.Errorf("with an entry for a transaction that the registry has: %s", got)
	}
	// An older version forgets it. The entry is there already, and right.
	oldUpdate(t, c, forgetAt(t0.Add(day)))
	if got, _ := history(t, f, c, time.Time{}); got != "A B " {
		t.Errorf("%s", got)
	}
	if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 1 {
		t.Errorf("the index is %q with %v", said, entries)
	}
	if got, asked := history(t, f, ro, t0); got != "A B " || underTx(f) != 0 {
		t.Errorf("%s: %s", got, asked)
	}
	// A swap that would have forgotten B stored both and lost: the registry
	// has B, and it is there once.
	b := reg.Txs[1]
	if err := errors.Join(c.replace(ctx, indexEntry(b.ID, b), indexed{b.ID}), c.replace(ctx, recordKey(b.ID), b)); err != nil {
		t.Fatal(err)
	}
	if got, asked := history(t, f, ro, time.Time{}); got != "A B " || asked.gets != 2 {
		t.Errorf("with the record of a transaction that the registry has: %s: %s", got, asked)
	}
	// A second entry for a transaction does not make it count twice.
	f.mu.Lock()
	f.objects[prefix+"/records/20260101T000000.000000001Z-A.json"] = []byte("{}")
	// What only looks like an entry is not read.
	f.objects[prefix+"/records/A.json"] = []byte("{}")
	f.objects[prefix+"/records/20260101T000000.000000000Z-A.json.bak"] = []byte("{}")
	f.objects[prefix+"/records/20260101T000000.000000000Z-.json"] = []byte("{}")
	f.objects[prefix+"/records/20260101T000000.000000000Z-A/B.json"] = []byte("{}")
	f.mu.Unlock()
	if got, _ := history(t, f, ro, time.Time{}); got != "A B " {
		t.Errorf("with more entries: %s", got)
	}
	// A rule of the bucket deleted the record and left the entry: the
	// transaction is gone, as it was before there was an index.
	f.mu.Lock()
	delete(f.objects, prefix+"/tx/A/record.json")
	f.mu.Unlock()
	if got, _ := history(t, f, ro, time.Time{}); got != "B " {
		t.Errorf("without the record: %s", got)
	}
}

// The time in an entry may never be before the time of the record. A
// transaction that ended keeps its time. One that still holds does not, so
// its entry, which only a swap that removes it out of turn writes, is found
// for every time.
func TestEntryOfATransactionThatChangedLater(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(day))(reg), nil })
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		tx := coordtest.Tx("H", "t.H")
		tx.SnapshotSeq = reg.Seq
		next, d, err := registry.Reserve(reg, tx, false, t0.Add(2*day), registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			err = fmt.Errorf("reserve H: %s", d.Outcome)
		}
		return next, err
	})
	without := func(reg registry.Registry) registry.Registry {
		reg.Txs = slices.DeleteFunc(slices.Clone(reg.Txs), func(tx registry.Tx) bool { return tx.ID == "H" })
		return reg
	}
	// A swap that removes H writes its entry and loses.
	reg, v, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	onFirstPut(f, "/registry.json", true, func() {
		oldUpdate(t, c, func(reg registry.Registry) registry.Registry { reg.Seq++; return reg })
	})
	if err := c.Swap(ctx, v, without(reg)); !errors.Is(err, coord.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict: this tests nothing", err)
	}
	if _, entries := indexOf(t, f); !slices.Contains(entries, stampAlways+"-H.json") {
		t.Fatalf("entries %v", entries)
	}
	// H goes on, and an older version removes it.
	later := t0.Add(10 * day)
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Advance(reg, "H", 1, registry.Applying, later, registry.DefaultOptions())
	})
	oldUpdate(t, c, without)
	if got, _ := history(t, f, c, later); got != "H " {
		t.Errorf("while the index is completed: %s", got)
	}
	if said, _ := indexOf(t, f); said != indexComplete {
		t.Fatalf("the index is %q", said)
	}
	if got, asked := history(t, f, readOnly(t, f), later); got != "H " || underTx(f) != 0 {
		t.Errorf("with the index: %s: %s", got, asked)
	}
}

// A person puts an old registry.json back: a transaction that had landed and
// was forgotten is there again, lands again, and is forgotten again. The entry
// of the first time says nothing about the record of the second.
func TestTransactionThatIsForgottenTwice(t *testing.T) {
	for name, fieldLeft := range map[string]bool{"the field was taken out": false, "the field was left in": true} {
		t.Run(name, func(t *testing.T) {
			f, client := newFake(t)
			c := open(t, client)
			end(t, c, "A", t0)
			reserve(t, c, "X")
			update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(day))(reg), nil })
			move := func(to registry.Status, at time.Time) {
				update(t, c, func(reg registry.Registry) (registry.Registry, error) {
					return registry.Advance(reg, "X", 1, to, at, registry.DefaultOptions())
				})
			}
			for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
				move(to, t0.Add(day))
			}
			backup := string(f.objects[prefix+"/registry.json"])
			move(registry.Landed, t0.Add(2*day))
			update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(3 * day))(reg), nil })

			const field = `"index":"complete",`
			if !strings.Contains(backup, field) {
				t.Fatalf("no index in %s: this tests nothing", backup)
			}
			if !fieldLeft {
				backup = strings.Replace(backup, field, "", 1)
			}
			f.modified = map[string]time.Time{}
			for key := range f.objects {
				f.modified[key] = t0.Add(3 * day)
			}
			f.objects[prefix+"/registry.json"] = []byte(backup)
			move(registry.Landed, t0.Add(5*day))
			oldUpdate(t, c, forgetAt(t0.Add(6*day)))
			f.modified[prefix+"/"+recordKey("X")] = t0.Add(6 * day)

			for _, when := range []string{"while the index is completed", "with the index"} {
				for since, want := range map[time.Duration]string{0: "A X ", 4 * day: "X ", 6 * day: ""} {
					if got, _ := history(t, f, c, t0.Add(since)); got != want {
						t.Errorf("%s, since %s: %q, want %q", when, since, got, want)
					}
				}
			}
			if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 3 {
				t.Errorf("the index is %q with %v", said, entries)
			}
		})
	}
}

// A process that cannot begin the index says why the reading takes long.
func TestIndexThatCannotBeBegun(t *testing.T) {
	f, client := newFake(t)
	end(t, open(t, client), "A", t0)
	var log []string
	c, err := Open(ctx, client, "bucket", prefix, Log(func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }))
	if err != nil {
		t.Fatal(err)
	}
	oldUpdate(t, c.(*store), forgetAt(t0.Add(day)))
	f.fault = func(key string, _ []byte) fault {
		if strings.HasSuffix(key, "/registry.json") {
			return loseRequest
		}
		return none
	}
	if got, _ := history(t, f, c, t0); got != "A " || len(log) != 1 || !strings.Contains(log[0], "could not be begun") {
		t.Errorf("%q, log %q", got, log)
	}
}

func TestIndexKeys(t *testing.T) {
	tx := coordtest.Tx("01ARZ3NDEKTSV4RRFFQ69G5FAV", "t.a")
	tx.Status = registry.Landed
	at := func(s string) time.Time {
		at, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	var keys []string
	// In the order of the times; as texts in RFC 3339 they have another one.
	for _, s := range []string{"0001-01-01T00:00:00Z", "2026-03-01T10:00:00+09:00", "2026-03-01T01:00:00.5Z", "2026-03-01T01:00:01Z", "9999-12-31T23:59:59.999999999Z"} {
		tx.UpdatedAt = at(s)
		key := indexEntry(tx.ID, tx)
		if id, ok := indexedID(key); !ok || id != tx.ID {
			t.Errorf("%s: the ID of %s is %q, %t", s, key, id, ok)
		}
		keys = append(keys, key)
	}
	if !slices.IsSorted(keys) || keys[1] != "records/20260301T010000.000000000Z-01ARZ3NDEKTSV4RRFFQ69G5FAV.json" {
		t.Errorf("keys %v", keys)
	}
	// What cannot stand in a key, or can still change, is found for every time.
	for name, change := range map[string]func(*registry.Tx){
		"holds":      func(tx *registry.Tx) { tx.Status = registry.Committed },
		"year 10000": func(tx *registry.Tx) { tx.UpdatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) },
		"before 0":   func(tx *registry.Tx) { tx.UpdatedAt = time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC) },
	} {
		other := tx
		change(&other)
		if key := indexEntry(other.ID, other); key != "records/"+stampAlways+"-"+other.ID+".json" {
			t.Errorf("%s: %s", name, key)
		}
	}
	if !reflect.DeepEqual(len(stampAlways), len(stampLayout)) {
		t.Error("the two forms of a time differ in length")
	}
}

// The index of a new coordinator is complete from the start, and no process
// ever lists tx/ for it. A swap of an older version takes the word back, and
// no swap gives it again: only a process that has listed the records knows.
func TestIndexOfANewCoordinator(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	if said, _ := indexOf(t, f); said != indexComplete {
		t.Errorf("the index of a new coordinator is %q", said)
	}
	forget := func(at time.Time) {
		update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(at)(reg), nil })
	}
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(2*day))
	forget(t0.Add(day))
	if got, asked := history(t, f, c, time.Time{}); got != "A B " || underTx(f) != 0 {
		t.Errorf("%s: %s", got, asked)
	}
	oldUpdate(t, c, func(reg registry.Registry) registry.Registry { reg.Seq++; return reg })
	forget(t0.Add(3 * day))
	if said, entries := indexOf(t, f); said != "" || len(entries) != 2 {
		t.Errorf("the index is %q with %v", said, entries)
	}
	if got, _ := history(t, f, c, time.Time{}); got != "A B " {
		t.Errorf("%s", got)
	}
	if said, _ := indexOf(t, f); said != indexComplete {
		t.Errorf("the index is %q", said)
	}
}

// A record that does not decode does not keep the index from being completed,
// and is reported as before. Where the store does not say when it was written,
// that is whatever time is asked for.
func TestDamagedRecordInTheIndex(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	end(t, c, "B", t0)
	oldUpdate(t, c, forgetAt(t0.Add(day)))
	f.mu.Lock()
	// It has a status and no time that can be read.
	f.objects[prefix+"/tx/A/record.json"] = []byte(`{"id":"A","status":"ABORTED","updated_at":1}`)
	f.mu.Unlock()
	for _, since := range []time.Time{{}, t0.Add(day)} {
		for range 2 { // while the index is completed, and with it
			txs, err := c.Transactions(ctx, since)
			if !errors.Is(err, coord.ErrDamaged) || since.IsZero() && (len(txs) != 1 || txs[0].ID != "B") {
				t.Errorf("since %s: %v, %v", since, txs, err)
			}
		}
	}
	if _, entries := indexOf(t, f); !slices.Contains(entries, stampAlways+"-A.json") {
		t.Errorf("a record without a time is not found for every time: %v", entries)
	}
	if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 2 {
		t.Errorf("the index is %q with %v", said, entries)
	}
}

// A damaged record is reported for the times for which it was read before
// there was an index: an old one does not stop a command that asks for lately.
func TestOldDamagedRecordInTheIndex(t *testing.T) {
	for what, record := range map[string]string{
		"cut off": `{"id":"A",`, "another form": `{"id":"A","status":"no status","updated_at":"2030-01-01T00:00:00Z"}`,
	} {
		t.Run(what, func(t *testing.T) { oldDamagedRecord(t, record) })
	}
}

func oldDamagedRecord(t *testing.T, record string) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(400*day))
	oldUpdate(t, c, forgetAt(t0.Add(401*day)))
	written := t0.Add(2 * day)
	f.mu.Lock()
	f.objects[prefix+"/tx/A/record.json"] = []byte(record)
	f.modified = map[string]time.Time{prefix + "/tx/A/record.json": written}
	f.mu.Unlock()
	ro := readOnly(t, f)
	ask := func(when string) {
		for since, damaged := range map[time.Time]bool{{}: true, written.Add(maxSkew): true, written.Add(maxSkew + 1): false, t0.Add(400 * day): false} {
			txs, err := ro.Transactions(ctx, since)
			if errors.Is(err, coord.ErrDamaged) != damaged || !damaged && err != nil || len(txs) != 1 || txs[0].ID != "B" {
				t.Errorf("%s, since %s: %v, %v", when, since, txs, err)
			}
		}
	}
	ask("without the index")
	if got, _ := history(t, f, c, t0.Add(400*day)); got != "B " {
		t.Errorf("%s", got)
	}
	if said, _ := indexOf(t, f); said != indexComplete {
		t.Fatalf("the index is %q", said)
	}
	ask("with the index")
}

// A coordinator that lost registry.json and was started empty again still has
// the records from before. They have no entries if an older version wrote
// them, so a new registry does not say that the index is complete.
func TestStartedEmptyBesideOldRecords(t *testing.T) {
	for name, older := range map[string]bool{"by this version": false, "by an older version": true} {
		t.Run(name, func(t *testing.T) {
			f, client := newFake(t)
			c := open(t, client)
			end(t, c, "A", t0)
			oldUpdate(t, c, forgetAt(t0.Add(day)))
			f.mu.Lock()
			delete(f.objects, prefix+"/registry.json")
			delete(f.objects, prefix+"/probe.json")
			f.mu.Unlock()
			c = open(t, client)
			if older {
				oldUpdate(t, c, func(reg registry.Registry) registry.Registry { return reg })
			}
			if said, _ := indexOf(t, f); said != "" {
				t.Errorf("the index is %q", said)
			}
			end(t, c, "B", t0.Add(3*day))
			update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(t0.Add(4 * day))(reg), nil })
			for _, r := range []coord.Coordinator{readOnly(t, f), c, c} {
				if got, _ := history(t, f, r, time.Time{}); got != "A B " {
					t.Errorf("%s", got)
				}
			}
			if said, entries := indexOf(t, f); said != indexComplete || len(entries) != 2 {
				t.Errorf("the index is %q with %v", said, entries)
			}
		})
	}
}

// A role that may do what a tfbraid without the index needs, and not more,
// works as before: with a line in the log, and the history costs what it did.
func TestRoleWithoutTheIndex(t *testing.T) {
	f, client := newFake(t)
	var log []string
	s, err := Open(ctx, client, "bucket", prefix, Log(func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }))
	if err != nil {
		t.Fatal(err)
	}
	c := s.(*store)
	forget := func(at time.Time) {
		t.Helper()
		update(t, c, func(reg registry.Registry) (registry.Registry, error) { return forgetAt(at)(reg), nil })
	}
	said := func(want string) {
		t.Helper()
		if len(log) != 1 || !strings.Contains(log[0], want) {
			t.Errorf("the log has not one line with %q: %q", want, log)
		}
		log = nil
	}
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(5*day))

	f.denyPut = prefix + "/records/"
	forget(t0.Add(day))
	said("could not be written")
	if word, entries := indexOf(t, f); word != "" || len(entries) != 0 {
		t.Errorf("the index is %q with %v", word, entries)
	}
	for range 2 {
		if got, _ := history(t, f, c, time.Time{}); got != "A B " {
			t.Errorf("%s", got)
		}
		said("is not complete")
	}
	if word, _ := indexOf(t, f); word == indexComplete {
		t.Error("the index is said to be complete, and has no entry")
	}

	f.denyPut = "" // a job with another role makes it
	history(t, f, c, time.Time{})
	if word, _ := indexOf(t, f); word != indexComplete || len(log) != 0 {
		t.Errorf("the index is %q; %q", word, log)
	}
	f.denyList = prefix + "/records/"
	if got, _ := history(t, f, c, time.Time{}); got != "A B " {
		t.Errorf("%s", got)
	}
	said("may not be read")
	if word, _ := indexOf(t, f); word != indexComplete {
		t.Errorf("a role that may not read the index changed it to %q", word)
	}
}

// A record that cannot be read now has an unknown time. The index is not said
// to be complete without it.
func TestUnreadableRecordKeepsTheIndexOpen(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(400*day))
	oldUpdate(t, c, forgetAt(t0.Add(401*day)))
	f.modified = map[string]time.Time{prefix + "/tx/A/record.json": t0.Add(day)}
	f.failGet = func(key string) int {
		if key == prefix+"/tx/A/record.json" {
			return 403
		}
		return 0
	}
	if got, _ := history(t, f, c, t0.Add(399*day)); got != "B " {
		t.Errorf("%s", got)
	}
	if said, _ := indexOf(t, f); said == indexComplete || said == "" {
		t.Errorf("the index is %q", said)
	}
	f.failGet = nil
	for range 2 {
		if got, _ := history(t, f, c, time.Time{}); got != "A B " {
			t.Errorf("%s", got)
		}
	}
	if said, _ := indexOf(t, f); said != indexComplete {
		t.Errorf("the index is %q", said)
	}
}

// An older version forgets a transaction between the last look at the token
// and the write that would replace it. That write is refused, and it is not
// repeated: the token is gone, and the index lacks an entry.
func TestOlderVersionSwapsBeforeTheLastWrite(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end(t, c, "A", t0)
	end(t, c, "B", t0.Add(day/2))
	oldUpdate(t, c, forgetAt(t0.Add(day/4)))
	writes := 0
	f.mu.Lock()
	f.beforePut = func(key string) {
		if key != prefix+"/registry.json" {
			return
		}
		if writes++; writes == 2 { // the first one stored the token
			oldUpdate(t, c, forgetAt(t0.Add(day)))
		}
	}
	f.mu.Unlock()
	if got, _ := history(t, f, c, time.Time{}); got != "A B " {
		t.Errorf("%s", got)
	}
	if said, entries := indexOf(t, f); writes < 3 || said != "" || len(entries) != 1 {
		t.Errorf("after %d swaps the index is %q with %v", writes, said, entries)
	}
	for range 2 {
		if got, _ := history(t, f, c, time.Time{}); got != "A B " {
			t.Errorf("%s", got)
		}
	}
	if said, _ := indexOf(t, f); said != indexComplete {
		t.Errorf("the index is %q", said)
	}
}
