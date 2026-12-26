package s3

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// What one apply of five resources leaves under tx/<id>/ today: the marks of
// the journal, the approval, the base of each address and what was kept, a
// start and an end for each resource; and the lease, the writes, the record.
const (
	costResources = 5
	costEvents    = 4 + 3*costResources
	costKept      = 24 // transactions that the registry still has: one an hour, a day of retention
)

// oldHistory fills the fake with the objects that n applies, one an hour up
// to now, leave when tfbraid v0.2.2 to v0.2.5 wrote all of them: the registry
// has the last ones, and has forgotten the others. It returns the IDs.
func oldHistory(t *testing.T, f *fake, n int, now time.Time) []string {
	t.Helper()
	body := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	env := envelope{Writes: []string{"w"}, Registry: registry.New()}
	ids := make([]string, n)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modified = map[string]time.Time{}
	for i := range n {
		ended := now.Add(-time.Duration(n-i) * time.Hour)
		id := fmt.Sprintf("%s%04d", coord.IDTime(ended.Add(-10*time.Minute)), i)
		ids[i] = id
		tx := coordtest.Tx(id, "t."+id)
		tx.PRRef = fmt.Sprint("pr-", i)
		env.Registry.Seq += 2
		tx.Status, tx.Epoch, tx.CommittedSeq, tx.ReleasedSeq = registry.Landed, 1, env.Registry.Seq-1, env.Registry.Seq
		tx.CreatedAt, tx.UpdatedAt = ended.Add(-10*time.Minute), ended
		dir := prefix + "/tx/" + id + "/"
		for e := 1; e <= costEvents; e++ {
			f.objects[prefix+"/"+eventKey(id, e)] = body(entry{Write: "w", Event: coord.Event{At: ended, Type: "resource_done", Address: "t." + id}})
		}
		f.objects[dir+"lease.json"] = body(coord.Lease{Epoch: 1, Until: ended})
		f.objects[prefix+"/"+writesKey(id, 1)] = body(written{someWrites})
		if i >= n-costKept {
			env.Registry.Txs = append(env.Registry.Txs, tx)
			continue
		}
		f.objects[dir+"record.json"] = body(tx)
		f.modified[dir+"record.json"] = ended.Add(24 * time.Hour) // forgotten a day after it ended
		env.Registry.Floor, env.Registry.Version = tx.ReleasedSeq, registry.PrunedVersion
	}
	f.objects[prefix+"/registry.json"] = body(env)
	return ids
}

// cost is what a call asked of the store.
type cost struct{ lists, listed, events, gets, puts int }

func (c cost) String() string {
	return fmt.Sprintf("%d LIST with %d keys (%d of events), %d GET, %d PUT", c.lists, c.listed, c.events, c.gets, c.puts)
}

func (f *fake) measure(call func()) (c cost) {
	f.mu.Lock()
	f.lists, f.listed, f.gets, f.puts = 0, nil, nil, nil
	f.mu.Unlock()
	call()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, key := range f.listed {
		if strings.Contains(key, "/events/") {
			c.events++
		}
	}
	c.lists, c.listed, c.gets, c.puts = f.lists, len(f.listed), len(f.gets), len(f.puts)
	return c
}
