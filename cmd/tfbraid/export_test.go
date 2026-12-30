package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/metrics"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

func TestSpan(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"28d": 28 * day, "72h": 72 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute, "1d": day,
		// What docs/usage/upgrading.md says is still taken: a sign at the
		// very front of a time without days, and the most days.
		"+5m": 5 * time.Minute, "65535d": 65535 * day, "1d1h": 25 * time.Hour,
	} {
		var s span
		if err := s.Set(text); err != nil || time.Duration(s) != want {
			t.Errorf("%s = %s, %v", text, time.Duration(s), err)
		}
	}
	// And what it says is refused: a sign after the days, which v0.5.0 took
	// for -since ("1d+1h" was 25 hours), a sign before them, and more days.
	for _, text := range []string{"", "d", "28", "-1d", "-3h", "1.5d", "2d-1h", "1d1d", "99999999d", "0", "0d", "1w", "1d+1h", "+1d", "65536d", "65535d2562047h"} {
		s := span(5)
		if err := s.Set(text); err == nil || s != 5 {
			t.Errorf("%q was taken as %s", text, time.Duration(s))
		}
	}
}

// The options that set a duration of a command, -wait and -lease, read a time
// as -since does, days included, and by the same parser. -wait takes nothing
// as well, which is not to queue; -lease does not.
func TestSpanOfAnOption(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"28d": 28 * day, "72h": 72 * time.Hour, "1d12h": 36 * time.Hour, "90m": 90 * time.Minute, "15m": 15 * time.Minute, "1s": time.Second,
	} {
		for _, orNone := range []bool{true, false} {
			got := time.Duration(5)
			if err := (spanOf{&got, orNone}).Set(text); err != nil || got != want {
				t.Errorf("%s = %s, %v", text, got, err)
			}
		}
		if parsed, err := parseSpan(text); err != nil || parsed != want {
			t.Errorf("parseSpan(%s) = %s, %v", text, parsed, err)
		}
	}
	for _, text := range []string{
		"", "d", "28", "-1d", "-3h", "1.5d", "2d-1h", "1d1d", "99999999d", "1w", "soon",
		"1d+1h", "1d-1h", "0d+0s", "0d-0s", "1d+", "1d-", "+1d", "1d +1h", "1h+1m", "1h-1m",
	} {
		if parsed, err := parseSpan(text); err == nil || parsed != 0 {
			t.Errorf("parseSpan(%q) = %s, %v", text, parsed, err)
		}
		since := span(5)
		if err := since.Set(text); err == nil || since != 5 {
			t.Errorf("a window of %q was taken as %s", text, time.Duration(since))
		}
		for _, orNone := range []bool{true, false} {
			got := time.Duration(5)
			if err := (spanOf{&got, orNone}).Set(text); err == nil || got != 5 {
				t.Errorf("%q was taken as %s", text, got)
			}
		}
	}
	// A sum that a duration cannot hold is refused, and does not wrap around
	// to a time below zero or to a small one. The largest time is taken.
	const most = time.Duration(math.MaxInt64)
	for text, want := range map[string]time.Duration{
		"2562047h47m16.854775807s":      most,
		"65535d989207h47m16.854775807s": most,
		"1d2562023h47m16.854775807s":    most,
		"65535d":                        65535 * day,
		"106751d23h47m16.854775807s":    0, // more days than the parser takes
	} {
		parsed, err := parseSpan(text)
		if want == 0 {
			if err == nil {
				t.Errorf("parseSpan(%s) = %s", text, parsed)
			}
			continue
		}
		if err != nil || parsed != want {
			t.Errorf("parseSpan(%s) = %s, %v", text, parsed, err)
		}
		wait, lease, since := time.Duration(5), time.Duration(5), span(5)
		if err := (spanOf{&wait, true}).Set(text); err != nil || wait != want {
			t.Errorf("a wait of %q = %s, %v", text, wait, err)
		}
		if err := (spanOf{&lease, false}).Set(text); err != nil || lease != want {
			t.Errorf("a lease of %q = %s, %v", text, lease, err)
		}
		if err := since.Set(text); err != nil || time.Duration(since) != want {
			t.Errorf("a window of %q = %s, %v", text, time.Duration(since), err)
		}
	}
	for _, text := range []string{
		"1d2562047h", "65535d2540400h", "65535d989207h47m16.854775808s", "1d2562023h47m16.854775808s", "65535d989208h",
		"2562047h47m16.854775808s", "65535d2562047h47m16.854775807s", "1d9223372036854775807ns", "65536d",
	} {
		if parsed, err := parseSpan(text); err == nil || parsed != 0 {
			t.Errorf("parseSpan(%s) = %s, %v", text, parsed, err)
		}
		wait, lease, since := time.Duration(5), time.Duration(5), span(5)
		if err := (spanOf{&wait, true}).Set(text); err == nil || wait != 5 {
			t.Errorf("a wait of %q was taken as %s", text, wait)
		}
		if err := (spanOf{&lease, false}).Set(text); err == nil || lease != 5 {
			t.Errorf("a lease of %q was taken as %s", text, lease)
		}
		if err := since.Set(text); err == nil || since != 5 {
			t.Errorf("a window of %q was taken as %s", text, time.Duration(since))
		}
	}
	for _, text := range []string{"0", "0d", "0s", "0d0h"} {
		wait, lease := time.Duration(5), time.Duration(5)
		if err := (spanOf{&wait, true}).Set(text); err != nil || wait != 0 {
			t.Errorf("a wait of %q = %s, %v", text, wait, err)
		}
		if err := (spanOf{&lease, false}).Set(text); err == nil || lease != 5 {
			t.Errorf("a lease of %q was taken as %s", text, lease)
		}
	}
	// What the help shows as the default: none for a wait of nothing.
	wait, lease := time.Duration(0), 5*time.Minute
	if got := (spanOf{to: &wait, orNone: true}).String(); got != (spanOf{}).String() {
		t.Errorf("the default of a wait reads %q", got)
	}
	if got := (spanOf{to: &lease}).String(); got != "5m0s" {
		t.Errorf("the default of a lease reads %q", got)
	}
}

// aHistory returns what a scope recorded: an attempt that was committed, one
// that waited and gave up, and one of 40 days ago, and the transaction of the
// first, which landed and was found to have caused a difference, by a run of
// reconcile that put two more down to a change from outside.
func aHistory(t *testing.T, now time.Time) ([]coord.Attempt, registry.Registry, coord.Verification) {
	t.Helper()
	committed, refused, old := coordtest.Attempt(now.Add(-time.Hour), 1), coordtest.Attempt(now.Add(-2*time.Hour), 2), coordtest.Attempt(now.Add(-40*day), 3)
	committed.Queued, committed.Replans = 0, 0
	refused.Outcome, refused.Replans, old.Outcome = coord.AttemptBlocked, 0, coord.AttemptBlocked
	at, opt := now.Add(-50*day), registry.DefaultOptions()
	reg, _, err := registry.Reserve(registry.New(), coordtest.Tx(committed.TxID, "aws_instance.secret_name"), false, at, opt)
	for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed, registry.Landed} {
		if err == nil {
			reg, err = registry.Advance(reg, committed.TxID, 1, to, now.Add(-30*time.Minute), opt)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	return []coord.Attempt{committed, refused, old}, reg, coord.Verification{
		Seq: reg.Seq, CommitSHA: "c0ffee", Checked: 5, ConfigDifferences: 3, ByTransaction: 1, ByOutside: 2, Transactions: []string{committed.TxID}, At: now,
	}
}

func TestExportCommand(t *testing.T) {
	attempts, reg, verification := aHistory(t, time.Now())
	setup := map[string]func(t *testing.T) (where string){
		"sqlite": func(t *testing.T) string {
			path := filepath.Join(t.TempDir(), "log.db")
			c, err := sqlite.Open(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for _, a := range attempts {
				if err := c.RecordAttempt(t.Context(), a); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := coord.Update(t.Context(), c, func(registry.Registry) (registry.Registry, error) { return reg, nil }); err != nil {
				t.Fatal(err)
			}
			if err := c.RecordVerification(t.Context(), verification); err != nil {
				t.Fatal(err)
			}
			return "sqlite:" + path
		},
		"s3": func(t *testing.T) string {
			objects := map[string]any{
				"registry.json": map[string]any{"writes": []string{}, "registry": reg},
				"verifications/00000000000000000002.json":   verification,
				"tx/" + attempts[0].TxID + "/lease.json":    "not for export",
				"tx/" + attempts[0].TxID + "/events/n.json": "not for export",
				"attempts/" + attempts[0].ID + ".json":      attempts[0],
				"attempts/" + attempts[1].ID + ".json":      attempts[1],
				"attempts/" + attempts[2].ID + ".json":      "older than the window, so nobody reads it",
			}
			readOnlyStore(t, "/log/team/scope/", objects)
			return "s3://log/team/scope"
		},
	}
	for name, open := range setup {
		t.Run(name, func(t *testing.T) {
			plainEnvironment(t)
			t.Chdir(t.TempDir())
			where := open(t)
			export := func(args ...string) string {
				t.Helper()
				var stdout bytes.Buffer
				var stderr lockedBuffer
				if code := run(context.Background(), append([]string{"export", "-coordinator", where}, args...), &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
					t.Fatalf("%v: exit code %d\n%s", args, code, stderr.String())
				}
				return stdout.String()
			}
			decode := func(doc string) (e metrics.Export) {
				t.Helper()
				if err := json.Unmarshal([]byte(doc), &e); err != nil {
					t.Fatalf("%v\n%s", err, doc)
				}
				return e
			}
			share := func(r metrics.Rate, numerator, denominator int) {
				t.Helper()
				if r.Numerator != numerator || r.Denominator != denominator || r.Rate == nil || *r.Rate != float64(numerator)/float64(denominator) {
					t.Errorf("%+v, want %d/%d", r, numerator, denominator)
				}
			}
			doc := export()
			e := decode(doc)
			share(e.Rates.Block, 1, 2)
			share(e.Rates.Conflict, 0, 2)
			// It began long before the window and landed in it.
			share(e.Rates.DriftRepair, 1, 1)
			if e.Window.Seconds != 28*24*3600 || e.SchemaVersion != metrics.SchemaVersion {
				t.Errorf("%+v", e.Window)
			}
			// The one run of reconcile, with what it put down to outside.
			if r := e.Reconcile; r.Outside != 2 || len(r.Runs) != 1 || r.Runs[0].Outside != 2 || !r.Runs[0].At.Equal(verification.At) {
				t.Errorf("from outside: %+v", r)
			}
			if e := decode(export("-since", "90m", "-format", "json")); e.Rates.Block.Denominator != 1 || e.Window.Seconds != 5400 {
				t.Errorf("the last 90 minutes: %+v", e)
			}
			// -json is another word for the default, as every command with a
			// report has it. The window ends now, so only what stays is compared.
			for _, args := range [][]string{{"-json"}, {"-json", "-format", "json"}, {"-json=false"}} {
				if got := decode(export(args...)); !reflect.DeepEqual(got.Rates, e.Rates) || got.SchemaVersion != e.SchemaVersion || got.Window.Seconds != e.Window.Seconds {
					t.Errorf("%v: %+v, want what no option gives: %+v", args, got, e)
				}
			}
			var refused bytes.Buffer
			var said lockedBuffer
			if code := run(context.Background(), []string{"export", "-coordinator", where, "-json", "-format", "prometheus"}, &refused, &said); code != exitError ||
				refused.Len() != 0 || !strings.Contains(said.String(), "-json and -format prometheus name two formats") {
				t.Errorf("-json with -format prometheus: exit code %d\n%s%s", code, refused.String(), said.String())
			}
			text := export("-format", "prometheus")
			for _, want := range []string{
				"# TYPE tfbraid_block_ratio gauge\ntfbraid_block_ratio{kind=\"change\"} 0.5\n",
				"tfbraid_attempts{kind=\"change\",outcome=\"committed\"} 1\n", "tfbraid_drift_repair_ratio{kind=\"change\"} 1\n",
				"# TYPE tfbraid_reconcile_differences_outside gauge\ntfbraid_reconcile_differences_outside 2\n", "tfbraid_reconcile_runs 1\n",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("no %q in\n%s", want, text)
				}
			}
			// Nothing that names anything (DESIGN.md 13.10).
			for _, name := range []string{"aws_", "secret_name", "t.shared", "o/r", "bot", "c0ffee", attempts[0].ID, attempts[0].TxID, "scope"} {
				if strings.Contains(doc+text, name) {
					t.Errorf("the export has %q", name)
				}
			}
			if name == "sqlite" {
				if e := decode(export("-since", "60d")); e.Rates.Block.Denominator != 3 {
					t.Errorf("the last 60 days: %+v", e.Rates)
				}
			}
		})
	}
}

// A run counts with what its transaction holds, also where the transaction
// changed its status last before the window and was only tried again in it:
// a retry of a transaction that holds the whole state is a run that holds
// the whole state. The list of the window does not have such a transaction,
// and the registry does.
func TestExportCountsARetryWithWhatItsTransactionHolds(t *testing.T) {
	plainEnvironment(t)
	now := time.Now()
	retry, refused, again := coordtest.Attempt(now.Add(-time.Hour), 1), coordtest.Attempt(now.Add(-2*time.Hour), 2), coordtest.Attempt(now.Add(-3*time.Hour), 3)
	retry.Outcome, refused.Outcome, again.Outcome = coord.AttemptBlocked, coord.AttemptBlocked, coord.AttemptBlocked
	again.TxID = retry.TxID
	// The transaction was reserved and applied long before the window, and
	// holds what it reserved, which is the whole state.
	at, opt := now.Add(-40*day), registry.DefaultOptions()
	whole := coordtest.Tx(retry.TxID, "aws_instance.a")
	whole.Claims = []footprint.Claim{{Key: footprint.All, Mode: footprint.Write}}
	reg, d, err := registry.Reserve(registry.New(), whole, false, at, opt)
	if err != nil || d.Outcome != registry.Granted {
		t.Fatalf("%+v, %v", d, err)
	}
	for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
		if reg, err = registry.Advance(reg, whole.ID, 1, to, at, opt); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, a := range []coord.Attempt{retry, refused, again} {
		if err := c.RecordAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := coord.Update(t.Context(), c, func(registry.Registry) (registry.Registry, error) { return reg, nil }); err != nil {
		t.Fatal(err)
	}
	// The window does not have the transaction, and the registry has it.
	if txs, err := c.Transactions(t.Context(), now.Add(-28*day)); err != nil || len(txs) != 0 {
		t.Fatalf("transactions of the window: %+v, %v", txs, err)
	}
	attempts := []coord.Attempt{retry, refused, again}
	txs, err := withHolders(t.Context(), c, attempts, nil)
	if err != nil || len(txs) != 1 || txs[0].ID != retry.TxID || !metrics.HoldsWholeState(txs[0]) {
		t.Fatalf("%+v, %v", txs, err)
	}
	// What the window has is kept as it is, and nothing is added twice.
	inWindow := []registry.Tx{{ID: retry.TxID, Kind: "change"}}
	if kept, err := withHolders(t.Context(), c, attempts, inWindow); err != nil || !reflect.DeepEqual(kept, inWindow) {
		t.Fatalf("%+v, %v", kept, err)
	}
	var out bytes.Buffer
	var said lockedBuffer
	if code := run(context.Background(), []string{"export", "-coordinator", "sqlite:" + path}, &out, &said); code != exitOK {
		t.Fatalf("exit code %d\n%s%s", code, out.String(), said.String())
	}
	var e metrics.Export
	if err := json.Unmarshal(out.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	// Of the three runs, the two of the holder of the whole state. The one
	// that was refused left no transaction.
	if got := e.Kinds["change"].WholeState; got.Numerator != 2 || got.Denominator != 3 {
		t.Errorf("whole_state: %+v", got)
	}
	// A transaction from before the window counts for nothing else.
	if got := e.Rates.DriftRepair; got.Denominator != 0 {
		t.Errorf("drift repair rate: %+v", got)
	}
}

// A run of the window names a transaction that landed before the window,
// which the registry has not forgotten yet: an apply that was told to
// continue it, and was refused. The run counts with the footprint that the
// transaction had, as a run does whose transaction landed in the window:
// "holds, or held". The log does not say what a transaction held at the time
// of a run, only what its footprint is now. Such a transaction counts for no
// rate. The registry is read also where every run of the window names a
// transaction of the window.
func TestExportCountsARunOnATransactionThatLandedBeforeTheWindow(t *testing.T) {
	plainEnvironment(t)
	now := time.Now()
	at, opt := now.Add(-35*day), registry.DefaultOptions()
	onWhole, onPart, refused := coordtest.Attempt(now.Add(-time.Hour), 1), coordtest.Attempt(now.Add(-2*time.Hour), 2), coordtest.Attempt(now.Add(-3*time.Hour), 3)
	onWhole.Outcome, onPart.Outcome, refused.Outcome = coord.AttemptError, coord.AttemptError, coord.AttemptBlocked
	whole, part := coordtest.Tx(onWhole.TxID, "aws_instance.a"), coordtest.Tx(onPart.TxID, "aws_instance.b")
	whole.Claims = []footprint.Claim{{Key: footprint.All, Mode: footprint.Write}}
	reg := registry.New()
	// One after the other: nothing is reserved beside the whole state.
	for _, tx := range []registry.Tx{whole, part} {
		tx.SnapshotSeq = reg.Seq
		var d registry.Decision
		var err error
		if reg, d, err = registry.Reserve(reg, tx, false, at, opt); err != nil || d.Outcome != registry.Granted {
			t.Fatalf("%+v, %v", d, err)
		}
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			if reg, err = registry.Advance(reg, tx.ID, 1, to, at, opt); err != nil {
				t.Fatal(err)
			}
		}
		if reg, err = registry.Land(reg, tx.ID, 1, "", at, opt); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	attempts := []coord.Attempt{onWhole, onPart, refused}
	for _, a := range attempts {
		if err := c.RecordAttempt(t.Context(), a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := coord.Update(t.Context(), c, func(registry.Registry) (registry.Registry, error) { return reg, nil }); err != nil {
		t.Fatal(err)
	}
	if txs, err := c.Transactions(t.Context(), now.Add(-28*day)); err != nil || len(txs) != 0 {
		t.Fatalf("transactions of the window: %+v, %v", txs, err)
	}
	txs, err := withHolders(t.Context(), c, attempts, nil)
	if err != nil || len(txs) != 2 || txs[0].ID != whole.ID || txs[0].Status != registry.Landed || !metrics.HoldsWholeState(txs[0]) ||
		txs[1].ID != part.ID || metrics.HoldsWholeState(txs[1]) {
		t.Fatalf("%+v, %v", txs, err)
	}
	// A window whose runs all name a transaction that it has: the registry
	// is read all the same, once, and nothing is added. The run that was
	// refused before it reserved has an ID that no transaction got.
	inWindow := []registry.Tx{{ID: whole.ID, Kind: "change"}, {ID: part.ID, Kind: "change"}, {ID: refused.TxID, Kind: "change"}}
	reads := &countingLoads{Coordinator: c}
	if kept, err := withHolders(t.Context(), reads, attempts, inWindow); err != nil || !reflect.DeepEqual(kept, inWindow) || reads.n != 1 {
		t.Fatalf("%+v, %v, the registry was read %d times", kept, err, reads.n)
	}
	if kept, err := withHolders(t.Context(), reads, nil, nil); err != nil || len(kept) != 0 || reads.n != 2 {
		t.Fatalf("no runs: %+v, %v, the registry was read %d times", kept, err, reads.n)
	}
	var out bytes.Buffer
	var said lockedBuffer
	if code := run(context.Background(), []string{"export", "-coordinator", "sqlite:" + path}, &out, &said); code != exitOK {
		t.Fatalf("exit code %d\n%s%s", code, out.String(), said.String())
	}
	var e metrics.Export
	if err := json.Unmarshal(out.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	// Of the three runs, the one on the transaction that held everything.
	change := e.Kinds["change"]
	if got := change.WholeState; got.Numerator != 1 || got.Denominator != 3 {
		t.Errorf("whole_state: %+v", got)
	}
	// What landed before the window landed in no window of this export.
	if got := e.Rates.DriftRepair; got.Denominator != 0 || change.NotReconciled != 0 {
		t.Errorf("drift repair rate: %+v, not reconciled %d", got, change.NotReconciled)
	}
}

// countingLoads counts how often the registry is read.
type countingLoads struct {
	coord.Coordinator
	n int
}

func (c *countingLoads) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	c.n++
	return c.Coordinator.Load(ctx)
}

// An export finds the coordinator as status does, and goes on where a list
// may. Where nothing was ever recorded it has nothing to count, and says so
// instead of printing rates of nothing (DESIGN.md 13.6).
func TestExportFindsTheCoordinator(t *testing.T) {
	plainEnvironment(t)
	repo := gitRepository(t, `
printf 'terraform {\n  backend "local" {}\n}\n' > main.tf
echo .terraform > .gitignore && git add -A && git commit -q -m base`)
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	db := filepath.Join(repo, ".terraform", "tfbraid.db")
	var stdout bytes.Buffer
	var stderr lockedBuffer
	if code := run(t.Context(), []string{"export", "-dir", repo}, &stdout, &stderr); code != exitError || stdout.Len() != 0 {
		t.Fatalf("exit code %d: %s%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "tfbraid export: warning: a SQLite coordinator") {
		t.Errorf("no warning: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "tfbraid export: nothing was ever recorded at the coordinator sqlite:"+db) || exists(filepath.Dir(db)) {
		t.Errorf("the coordinator beside the state was not asked, or it was made: %s", stderr.String())
	}
	// Once something was recorded there, if only long ago: rates of nothing
	// say that they are.
	if err := os.Mkdir(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := sqlite.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.RecordAttempt(t.Context(), coordtest.Attempt(time.Now().Add(-40*day), 1)); err != nil {
		t.Fatal(err)
	}
	c.Close()
	stderr.Reset()
	if code := run(t.Context(), []string{"export", "-dir", repo}, &stdout, &stderr); code != exitOK || !json.Valid(stdout.Bytes()) {
		t.Fatalf("exit code %d: %s%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"rate": null`) {
		t.Errorf("%s", stdout.String())
	}
}

// readOnlyStore is an S3 store with the objects under prefix, and the
// environment that points the AWS SDK at it. Anything but a read is an error
// of the test: an export needs no right to write.
func readOnlyStore(t *testing.T, prefix string, objects map[string]any) {
	t.Helper()
	bodies := map[string][]byte{}
	for key, value := range objects {
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		bodies[prefix+key] = body
	}
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch body, ok := bodies[r.URL.Path]; {
		case r.Method != http.MethodGet:
			t.Errorf("%s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusForbidden)
		case q.Get("list-type") == "2":
			type content struct{ Key string }
			result := struct {
				XMLName  xml.Name `xml:"ListBucketResult"`
				Contents []content
			}{}
			bucket := strings.TrimSuffix(r.URL.Path, "/") + "/"
			for path := range bodies {
				if key, ok := strings.CutPrefix(path, bucket); ok && strings.HasPrefix(key, q.Get("prefix")) && key > q.Get("start-after") {
					result.Contents = append(result.Contents, content{key})
				}
			}
			slices.SortFunc(result.Contents, func(a, b content) int { return strings.Compare(a.Key, b.Key) })
			xml.NewEncoder(w).Encode(result)
		case ok:
			w.Header().Set("ETag", `"x"`)
			w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`<Error><Code>NoSuchKey</Code></Error>`))
		}
	}))
	t.Cleanup(store.Close)
	for name, value := range map[string]string{
		"AWS_ENDPOINT_URL": store.URL, "AWS_ENDPOINT_URL_S3": "", "AWS_REGION": "us-east-1", "AWS_ACCESS_KEY_ID": "test",
		"AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "", "AWS_MAX_ATTEMPTS": "1",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_CONFIG_FILE": os.DevNull, "AWS_SHARED_CREDENTIALS_FILE": os.DevNull,
	} {
		t.Setenv(name, value)
	}
}
