package metrics

import (
	"fmt"
	"slices"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// manyLanded are changes T001 and on that landed in the window, each at the
// position of its number.
func manyLanded(n int) (txs []registry.Tx) {
	for i := range n {
		txs = append(txs, tx(fmt.Sprintf("T%03d", i+1), int64(i+1)))
	}
	return txs
}

func TestCountDrift(t *testing.T) {
	found := func(seq int64, ids ...string) coord.Verification {
		return coord.Verification{Seq: seq, At: to.Add(-day / 2), Transactions: ids}
	}
	for _, tt := range []struct {
		name                    string
		txs                     []registry.Tx
		after                   int64
		missing                 int
		found                   []coord.Verification
		wantLanded, wantDrifted int
		wantStrict              bool
	}{
		{"nothing", nil, 0, 0, nil, 0, 0, false},
		{"at both thresholds", manyLanded(100), 0, 0, []coord.Verification{found(100, "T007")}, 100, 1, true},
		{"one landing less", manyLanded(99), 0, 0, []coord.Verification{found(99, "T007")}, 99, 1, false},
		{"a rate just below", manyLanded(101), 0, 0, []coord.Verification{found(101, "T007")}, 101, 1, false},
		{"two of 200", manyLanded(200), 0, 0, []coord.Verification{found(200, "T007", "T008")}, 200, 2, true},
		{"one of 200", manyLanded(200), 0, 0, []coord.Verification{found(200, "T007")}, 200, 1, false},
		{"one that is named twice", manyLanded(200), 0, 0, []coord.Verification{found(9, "T007"), found(200, "T007")}, 200, 1, false},
		{"no drift", manyLanded(300), 0, 0, []coord.Verification{found(300)}, 300, 0, false},
		{"a repair and one from before the window are no landed changes", append(manyLanded(100),
			tx("R", 101, func(t *registry.Tx) { t.Kind = "repair" }), tx("OLD", 102, func(t *registry.Tx) { t.UpdatedAt = from })), 0, 0,
			[]coord.Verification{found(102, "R", "OLD")}, 100, 0, false},
		// After a person switched back at position 100, all starts anew.
		{"the old numbers after a switch back", manyLanded(150), 100, 0, []coord.Verification{found(150, "T007")}, 50, 0, false},
		{"too few new ones", manyLanded(199), 100, 0, []coord.Verification{found(199, "T150")}, 99, 1, false},
		{"enough new ones", manyLanded(200), 100, 0, []coord.Verification{found(200, "T150")}, 100, 1, true},
		// What the history lost brings it forward.
		{"lost positions count for the minimum", manyLanded(60), 0, 40, []coord.Verification{found(100, "T007")}, 60, 1, true},
		{"and alone for nothing", nil, 0, 500, nil, 0, 0, false},
		{"and not for the rate", manyLanded(101), 0, 900, []coord.Verification{found(101, "T007")}, 101, 1, false},
		{"a lost cause", manyLanded(99), 0, 0, []coord.Verification{found(100, "GONE")}, 100, 1, true},
		{"a lost cause that was named twice", manyLanded(99), 0, 0, []coord.Verification{found(100, "GONE"), found(101, "GONE")}, 100, 1, true},
		{"a lost cause from before the window", manyLanded(100), 0, 0, []coord.Verification{{Seq: 1, At: from, Transactions: []string{"GONE"}}}, 100, 0, false},
		{"a lost cause from before the switch back", manyLanded(200), 100, 0, []coord.Verification{found(100, "GONE")}, 100, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := CountDrift(from, to, tt.after, tt.txs, tt.missing, tt.found)
			if got.Landed != tt.wantLanded || got.Drifted != tt.wantDrifted || got.Missing != tt.missing || TooMuchDrift(got) != tt.wantStrict {
				t.Errorf("%+v, strict %t; want %d, %d, %t", got, TooMuchDrift(got), tt.wantLanded, tt.wantDrifted, tt.wantStrict)
			}
			if tt.missing == 0 && tt.after == 0 && !slices.Contains(got.Causes, "GONE") {
				// Where nothing is lost, it is what an export has.
				check(t, "the export", Compute(from, to, nil, tt.txs, tt.found).Rates.DriftRepair, got.Drifted, got.Landed)
			}
		})
	}
	var all []string
	for _, tx := range manyLanded(100) {
		all = append(all, tx.ID)
	}
	if got := CountDrift(from, to, 0, manyLanded(100), 0, []coord.Verification{found(100, all...)}); got.Drifted != 100 || len(got.Causes) != maxCauses || got.Causes[0] != "T001" {
		t.Errorf("%+v", got)
	}
}
