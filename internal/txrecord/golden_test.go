package txrecord

import (
	"bytes"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// Every field has a value of its own, so that one that is left out, or printed
// in the place of another, shows.
func TestTextAndFieldsExactly(t *testing.T) {
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	tx := registry.Tx{
		ID: one, Kind: "rollback", Status: registry.Applying, Actor: registry.Actor{Kind: "human", Name: "who"}, PRRef: "o/r#1",
		BaseSHA: "base", HeadSHA: "head", Reverts: "reverted", PlanDigest: "plan", Engine: "engine", Lineage: "lineage",
		BaseSerial: 11, SnapshotSeq: 12, Epoch: 13, CommittedSeq: 14, ReleasedSeq: 15, LandedSHA: "landed", Dirty: true,
		Inputs: []string{"in1", "in2"}, CreatedAt: at(1), UpdatedAt: at(2), LeaseUntil: at(3),
		Claims: []footprint.Claim{{Key: "addr:t.a", Mode: footprint.Write, Changed: []string{"c1", "c2"}, Reason: "why"}},
	}
	approval := func(epoch int) string {
		return `{"epoch":` + string(rune('0'+epoch)) + `}`
	}
	journal := []coord.Numbered{
		{N: 1, Event: coord.Event{At: at(4), Type: "journal_begun", IDKey: "epoch", IDValue: "1"}},
		{N: 2, Event: coord.Event{At: at(5), Type: "approval_checked", IDKey: "approval", IDValue: approval(1)}},
		{N: 3, Event: coord.Event{At: at(6), Type: "journal_begun", IDKey: "epoch", IDValue: "2"}},
		{N: 4, Event: coord.Event{At: at(7), Type: "apply_start", Address: "t.a", Action: "update"}},
	}
	run := func(id string, s int, outcome string) coord.Attempt {
		return coord.Attempt{ID: id, TxID: one, Kind: "rollback", ActorKind: "human", BeganAt: at(s), EndedAt: at(s + 1), Outcome: outcome,
			Queued: 21 * time.Second, Planning: 22 * time.Second, Replans: 23, Applying: 24 * time.Second, Claims: 25, Writes: 26}
	}
	found := func(seq int64, other string) coord.Verification {
		return coord.Verification{Seq: seq, Serial: seq + 1, CommitSHA: "commit", Checked: 31, Drifted: 32, Repaired: 33, ConfigDifferences: 34, Skipped: 35,
			ByTransaction: 36, ByOutside: 37, ByUnknown: 38, Transactions: []string{one, other}, At: at(8)}
	}
	s := stub{loads: new(int), regs: []registry.Registry{registryOf(tx)}, journal: journal,
		writes:        []coord.Write{{Address: "t.a", Action: "replace", RollbackClass: "irreversible"}},
		attempts:      []coord.Attempt{run("run1", 9, coord.AttemptPartial), run("run2", 10, coord.AttemptBlocked)},
		verifications: []coord.Verification{found(41, "other1"), found(51, "other2")}}
	d, err := Read(ctx, s, one, Options{Now: at(0)})
	must(t, err)
	var out bytes.Buffer
	must(t, d.Text(&out))
	const want = `transaction "01KD4T0000000000000000000E"
  from the registry: kind rollback, status APPLYING, epoch 13
    actor human "who"
    pull request "o/r#1"
    base commit "base"
    head commit "head"
    rolls back transaction "reverted"
    plan digest "plan"
    engine "engine"
    state lineage "lineage", serial 11 when it was read; log position 12 before that
    committed at log position 14
    released at log position 15
    landed with the base commit "landed"
    an earlier attempt may have changed something (dirty)
    inputs outside git: "in1", "in2"
    created 2026-12-24T03:00:01Z, last changed 2026-12-24T03:00:02Z
    lease until 2026-12-24T03:00:03Z
    footprint: 1 key
      w "addr:t.a", changed "c1", "c2", reason "why"
  journal: 4 events
    1  2026-12-24T03:00:04Z  "journal_begun"  id_key="epoch"  id_value="1"
    2  2026-12-24T03:00:05Z  "approval_checked"  id_key="approval"  id_value="{\"epoch\":1}"
    3  2026-12-24T03:00:06Z  "journal_begun"  id_key="epoch"  id_value="2"
    4  2026-12-24T03:00:07Z  "apply_start"  address="t.a"  action="update"
  writes: 1 address
    "t.a"  replace  no outcome recorded  rollback irreversible
      keyed digest before none (no object), after none (no object)
  attempts: 2 runs
    run1  rollback by human  ended partial: began 2026-12-24T03:00:09Z, ended 2026-12-24T03:00:10Z
      queued 21s, planned 22s with 23 plans made again, applied 24s; footprint of 25, plan of 26
    run2  rollback by human  ended blocked: began 2026-12-24T03:00:10Z, ended 2026-12-24T03:00:11Z
      queued 21s, planned 22s with 23 plans made again, applied 24s; footprint of 25, plan of 26
  reconcile put a difference down to it: 2 runs
    at 2026-12-24T03:00:08Z, up to log position 41, state serial 42, commit "commit"
      of the whole run: checked 31, drifted 32, repaired 33, not as configured 34, skipped 35; put down to transactions 36, to outside 37, to nothing known 38
      transactions: "01KD4T0000000000000000000E", "other1"
    at 2026-12-24T03:00:08Z, up to log position 51, state serial 52, commit "commit"
      of the whole run: checked 31, drifted 32, repaired 33, not as configured 34, skipped 35; put down to transactions 36, to outside 37, to nothing known 38
      transactions: "01KD4T0000000000000000000E", "other2"
`
	if out.String() != want {
		t.Errorf("the text:\n%s", out.String())
	}
	got := d.Transactions[0].Transaction
	if got.SnapshotSeq != 12 || got.BaseSerial != 11 || got.Epoch != 13 || got.CommittedSeq != 14 || got.ReleasedSeq != 15 || !got.Dirty ||
		got.Reverts != "reverted" || got.LandedSHA != "landed" || !got.LeaseUntil.Equal(at(3)) {
		t.Errorf("%+v", got)
	}
}
