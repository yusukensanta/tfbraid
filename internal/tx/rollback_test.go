package tx

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

func TestRevertTarget(t *testing.T) {
	repo := gitRepo(t, `
mkdir .tfbraid; echo rules-of-main > .tfbraid/policy.yaml
echo a0 > a.tf; echo d0 > d.tf; git add -A; git commit -q -m base
git checkout -q -b x; echo d1 > d.tf; echo n1 > n.tf; echo rules-of-x > .tfbraid/policy.yaml; git add -A; git commit -q -m x
git checkout -q main`)
	rev := func(name string) string {
		t.Helper()
		return gitScript(t, repo, "git rev-parse "+name)
	}
	show := func(tree, file string) string {
		out, err := git(ctx, repo, "show", tree+":"+file)
		if err != nil {
			return "(none)"
		}
		return out
	}
	x := registry.Tx{ID: "X", BaseSHA: rev("main"), HeadSHA: rev("x"), Status: registry.Committed}
	refs := gitScript(t, repo, "git for-each-ref; git status --porcelain")

	// Not merged: the base branch as it is. What plays the base has the
	// change, and the rules of the base branch, not those of the change.
	got, err := revertTarget(ctx, repo, "main", x, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.revert != "" || got.recordedBase != rev("main") || got.recordedHead != rev("main") || len(got.conflicts) != 0 {
		t.Errorf("not merged: %+v", got)
	}
	if tree, err := mergedTree(ctx, repo, got.base, got.head); err != nil || tree != rev("main^{tree}") {
		t.Errorf("not merged: the configuration to apply is %s, %v; want the tree of main", tree, err)
	}
	if d, n, rules := show(got.base, "d.tf"), show(got.base, "n.tf"), show(got.base, ".tfbraid/policy.yaml"); d != "d1" || n != "n1" || rules != "rules-of-main" {
		t.Errorf("not merged: what plays the base has d.tf %q, n.tf %q, rules %q", d, n, rules)
	}

	// Merged, and the base branch went on: the base branch without the
	// change, as a commit on top of it.
	gitScript(t, repo, "git merge -q --no-ff --no-edit x; echo a1 > a.tf; git commit -q -a -m later")
	x.Status = registry.Landed
	refs = gitScript(t, repo, "git for-each-ref; git status --porcelain")
	got, err = revertTarget(ctx, repo, "main", x, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.revert == "" || got.base != rev("main") || got.head != got.revert || got.recordedBase != rev("main") || got.recordedHead != got.revert {
		t.Fatalf("merged: %+v", got)
	}
	if parent := rev(got.revert + "^"); parent != rev("main") {
		t.Errorf("the revert commit follows %s, want main", parent)
	}
	for file, want := range map[string]string{"a.tf": "a1", "d.tf": "d0", "n.tf": "(none)", ".tfbraid/policy.yaml": "rules-of-main"} {
		if content := show(got.revert, file); content != want {
			t.Errorf("merged: %s of the revert commit is %q, want %q", file, content, want)
		}
	}
	// Merged and not landed yet: the base branch has the change all the same.
	x.Status = registry.Committed
	if held, err := revertTarget(ctx, repo, "main", x, false); err != nil || held.revert != got.revert || held.base != rev("main") {
		t.Errorf("merged and not landed: %+v, %v", held, err)
	}
	x.Status = registry.Landed
	// The same input gives the same commit, whoever asks.
	t.Setenv("GIT_AUTHOR_NAME", "someone else")
	if again, err := revertTarget(ctx, repo, "main", x, false); err != nil || again.head != got.head || again.base != got.base {
		t.Errorf("a second time: %+v, %v; was %+v", again, err, got)
	}
	// No branch moved, and the work tree is as it was.
	if now := gitScript(t, repo, "git for-each-ref; git status --porcelain"); now != refs {
		t.Errorf("the repository changed:\n%s\nwas:\n%s", now, refs)
	}

	// Told that the base branch lacks the change, it does not look.
	if asIs, err := revertTarget(ctx, repo, "main", x, true); err != nil || asIs.revert != "" || asIs.recordedHead != rev("main") {
		t.Errorf("as it is: %+v, %v", asIs, err)
	}

	// The revert is on the base branch: nothing is left to take out, and what
	// plays the base has the change again, although the branch is merged.
	gitScript(t, repo, "git merge -q --ff-only "+got.revert)
	got, err = revertTarget(ctx, repo, "main", x, false)
	if err != nil || got.revert != "" || got.recordedBase != rev("main") || got.recordedHead != rev("main") {
		t.Fatalf("reverted already: %+v, %v", got, err)
	}
	if d, n, a := show(got.base, "d.tf"), show(got.base, "n.tf"), show(got.base, "a.tf"); d != "d1" || n != "n1" || a != "a1" {
		t.Errorf("reverted already: what plays the base has d.tf %q, n.tf %q, a.tf %q", d, n, a)
	}
	if d := show(got.head, "d.tf"); d != "d0" {
		t.Errorf("reverted already: the configuration to apply has d.tf %q", d)
	}

	// A later commit changed the same line: the change cannot be taken out.
	gitScript(t, repo, "git reset -q --hard HEAD~1; echo d2 > d.tf; echo other > o.tf; git add -A; git commit -q -m edit")
	got, err = revertTarget(ctx, repo, "main", x, false)
	if err != nil || !slices.Equal(got.conflicts, []string{"d.tf"}) || got.base != "" || got.revert != "" {
		t.Errorf("conflict: %+v, %v", got, err)
	}
	// A transaction that holds its reservation counts as not merged then,
	// and what plays the base is what it applied.
	x.Status = registry.Partial
	got, err = revertTarget(ctx, repo, "main", x, false)
	if err != nil || len(got.conflicts) != 0 || got.revert != "" || show(got.base, "d.tf") != "d1" || show(got.base, "o.tf") != "(none)" || show(got.head, "d.tf") != "d2" {
		t.Errorf("conflict of a held transaction: %+v, %v", got, err)
	}

	// Nothing of its own to take out, and commits that are not there.
	same := registry.Tx{ID: "SAME", BaseSHA: rev("main"), HeadSHA: rev("main"), Status: registry.Landed}
	if _, err := revertTarget(ctx, repo, "main", same, false); err == nil || !strings.Contains(err.Error(), "no change of its own") {
		t.Errorf("no change: %v", err)
	}
	gone := registry.Tx{ID: "GONE", BaseSHA: rev("main"), HeadSHA: strings.Repeat("0", 40), Status: registry.Landed}
	if _, err := revertTarget(ctx, repo, "main", gone, false); err == nil || !strings.Contains(err.Error(), "commits of transaction GONE") {
		t.Errorf("unknown commit: %v", err)
	}
	if _, err := revertTarget(ctx, repo, "nope", x, false); err == nil {
		t.Error("an unknown base commit was accepted")
	}
}

func TestDependents(t *testing.T) {
	tx := func(id string, status registry.Status, released int64, claims ...footprint.Claim) registry.Tx {
		return registry.Tx{ID: id, Kind: "change", PRRef: "o/r#" + id, Status: status, ReleasedSeq: released, Claims: claims}
	}
	x := tx("X", registry.Landed, 7, claim("w", "addr:t.a"), claim("w", "addr:t.b"), claim("w", "addr:t.never"))
	x.SnapshotSeq = 5
	repair := tx("REPAIR", registry.Landed, 9, claim("w", "addr:t.a"))
	repair.Kind, repair.PlanDigest = "repair", refreshDigest([]string{"t.a"})
	// A repair that applied the base branch wrote the resource after X did.
	applied := tx("APPLIED", registry.Landed, 9, claim("w", "addr:t.a"))
	applied.Kind, applied.PlanDigest = "repair", "sha256:of-a-plan"
	reg := registry.Registry{Seq: 12, Txs: []registry.Tx{
		tx("EARLIER", registry.Landed, 5, claim("w", "addr:t.a")), // released before X read the state
		x,
		tx("READER", registry.Landed, 8, claim("r", "addr:t.a#input"), claim("w", "addr:t.r")),
		tx("ID", registry.Landed, 8, claim("r", "addr:t.a#id")), // X did not change the ID
		repair, applied,
		tx("GAVEUP", registry.Aborted, 10, claim("w", "addr:t.a")),
		tx("WRITER", registry.Landed, 11, claim("w", "addr:t.b"), claim("r", "addr:t.a")),
		tx("OTHER", registry.Committed, 0, claim("w", "addr:t.z"), claim("w", "addr:t.never")),
		tx("MODULE", registry.Committed, 0, claim("r", "addr:t.b#id")), // created by X, so all of it is new
		tx("SELF", registry.Partial, 0, claim("w", "addr:t.a")),
	}}
	probe, err := writeProbe([]coord.Write{
		{Address: "t.a", Action: "update", ChangedPaths: []string{"input", "output"}, Outcome: "applied"},
		{Address: "t.b", Action: "create", Outcome: "failed"},
		{Address: "t.never", Action: "create", Outcome: "not_started"},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps, err := dependents(reg, x, probe, "SELF")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range deps {
		got = append(got, d.tx.ID+":"+strings.Join(d.addresses, "+"))
	}
	// The newest first.
	if want := "MODULE:t.b WRITER:t.a+t.b APPLIED:t.a READER:t.a"; strings.Join(got, " ") != want {
		t.Errorf("dependents = %q, want %q", got, want)
	}
	f := dependentTx("X", deps)
	if f.Code != "DEPENDENT_TX" || !f.Blocking || strings.Join(f.Addresses, " ") != "t.a t.b" || len(f.ConflictsWith) != 4 ||
		f.ConflictsWith[0] != (report.TxRef{Tx: "MODULE", Status: "COMMITTED", PRRef: "o/r#MODULE"}) || f.ConflictsWith[3].Tx != "READER" ||
		!slices.Equal(f.NextActions[0].Command, []string{"tfbraid", "rollback", "MODULE"}) || f.NextActions[0].Action != "rollback" {
		t.Errorf("%+v", f)
	}
	// A transaction that needs the whole state read everything.
	reg.Txs = append(reg.Txs, tx("ALL", registry.Landed, 12, claim("w", "*")))
	if deps, _ := dependents(reg, x, probe, "SELF"); len(deps) != 5 || deps[0].tx.ID != "ALL" {
		t.Errorf("%+v", deps)
	}
	reg.Txs = append(reg.Txs, tx("BROKEN", registry.Landed, 12, claim("x", "addr:t.a")))
	if _, err := dependents(reg, x, probe, "SELF"); err == nil {
		t.Error("a footprint that cannot be read was taken for no footprint")
	}

	// A dependent transaction that was rolled back is none any more, and
	// neither is its rollback, which holds what that one held.
	rollback := func(id, of string, status registry.Status, claims ...footprint.Claim) registry.Tx {
		rb := tx(id, status, 10, claims...)
		rb.Kind, rb.Reverts = "rollback", of
		return rb
	}
	ids := func(txs ...registry.Tx) string {
		t.Helper()
		deps, err := dependents(registry.Registry{Txs: append([]registry.Tx{x}, txs...)}, x, probe, "SELF")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range deps {
			out = append(out, d.tx.ID)
		}
		return strings.Join(out, " ")
	}
	y := tx("Y", registry.Landed, 8, claim("r", "addr:t.a"), claim("w", "addr:t.y"))
	z := tx("Z", registry.Landed, 9, claim("w", "addr:t.z"))
	undo := []footprint.Claim{claim("r", "addr:t.a"), claim("w", "addr:t.y")}
	for name, tt := range map[string]struct {
		txs  []registry.Tx
		want string
	}{
		"rolled back":               {[]registry.Tx{y, rollback("R", "Y", registry.Committed, undo...)}, ""},
		"rolled back and landed":    {[]registry.Tx{y, rollback("R", "Y", registry.Landed, undo...)}, ""},
		"its rollback is not done":  {[]registry.Tx{y, rollback("R", "Y", registry.Partial, undo...)}, "Y"},
		"its rollback was given up": {[]registry.Tx{y, rollback("R", "Y", registry.Aborted, undo...)}, "Y"},
		// The rollback of the rollback applied the change again.
		"rolled back, and that rolled back": {
			[]registry.Tx{y, rollback("R", "Y", registry.Landed, undo...), rollback("R2", "R", registry.Committed, undo...)}, "Y",
		},
		"three times": {
			[]registry.Tx{y, rollback("R", "Y", registry.Landed, undo...), rollback("R2", "R", registry.Landed, undo...), rollback("R3", "R2", registry.Landed, undo...)}, "",
		},
		// A rollback of X itself wrote what X wrote.
		"x rolled back already": {[]registry.Tx{rollback("R", "X", registry.Committed, claim("w", "addr:t.a"))}, "R"},
		// The rollback of an unrelated transaction that changes what X wrote
		// stands for itself.
		"the rollback of another one":           {[]registry.Tx{z, rollback("R", "Z", registry.Landed, claim("w", "addr:t.z"), claim("w", "addr:t.b"))}, "R"},
		"the rollback of one that is forgotten": {[]registry.Tx{rollback("R", "GONE", registry.Landed, claim("w", "addr:t.b"))}, "R"},
	} {
		if got := ids(tt.txs...); got != tt.want {
			t.Errorf("%s: dependents %q, want %q", name, got, tt.want)
		}
	}

	// The rollback that failed part way is found, and no other.
	rb := tx("RB", registry.Partial, 0, claim("w", "addr:t.a"))
	rb.Kind, rb.Reverts = "rollback", "X"
	done := rb
	done.ID, done.Status = "DONE", registry.Landed
	other := rb
	other.ID, other.Reverts = "ELSE", "Y"
	if got := continued(registry.Registry{Txs: []registry.Tx{done, other, x, rb}}, "X"); got == nil || got.ID != "RB" {
		t.Errorf("continued = %+v", got)
	}
	if got := continued(registry.Registry{Txs: []registry.Tx{done, other, x}}, "X"); got != nil {
		t.Errorf("continued = %+v", got)
	}
}

// A rollback passes over a recorded address only if the write was not begun
// and the state has no object there that it did not have before the
// transaction. "Not begun" is said of an address that has such an object as
// well: one to which the plan moved an object, and one at which an earlier
// attempt created one. Such an address is claimed for the question who built
// on it, counts for what the rollback loses, and is compared afterwards.
func TestUntouched(t *testing.T) {
	const d0, d1 = "hmac-sha256:00", "hmac-sha256:01"
	for _, tt := range []struct {
		name string
		r    coord.Write
		want bool
	}{
		{"a creation that was not begun", coord.Write{Outcome: "not_started"}, true},
		{"an update that was not begun", coord.Write{Outcome: "not_started", BeforeDigest: d0, AfterDigest: d0}, true},
		{"a moved object whose change was not begun", coord.Write{Outcome: "not_started", AfterDigest: d1}, false},
		{"what an earlier attempt created, and the retry did not begin to replace", coord.Write{Action: "replace", Outcome: "not_started", AfterDigest: d1}, false},
		// Where the state had an object, another digest is also what reading
		// the object again leaves, and does not count.
		{"an object that was read again, and its update was not begun", coord.Write{Outcome: "not_started", BeforeDigest: d0, AfterDigest: d1}, true},
		{"an object that is gone, and its delete was not begun", coord.Write{Outcome: "not_started", BeforeDigest: d0}, true},
		{"applied, and the state as before", coord.Write{Outcome: "applied", BeforeDigest: d0, AfterDigest: d0}, false},
		{"failed", coord.Write{Outcome: "failed", BeforeDigest: d0, AfterDigest: d0}, false},
		{"in doubt", coord.Write{Outcome: "in_doubt", BeforeDigest: d0, AfterDigest: d0}, false},
		{"no outcome", coord.Write{BeforeDigest: d0}, false},
	} {
		if got := untouched(tt.r); got != tt.want {
			t.Errorf("%s: untouched = %t", tt.name, got)
		}
	}
	records := []coord.Write{
		{Address: "t.never", Action: "update", RollbackClass: "lossy", Outcome: "not_started", BeforeDigest: d0, AfterDigest: d0},
		{Address: "t.v", Action: "update", RollbackClass: "lossy", Outcome: "not_started", AfterDigest: d1},
	}
	probe, err := writeProbe(records)
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]bool{"t.v": true, "t.never": false} {
		if got, err := touches(probe, address, footprint.Read); err != nil || got != want {
			t.Errorf("the probe holds %s: %t, %v; want %t", address, got, err, want)
		}
	}
	if _, lossy, err := lossOf("X", records, nil); err != nil || !slices.Equal(lossy, []string{"t.v"}) {
		t.Errorf("lossy: %q, %v; want t.v", lossy, err)
	}
	if _, lossy, err := lossOf("X", records, []string{"t.v"}); err != nil || len(lossy) != 0 {
		t.Errorf("with the loss accepted: %q, %v", lossy, err)
	}
}

func TestLossOf(t *testing.T) {
	records := []coord.Write{
		{Address: "t.kept", RollbackClass: "reversible", Outcome: "applied"},
		{Address: "t.gone", RollbackClass: "lossy", Outcome: "applied"},
		{Address: "t.new", RollbackClass: "lossy", Outcome: "in_doubt"},
		{Address: "t.never", RollbackClass: "irreversible", Outcome: "not_started"},
		{Address: "t.odd", RollbackClass: "unheard-of"},
	}
	for name, tt := range map[string]struct {
		accepted            []string
		more                []coord.Write
		irreversible, lossy string
		err                 string
	}{
		"nothing accepted":            {lossy: "t.gone t.new t.odd"},
		"some accepted":               {accepted: []string{"t.new", "t.odd"}, lossy: "t.gone"},
		"all accepted":                {accepted: []string{"t.gone", "t.new", "t.odd"}},
		"an address it did not write": {accepted: []string{"t.gone", "t.new", "t.odd", "t.gon"}, err: "-accept-loss t.gon: transaction X wrote no such resource"},
		"a write that loses nothing":  {accepted: []string{"t.kept"}, err: "loses nothing"},
		"a write that never started":  {accepted: []string{"t.never"}, err: "wrote no such resource"},
		"irreversible, whatever is accepted": {
			accepted: []string{"t.gone", "t.new", "t.odd", "t.run", "t.typo"}, more: []coord.Write{{Address: "t.run", RollbackClass: "irreversible", Outcome: "applied"}},
			irreversible: "t.run",
		},
	} {
		irreversible, lossy, err := lossOf("X", append(slices.Clone(records), tt.more...), tt.accepted)
		if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: error %v, want %q", name, err, tt.err)
		}
		if got := strings.Join(irreversible, " "); got != tt.irreversible {
			t.Errorf("%s: irreversible %q, want %q", name, got, tt.irreversible)
		}
		if got := strings.Join(lossy, " "); got != tt.lossy {
			t.Errorf("%s: lossy %q, want %q", name, got, tt.lossy)
		}
	}
	both := notReversible("X", []string{"t.run"}, []string{"t.gone"})
	if len(both) != 2 || both[0].Code != "NOT_REVERSIBLE" || !both[0].Blocking || both[0].Addresses[0] != "t.run" ||
		both[1].Addresses[0] != "t.gone" || !strings.Contains(both[1].Message, "-accept-loss") || strings.Contains(both[0].Message, "-accept-loss") {
		t.Errorf("%+v", both)
	}
	if none := notReversible("X", nil, nil); none != nil {
		t.Errorf("%+v", none)
	}
}

func TestReserveOverAndStart(t *testing.T) {
	now := time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)
	limits := registry.DefaultOptions()
	actor := registry.Actor{Kind: "agent", Name: "test"}
	change := func(id string, claims ...footprint.Claim) registry.Tx {
		return registry.Tx{ID: id, Kind: "change", Actor: actor, Claims: claims}
	}
	// Three transactions hold something: X, which is applied and not merged,
	// one before it, and one after it.
	reg := registry.New()
	for _, tx := range []registry.Tx{
		change("BEFORE", claim("w", "addr:t.before")),
		change("X", claim("w", "addr:t.a"), claim("r", "addr:t.read"), claim("w", "cfg:local.l")),
		change("AFTER", claim("w", "addr:t.after")),
	} {
		next, d, err := registry.Reserve(reg, tx, false, now, limits)
		if err != nil || d.Outcome != registry.Granted {
			t.Fatalf("%s: %+v, %v", tx.ID, d, err)
		}
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			if next, err = registry.Advance(next, tx.ID, 1, to, now, limits); err != nil {
				t.Fatal(err)
			}
		}
		reg = next
	}
	x, _ := reg.Find("X")
	rb := change("RB", claim("w", "addr:t.a"))
	rb.Kind, rb.Reverts, rb.SnapshotSeq = "rollback", "X", reg.Seq

	// By the rules for everyone it is blocked by the transaction itself.
	if _, d, err := registry.Reserve(reg, rb, false, now, limits); err != nil || d.Outcome != registry.Blocked || d.Blockers[0].TxID != "X" {
		t.Fatalf("%+v, %v", d, err)
	}
	next, d, err := reserveOver(reg, rb, x, false, now, limits)
	if err != nil || d.Outcome != registry.Granted {
		t.Fatalf("%+v, %v", d, err)
	}
	// The transaction is where and as it was, and the rollback holds its own
	// footprint and all of that one's.
	if len(next.Txs) != 4 || next.Txs[1].ID != "X" || next.Txs[1].Status != registry.Committed || next.Txs[3].ID != "RB" ||
		next.Txs[3].Status != registry.Reserved || len(next.Txs[3].Claims) != 4 || len(reg.Txs) != 3 || len(rb.Claims) != 1 {
		t.Errorf("%+v", next.Txs)
	}
	// Anything else that is in its way still is, also for what it took over.
	for name, other := range map[string]registry.Tx{
		"its own write":     change("OTHER", claim("r", "addr:t.a")),
		"what it took over": change("OTHER", claim("w", "addr:t.read")),
	} {
		// The registry would not have let it in beside X. It stands for
		// whatever holds such a claim by other rules, as two readers do.
		other.Status = registry.Committed
		with := reg
		with.Txs = append(slices.Clone(reg.Txs), other)
		if blocked, d, err := reserveOver(with, rb, x, true, now, limits); err != nil || d.Outcome != registry.Blocked || d.Blockers[0].TxID != "OTHER" ||
			len(blocked.Tickets) != 1 || blocked.Txs[1].ID != "X" || blocked.Txs[1].Status != registry.Committed || len(blocked.Txs) != len(with.Txs) {
			t.Errorf("%s: %+v, %v, %+v", name, d, err, blocked)
		}
	}
	// A transaction that a process is working on is not taken over.
	busy := x
	busy.Status = registry.Applying
	if _, _, err := reserveOver(reg, rb, busy, false, now, limits); err == nil || !strings.Contains(err.Error(), "being applied") {
		t.Errorf("err = %v", err)
	}
	// One that has landed is in nobody's way, unless it landed after the plan.
	landed, err := registry.Advance(reg, "X", 1, registry.Landed, now, limits)
	if err != nil {
		t.Fatal(err)
	}
	gone, _ := landed.Find("X")
	if _, d, err := reserveOver(landed, rb, gone, false, now, limits); err != nil || d.Outcome != registry.Stale {
		t.Errorf("%+v, %v", d, err)
	}
	rb.SnapshotSeq = landed.Seq
	if after, d, err := reserveOver(landed, rb, gone, false, now, limits); err != nil || d.Outcome != registry.Granted || len(after.Txs[3].Claims) != 1 {
		t.Errorf("%+v, %v", d, err)
	}

	// The apply starts: in one step the rollback is APPLYING and the
	// transaction has ended.
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	store := func(reg registry.Registry) {
		t.Helper()
		if _, err := coord.Update(ctx, c, func(registry.Registry) (registry.Registry, error) { return reg, nil }); err != nil {
			t.Fatal(err)
		}
	}
	find := func(id string) registry.Tx {
		t.Helper()
		reg, _, err := c.Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx, _ := reg.Find(id)
		return tx
	}
	opt := RollbackOptions{Coordinator: c, Registry: limits, Now: func() time.Time { return now }}
	store(next)
	held, err := holderOf(opt.apply(), next, "RB")
	if err != nil {
		t.Fatal(err)
	}
	took, err := opt.start(held, "X")
	if err != nil || !took || held.status != registry.Applying {
		t.Fatalf("took %v, %v, %s", took, err, held.status)
	}
	if x, rb := find("X"), find("RB"); x.Status != registry.Landed || x.ReleasedSeq != next.Seq+1 || rb.Status != registry.Applying || find("AFTER").Status != registry.Committed {
		t.Errorf("X %+v\nRB %+v", x, rb)
	}
	// Again, as after a write to the log whose answer was lost: nothing more.
	if took, err := opt.start(held, "X"); err != nil || took || find("X").ReleasedSeq != next.Seq+1 {
		t.Errorf("a second time: took %v, %v", took, err)
	}

	// A rollback that lost its reservation does not start, and the
	// transaction keeps what it holds.
	late := func() time.Time { return now.Add(limits.Lease + time.Minute) }
	store(next)
	opt.Now = late
	if held, err = holderOf(opt.apply(), next, "RB"); err != nil {
		t.Fatal(err)
	}
	store(registry.Expire(next, late()))
	if took, err := opt.start(held, "X"); err == nil || took {
		t.Errorf("a rollback without its reservation started: took %v", took)
	}
	if x, rb := find("X"), find("RB"); x.Status != registry.Committed || rb.Status != registry.Aborted {
		t.Errorf("X is %s, the rollback %s", x.Status, rb.Status)
	}
}

func TestRollbackNeedsACoordinator(t *testing.T) {
	if _, err := Rollback(ctx, RollbackOptions{TxID: "X"}); err == nil || !strings.Contains(err.Error(), "coordinator") {
		t.Errorf("err = %v", err)
	}
}

func (f *applyFixture) rollbackOptions(id string) RollbackOptions {
	return RollbackOptions{
		Dir: f.root, Base: "main", Engine: f.bin, Coordinator: f.c, TxID: id,
		Actor: registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true, Poll: 50 * time.Millisecond,
	}
}

func (f *applyFixture) rollback(opt RollbackOptions) report.Report {
	f.t.Helper()
	rep, err := Rollback(ctx, opt)
	if err != nil {
		f.t.Fatalf("rollback %s: %v", opt.TxID, err)
	}
	if doc, err := json.Marshal(rep); err != nil || !json.Valid(doc) {
		f.t.Fatal(err)
	}
	if rep.Command != "rollback" || rep.Rollback == nil || rep.Rollback.Reverts != opt.TxID {
		f.t.Errorf("report of the rollback of %s: %+v", opt.TxID, rep)
	}
	return rep
}

// appliedAndLanded applies a branch, merges it, and lands its transaction.
func (f *applyFixture) appliedAndLanded(branch string) (id string) {
	f.t.Helper()
	rep := f.apply(f.options(branch))
	if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "COMMITTED" {
		f.t.Fatalf("apply %s: %+v %+v", branch, rep, rep.Findings)
	}
	f.run(f.repo, "git", "merge", "-q", "--no-edit", branch)
	f.land(LandOptions{TxID: rep.Transaction.ID})
	return rep.Transaction.ID
}

func (f *applyFixture) txs() []registry.Tx {
	f.t.Helper()
	reg, _, err := f.c.Load(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return reg.Txs
}

func (f *applyFixture) tx(id string) registry.Tx {
	f.t.Helper()
	i := slices.IndexFunc(f.txs(), func(tx registry.Tx) bool { return tx.ID == id })
	if i < 0 {
		f.t.Fatalf("no transaction %s", id)
	}
	return f.txs()[i]
}

func finding(rep report.Report, code string) report.Finding {
	for _, f := range rep.Findings {
		if f.Code == code {
			return f
		}
	}
	return report.Finding{}
}

const resourceN = `resource "terraform_data" "n" { input = "n1" }`

func TestRollbackOfALandedTransaction(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("x", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`, "n.tf": resourceN})
	x := f.appliedAndLanded("x")
	if got := f.state(); got != "a=a0 b=b0 d=d1 e=e0 both=d1+e0" || f.digest("n") == "" {
		t.Fatalf("state: %s", got)
	}
	main := f.run(f.repo, "git", "rev-parse", "main")

	// A rollback is an apply: without approval it is planned and shown, and
	// nothing else happens.
	opt := f.rollbackOptions(x)
	opt.AutoApprove = false
	planned := f.rollback(opt)
	if planned.Result != report.Blocked || planned.ExitCode() != 3 || finding(planned, "PLAN_CHANGED").NextActions[0].Action != "reapprove" ||
		writes(planned) != "d update diff, n delete diff" || planned.Transaction.Kind != "rollback" || planned.Rollback.RevertCommit == "" {
		t.Fatalf("%+v %+v", planned, planned.Findings)
	}
	opt.Digest = "sha256:" + strings.Repeat("0", 64)
	if rep := f.rollback(opt); rep.Result != report.Blocked || len(f.txs()) != 1 || !strings.Contains(f.state(), "d=d1") {
		t.Fatalf("a rollback that was not approved did something: %+v, %s", rep, f.state())
	}

	// With the digest of that plan it is applied.
	opt.Digest = planned.Transaction.PlanDigest
	rep := f.rollback(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || rep.Transaction.Kind != "rollback" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.HasPrefix(got, "a=a0 b=b0 d=d0 e=e0") || f.digest("n") != "" {
		t.Errorf("state: %s, n %q", got, f.digest("n"))
	}
	// Both are in the state as they were before the transaction, which the
	// digests of its record prove.
	rb := rep.Rollback
	if !rb.Compared || rb.Restored != 2 || rb.Differing != 0 || rb.TookOver || rb.PRRef != "o/r#x" || finding(rep, "NOT_RESTORED").Code != "" {
		t.Errorf("%+v %+v", rb, rep.Findings)
	}
	if w := f.recorded(x)["d"]; w.BeforeDigest != f.digest("d") {
		t.Errorf("d is not as before: %q, was %q", f.digest("d"), w.BeforeDigest)
	}
	// The log has it as a transaction like any other, which names what it
	// reverts and records what it wrote.
	tx := f.tx(rep.Transaction.ID)
	if tx.Kind != "rollback" || tx.Reverts != x || tx.Actor.Name != "test" || tx.BaseSHA != strings.TrimSpace(main) || tx.HeadSHA != rb.RevertCommit {
		t.Errorf("%+v", tx)
	}
	if w := f.recorded(tx.ID); len(w) != 2 || w["d"].Action != "update" || w["d"].Outcome != "applied" || w["n"].Action != "delete" ||
		w["n"].RollbackClass != "lossy" || w["n"].AfterDigest != "" || w["n"].BeforeDigest != f.recorded(x)["n"].AfterDigest {
		t.Errorf("recorded %+v", w)
	}
	// Its journal says that it is complete, as the journal of an apply does:
	// after a crash, recover goes by that (DESIGN.md 13.7).
	events, err := f.c.Events(ctx, tx.ID)
	// (What it was approved for, what it was about to write and two events of
	// the engine for each of the two objects, and the mark at the end.)
	if own, complete := lastAttempt(events); err != nil || !complete || len(events) != len(own)+1 || len(own) != 8 || own[0].Type != eventApprovalChecked ||
		len(ofActions(own)) != 4 {
		t.Errorf("the journal of the rollback, complete %t: %+v, %v", complete, events, err)
	}
	// And it says what the rollback was about to write, with the digests of
	// what the state had there, which are those of its record: it has one
	// attempt.
	if plan, w := planOfLast(events), f.recorded(tx.ID); !plan.listed || len(plan.before) != 2 || w["d"].BeforeDigest == "" ||
		plan.before["terraform_data.d"] != w["d"].BeforeDigest || plan.before["terraform_data.n"] != w["n"].BeforeDigest {
		t.Errorf("what the rollback said that it was about to write: %+v, recorded %+v", plan, w)
	}
	// tfbraid wrote no branch. The report names the commit that the base
	// branch needs, and how to get it there.
	if now := f.run(f.repo, "git", "rev-parse", "main"); now != main || f.run(f.repo, "git", "status", "--porcelain") != "" {
		t.Errorf("the repository changed: main is %s", now)
	}
	note := finding(rep, "CONFIG_DRIFT")
	if note.Blocking || len(note.NextActions) != 1 || note.NextActions[0].Action != "repair_config" ||
		!slices.Contains(note.NextActions[0].Command, rb.RevertCommit+":refs/heads/tfbraid-rollback-"+x) ||
		strings.Join(note.Addresses, " ") != "terraform_data.d terraform_data.n" || !strings.Contains(note.Message, "tfbraid land -base origin/main "+tx.ID) {
		t.Errorf("%+v", note)
	}
	if md := rep.Markdown(); !strings.Contains(md, "Rollback of transaction `"+x+"`") || !strings.Contains(md, rb.RevertCommit) ||
		!strings.Contains(md, "| delete | `terraform_data.n` |") {
		t.Errorf("comment:\n%s", md)
	}
	// Until it lands, the rollback holds what it wrote.
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	if blocked := f.apply(f.options("d2")); blocked.Result != report.Blocked || blocked.Findings[0].ConflictsWith[0].Tx != tx.ID {
		t.Errorf("%+v", blocked)
	}
	// A second rollback of the same transaction is refused: the first one
	// wrote what it wrote.
	if twice := f.rollback(f.rollbackOptions(x)); finding(twice, "DEPENDENT_TX").ConflictsWith[0].Tx != tx.ID {
		t.Errorf("%+v", twice.Findings)
	}

	// The revert commit gets on the base branch, and the rollback lands.
	f.run(f.repo, "git", "merge", "-q", "--ff-only", rb.RevertCommit)
	if landed := f.land(LandOptions{TxID: tx.ID}); landed.Transaction.Status != "LANDED" {
		t.Errorf("%+v", landed)
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e0 both=d0+e0" {
		t.Errorf("state: %s", got)
	}
	// Reality, state, and configuration agree: a full plan has nothing to do.
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")

	// A rollback is rolled back like any transaction. It deleted n, and a
	// deleted object does not come back as it was: that needs consent.
	refused := f.rollback(f.rollbackOptions(tx.ID))
	if nr := finding(refused, "NOT_REVERSIBLE"); refused.Result != report.Blocked || refused.ExitCode() != 3 || !nr.Blocking ||
		strings.Join(nr.Addresses, " ") != "terraform_data.n" || refused.Transaction != nil {
		t.Fatalf("%+v %+v", refused, refused.Findings)
	}
	if got := f.state(); got != "a=a0 b=b0 d=d0 e=e0 both=d0+e0" || len(f.txs()) != 2 {
		t.Errorf("a refused rollback did something: %s, %d transactions", got, len(f.txs()))
	}
	opt = f.rollbackOptions(tx.ID)
	opt.AcceptLoss = []string{"terraform_data.n"}
	redo := f.rollback(opt)
	if redo.Result != report.OK || redo.Transaction.Status != "COMMITTED" || writes(redo) != "d update diff, n create diff" {
		t.Fatalf("%+v %+v", redo, redo.Findings)
	}
	if got := f.state(); !strings.HasPrefix(got, "a=a0 b=b0 d=d1 e=e0") || f.digest("n") == "" {
		t.Errorf("state: %s", got)
	}
	// The object that was created again has a new ID, and the report names
	// it. The other one is as it was.
	if nr := finding(redo, "NOT_RESTORED"); nr.Blocking || strings.Join(nr.Addresses, " ") != "terraform_data.n" ||
		redo.Rollback.Restored != 1 || redo.Rollback.Differing != 1 || !redo.Rollback.Compared {
		t.Errorf("%+v %+v", redo.Rollback, redo.Findings)
	}
	if created := createdID(t, f.c, x, "terraform_data.n"); created == "" || f.attribute("n", "id") == created {
		t.Errorf("n has the ID %q, as before: %q", f.attribute("n", "id"), created)
	}
	if w := f.recorded(x)["d"]; w.AfterDigest != f.digest("d") {
		t.Errorf("d is not as the first transaction left it")
	}
	f.run(f.repo, "git", "merge", "-q", "--ff-only", redo.Rollback.RevertCommit)
	f.land(LandOptions{TxID: redo.Transaction.ID})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	if content, err := os.ReadFile(filepath.Join(f.repo, "n.tf")); err != nil || string(content) != resourceN {
		t.Errorf("n.tf on the base branch: %q, %v", content, err)
	}
}

func TestRollbackRefusesWhileLaterTransactionsDepend(t *testing.T) {
	f := newApplyFixture(t)
	x := f.appliedAndLanded("d")
	// Two that read what it wrote, one landed and one not, and one that has
	// nothing to do with it.
	f.branch("r1", map[string]string{"r1.tf": `resource "terraform_data" "r1" { input = terraform_data.d.output }`})
	first := f.appliedAndLanded("r1")
	f.branch("r2", map[string]string{"r2.tf": `resource "terraform_data" "r2" { input = terraform_data.d.output }`})
	second := f.apply(f.options("r2")).Transaction.ID
	other := f.apply(f.options("e")).Transaction.ID
	before, txs := f.state(), len(f.txs())

	rep := f.rollback(f.rollbackOptions(x))
	dep := finding(rep, "DEPENDENT_TX")
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 || !dep.Blocking || rep.Transaction != nil {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// The newest first: that is the one to roll back first.
	want := []report.TxRef{{Tx: second, Status: "COMMITTED", PRRef: "o/r#r2"}, {Tx: first, Status: "LANDED", PRRef: "o/r#r1"}}
	if !slices.Equal(dep.ConflictsWith, want) || strings.Join(dep.Addresses, " ") != "terraform_data.d" {
		t.Errorf("%+v, without %s", dep, other)
	}
	if next := dep.NextActions; len(next) != 1 || next[0].Action != "rollback" || !slices.Equal(next[0].Command, []string{"tfbraid", "rollback", second}) {
		t.Errorf("%+v", dep.NextActions)
	}
	if got := f.state(); got != before || len(f.txs()) != txs {
		t.Errorf("a refused rollback did something: %s", got)
	}

	// Rolled back in that order, each one frees the next. The second is not
	// merged, so the base branch has nothing of it.
	if rep := f.rollback(f.rollbackOptions(second)); rep.Result != report.OK || !rep.Rollback.TookOver {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	} else {
		f.land(LandOptions{TxID: rep.Transaction.ID})
	}
	rep = f.rollback(f.rollbackOptions(x))
	if dep := finding(rep, "DEPENDENT_TX"); len(dep.ConflictsWith) != 1 || dep.ConflictsWith[0].Tx != first {
		t.Fatalf("%+v", rep.Findings)
	}
}

func TestRollbackTakesOverAnUnmergedTransaction(t *testing.T) {
	f := newApplyFixture(t)
	applied := f.apply(f.options("d"))
	x := applied.Transaction.ID
	main := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main"))

	// A rollback that does not get as far as the apply leaves the transaction
	// with its reservation.
	opt := f.rollbackOptions(x)
	opt.AutoApprove = false
	if rep := f.rollback(opt); rep.Result != report.Blocked || rep.Rollback.RevertCommit != "" || writes(rep) != "d update diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if f.status(x) != registry.Committed || len(f.txs()) != 1 {
		t.Fatalf("the transaction is %s", f.status(x))
	}

	// The base branch never had the change: it is applied as it is.
	rep := f.rollback(f.rollbackOptions(x))
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || rep.BaseSHA != main || rep.HeadSHA != main {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	rb := rep.Rollback
	if !rb.TookOver || rb.RevertCommit != "" || !rb.Compared || rb.Restored != 1 || rb.Differing != 0 || len(rep.Findings) != 0 {
		t.Errorf("%+v %+v", rb, rep.Findings)
	}
	if got := f.state(); !strings.HasPrefix(got, "a=a0 b=b0 d=d0 e=e0") {
		t.Errorf("state: %s", got)
	}
	// The transaction has ended, and the rollback holds all that it held.
	tx := f.tx(rep.Transaction.ID)
	if f.status(x) != registry.Landed || tx.Reverts != x || tx.BaseSHA != main || tx.HeadSHA != main {
		t.Errorf("the transaction is %s; the rollback: %+v", f.status(x), tx)
	}
	for _, c := range f.tx(x).Claims {
		if !slices.ContainsFunc(tx.Claims, func(mine footprint.Claim) bool { return mine.Key == c.Key && mine.Mode == c.Mode }) {
			t.Errorf("the rollback does not hold %s %s", c.Mode, c.Key)
		}
	}
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	if blocked := f.apply(f.options("d2")); blocked.Result != report.Blocked || blocked.Findings[0].ConflictsWith[0].Tx != tx.ID {
		t.Errorf("%+v", blocked)
	}
	// Nothing has to be merged before it lands.
	f.land(LandOptions{TxID: tx.ID})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	if now := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main")); now != main {
		t.Errorf("main moved to %s", now)
	}

	// A transaction that failed part way and is given up is taken over the
	// same way. Only what it did is undone, and only that is compared.
	flag := filepath.Join(t.TempDir(), "fail")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.branch("pq", map[string]string{"p.tf": failingWhile(flag)})
	failed := f.apply(f.options("pq"))
	if failed.Transaction.Status != "PARTIAL" || f.digest("p") == "" || f.digest("q") != "" {
		t.Fatalf("%+v %+v", failed, failed.Findings)
	}
	if w := f.recorded(failed.Transaction.ID); w["p"].Outcome != "applied" || w["q"].Outcome != "not_started" {
		t.Fatalf("recorded %+v", w)
	}
	// The rollback plans the configuration of the change, too, to tell what
	// undoes it from what else is pending. If that cannot be planned, the
	// error says which plan it was.
	if _, err := Rollback(ctx, f.rollbackOptions(failed.Transaction.ID)); err == nil ||
		!strings.Contains(err.Error(), `"base" is the configuration with the change`) || f.status(failed.Transaction.ID) != registry.Partial {
		t.Errorf("err = %v", err)
	}
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	rep = f.rollback(f.rollbackOptions(failed.Transaction.ID))
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || writes(rep) != "p delete diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	if rb := rep.Rollback; !rb.TookOver || rb.Restored != 1 || rb.Differing != 0 || f.status(failed.Transaction.ID) != registry.Landed || f.digest("p") != "" {
		t.Errorf("%+v, the transaction is %s", rb, f.status(failed.Transaction.ID))
	}
	f.land(LandOptions{TxID: rep.Transaction.ID})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
}

func TestRollbackRefusesWhatCannotBeUndone(t *testing.T) {
	f := newApplyFixture(t)
	// The resource with the provisioner ran a program: nothing takes that
	// back. Deleting f can be undone only with a loss.
	f.branch("x", map[string]string{"bad.tf": strings.Replace(failing, "%d", "0", 1), "f.tf": ""})
	x := f.appliedAndLanded("x")
	if w := f.recorded(x); w["bad"].RollbackClass != "irreversible" || w["f"].RollbackClass != "lossy" || w["ok"].RollbackClass != "reversible" {
		t.Fatalf("recorded %+v", w)
	}
	before := f.state()
	for name, accepted := range map[string][]string{
		"nothing accepted": nil, "the loss accepted": {"terraform_data.f"}, "all accepted": {"terraform_data.f", "terraform_data.bad"},
	} {
		opt := f.rollbackOptions(x)
		opt.AcceptLoss = accepted
		rep := f.rollback(opt)
		nr := finding(rep, "NOT_REVERSIBLE")
		if rep.Result != report.Unsupported || rep.ExitCode() != 5 || !nr.Blocking || strings.Join(nr.Addresses, " ") != "terraform_data.bad" ||
			rep.Transaction != nil || len(rep.Writes) != 0 {
			t.Errorf("%s: %+v %+v", name, rep, rep.Findings)
		}
		// The loss is named beside it as long as nobody accepted it.
		if lossy := len(rep.Findings) == 2 && rep.Findings[1].Addresses[0] == "terraform_data.f"; lossy != (accepted == nil) {
			t.Errorf("%s: %+v", name, rep.Findings)
		}
	}
	if got := f.state(); got != before || len(f.txs()) != 1 {
		t.Errorf("a refused rollback did something: %s", got)
	}
}

func TestRollbackStopsWhenTheRevertDoesNotApply(t *testing.T) {
	f := newApplyFixture(t)
	x := f.appliedAndLanded("d")
	// A later commit changes the same line, without changing any resource.
	f.commit(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" } # checked`})
	before, main := f.state(), f.run(f.repo, "git", "rev-parse", "main")

	rep := f.rollback(f.rollbackOptions(x))
	mc := finding(rep, "MERGE_CONFLICT")
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 || !mc.Blocking || rep.Transaction != nil {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// The finding names the files, for a person and for a program.
	if !slices.Equal(mc.Keys, []report.Key{{Key: "cfg:file:d.tf", Mode: "w"}}) || mc.NextActions[0].Action != "ask_human" ||
		!strings.Contains(rep.Markdown(), "**Blocked: MERGE_CONFLICT.**") || !strings.Contains(rep.Markdown(), "\n- `d.tf`\n") {
		t.Errorf("%+v\n%s", mc, rep.Markdown())
	}
	// Nothing was reserved, applied, or written.
	if got := f.state(); got != before || len(f.txs()) != 1 || f.run(f.repo, "git", "rev-parse", "main") != main {
		t.Errorf("a rollback that cannot be built did something: %s, %+v", got, f.txs())
	}
}

// silent is a coordinator whose log has no record of what was written.
type silent struct{ coord.Coordinator }

func (silent) Writes(context.Context, string) ([]coord.Write, error) { return nil, nil }

func TestRollbackNeedsTheRecordOfWrites(t *testing.T) {
	f := newApplyFixture(t)
	x := f.appliedAndLanded("d")
	opt := f.rollbackOptions(x)
	opt.Coordinator = silent{f.c}
	rep := f.rollback(opt)
	if rep.Result != report.Unsupported || rep.ExitCode() != 5 || len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" ||
		!rep.Findings[0].Blocking || !strings.Contains(rep.Findings[0].Message, "no record") || rep.Transaction != nil {
		t.Errorf("%+v %+v", rep, rep.Findings)
	}
	if got := f.state(); !strings.Contains(got, "d=d1") || len(f.txs()) != 1 {
		t.Errorf("a refused rollback did something: %s", got)
	}

	// What cannot be rolled back at all is an error that says why.
	for name, tt := range map[string]struct {
		id, want string
	}{
		"unknown":       {"01KD4M5Z8Q0V6T3N2B7C9XHJRW", "not found"},
		"being applied": {"", "being applied"},
	} {
		opt := f.rollbackOptions(tt.id)
		if tt.id == "" {
			// A transaction that another process is applying.
			held := f.options("e")
			var id string
			hook := &hooked{Coordinator: f.c}
			hook.onStart = func() {
				for _, tx := range f.txs() {
					if tx.Status == registry.Applying {
						id = tx.ID
					}
				}
				o := f.rollbackOptions(id)
				if _, err := Rollback(ctx, o); err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("%s: %v", name, err)
				}
			}
			held.Coordinator = hook
			f.apply(held)
			if id == "" {
				t.Errorf("%s: no transaction was seen being applied", name)
			}
			continue
		}
		if _, err := Rollback(ctx, opt); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRollbackWaitsForWhatIsInItsWay(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("l", map[string]string{"l.tf": "locals { l = \"v1\" }\nresource \"terraform_data\" \"g\" { input = local.l }"})
	x := f.appliedAndLanded("l")
	// A later change uses the local value. It touches no resource that the
	// transaction wrote, so it does not depend on it: but its plan was made
	// with the value that the rollback changes.
	f.branch("h", map[string]string{"h.tf": `resource "terraform_data" "h" { input = local.l }`})
	user := f.apply(f.options("h"))
	if user.Result != report.OK {
		t.Fatalf("%+v %+v", user, user.Findings)
	}
	opt := f.rollbackOptions(x)
	opt.Wait = 200 * time.Millisecond
	rep := f.rollback(opt)
	if rep.Result != report.Blocked || rep.Transaction.Status != "ABORTED" || finding(rep, "CONFIG_SYMBOL").ConflictsWith[0].Tx != user.Transaction.ID ||
		finding(rep, "DEPENDENT_TX").Code != "" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	reg, _, _ := f.c.Load(ctx)
	if len(reg.Tickets) != 0 || len(reg.Txs) != 2 || f.status(x) != registry.Landed {
		t.Errorf("after the wait: %+v", reg)
	}

	// Once that one has landed, the rollback goes through, and it changes
	// what the later change made from the value, too.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "h")
	f.land(LandOptions{TxID: user.Transaction.ID})
	rep = f.rollback(f.rollbackOptions(x))
	if rep.Result != report.OK || writes(rep) != "g update diff, h update diff" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	f.run(f.repo, "git", "merge", "-q", "--ff-only", rep.Rollback.RevertCommit)
	f.land(LandOptions{TxID: rep.Transaction.ID})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
}

// failingWhile is a resource p whose creation fails, once the object is made,
// while the file is there, and a resource q that depends on it. The condition
// is not known before the apply, and no program runs.
func failingWhile(file string) string {
	return `resource "terraform_data" "p" {
  input = "p0"
  lifecycle {
    postcondition {
      condition     = !fileexists(self.id == "" ? "/nowhere" : "` + file + `")
      error_message = "The file is there."
    }
  }
}
resource "terraform_data" "q" { input = terraform_data.p.output }
`
}

func TestRollbackPartialAndAgain(t *testing.T) {
	// The transaction deletes both resources, and the rollback creates them
	// again.
	flag := filepath.Join(t.TempDir(), "fail")
	files := base("a0", "b0", "d0", "e0")
	files["p.tf"] = failingWhile(flag)
	fx := newFixture(t, ".", "", files)
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	f := &applyFixture{fixture: fx, c: c}
	f.branch("x", map[string]string{"p.tf": "", "d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	x := f.appliedAndLanded("x")

	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	opt := f.rollbackOptions(x)
	opt.AcceptLoss = []string{"terraform_data.p", "terraform_data.q"}
	rep := f.rollback(opt)
	partial := finding(rep, "PARTIAL_APPLY")
	if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction.Status != "PARTIAL" ||
		!partial.Blocking || !slices.Equal(partial.NextActions[0].Command, []string{"tfbraid", "rollback", x}) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	// What happened is in the state: p is there, and q is not.
	if f.digest("p") == "" || f.digest("q") != "" {
		t.Errorf("after the failure: p %q, q %q", f.digest("p"), f.digest("q"))
	}
	// Nothing is compared while the rollback is not done.
	if rep.Rollback.Compared || finding(rep, "NOT_RESTORED").Code != "" || finding(rep, "CONFIG_DRIFT").Code != "" {
		t.Errorf("%+v %+v", rep.Rollback, rep.Findings)
	}
	id := rep.Transaction.ID
	// Its rollback is not done, so what it rolls back still stands in the
	// way of rolling back anything that came before: here there is nothing
	// before, but the rollback itself cannot be rolled back twice.
	if f.tx(id).Reverts != x || f.status(id) != registry.Partial {
		t.Errorf("%+v", f.tx(id))
	}

	// Run again, it goes on as the same transaction.
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	again := f.rollback(opt)
	if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" || len(f.txs()) != 2 {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if again.Rollback.RevertCommit != rep.Rollback.RevertCommit || again.Rollback.RevertCommit == "" {
		t.Errorf("the revert commit is %q, was %q", again.Rollback.RevertCommit, rep.Rollback.RevertCommit)
	}
	// d is as before; p and q were created again and are other objects.
	if nr := finding(again, "NOT_RESTORED"); strings.Join(nr.Addresses, " ") != "terraform_data.p terraform_data.q" ||
		again.Rollback.Restored != 1 || again.Rollback.Differing != 2 {
		t.Errorf("%+v %+v", again.Rollback, again.Findings)
	}
	// The record of the rollback has both attempts.
	if w := f.recorded(id); len(w) != 3 || w["p"].Outcome != "applied" || w["q"].Outcome != "applied" || w["d"].Outcome != "applied" {
		t.Errorf("recorded %+v", w)
	}
	f.run(f.repo, "git", "merge", "-q", "--ff-only", again.Rollback.RevertCommit)
	f.land(LandOptions{TxID: id})
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
}

// A rollback that is continued is planned with the inputs of its first
// attempt, as an apply is: with others it would undo something else.
func TestRollbackGoesOnWithItsInputs(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "fail")
	const fromInput = "variable \"v\" { default = \"none\" }\nresource \"terraform_data\" \"v\" { input = var.v }"
	files := base("a0", "b0", "d0", "e0")
	files["p.tf"], files["v.tf"], files[".gitignore"] = failingWhile(flag), fromInput, ".terraform/\nterraform.tfstate*\n*.tfvars\n"
	fx := newFixture(t, ".", "", files)
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	f := &applyFixture{fixture: fx, c: c}
	f.branch("x", map[string]string{"p.tf": "", "v.tf": ""})
	x := f.appliedAndLanded("x")

	fx.write(map[string]string{"terraform.tfvars": `v = "given"`})
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	opt := f.rollbackOptions(x)
	opt.AcceptLoss = []string{"terraform_data.p", "terraform_data.q", "terraform_data.v"}
	opt.Inputs = []string{"terraform.tfvars"}

	rep := f.rollback(opt)
	if rep.Transaction.Status != "PARTIAL" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id, given := rep.Transaction.ID, f.digest("v")
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	// Without an option, whatever the file of the base branch lists by now.
	var log logLines
	opt.Inputs, opt.DefaultInputs, opt.Log = []string{"missing.tfvars"}, true, &log
	again := f.rollback(opt)
	if again.Result != report.OK || again.Transaction.ID != id || strings.Join(f.tx(id).Inputs, " ") != "terraform.tfvars" {
		t.Fatalf("%+v %+v", again, again.Findings)
	}
	if given == "" || f.digest("v") != given {
		t.Errorf("v is not as the input says: %q, was %q", f.digest("v"), given)
	}
	if !strings.Contains(log.take(), "planning with the inputs that transaction "+id+" recorded: terraform.tfvars") {
		t.Error("the rollback did not say which inputs it used")
	}
}

// Whoever is asked to approve a rollback is told that it runs code whose
// effect no plan shows, as for any plan: here a provisioner that the base
// branch got after the transaction.
func TestRollbackSaysThatItRunsAProvisioner(t *testing.T) {
	const h = "resource \"terraform_data\" \"h\" {\n  triggers_replace = \"%s\"\n  # 1\n  # 2\n  # 3\n  # 4\n%s}\n"
	files := base("a0", "b0", "d0", "e0")
	files["h.tf"] = fmt.Sprintf(h, "old", "")
	fx := newFixture(t, ".", "", files)
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	f := &applyFixture{fixture: fx, c: c}
	f.branch("x", map[string]string{"h.tf": fmt.Sprintf(h, "new", "")})
	x := f.appliedAndLanded("x")
	fx.commit(map[string]string{"h.tf": fmt.Sprintf(h, "new", "  provisioner \"local-exec\" { command = \"true\" }\n")})

	opt := f.rollbackOptions(x)
	opt.AutoApprove, opt.AcceptLoss = false, []string{"terraform_data.h"}
	rep := f.rollback(opt)
	note := finding(rep, "OPAQUE_EFFECT")
	if rep.Result != report.Blocked || finding(rep, "PLAN_CHANGED").Code == "" || note.Blocking || !slices.Equal(note.Addresses, []string{"terraform_data.h"}) {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
}

// An object that an apply wrote without its plan saying so is in no record of a
// write. Whoever read it after is a dependent all the same, and the finding does
// not show its ID.
func TestDependentsOfAnUnpredictedWrite(t *testing.T) {
	policy := builtinPolicy(t)
	wrote := policy.Written("aws", "aws_iam_role", "unpredicted-role", true, footprint.Write, "IAM")
	read := policy.Read("aws", "aws_iam_role", "unpredicted-role", true, "IAM")
	x := registry.Tx{ID: "X", Kind: "change", Status: registry.Committed, SnapshotSeq: 1, Claims: wrote}
	reader := registry.Tx{ID: "R", Kind: "change", Status: registry.Committed, Claims: read}
	probe, err := writeProbe(nil)
	if err != nil {
		t.Fatal(err)
	}
	deps, err := dependents(registry.Registry{Txs: []registry.Tx{x, reader}}, x, probe, "SELF")
	if err != nil || len(deps) != 1 || deps[0].tx.ID != "R" || len(deps[0].addresses) != 0 {
		t.Fatalf("%v %+v", err, deps)
	}
	// A claim to add to a parent leaves what others did with it.
	added := policy.Written("aws", "aws_iam_role", "unpredicted-role", true, footprint.Change, "IAM")
	under := registry.Tx{ID: "X", Kind: "change", Status: registry.Committed, SnapshotSeq: 1, Claims: added}
	writer := registry.Tx{ID: "W", Kind: "change", Status: registry.Committed, Claims: wrote}
	if deps, err := dependents(registry.Registry{Txs: []registry.Tx{under, writer}}, under, probe, "SELF"); err != nil || len(deps) != 0 {
		t.Errorf("%v %+v", err, deps)
	}
	// A claim of a plan on a real object says nothing here, as before.
	for i := range x.Claims {
		x.Claims[i].Reason = "the plan"
	}
	if deps, err := dependents(registry.Registry{Txs: []registry.Tx{x, reader}}, x, probe, "SELF"); err != nil || len(deps) != 0 {
		t.Errorf("%v %+v", err, deps)
	}
}
