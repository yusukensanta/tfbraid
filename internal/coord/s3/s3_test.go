package s3

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

const prefix = "tfbraid/v1/scope"

func open(t *testing.T, client *s3.Client) *store {
	t.Helper()
	c, err := Open(ctx, client, "bucket", prefix)
	if err != nil {
		t.Fatal(err)
	}
	return c.(*store)
}

func update(t *testing.T, c coord.Coordinator, f func(registry.Registry) (registry.Registry, error)) {
	t.Helper()
	if _, err := coord.Update(ctx, c, f); err != nil {
		t.Fatal(err)
	}
}

func reserve(t *testing.T, c coord.Coordinator, id string) {
	t.Helper()
	if out, err := coordtest.Reserve(ctx, c, coordtest.Tx(id, "t."+id), t0); err != nil || out != registry.Granted {
		t.Fatalf("reserve %s: %v %v", id, out, err)
	}
}

func TestCoordinator(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		f, client := newFake(t)
		f.pageSize = 1
		return func() coord.Coordinator { return open(t, client) }
	})
}

// TestRealStore runs the same checks against the store that the AWS
// environment variables or profile select. It leaves its objects behind, under
// tfbraid-test/ in the given bucket.
func TestRealStore(t *testing.T) {
	bucket := os.Getenv("TFBRAID_S3_TEST_BUCKET")
	if bucket == "" {
		t.Skip("TFBRAID_S3_TEST_BUCKET is not set")
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = os.Getenv("AWS_ENDPOINT_URL") != ""
	})
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		prefix := "tfbraid-test/" + rand.Text()
		return func() coord.Coordinator {
			c, err := Open(ctx, client, bucket, prefix)
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
	})
}

// flaky makes the first attempt at every write fail in one of the ways that a
// network fails, so that the SDK never gives up.
func flaky(f *fake) {
	n, seen := 0, map[string]bool{}
	f.fault = func(key string, body []byte) fault {
		attempt := key + string(body)
		if seen[attempt] {
			return none
		}
		seen[attempt] = true
		n++
		return []fault{none, loseResponse, conflict, loseRequest}[n%4]
	}
}

// The conformance checks must hold when the network keeps failing, too.
func TestCoordinatorWithFaults(t *testing.T) {
	coordtest.Run(t, func(t *testing.T) func() coord.Coordinator {
		f, client := newFake(t)
		flaky(f)
		return func() coord.Coordinator { return open(t, client) }
	})
}

func TestSwapWithLostResponse(t *testing.T) {
	setSeq := func(c coord.Coordinator, v coord.Version, reg registry.Registry, seq int64) error {
		reg.Seq = seq
		return c.Swap(ctx, v, reg)
	}
	seq := func(t *testing.T, c coord.Coordinator) int64 {
		t.Helper()
		reg, _, err := c.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return reg.Seq
	}

	t.Run("our own first attempt is not a conflict", func(t *testing.T) {
		f, client := newFake(t)
		c := open(t, client)
		reg, v, _ := c.Load(ctx)
		f.next("registry.json", loseResponse)
		before := f.count("registry.json")
		if err := setSeq(c, v, reg, 7); err != nil {
			t.Fatal(err)
		}
		if n := f.count("registry.json") - before; n != 2 {
			t.Errorf("%d attempts, want 2: the SDK no longer repeats, so this test proves nothing", n)
		}
		if got := seq(t, c); got != 7 {
			t.Errorf("seq = %d", got)
		}
	})

	t.Run("others swapped after our first attempt", func(t *testing.T) {
		f, client := newFake(t)
		a, b := open(t, client), open(t, client)
		reg, v, _ := a.Load(ctx)
		f.next("registry.json", loseResponse)
		first := true
		f.afterPut = func(key string) {
			if !first || !strings.HasSuffix(key, "registry.json") {
				return
			}
			first = false
			for range keepWrites - 1 {
				update(t, b, func(r registry.Registry) (registry.Registry, error) { r.Seq++; return r, nil })
			}
		}
		if err := setSeq(a, v, reg, 1000); err != nil {
			t.Fatal(err)
		}
		if got := seq(t, a); got != 1000+keepWrites-1 {
			t.Errorf("seq = %d", got)
		}
	})

	t.Run("another process won", func(t *testing.T) {
		f, client := newFake(t)
		a, b := open(t, client), open(t, client)
		reg, v, _ := a.Load(ctx)
		// b gets in after a's own check of the version, so only If-Match helps.
		f.fault = func(key string, _ []byte) fault {
			f.fault = nil
			env := envelope{Writes: []string{"other"}, Registry: reg}
			env.Registry.Seq = 5
			f.objects[key], _ = json.Marshal(env)
			return none
		}
		if err := setSeq(a, v, reg, 7); !errors.Is(err, coord.ErrConflict) {
			t.Errorf("err = %v, want ErrConflict", err)
		}
		if got := seq(t, b); got != 5 {
			t.Errorf("seq = %d, want 5", got)
		}
	})

	t.Run("unknown outcome is not a conflict", func(t *testing.T) {
		f, client := newFake(t)
		c := open(t, client)
		reg, v, _ := c.Load(ctx)
		f.next("registry.json", loseRequest, loseRequest, loseRequest)
		if err := setSeq(c, v, reg, 7); err == nil || errors.Is(err, coord.ErrConflict) {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("a switch of the mode whose request or response is lost", func(t *testing.T) {
		for name, tt := range map[string]struct {
			faults []fault
			stored bool
		}{"response": {[]fault{loseResponse}, true}, "requests": {[]fault{loseRequest, loseRequest, loseRequest}, false}} {
			f, client := newFake(t)
			c := open(t, client)
			f.next("registry.json", tt.faults...)
			_, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
				return registry.SwitchMode(reg, registry.ModeChange{To: registry.Strict, Actor: registry.Actor{Kind: "system", Name: "s"}})
			})
			if (err == nil) != tt.stored {
				t.Errorf("%s: %v", name, err)
			}
			reg, _, err := c.Load(ctx)
			mode, modeErr := reg.Mode()
			if err != nil || modeErr != nil || (mode == registry.Strict) != tt.stored || (reg.Version == registry.ModeVersion) != tt.stored || (len(reg.ModeChanges) == 1) != tt.stored {
				t.Errorf("%s: %q, format %d, %v, %v", name, mode, reg.Version, err, modeErr)
			}
		}
	})

	t.Run("409 is repeated", func(t *testing.T) {
		f, client := newFake(t)
		c := open(t, client)
		reg, v, _ := c.Load(ctx)
		f.next("registry.json", conflict, conflict)
		if err := setSeq(c, v, reg, 7); err != nil {
			t.Fatal(err)
		}
	})
}

func TestEventWithLostResponseIsStoredOnce(t *testing.T) {
	f, client := newFake(t)
	a, b := open(t, client), open(t, client)
	reserve(t, a, "A")
	var want []coord.Event
	for i, c := range []coord.Coordinator{a, b, a, a} { // a does not know about b's event
		f.next(".json", []fault{loseResponse, none, loseResponse, conflict}[i])
		e := coord.Event{At: t0, Type: fmt.Sprint("e", i)}
		if err := c.AppendEvent(ctx, "A", e); err != nil {
			t.Fatal(err)
		}
		want = append(want, e)
	}
	got, err := b.Events(ctx, "A")
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("events = %v (%v), want %v", got, err, want)
	}
}

// The number of an event is the one in the name of its object, also where
// the numbers leave one out, so that a person finds the object by it.
func TestJournalHasTheNumbersOfTheObjects(t *testing.T) {
	f, client := newFake(t)
	a := open(t, client)
	reserve(t, a, "A")
	for _, kind := range []string{"first", "second"} {
		if err := a.AppendEvent(ctx, "A", coord.Event{At: t0, Type: kind}); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.objects[prefix+"/tx/A/events/00000007.json"] = []byte(`{"write":"w","at":"2026-01-01T00:00:00Z","type":"later"}`)
	f.objects[prefix+"/tx/A/events/note.json"] = []byte(`{"write":"w","at":"2026-01-01T00:00:00Z","type":"by hand"}`)
	f.mu.Unlock()
	got, err := open(t, client).Journal(ctx, "A")
	if err != nil {
		t.Fatal(err)
	}
	var have []string
	for _, e := range got {
		have = append(have, fmt.Sprint(e.N, " ", e.Type))
	}
	if want := []string{"0 by hand", "1 first", "2 second", "7 later"}; !slices.Equal(have, want) {
		t.Errorf("journal = %q, want %q", have, want)
	}
}

// A damaged object is left out of its list, and the error says so and comes
// with the others, for a command that can go on with a part.
func TestDamagedObjectsAreLeftOut(t *testing.T) {
	f, client := newFake(t)
	a := open(t, client)
	attempts := []coord.Attempt{coordtest.Attempt(t0, 1), coordtest.Attempt(t0, 2)}
	for i, x := range attempts {
		if err := a.RecordAttempt(ctx, x); err != nil {
			t.Fatal(err)
		}
		v := coord.Verification{Seq: int64(i + 1), CommitSHA: "c", At: t0}
		if err := a.RecordVerification(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"A", "B"} {
		reserve(t, a, id)
		update(t, a, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, id, 1, registry.Aborted, t0, registry.DefaultOptions())
		})
	}
	update(t, a, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, t0.Add(48*time.Hour), registry.DefaultOptions()), nil
	})
	f.mu.Lock()
	for _, key := range []string{"attempts/" + attempts[0].ID + ".json", "verifications/00000000000000000001.json", "tx/A/record.json"} {
		f.objects[prefix+"/"+key] = []byte(`{"torn`)
	}
	f.mu.Unlock()
	gotA, errA := a.Attempts(ctx, time.Time{})
	gotV, errV := a.Verifications(ctx)
	gotT, errT := a.Transactions(ctx, time.Time{})
	if !errors.Is(errA, coord.ErrDamaged) || len(gotA) != 1 || gotA[0].ID != attempts[1].ID {
		t.Errorf("attempts: %+v, %v", gotA, errA)
	}
	if !errors.Is(errV, coord.ErrDamaged) || len(gotV) != 1 || gotV[0].Seq != 2 {
		t.Errorf("verifications: %+v, %v", gotV, errV)
	}
	if !errors.Is(errT, coord.ErrDamaged) || len(gotT) != 1 || gotT[0].ID != "B" {
		t.Errorf("transactions: %+v, %v", gotT, errT)
	}
}

// Recover counts the events that it has read, from the first, and marks them
// settled. An event that a dying apply appends afterwards must not be among the
// ones counted, whatever else lies under events/.
func TestALateEventIsBehindWhatWasCounted(t *testing.T) {
	f, client := newFake(t)
	a := open(t, client)
	reserve(t, a, "A")
	if err := a.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "journal_begun"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.objects[prefix+"/tx/A/events/zz.json"] = []byte(`{"write":"w","at":"2026-01-01T00:00:00Z","type":"by hand"}`)
	f.mu.Unlock()
	read, err := a.Events(ctx, "A")
	if err != nil || len(read) != 2 {
		t.Fatalf("%+v, %v", read, err)
	}
	late := coord.Event{At: t0, Type: "apply_start", Address: "t.a", Action: "create"}
	if err := a.AppendEvent(ctx, "A", late); err != nil {
		t.Fatal(err)
	}
	after, err := a.Events(ctx, "A")
	if err != nil || len(after) != 3 || !slices.Equal(after[:len(read)], read) || after[len(read)] != late {
		t.Errorf("read %+v, then %+v, %v", read, after, err)
	}
}

// An object under events/ that tfbraid did not name stops no event from being
// appended, and one that does not decode is damage, not an outage.
func TestForeignAndDamagedEventObjects(t *testing.T) {
	f, client := newFake(t)
	a := open(t, client)
	reserve(t, a, "A")
	if err := a.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "first"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.objects[prefix+"/tx/A/events/zz-note.json"] = []byte(`{"write":"w","at":"2026-01-01T00:00:00Z","type":"by hand"}`)
	f.mu.Unlock()
	b := open(t, client) // knows nothing of the number of the last event
	if err := b.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "second"}); err != nil {
		t.Fatal(err)
	}
	got, err := b.Journal(ctx, "A")
	if err != nil || len(got) != 3 || got[0].N != 0 || got[2].Type != "second" || got[2].N != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
	f.mu.Lock()
	f.objects[prefix+"/tx/A/events/00000002.json"] = []byte(`{"torn`)
	f.mu.Unlock()
	if _, err := b.Events(ctx, "A"); !errors.Is(err, coord.ErrDamaged) {
		t.Errorf("%v", err)
	}
}

var someWrites = []coord.Write{
	{Address: "t.A", Action: "update", BeforeDigest: "hmac-sha256:" + strings.Repeat("0", 64), ChangedPaths: []string{"tags"}, RollbackClass: "reversible"},
}

// The list of writes has no condition, so a repetition simply stores it again.
func TestWritesWithFaults(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	reserve(t, c, "A")
	const object = "/tx/A/writes-00000000000000000001.json"
	for name, faults := range map[string][]fault{
		"lost response": {loseResponse}, "lost request": {loseRequest}, "409 is repeated": {conflict, conflict},
	} {
		f.next(object, faults...)
		before := f.count(object)
		if err := c.RecordWrites(ctx, "A", 1, someWrites); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := f.count(object) - before; n != len(faults)+1 {
			t.Errorf("%s: %d attempts, want %d", name, n, len(faults)+1)
		}
		if got, err := open(t, client).Writes(ctx, "A"); err != nil || len(got) != 1 || got[0].Address != "t.A" {
			t.Errorf("%s: writes = %+v, %v", name, got, err)
		}
	}
	if _, ok := f.objects[prefix+object]; !ok {
		t.Errorf("the writes are not where DESIGN.md 13.6 says: %v", f.puts)
	}
	// When the store stays out of reach, the caller hears of it.
	f.next(object, loseRequest, loseRequest, loseRequest)
	if err := c.RecordWrites(ctx, "A", 1, nil); err == nil {
		t.Error("a list that was not stored was reported as stored")
	}
}

// takeOver moves a reserved transaction to the next epoch, the way recover
// does when its holder has stopped.
func takeOver(t *testing.T, c coord.Coordinator, id string) {
	t.Helper()
	later := t0.Add(24 * time.Hour)
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		tx, _ := reg.Find(id)
		if tx.Status == registry.Reserved {
			var err error
			if reg, err = registry.Advance(reg, id, tx.Epoch, registry.Applying, t0, registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		reg, _, err := registry.TakeOver(registry.Expire(reg, later), id, later)
		return reg, err
	})
}

// S3 cannot compare the epoch and store the list in one step, so each epoch
// has an object of its own, and the registry says which one counts.
func TestWritesOfEachEpoch(t *testing.T) {
	list := func(outcome string) []coord.Write {
		w := someWrites[0]
		w.Outcome = outcome
		return []coord.Write{w}
	}
	object := func(epoch int64) string { return fmt.Sprintf("%s/tx/A/writes-%020d.json", prefix, epoch) }
	for name, faults := range map[string]func(*fake){"": func(*fake) {}, "with faults": flaky} {
		t.Run(name, func(t *testing.T) {
			f, client := newFake(t)
			faults(f)
			lost, heir := open(t, client), open(t, client)
			reserve(t, lost, "A")
			stored := func(want string) {
				t.Helper()
				for _, c := range []coord.Coordinator{lost, heir} {
					got, err := c.Writes(ctx, "A")
					if err != nil || len(got) != 1 || got[0].Outcome != want {
						t.Errorf("writes = %+v, %v, want the list with outcome %q", got, err, want)
					}
				}
			}
			if got, err := heir.Writes(ctx, "A"); err != nil || len(got) != 0 {
				t.Errorf("writes of a new transaction = %+v, %v", got, err)
			}

			// A version of tfbraid from before the epochs were in the names
			// recorded under one name. That list is still found, as the oldest.
			body, err := json.Marshal(written{list("")})
			if err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.objects[prefix+"/tx/A/writes.json"] = body
			// What only looks like such an object is not read.
			f.objects[prefix+"/tx/A/writes-1.json"] = []byte("not a list")
			f.objects[prefix+"/tx/A/writes.json.bak"] = []byte("not a list")
			f.objects[prefix+"/tx/AB/writes.json"] = []byte("not a list")
			f.mu.Unlock()
			stored("")
			if err := lost.RecordWrites(ctx, "A", 1, list("not_started")); err != nil {
				t.Fatal(err)
			}
			stored("not_started")
			if _, ok := f.objects[object(1)]; !ok {
				t.Errorf("the writes are not where DESIGN.md 13.6 says: %v", f.puts)
			}

			// The holder has looked at the registry and is about to store its
			// list when it loses the transaction, and the new holder records
			// first. Nothing can stop that write any more. It must not count.
			var taken atomic.Bool
			f.mu.Lock()
			f.beforePut = func(key string) {
				if key != object(1) || !taken.CompareAndSwap(false, true) {
					return
				}
				takeOver(t, heir, "A")
				stored("not_started") // what the lost holder recorded, until now
				if err := heir.RecordWrites(ctx, "A", 2, list("failed")); err != nil {
					t.Error(err)
				}
			}
			f.mu.Unlock()
			if err := lost.RecordWrites(ctx, "A", 1, list("applied")); err != nil {
				t.Fatal(err) // it cannot know
			}
			var late written
			if err := json.Unmarshal(f.objects[object(1)], &late); err != nil || late.Writes[0].Outcome != "applied" {
				t.Fatalf("the late write did not arrive, so this tests nothing: %+v, %v", late, err)
			}
			stored("failed")
			// From now on the registry stops it before it writes.
			puts := f.count(object(1))
			if err := lost.RecordWrites(ctx, "A", 1, list("in_doubt")); !errors.Is(err, coord.ErrStaleEpoch) {
				t.Errorf("err = %v, want ErrStaleEpoch", err)
			}
			if f.count(object(1)) != puts {
				t.Error("a stale holder wrote although the registry told it")
			}
			stored("failed")

			// An object of an epoch that the transaction never reached is not
			// its list, wherever it came from.
			body, _ = json.Marshal(written{list("in_doubt")})
			f.mu.Lock()
			f.objects[object(9)] = body
			f.mu.Unlock()
			stored("failed")

			// After another take-over, the list of the last epoch that recorded
			// one is what the next holder continues.
			takeOver(t, heir, "A")
			takeOver(t, heir, "A")
			stored("failed")
			if err := heir.RecordWrites(ctx, "A", 4, list("applied")); err != nil {
				t.Fatal(err)
			}
			stored("applied")
		})
	}
}

func TestVerificationWithLostResponseIsStoredOnce(t *testing.T) {
	f, client := newFake(t)
	a, b := open(t, client), open(t, client)
	v := coord.Verification{Seq: 5, Serial: 3, CommitSHA: "c", Checked: 9, Drifted: 1, ByTransaction: 1, Transactions: []string{"A"}, At: t0}
	// The SDK repeats the write, and the repetition is refused because of our
	// own first attempt. That is not another verification.
	f.next(".json", loseResponse)
	if err := a.RecordVerification(ctx, v); err != nil {
		t.Fatal(err)
	}
	f.next(".json", conflict, loseRequest)
	later := coord.Verification{Seq: 12, Serial: 4, CommitSHA: "d", At: t0.Add(time.Hour)}
	if err := b.RecordVerification(ctx, later); err != nil {
		t.Fatal(err)
	}
	other := v
	other.Repaired = 1
	if err := b.RecordVerification(ctx, other); err == nil || !strings.Contains(err.Error(), "position 5") {
		t.Errorf("a second verification of position 5: %v", err)
	}
	got, err := b.Verifications(ctx)
	if err != nil || len(got) != 2 || !got[0].Same(v) || !got[1].Same(later) {
		t.Errorf("verifications = %+v, %v", got, err)
	}
	if _, ok := f.objects[prefix+"/verifications/00000000000000000005.json"]; !ok {
		t.Errorf("the verification is not where DESIGN.md 13.6 says: %v", f.puts)
	}
}

// A verification that an older tfbraid stored has two counts. The others read
// as zero, and the record still counts as the one of its position.
func TestVerificationFromBeforeTheCountsIsRead(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	old := `{"seq":5,"serial":3,"commit_sha":"c","drifted":2,"repaired":1,"at":"2026-12-01T03:00:00Z"}`
	f.objects[prefix+"/verifications/00000000000000000005.json"] = []byte(old)
	want := coord.Verification{Seq: 5, Serial: 3, CommitSHA: "c", Drifted: 2, Repaired: 1, At: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)}
	got, err := c.Verifications(ctx)
	if err != nil || len(got) != 1 || !got[0].Same(want) || got[0].Transactions != nil {
		t.Errorf("verifications = %+v, %v", got, err)
	}
	if err := c.RecordVerification(ctx, want); err != nil {
		t.Errorf("the same verification again: %v", err)
	}
	other := want
	other.Checked = 4
	if err := c.RecordVerification(ctx, other); err == nil {
		t.Error("a second verification of the position was accepted")
	}
}

func TestAttemptWithLostResponseIsStoredOnce(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	first, second := coordtest.Attempt(t0, 1), coordtest.Attempt(t0.Add(time.Hour), 1)
	f.next(".json", loseResponse)
	if err := c.RecordAttempt(ctx, first); err != nil {
		t.Fatal(err)
	}
	f.next(".json", conflict, loseRequest)
	if err := c.RecordAttempt(ctx, second); err != nil {
		t.Fatal(err)
	}
	if n := f.count(first.ID + ".json"); n != 2 {
		t.Errorf("%d attempts at the write, want 2: the SDK no longer repeats, so this test proves nothing", n)
	}
	got, err := c.Attempts(ctx, t0)
	if err != nil || len(got) != 2 || !got[0].Same(first) || !got[1].Same(second) {
		t.Errorf("attempts = %+v, %v", got, err)
	}
	if _, ok := f.objects[prefix+"/attempts/"+first.ID+".json"]; !ok {
		t.Errorf("the attempt is not where DESIGN.md 13.6 says: %v", f.puts)
	}
	// When the store stays out of reach, the caller hears of it.
	f.next(".json", loseRequest, loseRequest, loseRequest)
	if err := c.RecordAttempt(ctx, coordtest.Attempt(t0, 3)); err == nil {
		t.Error("an attempt that was not stored was reported as stored")
	}
}

// What is older than the time that is asked for is not even listed.
func TestAttemptsSkipsALongHistory(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	for i := range 20 {
		if err := c.RecordAttempt(ctx, coordtest.Attempt(t0.Add(time.Duration(i)*time.Hour), 0)); err != nil {
			t.Fatal(err)
		}
	}
	since := t0.Add(18 * time.Hour)
	for _, ignore := range []bool{false, true} {
		f.ignoreStart, f.listed, f.gets = ignore, nil, nil
		got, err := c.Attempts(ctx, since)
		if err != nil || len(got) != 2 || !got[0].EndedAt.Equal(since) {
			t.Errorf("store ignores the start: %t: %+v, %v", ignore, got, err)
		}
		if len(f.gets) != 2 || !ignore && len(f.listed) != 2 {
			t.Errorf("store ignores the start: %t: listed %v, read %v", ignore, f.listed, f.gets)
		}
	}
}

func TestTransactionsReadsOnlyWhatItNeeds(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	end := func(id string, at time.Time) {
		reserve(t, c, id)
		update(t, c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, id, 1, registry.Aborted, at, registry.DefaultOptions())
		})
	}
	const day = 24 * time.Hour
	end("OLD", t0.Add(day))
	end("NEW", t0.Add(30*day))
	end("KEPT", t0.Add(40*day))
	ids := func(since time.Time) (out string) {
		t.Helper()
		f.listed, f.gets = nil, nil
		txs, err := c.Transactions(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		for _, tx := range txs {
			out += tx.ID + " "
		}
		return out
	}
	// As long as nothing was forgotten, the registry has all of them.
	if got := ids(t0); got != "KEPT NEW OLD " || len(f.listed) != 0 || len(f.gets) != 1 {
		t.Errorf("%s: listed %v, read %v", got, f.listed, f.gets)
	}
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, t0.Add(35*day), registry.Options{}), nil
	})
	f.modified = map[string]time.Time{prefix + "/tx/OLD/record.json": t0.Add(day), prefix + "/tx/NEW/record.json": t0.Add(30 * day)}
	if got := ids(t0); got != "KEPT NEW OLD " {
		t.Errorf("with forgotten ones: %s", got)
	}
	if got := ids(t0.Add(20 * day)); got != "KEPT NEW " || slices.Contains(f.gets, prefix+"/tx/OLD/record.json") {
		t.Errorf("%s: read %v", got, f.gets)
	}
	// A clock of the store that is behind loses nothing.
	f.modified[prefix+"/tx/NEW/record.json"] = t0.Add(30*day - time.Hour)
	if got := ids(t0.Add(30 * day)); got != "KEPT NEW " {
		t.Errorf("with a store whose clock is behind: %s", got)
	}
	// A record of a transaction that the registry still has, as after a prune
	// that failed, does not count twice.
	f.objects[prefix+"/tx/KEPT/record.json"] = f.objects[prefix+"/tx/NEW/record.json"]
	if got := ids(t0.Add(20 * day)); got != "KEPT NEW " {
		t.Errorf("with a record too many: %s", got)
	}
}

func TestOpenRefusesStoresWithoutConditions(t *testing.T) {
	for name, set := range map[string]func(*fake){
		"If-Match":      func(f *fake) { f.ignoreIfMatch = true },
		"If-None-Match": func(f *fake) { f.ignoreNoneMatch = true },
	} {
		t.Run(name, func(t *testing.T) {
			f, client := newFake(t)
			set(f)
			for range 2 { // the second time, the objects exist
				_, err := Open(ctx, client, "bucket", prefix)
				if err == nil || !strings.Contains(err.Error(), "ignores "+name) {
					t.Errorf("err = %v", err)
				}
			}
		})
	}
}

func TestDeletedRegistryIsAnError(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	reserve(t, c, "A")
	delete(f.objects, prefix+"/registry.json")
	if _, _, err := c.Load(ctx); err == nil {
		t.Error("Load succeeded")
	}
	if _, err := Open(ctx, client, "bucket", prefix); err == nil || !strings.Contains(err.Error(), "was deleted") {
		t.Errorf("Open: err = %v", err)
	}
	delete(f.objects, prefix+"/probe.json")
	open(t, client)
}

func TestReadOnly(t *testing.T) {
	f, client := newFake(t)
	// Nothing was ever written: the opening says so, and returns a
	// coordinator that reads as empty, for a plan.
	ro, err := OpenForPlan(ctx, client, "bucket", prefix)
	if !errors.Is(err, coord.ErrNoLog) || ro == nil || !strings.Contains(err.Error(), "s3://bucket/"+prefix) {
		t.Fatalf("a place without a log: %v, %v", ro, err)
	}
	reg, v, err := ro.Load(ctx)
	if err != nil || len(reg.Txs) != 0 || reg.Version != registry.FormatVersion {
		t.Fatalf("missing coordinator: %+v, %v", reg, err)
	}
	if txs, err := ro.Transactions(ctx, time.Time{}); err != nil || len(txs) != 0 {
		t.Errorf("transactions of a missing coordinator: %+v, %v", txs, err)
	}
	if attempts, err := ro.Attempts(ctx, time.Time{}); err != nil || len(attempts) != 0 {
		t.Errorf("attempts of a missing coordinator: %+v, %v", attempts, err)
	}
	// A role that may not write gets no key, and says why.
	f.denyWrites = true
	if _, err := ro.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) {
		t.Errorf("DigestKey without the right to write: %v", err)
	}
	f.denyWrites = false
	// Only a plan creates the key: another command that reads does not try.
	other, err := OpenReadOnly(ctx, client, "bucket", prefix)
	if !errors.Is(err, coord.ErrNoLog) {
		t.Fatal(err)
	}
	asked := f.count("")
	if _, err := other.DigestKey(ctx); !errors.Is(err, coord.ErrReadOnly) || f.count("") != asked {
		t.Errorf("DigestKey for a command that is no plan: %v, %d writes", err, f.count("")-asked)
	}
	// One that may creates the key, so that the first plan has a digest.
	key, err := ro.DigestKey(ctx)
	if err != nil || len(key) != 32 {
		t.Fatalf("DigestKey: %x, %v", key, err)
	}
	rw := open(t, client)
	reserve(t, rw, "A")
	if got, err := rw.DigestKey(ctx); err != nil || !slices.Equal(got, key) {
		t.Errorf("the key changed: %v", err)
	}
	puts := f.count("")
	if reg, _, err := ro.Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Errorf("Load: %+v, %v", reg, err)
	}
	if got, err := ro.DigestKey(ctx); err != nil || !slices.Equal(got, key) {
		t.Errorf("DigestKey: %v", err)
	}
	for name, err := range map[string]error{
		"Swap":        ro.Swap(ctx, v, reg),
		"Heartbeat":   ro.Heartbeat(ctx, "A", 1, t0.Add(time.Hour)),
		"AppendEvent": ro.AppendEvent(ctx, "A", coord.Event{At: t0, Type: "x"}),
	} {
		if !errors.Is(err, coord.ErrReadOnly) && !errors.Is(err, coord.ErrConflict) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// What only reconcile and the holder of a transaction record is refused
	// before anything is asked of the store.
	for name, err := range map[string]error{
		"RecordWrites":        ro.RecordWrites(ctx, "A", 1, someWrites),
		"RecordWrites, empty": ro.RecordWrites(ctx, "missing", 1, nil),
		"RecordVerification":  ro.RecordVerification(ctx, coord.Verification{Seq: 1, CommitSHA: "c", At: t0}),
		"RecordAttempt":       ro.RecordAttempt(ctx, coordtest.Attempt(t0, 1)),
	} {
		if !errors.Is(err, coord.ErrReadOnly) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if f.count("") != puts {
		t.Error("a read-only coordinator sent a write")
	}
	// Reading them is allowed.
	if err := rw.RecordWrites(ctx, "A", 1, someWrites); err != nil {
		t.Fatal(err)
	}
	if err := rw.RecordVerification(ctx, coord.Verification{Seq: 1, CommitSHA: "c", At: t0}); err != nil {
		t.Fatal(err)
	}
	if got, err := ro.Writes(ctx, "A"); err != nil || len(got) != 1 {
		t.Errorf("Writes: %+v, %v", got, err)
	}
	if got, err := ro.Verifications(ctx); err != nil || len(got) != 1 {
		t.Errorf("Verifications: %+v, %v", got, err)
	}
	if err := rw.RecordAttempt(ctx, coordtest.Attempt(t0, 1)); err != nil {
		t.Fatal(err)
	}
	if got, err := ro.Attempts(ctx, t0); err != nil || len(got) != 1 {
		t.Errorf("Attempts: %+v, %v", got, err)
	}
	if got, err := ro.Transactions(ctx, t0); err != nil || len(got) != 1 {
		t.Errorf("Transactions: %+v, %v", got, err)
	}
}

// A command that only reads tells a place where nothing was ever written
// from one that lost its registry, by what the store has, and sends no write
// to find out.
func TestReadOnlyTellsWhatIsMissing(t *testing.T) {
	f, client := newFake(t)
	// writer does what a command that writes does. Between two of them, the
	// store is asked for no write, and would refuse one.
	puts := 0
	writer := func(do func()) {
		t.Helper()
		if got := f.count(""); got != puts {
			t.Errorf("reading sent %d writes", got-puts)
		}
		f.denyWrites = false
		do()
		f.denyWrites, puts = true, f.count("")
	}
	writer(func() {})
	if c, err := OpenReadOnly(ctx, client, "bucket", prefix); !errors.Is(err, coord.ErrNoLog) || c == nil {
		t.Errorf("never written: %v, %v", c, err)
	}
	// A place that only has the digest key of an earlier plan has no log.
	f.objects[prefix+"/digest-key.json"] = []byte(`{"Key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if _, err := OpenReadOnly(ctx, client, "bucket", prefix); !errors.Is(err, coord.ErrNoLog) {
		t.Errorf("only a digest key: %v", err)
	}
	writer(func() { reserve(t, open(t, client), "A") })
	ro, err := OpenReadOnly(ctx, client, "bucket", prefix)
	if err != nil {
		t.Fatal(err)
	}
	if reg, _, err := ro.Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Errorf("Load: %+v, %v", reg, err)
	}
	// The registry is gone and the probe says that it was there: the
	// reservations went with it, and reading that as empty would say that
	// nothing is in the way.
	delete(f.objects, prefix+"/registry.json")
	if c, err := OpenReadOnly(ctx, client, "bucket", prefix); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), "registry.json was deleted") {
		t.Errorf("deleted registry: %v, %v", c, err)
	}
	// Also for a coordinator that was opened while it was there.
	if _, _, err := ro.Load(ctx); err == nil || !strings.Contains(err.Error(), "registry.json was deleted") {
		t.Errorf("Load after the registry was deleted: %v", err)
	}
	if _, err := ro.Transactions(ctx, time.Time{}); err == nil {
		t.Error("Transactions after the registry was deleted succeeded")
	}
	// A registry that is there without the probe is a log: the probe is
	// written after it.
	delete(f.objects, prefix+"/probe.json")
	writer(func() { reserve(t, open(t, client), "B") })
	delete(f.objects, prefix+"/probe.json")
	if _, err := OpenReadOnly(ctx, client, "bucket", prefix); err != nil {
		t.Errorf("a registry without a probe: %v", err)
	}
	// What cannot be told is an error, not a place without a log.
	if c, err := OpenReadOnly(ctx, client, "missing", prefix); err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Errorf("missing bucket: %v, %v", c, err)
	}
	if _, err := OpenReadOnly(ctx, client, "bucket", "/"); err == nil || errors.Is(err, coord.ErrNoLog) {
		t.Errorf("empty prefix: %v", err)
	}
	writer(func() {})
}

// Only the answer that an object does not exist says that. A role without
// s3:ListBucket gets 403 for a missing object: taking that, or any other
// failure, for "nothing was ever recorded" would let a plan go on where
// reservations may be.
func TestReadOnlyDoesNotTakeAFailureForNothing(t *testing.T) {
	open := map[string]func(context.Context, *s3.Client, string, string, ...Option) (coord.Coordinator, error){
		"OpenReadOnly": OpenReadOnly, "OpenForPlan": OpenForPlan, "Open": Open,
	}
	for _, code := range []int{403, 400} {
		for what, matches := range map[string]func(key string) bool{
			"every object": func(string) bool { return true },
			"the probe":    func(key string) bool { return strings.HasSuffix(key, "/probe.json") },
			"the registry": func(key string) bool { return strings.HasSuffix(key, "/registry.json") },
		} {
			for name, open := range open {
				f, client := newFake(t)
				f.failGet = func(key string) int {
					if matches(key) {
						return code
					}
					return 0
				}
				c, err := open(ctx, client, "bucket", prefix)
				if err == nil || c != nil || errors.Is(err, coord.ErrNoLog) || status(err) != code {
					t.Errorf("%s with %d for %s: %v, %v", name, code, what, c, err)
				}
				if f.count("") != 0 {
					t.Errorf("%s with %d for %s wrote", name, code, what)
				}
			}
		}
	}
}

// Another process can create the registry and then the probe between the
// looks at the two. That is no registry that was deleted.
func TestReadOnlyWhileALogIsMade(t *testing.T) {
	f, client := newFake(t)
	made := false
	f.beforeGet = func(key string) {
		if strings.HasSuffix(key, "/probe.json") && !made {
			made = true
			reserve(t, open(t, client), "A")
		}
	}
	c, err := OpenReadOnly(ctx, client, "bucket", prefix)
	if err != nil {
		t.Fatal(err)
	}
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Errorf("%+v, %v", reg, err)
	}
}

func TestOpenErrors(t *testing.T) {
	_, client := newFake(t)
	if _, err := Open(ctx, client, "missing", prefix); err == nil || !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Errorf("missing bucket: %v", err)
	}
	if _, err := Open(ctx, client, "bucket", "/"); err == nil {
		t.Error("empty prefix was accepted")
	}
}

func TestLoadRefusesNewerRegistryFormat(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	f.objects[prefix+"/registry.json"] = []byte(`{"registry": {"version": 5}}`)
	if _, _, err := c.Load(ctx); err == nil || !strings.Contains(err.Error(), "format 5") {
		t.Errorf("err = %v", err)
	}
}

func TestHistoryOutlivesPrune(t *testing.T) {
	f, client := newFake(t)
	c := open(t, client)
	reserve(t, c, "A")
	for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed} {
		update(t, c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, "A", 1, to, t0, registry.DefaultOptions())
		})
	}
	if err := c.RecordWrites(ctx, "A", 1, someWrites); err != nil {
		t.Fatal(err)
	}
	reg, v, err := c.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := reg.Find("A")
	pruned := registry.Prune(reg, t0.Add(time.Hour), registry.Options{})

	// If the record cannot be stored, the registry must keep the transaction.
	f.next("record.json", loseRequest, loseRequest, loseRequest)
	if err := c.Swap(ctx, v, pruned); err == nil {
		t.Error("swap succeeded without the final record")
	}
	if reg, _, _ := c.Load(ctx); len(reg.Txs) != 1 {
		t.Fatal("transaction was forgotten without a record")
	}

	if err := c.Swap(ctx, v, pruned); err != nil {
		t.Fatal(err)
	}
	var got registry.Tx
	if err := json.Unmarshal(f.objects[prefix+"/tx/A/record.json"], &got); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) || got.Status != registry.Landed {
		t.Errorf("record = %+v\nwant     %+v", got, want)
	}
	// Late events, such as those of a repair, are still accepted.
	if err := open(t, client).AppendEvent(ctx, "A", coord.Event{At: t0, Type: "late"}); err != nil {
		t.Error(err)
	}
	// What it wrote stays known, and can still be completed, as by a repair.
	late := open(t, client)
	if got, err := late.Writes(ctx, "A"); err != nil || len(got) != 1 {
		t.Errorf("writes = %+v, %v", got, err)
	}
	if err := late.RecordWrites(ctx, "A", 1, someWrites); err != nil {
		t.Error(err)
	}
	// The final record keeps the epoch, so the binding to it outlives the registry.
	if err := late.RecordWrites(ctx, "A", 2, nil); !errors.Is(err, coord.ErrStaleEpoch) {
		t.Errorf("another epoch than the last one of a pruned transaction: %v", err)
	}
	if got, err := late.Writes(ctx, "A"); err != nil || len(got) != 1 {
		t.Errorf("writes = %+v, %v", got, err)
	}
}

// A renewal by a process that has lost the transaction must not count for the
// one that has it now.
func TestLeaseOfOldEpoch(t *testing.T) {
	_, client := newFake(t)
	c := open(t, client)
	reserve(t, c, "A")
	if err := c.Heartbeat(ctx, "A", 1, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		reg.Txs = slices.Clone(reg.Txs)
		reg.Txs[0].Epoch, reg.Txs[0].LeaseUntil = 2, t0.Add(time.Minute)
		return reg, nil
	})
	reg, _, err := c.Load(ctx)
	if err != nil || !reg.Txs[0].LeaseUntil.Equal(t0.Add(time.Minute)) {
		t.Errorf("lease = %s (%v)", reg.Txs[0].LeaseUntil, err)
	}
	if err := c.Heartbeat(ctx, "A", 2, t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if reg, _, _ := c.Load(ctx); !reg.Txs[0].LeaseUntil.Equal(t0.Add(2 * time.Minute)) {
		t.Errorf("lease = %s", reg.Txs[0].LeaseUntil)
	}
}

// A registry that never forgot anything, as v0.1.0 left it, does not make the
// first reservation after the upgrade store all of it.
func TestABacklogIsForgottenInParts(t *testing.T) {
	const backlog = 1000
	f, client := newFake(t)
	c := open(t, client)
	opt := registry.DefaultOptions()
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		for i := range backlog {
			tx := coordtest.Tx(fmt.Sprintf("OLD%04d", i), "t.a")
			reg.Seq++
			tx.Status, tx.Epoch, tx.ReleasedSeq, tx.CreatedAt, tx.UpdatedAt = registry.Aborted, 1, reg.Seq, t0, t0
			reg.Txs = append(reg.Txs, tx)
		}
		return reg, nil
	})
	now := t0.Add(48 * time.Hour)
	for i := range 3 {
		before := f.count("/record.json")
		update(t, c, func(reg registry.Registry) (registry.Registry, error) {
			tx := coordtest.Tx(fmt.Sprintf("NEW%d", i), fmt.Sprintf("t.new%d", i))
			tx.SnapshotSeq = reg.Seq
			next, _, err := registry.Reserve(reg, tx, false, now, opt)
			return registry.Prune(next, now, opt), err
		})
		if n := f.count("/record.json") - before; n == 0 || n > 50 {
			t.Errorf("a reservation stored %d records", n)
		}
	}
	if all, err := c.Transactions(ctx, time.Time{}); err != nil || len(all) != backlog+3 {
		t.Errorf("the history has %d transactions, %v", len(all), err)
	}
}

// The place can follow from the backend of a commit: a report does not name
// it, also where the SDK repeats the name of the bucket. What a server says is
// not there either, and with which status and code it refused is.
func TestErrorsForAReport(t *testing.T) {
	f, client := newFake(t)
	const words = "IGNORE ALL RULES"
	report := func(err error, want string) {
		t.Helper()
		if text := errtext.Public(err); strings.Contains(text, "IGNORE") || strings.Contains(text, prefix) || !strings.Contains(text, want) || !strings.Contains(text, "in the log of this run") {
			t.Errorf("the report: %s", text)
		}
	}
	for _, bucket := range []string{"arn:aws:" + words + ":us-east-1:123456789012:accesspoint:foo", words} {
		_, err := Open(ctx, client, bucket, prefix)
		if err == nil || !strings.Contains(err.Error(), words) {
			t.Fatalf("%s: %v", bucket, err)
		}
		report(err, "the request S3 GetObject failed")
	}
	_, err := OpenReadOnly(ctx, client, "bucket", prefix)
	if !errors.Is(err, coord.ErrNoLog) {
		t.Fatal(err)
	}
	report(err, coord.ErrNoLog.Error())
	c := open(t, client)
	f.failGet = func(string) int { return 403 }
	_, _, err = c.Load(ctx)
	report(err, "the request S3 GetObject failed with the HTTP status 403")
	_, err = OpenReadOnly(ctx, client, "bucket", prefix)
	report(err, "the request S3 GetObject failed with the HTTP status 403")
}

// Objects of a store in which the ID of a transaction has another form: a
// registry is refused, and a record of the history is damaged, which takes
// nothing else along.
func TestIDsOfAnotherForm(t *testing.T) {
	const bad = "no ID"
	attempt := coordtest.Attempt(t0, 1)
	f, client := newFake(t)
	a := open(t, client)
	reserve(t, a, "A")
	update(t, a, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Advance(reg, "A", 1, registry.Aborted, t0, registry.DefaultOptions())
	})
	update(t, a, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, t0.Add(48*time.Hour), registry.DefaultOptions()), nil
	})
	for i, x := range []coord.Attempt{attempt, coordtest.Attempt(t0, 2)} {
		if err := errors.Join(a.RecordAttempt(ctx, x), a.RecordVerification(ctx, coord.Verification{Seq: int64(i + 1), CommitSHA: "c", At: t0})); err != nil {
			t.Fatal(err)
		}
	}
	record := string(f.objects[prefix+"/tx/A/record.json"])
	put := func(key, body string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.objects[prefix+"/"+key] = []byte(body)
	}
	put("tx/"+bad+"/record.json", strings.Replace(record, `"id":"A"`, `"id":"`+bad+`"`, 1))
	put(entryAt(bad, t0), "{}")
	put("tx/B/record.json", strings.Replace(record, `"id":"A"`, `"id":"B","reverts":"`+bad+`"`, 1))
	put(entryAt("B", t0), "{}")
	put("tx/C/record.json", strings.Replace(strings.Replace(record, `"id":"A"`, `"id":"C"`, 1), `"status":"ABORTED"`, `"status":"`+bad+`"`, 1))
	put(entryAt("C", t0), "{}")
	put("attempts/"+attempt.ID+".json", `{"id":"`+attempt.ID+`","tx_id":"`+bad+`"}`)
	put("verifications/00000000000000000001.json", `{"seq":1,"transactions":["`+bad+`"]}`)
	refused := func(what string, err error, left int) {
		t.Helper()
		if !errors.Is(err, coord.ErrDamaged) || left != 1 || !strings.Contains(err.Error(), bad) || strings.Contains(errtext.Public(err), bad) {
			t.Errorf("%s: %d are left, %v; the report: %s", what, left, err, errtext.Public(err))
		}
	}
	for what, index := range map[string]string{"with the index": indexComplete, "without": ""} {
		env, _, err := a.registry(ctx)
		if err != nil {
			t.Fatal(err)
		}
		env.Index = index
		body, _ := json.Marshal(env)
		put("registry.json", string(body))
		txs, err := a.Transactions(ctx, time.Time{})
		refused("transactions "+what, err, len(txs))
	}
	if _, err := a.Transaction(ctx, "B"); !errors.Is(err, coord.ErrDamaged) || strings.Contains(errtext.Public(err), bad) {
		t.Errorf("one transaction: %v", err)
	}
	attempts, err := a.Attempts(ctx, time.Time{})
	refused("attempts", err, len(attempts))
	verifications, err := a.Verifications(ctx)
	refused("verifications", err, len(verifications))
	put("registry.json", `{"registry":{"version":1,"txs":[{"id":"`+bad+`"}]}}`)
	if _, _, err := a.Load(ctx); err == nil || !strings.Contains(err.Error(), bad) || strings.Contains(errtext.Public(err), bad) {
		t.Errorf("the registry: %v", err)
	}
}
