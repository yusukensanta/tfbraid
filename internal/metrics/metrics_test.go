package metrics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

const (
	schemaFile  = "../../docs/spec/export.schema.json"
	exampleFile = "../../docs/spec/examples/export.json"
	day         = 24 * time.Hour
)

var (
	to   = time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	from = to.Add(-28 * day)
)

// attempt is one of a change by an agent that ended in the window, with what
// the options set.
func attempt(outcome string, set ...func(*coord.Attempt)) coord.Attempt {
	a := coord.Attempt{
		Kind: "change", ActorKind: "agent", Outcome: outcome, BeganAt: to.Add(-2 * day), EndedAt: to.Add(-day), Planning: 20 * time.Second,
	}
	for _, f := range set {
		f(&a)
	}
	return a
}

func queued(d time.Duration) func(*coord.Attempt)   { return func(a *coord.Attempt) { a.Queued = d } }
func planning(d time.Duration) func(*coord.Attempt) { return func(a *coord.Attempt) { a.Planning = d } }
func applying(d time.Duration) func(*coord.Attempt) { return func(a *coord.Attempt) { a.Applying = d } }
func replans(n int) func(*coord.Attempt)            { return func(a *coord.Attempt) { a.Replans = n } }
func kind(k string) func(*coord.Attempt)            { return func(a *coord.Attempt) { a.Kind = k } }
func actor(k string) func(*coord.Attempt)           { return func(a *coord.Attempt) { a.ActorKind = k } }
func ended(t time.Time) func(*coord.Attempt)        { return func(a *coord.Attempt) { a.EndedAt = t } }
func of(id string) func(*coord.Attempt)             { return func(a *coord.Attempt) { a.TxID = id } }

// wholeState gives a transaction the footprint of one that nothing could
// run beside: a write of the whole state, with what else it claims.
func wholeState(t *registry.Tx) {
	t.Claims = []footprint.Claim{{Key: "addr:t.a", Mode: footprint.Write}, {Key: footprint.All, Mode: footprint.Write}}
}

// tx is a transaction of kind change that landed in the window.
func tx(id string, released int64, set ...func(*registry.Tx)) registry.Tx {
	t := registry.Tx{
		ID: id, Kind: "change", Status: registry.Landed, ReleasedSeq: released, CreatedAt: to.Add(-3 * day), UpdatedAt: to.Add(-day),
	}
	for _, f := range set {
		f(&t)
	}
	return t
}

// aLog is a log with something of everything. The example in docs/spec is
// what comes out of it.
func aLog() ([]coord.Attempt, []registry.Tx, []coord.Verification) {
	attempts := []coord.Attempt{
		attempt(coord.AttemptCommitted, applying(30*time.Second), of("A")),
		attempt(coord.AttemptCommitted, applying(90*time.Second), queued(4*time.Minute), replans(1), planning(41500*time.Millisecond), of("B")),
		attempt(coord.AttemptCommitted, applying(12250*time.Millisecond), actor("human"), of("C")),
		attempt(coord.AttemptPartial, applying(65*time.Second), of("HELD")),
		attempt(coord.AttemptNeedsAttention, applying(20*time.Second), actor("human")),
		attempt(coord.AttemptBlocked),
		attempt(coord.AttemptBlocked, queued(15*time.Minute)),
		attempt(coord.AttemptPlanChanged, actor("human")),
		attempt(coord.AttemptStale, replans(2), planning(time.Minute)),
		attempt(coord.AttemptError, queued(30*time.Second)),
		attempt(coord.AttemptCommitted, applying(8*time.Second), kind("rollback"), actor("human")),
		attempt(coord.AttemptBlocked, kind("repair"), actor("system"), of("REFUSED")),
		attempt(coord.AttemptBlocked, ended(from), of("A")), // the window before
	}
	txs := []registry.Tx{
		tx("A", 4, wholeState), tx("B", 6), tx("C", 8), tx("D", 12, wholeState),
		tx("R", 9, func(t *registry.Tx) { t.Kind = "rollback" }),
		tx("S", 10, func(t *registry.Tx) { t.Kind = "repair" }),
		tx("HELD", 0, func(t *registry.Tx) { t.Status = registry.Committed }, wholeState),
		tx("BEFORE", 2, func(t *registry.Tx) { t.UpdatedAt = from.Add(-day) }),
	}
	verifications := []coord.Verification{
		{Seq: 1, ByOutside: 7, At: from}, // the window before
		{Seq: 5, ByTransaction: 2, Transactions: []string{"B", "BEFORE"}, At: to.Add(-2 * day)},
		{Seq: 10, ByTransaction: 1, ByOutside: 3, ByUnknown: 4, Transactions: []string{"S"}, At: to.Add(-day)},
	}
	return attempts, txs, verifications
}

func check(t *testing.T, name string, got Rate, numerator, denominator int) {
	t.Helper()
	want := Rate{Numerator: numerator, Denominator: denominator}
	if denominator > 0 {
		share := float64(numerator) / float64(denominator)
		want.Rate = &share
	}
	if !reflect.DeepEqual(got, want) {
		text, _ := json.Marshal(got)
		t.Errorf("%s = %s, want %d/%d", name, text, numerator, denominator)
	}
}

func TestRates(t *testing.T) {
	attempts, txs, verifications := aLog()
	e := Compute(from, to, attempts, txs, verifications)
	// Two that were refused, one of them after a wait, and two more that waited.
	check(t, "block rate", e.Rates.Block, 4, 10)
	// One that planned again and was committed, one that gave up, and one whose
	// digest was not the approved one.
	check(t, "conflict rate", e.Rates.Conflict, 3, 10)
	// B only. S is a repair, and BEFORE landed before the window.
	check(t, "drift repair rate", e.Rates.DriftRepair, 1, 4)
	change, rollback, repair := e.Kinds["change"], e.Kinds["rollback"], e.Kinds["repair"]
	if !reflect.DeepEqual(e.Rates, change.Rates) {
		t.Errorf("the rates are not those of changes: %+v", change.Rates)
	}
	check(t, "block rate of rollbacks", rollback.Rates.Block, 0, 1)
	check(t, "drift repair rate of rollbacks", rollback.Rates.DriftRepair, 0, 1)
	check(t, "block rate of repairs", repair.Rates.Block, 1, 1)
	check(t, "drift repair rate of repairs", repair.Rates.DriftRepair, 1, 1)
	if want := (map[string]int{
		"committed": 3, "partial": 1, "needs_attention": 1, "blocked": 2, "plan_changed": 1, "stale": 1, "nothing_to_do": 0, "error": 1,
	}); !maps.Equal(change.Outcomes, want) {
		t.Errorf("outcomes = %v", change.Outcomes)
	}
	if want := (map[string]int{"human": 3, "agent": 7, "system": 0}); !maps.Equal(change.Actors, want) || change.Attempts != 10 {
		t.Errorf("actors = %v of %d", change.Actors, change.Attempts)
	}
	// The attempts of A and of HELD, which holds the whole state and has
	// not landed. D holds it too and has no attempt in the window; B and C
	// hold less; and the others left no transaction, so they hold nothing.
	check(t, "share that holds the whole state", change.WholeState, 2, 10)
	check(t, "share of rollbacks that holds the whole state", rollback.WholeState, 0, 1)
	// A repair that was refused has no transaction, whatever it asked for.
	check(t, "share of repairs that holds the whole state", repair.WholeState, 0, 1)
	// D landed after position 10, the last that was compared.
	if change.NotReconciled != 1 || rollback.NotReconciled != 0 {
		t.Errorf("not reconciled: %d and %d", change.NotReconciled, rollback.NotReconciled)
	}
	if e.Window.Seconds != 28*24*3600 {
		t.Errorf("window = %+v", e.Window)
	}
}

// Every outcome and every way to wait, one at a time: what counts for what.
func TestWhatCounts(t *testing.T) {
	for name, tt := range map[string]struct {
		a                 coord.Attempt
		blocked, conflict int
	}{
		"committed":                        {attempt(coord.AttemptCommitted), 0, 0},
		"committed after a wait":           {attempt(coord.AttemptCommitted, queued(1)), 1, 0},
		"committed with the second plan":   {attempt(coord.AttemptCommitted, replans(1)), 0, 1},
		"waited and planned again":         {attempt(coord.AttemptCommitted, queued(time.Second), replans(2)), 1, 1},
		"partial":                          {attempt(coord.AttemptPartial), 0, 0},
		"needs attention":                  {attempt(coord.AttemptNeedsAttention), 0, 0},
		"refused":                          {attempt(coord.AttemptBlocked), 1, 0},
		"refused after a wait":             {attempt(coord.AttemptBlocked, queued(time.Minute)), 1, 0},
		"refused with the second plan":     {attempt(coord.AttemptBlocked, replans(1)), 1, 1},
		"another digest":                   {attempt(coord.AttemptPlanChanged), 0, 1},
		"another digest after a new plan":  {attempt(coord.AttemptPlanChanged, replans(1)), 0, 1},
		"stale to the end":                 {attempt(coord.AttemptStale, replans(2)), 0, 1},
		"nothing left with the new plan":   {attempt(coord.AttemptNothingToDo, replans(1)), 0, 1},
		"an error":                         {attempt(coord.AttemptError), 0, 0},
		"an error after a wait":            {attempt(coord.AttemptError, queued(time.Second)), 1, 0},
		"an error in making the plan anew": {attempt(coord.AttemptError, replans(1)), 0, 1},
	} {
		e := Compute(from, to, []coord.Attempt{tt.a}, nil, nil)
		check(t, name+": block rate", e.Rates.Block, tt.blocked, 1)
		check(t, name+": conflict rate", e.Rates.Conflict, tt.conflict, 1)
	}
}

func TestNothingHappened(t *testing.T) {
	e := Compute(from, to, nil, nil, nil)
	for kind, k := range e.Kinds {
		check(t, kind+": block rate", k.Rates.Block, 0, 0)
		check(t, kind+": conflict rate", k.Rates.Conflict, 0, 0)
		check(t, kind+": drift repair rate", k.Rates.DriftRepair, 0, 0)
		if k.Queue != (Durations{}) || k.Plan != (Durations{}) || k.Apply != (Durations{}) {
			t.Errorf("%s: durations of nothing: %+v", kind, k)
		}
	}
	if len(e.Kinds) != 3 {
		t.Errorf("kinds = %v", e.Kinds)
	}
	doc, _ := json.Marshal(e)
	if !strings.Contains(string(doc), `"rates":{"block":{"numerator":0,"denominator":0,"rate":null}`) {
		t.Errorf("a rate of nothing must be null: %s", doc)
	}
}

func TestWindow(t *testing.T) {
	at := []time.Time{from.Add(-time.Nanosecond), from, from.Add(time.Nanosecond), to, to.Add(time.Nanosecond)}
	var attempts []coord.Attempt
	var txs []registry.Tx
	for i, when := range at {
		attempts = append(attempts, attempt(coord.AttemptBlocked, ended(when)))
		// All of them began long before the window. What counts is the landing.
		txs = append(txs, tx(fmt.Sprint("T", i), int64(i+1), func(t *registry.Tx) { t.CreatedAt, t.UpdatedAt = from.Add(-100*day), when }))
	}
	// A verification counts whenever it was made.
	found := []coord.Verification{{Seq: 9, ByTransaction: 1, Transactions: []string{"T0", "T1", "T2", "T4"}, At: to.Add(day)}}
	e := Compute(from, to, attempts, txs, found)
	check(t, "block rate", e.Rates.Block, 2, 2)
	check(t, "drift repair rate", e.Rates.DriftRepair, 1, 2)
	// The window before and the one after have the rest, each once.
	check(t, "before", Compute(from.Add(-day), from, attempts, txs, found).Rates.DriftRepair, 2, 2)
	check(t, "after", Compute(to, to.Add(day), attempts, txs, found).Rates.Block, 1, 1)
}

// Only a transaction that has landed counts, whatever a verification says.
func TestLandedOnly(t *testing.T) {
	var txs []registry.Tx
	for _, s := range []registry.Status{
		registry.Reserved, registry.Applying, registry.Applied, registry.Committed, registry.Partial, registry.Quarantined, registry.Aborted, registry.Landed,
	} {
		txs = append(txs, tx(string(s), 1, func(t *registry.Tx) { t.Status = s }))
	}
	found := []coord.Verification{{Seq: 1, Transactions: []string{"ABORTED", "COMMITTED"}}, {Seq: 3, Transactions: []string{"LANDED", "GONE"}}, {Seq: 4, Transactions: []string{"LANDED"}}}
	e := Compute(from, to, nil, txs, found)
	check(t, "drift repair rate", e.Rates.DriftRepair, 1, 1)
	check(t, "without a verification", Compute(from, to, nil, txs, nil).Rates.DriftRepair, 0, 1)
	if n := Compute(from, to, nil, txs, nil).Kinds["change"].NotReconciled; n != 1 {
		t.Errorf("not reconciled = %d", n)
	}
}

// The differences from outside are those of the runs in the window: each run
// with its own number, the oldest first, and all together. No other number of
// a verification is among them.
func TestOutside(t *testing.T) {
	at := []time.Time{to.Add(time.Nanosecond), to, from.Add(time.Nanosecond), from, to.Add(-day)}
	var found []coord.Verification
	for i, when := range at {
		found = append(found, coord.Verification{
			Seq: int64(i + 1), At: when, ByOutside: 1 << i, ByTransaction: 100, ByUnknown: 1000, Drifted: 10000, Transactions: []string{"T"},
		})
	}
	found = append(found, coord.Verification{Seq: 9, At: to.Add(-2 * day)}) // a run that found nothing
	got := Compute(from, to, nil, nil, found).Reconcile
	want := Reconcile{Outside: 2 + 4 + 16, Runs: []ReconcileRun{{from.Add(time.Nanosecond), 4}, {to.Add(-2 * day), 0}, {to.Add(-day), 16}, {to, 2}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
	// The windows before and after have the rest, each once.
	if before, after := Compute(from.Add(-day), from, nil, nil, found).Reconcile, Compute(to, to.Add(day), nil, nil, found).Reconcile; before.Outside != 8 || after.Outside != 1 {
		t.Errorf("before %+v, after %+v", before, after)
	}
	// Without a run the list is empty and there, and so in JSON.
	none := Compute(from, to, nil, nil, nil)
	doc, _ := json.Marshal(none)
	if none.Reconcile.Outside != 0 || !strings.Contains(string(doc), `"reconcile":{"outside":0,"runs":[]}`) {
		t.Errorf("%s", doc)
	}
	// It is in no rate.
	_, txs, _ := aLog()
	check(t, "drift repair rate", Compute(from, to, nil, txs, found).Rates.DriftRepair, 0, 4)
}

func TestDurations(t *testing.T) {
	seconds := func(n int) (out []time.Duration) {
		for i := range n {
			out = append(out, time.Duration(n-i)*time.Second) // not sorted
		}
		return out
	}
	for _, tt := range []struct {
		list             []time.Duration
		sum, median, p95 float64
	}{
		{[]time.Duration{1500 * time.Millisecond}, 1.5, 1.5, 1.5},
		{seconds(2), 3, 1.5, 2},
		{seconds(3), 6, 2, 3},
		{seconds(20), 210, 10.5, 19},
		{seconds(21), 231, 11, 20},
		{seconds(100), 5050, 50.5, 95},
		{[]time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 0}, 0.3, 0.1, 0.2},
	} {
		got := summarize(tt.list)
		if got.Count != len(tt.list) || got.Sum != tt.sum || *got.Median != tt.median || *got.P95 != tt.p95 {
			t.Errorf("%d durations: %d %v %v %v, want %v %v %v", len(tt.list), got.Count, got.Sum, *got.Median, *got.P95, tt.sum, tt.median, tt.p95)
		}
	}
	if got := summarize(nil); got != (Durations{}) {
		t.Errorf("of nothing: %+v", got)
	}
	attempts, txs, verifications := aLog()
	k := Compute(from, to, attempts, txs, verifications).Kinds["change"]
	// Queue is about those that waited, Apply about those that got there.
	if k.Queue.Count != 3 || k.Queue.Sum != 1170 || *k.Queue.Median != 240 || k.Plan.Count != 10 || k.Apply.Count != 5 || *k.Apply.P95 != 90 {
		t.Errorf("%+v", k)
	}
}

func validate(t *testing.T, doc []byte) error {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	schema, err := compiler.Compile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return schema.Validate(value)
}

func TestExportFollowsTheSchema(t *testing.T) {
	example, err := os.ReadFile(exampleFile)
	if err != nil {
		t.Fatal(err)
	}
	attempts, txs, verifications := aLog()
	full, err := json.MarshalIndent(Compute(from, to, attempts, txs, verifications), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if string(example) != string(full)+"\n" {
		t.Errorf("%s is not what the log of this test gives:\n%s", exampleFile, full)
	}
	empty, _ := json.Marshal(Compute(from, to, nil, nil, nil))
	for name, doc := range map[string][]byte{"the example": example, "a full log": full, "an empty log": empty} {
		if err := validate(t, doc); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string][2]string{
		"another version":             {`"schema_version": "1"`, `"schema_version": "2"`},
		"a rate above 1":              {`"rate": 0.4`, `"rate": 1.4`},
		"no rate of something":        {`"rate": 0.4`, `"rate": null`},
		"a negative count":            {`"attempts": 10`, `"attempts": -1`},
		"a missing outcome":           {`"partial": 1,`, ``},
		"a missing kind":              {`"repair": {`, `"repairs": {`},
		"a window without beginning":  {`"from":`, `"since":`},
		"a negative sum from outside": {`"outside": 3,`, `"outside": -3,`},
		"a run without its count":     {`"outside": 0`, `"differences": 0`},
		"a run without its time":      {`"at": "2026-12-22T03:00:00Z"`, `"when": "2026-12-22T03:00:00Z"`},
		"no list of the runs":         {`"runs": [`, `"each": [`},
		"no median of something":      {`"median": 240`, `"median": null`},
	} {
		broken := strings.Replace(string(example), change[0], change[1], 1)
		if broken == string(example) {
			t.Fatalf("%s: the example has no %s", name, change[0])
		}
		if validate(t, []byte(broken)) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if validate(t, bytes.Replace(empty, []byte(`"rate":null`), []byte(`"rate":0`), 1)) == nil {
		t.Error("a rate of nothing that is 0: accepted")
	}
}

var (
	metricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	sampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$`)
	labelPair  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\\n]|\\["\\n])*)"(?:,|$)`)
)

// parseProm reads the text format 0.0.4 and is stricter than the format: every
// family has HELP and then TYPE before its samples, once, and every sample
// belongs to the family above it. The result has the samples by name and
// sorted labels.
func parseProm(text string) (map[string]float64, map[string]string, error) {
	samples, types := map[string]float64{}, map[string]string{}
	if text == "" || !strings.HasSuffix(text, "\n") {
		return nil, nil, fmt.Errorf("the last line does not end")
	}
	help, family, count := "", "", 0
	for i, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		fail := func(why string) (map[string]float64, map[string]string, error) {
			return nil, nil, fmt.Errorf("line %d: %s: %q", i+1, why, line)
		}
		if rest, ok := strings.CutPrefix(line, "# HELP "); ok {
			name, words, _ := strings.Cut(rest, " ")
			switch {
			case family != "" && count == 0:
				return fail("the family before has no sample")
			case !metricName.MatchString(name) || words == "" || strings.Contains(words, `\`):
				return fail("invalid HELP")
			case types[name] != "":
				return fail("a family twice")
			}
			help, family, count = name, "", 0
			continue
		}
		if rest, ok := strings.CutPrefix(line, "# TYPE "); ok {
			name, kind, _ := strings.Cut(rest, " ")
			if name != help || family != "" || !slices.Contains([]string{"counter", "gauge", "histogram", "summary", "untyped"}, kind) {
				return fail("invalid TYPE")
			}
			family, types[name] = name, kind
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil || m[1] != family {
			return fail("not a sample of the family")
		}
		var labels []string
		for rest := m[2]; rest != ""; {
			pair := labelPair.FindStringSubmatch(rest)
			if pair == nil {
				return fail("invalid labels")
			}
			labels, rest = append(labels, pair[1]+"="+pair[2]), rest[len(pair[0]):]
		}
		slices.Sort(labels)
		value, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			return fail("invalid value")
		}
		key := family + "{" + strings.Join(labels, ",") + "}"
		if _, twice := samples[key]; twice {
			return fail("a sample twice")
		}
		samples[key], count = value, count+1
	}
	if count == 0 {
		return nil, nil, fmt.Errorf("the last family has no sample")
	}
	return samples, types, nil
}

func TestPrometheus(t *testing.T) {
	attempts, txs, verifications := aLog()
	text := Compute(from, to, attempts, txs, verifications).Prometheus()
	samples, types, err := parseProm(text)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	for name, kind := range types {
		if !strings.HasPrefix(name, "tfbraid_") || kind != "gauge" {
			t.Errorf("%s is a %s", name, kind)
		}
	}
	for key, want := range map[string]float64{
		"tfbraid_window_seconds{}":                            2419200,
		"tfbraid_block_ratio{kind=change}":                    0.4,
		"tfbraid_conflict_ratio{kind=change}":                 0.3,
		"tfbraid_drift_repair_ratio{kind=change}":             0.25,
		"tfbraid_drift_repair_ratio{kind=repair}":             1,
		"tfbraid_attempts{kind=change,outcome=committed}":     3,
		"tfbraid_attempts{kind=change,outcome=plan_changed}":  1,
		"tfbraid_attempts{kind=change,outcome=nothing_to_do}": 0,
		"tfbraid_attempts_by_actor{actor=human,kind=change}":  3,
		"tfbraid_attempts_blocked{kind=change}":               4,
		"tfbraid_attempts_conflicted{kind=change}":            3,
		"tfbraid_attempts_whole_state{kind=change}":           2,
		"tfbraid_whole_state_ratio{kind=change}":              0.2,
		"tfbraid_whole_state_ratio{kind=rollback}":            0,
		"tfbraid_transactions_landed{kind=change}":            4,
		"tfbraid_transactions_drifted{kind=change}":           1,
		"tfbraid_transactions_not_reconciled{kind=change}":    1,
		"tfbraid_queue_seconds{kind=change,quantile=0.5}":     240,
		"tfbraid_queue_seconds{kind=change,quantile=0.95}":    900,
		"tfbraid_queue_sum_seconds{kind=change}":              1170,
		"tfbraid_queue_attempts{kind=change}":                 3,
		"tfbraid_apply_seconds{kind=rollback,quantile=0.5}":   8,
		"tfbraid_plan_attempts{kind=change}":                  10,
		"tfbraid_apply_attempts{kind=repair}":                 0,
		"tfbraid_reconcile_runs{}":                            2,
		"tfbraid_reconcile_differences_outside{}":             3,
	} {
		if got, ok := samples[key]; !ok || got != want {
			t.Errorf("%s = %v (there: %t), want %v", key, got, ok, want)
		}
	}
	// A quantile of nothing is absent.
	if _, ok := samples["tfbraid_queue_seconds{kind=rollback,quantile=0.5}"]; ok {
		t.Error("a median of no durations")
	}

	// The mode, where the export has it.
	if _, ok := samples["tfbraid_strict_mode{}"]; ok {
		t.Error("a mode that nobody asked for")
	}
	for mode, want := range map[string]float64{"aggressive": 0, "strict": 1} {
		samples, _, err := parseProm(Export{Mode: mode}.Prometheus())
		if got, ok := samples["tfbraid_strict_mode{}"]; err != nil || !ok || got != want {
			t.Errorf("%s: %v (there: %t), %v", mode, got, ok, err)
		}
	}

	// Without anything, the counts are there and no rate is.
	text = Compute(from, to, nil, nil, nil).Prometheus()
	samples, types, err = parseProm(text)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	for name := range types {
		if strings.HasSuffix(name, "_ratio") || slices.Contains([]string{"tfbraid_queue_seconds", "tfbraid_plan_seconds", "tfbraid_apply_seconds"}, name) {
			t.Errorf("%s of nothing", name)
		}
	}
	if v, ok := samples["tfbraid_attempts{kind=change,outcome=blocked}"]; !ok || v != 0 || math.IsNaN(v) {
		t.Errorf("attempts = %v, %t", v, ok)
	}
	if v, ok := samples["tfbraid_reconcile_differences_outside{}"]; !ok || v != 0 || samples["tfbraid_reconcile_runs{}"] != 0 {
		t.Errorf("differences from outside = %v, %t", v, ok)
	}
}

// The parser of the test must notice what Prometheus would not take.
func TestParserIsStrict(t *testing.T) {
	good := "# HELP a_b Text.\n# TYPE a_b gauge\na_b{x=\"y\"} 1\n"
	if _, _, err := parseProm(good); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"empty":            "",
		"no end of line":   strings.TrimSuffix(good, "\n"),
		"no TYPE":          "# HELP a_b Text.\na_b 1\n",
		"no HELP":          "# TYPE a_b gauge\na_b 1\n",
		"unknown type":     strings.Replace(good, "gauge", "rate", 1),
		"no value":         strings.Replace(good, " 1\n", "\n", 1),
		"null":             strings.Replace(good, " 1\n", " null\n", 1),
		"an open label":    strings.Replace(good, `"y"`, `"y`, 1),
		"a sample twice":   good + "a_b{x=\"y\"} 2\n",
		"a family twice":   good + good,
		"another family":   good + "c 1\n",
		"an empty line":    good + "\n",
		"an invalid name":  strings.ReplaceAll(good, "a_b", "a-b"),
		"nothing under it": "# HELP a_b Text.\n# TYPE a_b gauge\n",
	} {
		if _, _, err := parseProm(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A transaction holds the whole state if it writes the key of everything.
// One that only reads it, as a change that reads every resource, lets
// others read beside it and is not counted; nor is one that writes less.
func TestHoldsWholeStateIsAWrite(t *testing.T) {
	for name, tt := range map[string]struct {
		claims []footprint.Claim
		want   bool
	}{
		"a write of everything":                 {[]footprint.Claim{{Key: footprint.All, Mode: footprint.Write}}, true},
		"a write of everything among others":    {[]footprint.Claim{{Key: footprint.Addr("t.a"), Mode: footprint.Read}, {Key: footprint.All, Mode: footprint.Write}}, true},
		"a read of everything":                  {[]footprint.Claim{{Key: footprint.All, Mode: footprint.Read}}, false},
		"a change that commutes, of everything": {[]footprint.Claim{{Key: footprint.All, Mode: footprint.Change}}, false},
		"a write of a resource":                 {[]footprint.Claim{{Key: footprint.Addr("t.a"), Mode: footprint.Write}, {Key: footprint.All, Mode: footprint.Read}}, false},
		"nothing":                               {nil, false},
	} {
		if got := HoldsWholeState(registry.Tx{Claims: tt.claims}); got != tt.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}
