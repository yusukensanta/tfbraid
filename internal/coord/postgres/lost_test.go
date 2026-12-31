package postgres

import (
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// wire passes connections on to the server, until a test cuts them: in one
// direction, so that the server gets a commit and its answer is lost, or in
// both, so that the commit never arrives. A connection that its client closes
// is closed for the server, too.
type wire struct {
	net.Listener
	mu      sync.Mutex
	links   []*link
	refuses atomic.Bool
}

type link struct{ answers, requests atomic.Bool } // lost, each

func newWire(t *testing.T, to string) *wire {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	w := &wire{Listener: l}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			if w.refuses.Load() {
				client.Close()
				continue
			}
			server, err := net.Dial("tcp", to)
			if err != nil {
				client.Close()
				continue
			}
			t.Cleanup(func() { client.Close(); server.Close() })
			k := new(link)
			w.mu.Lock()
			w.links = append(w.links, k)
			w.mu.Unlock()
			pass := func(to, from net.Conn, lost *atomic.Bool) {
				buffer := make([]byte, 32<<10)
				for {
					n, err := from.Read(buffer)
					if err != nil {
						to.Close()
						return
					}
					if !lost.Load() {
						to.Write(buffer[:n])
					}
				}
			}
			go pass(server, client, &k.requests)
			go pass(client, server, &k.answers)
		}
	}()
	return w
}

// lose cuts the connections that there are. New ones work, unless refused.
func (w *wire) lose(requests bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, k := range w.links {
		k.answers.Store(true)
		k.requests.Store(requests)
	}
}

// around sets what happens before and after the next commit of a call, once.
func around(t *testing.T, call string, before, after func()) {
	t.Helper()
	var did atomic.Int32
	oldBefore, oldAfter := beforeCommit, afterCommit
	beforeCommit = func(what string) {
		if what == call && did.CompareAndSwap(0, 1) {
			before()
		}
	}
	afterCommit = func(what string) {
		if what == call && did.CompareAndSwap(1, 2) && after != nil {
			after()
		}
	}
	t.Cleanup(func() {
		beforeCommit, afterCommit = oldBefore, oldAfter
		if did.Load() == 0 {
			t.Errorf("no commit of %q was cut: the test proves nothing", call)
		}
	})
}

// A swap whose commit is not answered (issue 39): the process looks for what
// became of it, and says "stored" only where it was, "not stored" only where
// it was not, a conflict only where another swap made the version, and that
// it cannot tell where it cannot.
func TestSwapWhoseAnswerIsLost(t *testing.T) {
	where := server(t)
	shorten := func(t *testing.T) {
		oldCall, oldSettle, oldConnect, oldKept := callTimeout, settleTimeout, connectTimeout, keptSwaps
		callTimeout, settleTimeout, connectTimeout = 1500*time.Millisecond, 10*time.Second, 3*time.Second
		t.Cleanup(func() {
			callTimeout, settleTimeout, connectTimeout, keptSwaps = oldCall, oldSettle, oldConnect, oldKept
		})
	}
	// How long the server lets the sessions of the store that is cut stand
	// inside a transaction, and how long a statement of theirs may take.
	idle, statement := time.Second, statementTimeout
	// setup returns a store whose connections go over a wire, one that goes
	// to the server, and what a swap of the first would store.
	setup := func(t *testing.T) (w *wire, cut, direct coord.Coordinator, v coord.Version, next registry.Registry) {
		t.Helper()
		shorten(t)
		at := place(t, where)
		direct = opened(t, at)
		w = newWire(t, net.JoinHostPort(at.Host, strconv.Itoa(at.Port)))
		over := at
		over.Port = w.Addr().(*net.TCPAddr).Port
		// The server ends a session that waits inside a transaction, which is
		// what a commit that never arrived leaves: sooner here than it does
		// for a job.
		func() {
			oldIdle, oldStatement := idleInTransaction, statementTimeout
			idleInTransaction, statementTimeout = idle, statement
			defer func() { idleInTransaction, statementTimeout = oldIdle, oldStatement }() // also where the test ends there
			cut = opened(t, over)
		}()
		reg, v, err := cut.Load(ctx)
		must(t, err)
		next, d, err := registry.Reserve(reg, coordtest.Tx("A", "t.a"), false, time.Now(), registry.DefaultOptions())
		must(t, err)
		if d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		return w, cut, direct, v, next
	}
	has := func(t *testing.T, direct coord.Coordinator, id string, want bool) {
		t.Helper()
		reg, _, err := direct.Load(ctx)
		must(t, err)
		_, found := reg.Find(id)
		// The history is written with the registry, or not at all.
		_, err = direct.Transaction(ctx, id)
		if found != want || (err == nil) != want {
			t.Errorf("the registry has %s: %v, and the history: %v; want %v", id, found, err, want)
		}
	}
	other := func(t *testing.T, direct coord.Coordinator, id string) {
		t.Helper()
		if out, err := coordtest.Reserve(ctx, direct, coordtest.Tx(id, "t."+id), time.Now()); err != nil || out != registry.Granted {
			t.Errorf("another swap: %s, %v", out, err)
		}
	}

	t.Run("stored, and the answer is lost", func(t *testing.T) {
		w, cut, direct, v, next := setup(t)
		around(t, "store the registry", func() { w.lose(false) }, nil)
		if err := cut.Swap(ctx, v, next); err != nil {
			t.Errorf("a swap that was stored: %v", err)
		}
		has(t, direct, "A", true)
		// The version is used up, as after any swap.
		if err := direct.Swap(ctx, v, next); !errors.Is(err, coord.ErrConflict) {
			t.Errorf("the same version again: %v", err)
		}
	})

	t.Run("stored, the answer is lost, and other swaps follow", func(t *testing.T) {
		w, cut, direct, v, next := setup(t)
		around(t, "store the registry", func() { w.lose(false) }, func() {
			other(t, direct, "B")
			other(t, direct, "C")
		})
		if err := cut.Swap(ctx, v, next); err != nil {
			t.Errorf("a swap that was stored: %v", err)
		}
		has(t, direct, "A", true)
		has(t, direct, "C", true)
	})

	t.Run("the commit never arrives", func(t *testing.T) {
		w, cut, direct, v, next := setup(t)
		around(t, "store the registry", func() { w.lose(true) }, nil)
		err := cut.Swap(ctx, v, next)
		if err == nil || errors.Is(err, ErrInDoubt) || errors.Is(err, coord.ErrConflict) || !strings.Contains(err.Error(), "nothing was stored") {
			t.Errorf("a swap that was not stored: %v", err)
		}
		if public := errtext.Public(err); !strings.Contains(public, "nothing was stored: ") || strings.Contains(public, "cannot be told") || strings.Contains(public, "127.0.0.1") {
			t.Errorf("a report: %s", public)
		}
		has(t, direct, "A", false)
		// Nothing is left of it: the version is free, and so is the row.
		must(t, direct.Swap(ctx, v, next))
		has(t, direct, "A", true)
	})

	// The session of the swap holds the lock for longer than a statement of
	// a session may take. Looking for the swap waits for longer than both.
	t.Run("the commit never arrives, and the lock is held for longer than a statement may take", func(t *testing.T) {
		idle, statement = 4*time.Second, time.Second
		defer func() { idle, statement = time.Second, statementTimeout }()
		w, cut, direct, v, next := setup(t)
		around(t, "store the registry", func() { w.lose(true) }, nil)
		began := time.Now()
		err := cut.Swap(ctx, v, next)
		if err == nil || errors.Is(err, ErrInDoubt) || !strings.Contains(err.Error(), "nothing was stored") {
			t.Errorf("a swap that was not stored: %v", err)
		}
		if took := time.Since(began); took < 3*time.Second {
			t.Errorf("it took %s: the lock was not held for longer than a statement may take, and the test proves nothing", took)
		}
		has(t, direct, "A", false)
	})

	t.Run("the commit never arrives, and another swap takes the version", func(t *testing.T) {
		w, cut, direct, v, next := setup(t)
		around(t, "store the registry", func() { w.lose(true) }, func() { other(t, direct, "B") })
		if err := cut.Swap(ctx, v, next); !errors.Is(err, coord.ErrConflict) {
			t.Errorf("a swap that lost its version: %v", err)
		}
		has(t, direct, "A", false)
		has(t, direct, "B", true)
	})

	// Where the server cannot be asked, it is "cannot tell", whichever way
	// it went.
	for name, requests := range map[string]bool{"stored, and nobody can be asked": false, "not stored, and nobody can be asked": true} {
		t.Run(name, func(t *testing.T) {
			w, cut, direct, v, next := setup(t)
			around(t, "store the registry", func() { w.lose(requests) }, func() { w.refuses.Store(true) })
			err := cut.Swap(ctx, v, next)
			if !errors.Is(err, ErrInDoubt) || errors.Is(err, coord.ErrConflict) || !strings.Contains(err.Error(), "looking for what became of it failed") {
				t.Errorf("a swap that nobody knows of: %v", err)
			}
			if public := errtext.Public(err); !strings.Contains(public, "cannot be told whether this was stored") || strings.Contains(public, "127.0.0.1") {
				t.Errorf("a report: %s", public)
			}
			has(t, direct, "A", !requests)
		})
	}

	t.Run("stored, and more swaps follow than are remembered", func(t *testing.T) {
		w, cut, direct, v, next := setup(t)
		keptSwaps = 2
		around(t, "store the registry", func() { w.lose(false) }, func() {
			for _, id := range []string{"B", "C", "D"} {
				other(t, direct, id)
			}
		})
		if err := cut.Swap(ctx, v, next); !errors.Is(err, ErrInDoubt) || !strings.Contains(err.Error(), "more than 2 swaps followed") {
			t.Errorf("a swap whose row is gone: %v", err)
		}
		has(t, direct, "A", true)
	})

	// The other writes: each says that it cannot tell, and each but the
	// event can be asked again, which changes nothing.
	t.Run("an event, an attempt, and the key", func(t *testing.T) {
		w, cut, direct, v, next := setup(t)
		must(t, cut.Swap(ctx, v, next))
		e := coord.Event{At: time.Now().UTC(), Type: "apply_start", Address: "t.a", Action: "create"}
		around(t, "append to the journal of a transaction", func() { w.lose(false) }, nil)
		if err := cut.AppendEvent(ctx, "A", e); !errors.Is(err, ErrInDoubt) {
			t.Errorf("an event: %v", err)
		}
		if got, err := direct.Events(ctx, "A"); err != nil || !reflect.DeepEqual(got, []coord.Event{e}) {
			t.Errorf("the journal: %+v, %v", got, err)
		}
	})
	t.Run("an attempt", func(t *testing.T) {
		w, cut, direct, _, _ := setup(t)
		a := coordtest.Attempt(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 1)
		around(t, "record an attempt", func() { w.lose(false) }, nil)
		if err := cut.RecordAttempt(ctx, a); !errors.Is(err, ErrInDoubt) {
			t.Errorf("an attempt: %v", err)
		}
		must(t, direct.RecordAttempt(ctx, a))
		if got, err := direct.Attempts(ctx, time.Time{}); err != nil || len(got) != 1 {
			t.Errorf("%+v, %v", got, err)
		}
	})
	t.Run("the key", func(t *testing.T) {
		w, cut, direct, _, _ := setup(t)
		want, err := direct.DigestKey(ctx)
		must(t, err)
		around(t, "read the key for digests", func() { w.lose(false) }, nil)
		// It reads again, over a connection that works.
		if got, err := cut.DigestKey(ctx); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the key: %v", err)
		}
	})
}

// A process that stops in the middle of a swap holds the row of the
// registry. The server ends its session, and the others go on.
func TestAStoppedProcessDoesNotHoldTheRegistry(t *testing.T) {
	where := server(t)
	old := idleInTransaction
	idleInTransaction = time.Second
	t.Cleanup(func() { idleInTransaction = old })
	at := place(t, where)
	stopped := opened(t, at).(*store)
	idleInTransaction = old
	live := opened(t, at)
	held := make(chan struct{})
	done := make(chan error)
	go func() {
		done <- stopped.write(ctx, "try", func(tx session) error {
			var v int64
			if err := tx.one([]any{&v}, "SELECT version FROM registry WHERE id = 1 FOR UPDATE"); err != nil {
				return err
			}
			close(held)
			time.Sleep(3 * time.Second) // as stopped
			_, err := tx.exec("UPDATE registry SET version = version + 1")
			return err
		})
	}()
	<-held
	began := time.Now()
	if out, err := coordtest.Reserve(ctx, live, coordtest.Tx("A", "t.a"), began); err != nil || out != registry.Granted {
		t.Errorf("%s, %v", out, err)
	}
	if waited := time.Since(began); waited > 2500*time.Millisecond {
		t.Errorf("the others waited %s", waited)
	}
	if err := <-done; err == nil {
		t.Error("the stopped process wrote after its session had ended")
	}
	if _, v, err := live.Load(ctx); err != nil || v != "2" {
		t.Errorf("version %s, %v", v, err)
	}
}
