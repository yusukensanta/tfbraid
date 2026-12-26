package s3

import (
	"crypto/rand"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Processes of this version and of older ones swap, forget, and read in a
// random order, die between two writes, and lose requests and responses.
// Whoever reads gets every transaction since the time it asks for, once.
func TestRandomOrderOfOldAndNewVersions(t *testing.T) {
	rounds := 40
	if testing.Short() {
		rounds = 5
	}
	completes, slow := 0, 0
	for round := range rounds {
		f, client := newFake(t)
		f.pageSize = 3
		first := open(t, client)
		var mu sync.Mutex
		known := map[string]time.Time{}
		seq := 0
		addTx := func(reg registry.Registry) (registry.Registry, string, time.Time) {
			mu.Lock()
			seq++
			n := seq
			id := fmt.Sprintf("T%04d", n)
			mu.Unlock()
			at := t0.Add(time.Duration(n)*time.Hour + time.Duration(mrand.IntN(20)-10)*time.Hour + time.Duration(mrand.IntN(3))*time.Nanosecond)
			tx := coordtest.Tx(id, "t."+id)
			tx.SnapshotSeq = reg.Seq
			next, d, err := registry.Reserve(reg, tx, false, at, registry.DefaultOptions())
			if err != nil || d.Outcome != registry.Granted {
				t.Errorf("reserve %v %v", d, err)
				return reg, "", at
			}
			next, err = registry.Advance(next, id, 1, registry.Aborted, at, registry.DefaultOptions())
			if err != nil {
				t.Error(err)
			}
			return next, id, at
		}
		change := func(reg registry.Registry) (registry.Registry, string, time.Time) {
			var id string
			var at time.Time
			if mrand.IntN(2) == 0 {
				mu.Lock()
				n := seq
				mu.Unlock()
				reg = forgetAt(t0.Add(time.Duration(mrand.IntN(n+2)) * time.Hour))(reg)
			}
			if mrand.IntN(2) == 0 {
				reg, id, at = addTx(reg)
			}
			reg.Seq++
			return reg, id, at
		}
		note := func(id string, at time.Time) {
			if id != "" {
				mu.Lock()
				known[id] = at
				mu.Unlock()
			}
		}
		oldSwap := func(s *store) {
			var env oldEnvelope
			etag, err := s.getJSON(ctx, "registry.json", &env)
			if err != nil {
				return
			}
			next, id, at := change(env.Registry)
			for _, tx := range env.Registry.Txs {
				if _, kept := next.Find(tx.ID); !kept {
					if mrand.IntN(10) == 0 {
						return // dies
					}
					if s.replace(ctx, recordKey(tx.ID), tx) != nil {
						return
					}
				}
			}
			if mrand.IntN(5) == 0 {
				return
			}
			w := rand.Text()
			err = s.put(ctx, "registry.json", oldEnvelope{Writes: append(env.Writes, w), Registry: next}, etag)
			if errors.Is(err, errCondition) {
				var cur oldEnvelope
				if _, e := s.getJSON(ctx, "registry.json", &cur); e == nil && slices.Contains(cur.Writes, w) {
					err = nil
				}
			}
			if err == nil {
				note(id, at)
			}
		}
		newSwap := func(s *store) {
			env, etag, err := s.registry(ctx)
			if err != nil {
				return
			}
			next, id, at := change(env.Registry)
			if mrand.IntN(5) == 0 { // dies while it forgets
				for _, tx := range env.Registry.Txs {
					if _, kept := next.Find(tx.ID); !kept {
						if s.replace(ctx, indexEntry(tx.ID, tx), indexed{tx.ID}) == nil && mrand.IntN(2) == 0 {
							_ = s.replace(ctx, recordKey(tx.ID), tx)
						}
						return
					}
				}
			}
			if s.Swap(ctx, coord.Version(etag), next) == nil {
				note(id, at)
			}
		}
		read := func(s *store) {
			mu.Lock()
			want := map[string]time.Time{}
			for id, at := range known {
				want[id] = at
			}
			since := t0.Add(time.Duration(mrand.IntN(seq+3)-3) * time.Hour)
			for _, at := range known { // exactly at one
				if mrand.IntN(4) == 0 {
					since = at
				}
				break
			}
			mu.Unlock()
			txs, err := s.Transactions(ctx, since)
			if err != nil {
				t.Errorf("read: %v", err)
				return
			}
			got := map[string]bool{}
			for _, tx := range txs {
				if got[tx.ID] {
					t.Errorf("%s twice", tx.ID)
				}
				got[tx.ID] = true
			}
			for id, at := range want {
				if !at.Before(since) != got[id] {
					t.Errorf("round %d: %s at %s, since %s: got %t", round, id, at, since, got[id])
				}
			}
		}
		weightOld := mrand.IntN(4)
		var wg sync.WaitGroup
		var stores []*store
		for range 4 {
			_, cl := f.client(t)
			stores = append(stores, open(t, cl))
		}
		f.fault = func(string, []byte) fault {
			switch mrand.IntN(20) {
			case 0:
				return loseResponse
			case 1:
				return loseRequest
			case 2:
				return conflict
			}
			return none
		}
		for _, s := range stores {
			cl := s.client
			r := &store{client: cl, bucket: s.bucket, prefix: s.prefix, readOnly: true, logf: s.logf}
			wg.Go(func() {
				for range 25 {
					switch k := mrand.IntN(10); {
					case k < weightOld:
						oldSwap(s)
					case k < 6:
						newSwap(s)
					case k < 8:
						read(s)
					default:
						read(r)
					}
				}
			})
		}
		wg.Wait()
		f.mu.Lock()
		f.fault = nil
		f.mu.Unlock()
		read(first)
		if said, _ := indexOf(t, f); said == indexComplete {
			completes++
		} else {
			slow++
		}
		for range 5 {
			read(first)
		}
		if t.Failed() {
			break
		}
	}
	if completes == 0 {
		t.Errorf("the index was never complete at the end of %d rounds: this tests little", slow)
	}
}
