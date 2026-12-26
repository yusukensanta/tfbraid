package txrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

const (
	schemaFile  = "../../docs/spec/transaction.schema.json"
	exampleFile = "../../docs/spec/examples/transaction.json"

	applied = "01KD4M2Y1F5G8H0J3K6M9P2R4S" // applied, landed, and found by reconcile
	failed  = "01KD4N7Q2W8E4R6T0Y1V3J5K7P" // its apply failed in part
	refused = "01KD4P0000000000000000000A" // never got a reservation
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	opt = registry.DefaultOptions()
)

func digest(of string) string { return "hmac-sha256:" + strings.Repeat(of, 64) }

func open(t *testing.T) coord.Coordinator {
	t.Helper()
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func update(t *testing.T, c coord.Coordinator, change func(registry.Registry) (registry.Registry, error)) {
	t.Helper()
	if _, err := coord.Update(ctx, c, change); err != nil {
		t.Fatal(err)
	}
}

func advance(t *testing.T, c coord.Coordinator, id string, at time.Time, to ...registry.Status) {
	t.Helper()
	for _, status := range to {
		update(t, c, func(reg registry.Registry) (registry.Registry, error) {
			if status == registry.Landed {
				return registry.Land(reg, id, 1, strings.Repeat("c", 40), at, opt)
			}
			return registry.Advance(reg, id, 1, status, at, opt)
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// change is a transaction of a pull request that writes one address and
// reads another.
func change(id, pr, address string) registry.Tx {
	return registry.Tx{
		ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "claude"}, PRRef: pr,
		BaseSHA: strings.Repeat("b", 40), HeadSHA: strings.Repeat("a", 40), Lineage: "8f1d2c3b-0000-4000-8000-000000000001", BaseSerial: 41,
		PlanDigest: "sha256:" + strings.Repeat("d", 64), Engine: "opentofu 1.13.11", Inputs: []string{"terraform.tfvars"},
		Claims: []footprint.Claim{
			{Key: footprint.Addr(address), Mode: footprint.Write, Changed: []string{"tags"}, Reason: "planned update"},
			{Key: footprint.AddrAttr("aws_vpc.main", "id"), Mode: footprint.Read, Reason: "read by " + address},
		},
	}
}

func reserve(t *testing.T, c coord.Coordinator, tx registry.Tx, at time.Time) {
	t.Helper()
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, tx, true, at, opt)
		if err == nil && d.Outcome != registry.Granted {
			err = errors.New(string(d.Outcome))
		}
		return next, err
	})
}

func attempt(id string, ended time.Time, outcome string) coord.Attempt {
	return coord.Attempt{
		ID: coord.IDTime(ended) + "0000000000000001", TxID: id, Kind: "change", ActorKind: "agent", BeganAt: ended.Add(-time.Minute), EndedAt: ended,
		Outcome: outcome, Planning: 21 * time.Second, Applying: 9500 * time.Millisecond, Claims: 2, Writes: 1,
	}
}

// aLog fills a coordinator with a transaction that was applied, landed, and
// later found by reconcile; one of the same pull request whose apply failed
// in part; and a run that was refused. The example in docs/spec is the first
// of them.
func aLog(t *testing.T, c coord.Coordinator) {
	t.Helper()
	reserve(t, c, change(applied, "acme/infra#12", `aws_instance.web["a"]`), t0)
	approval := `{"epoch":1,"by":"digest","base":"` + strings.Repeat("b", 40) + `","head":"` + strings.Repeat("a", 40) + `","tree":"` +
		strings.Repeat("e", 40) + `","plan_digest":"sha256:` + strings.Repeat("d", 64) + `","fetched":"` + digest("f") + `","inputs":["terraform.tfvars"]}`
	for i, e := range []coord.Event{
		{Type: "journal_begun", IDKey: "epoch", IDValue: "1"},
		{Type: "approval_checked", IDKey: "approval", IDValue: approval},
		{Type: "write_planned", Address: `aws_instance.web["a"]`, Action: "update", IDKey: "before@1", IDValue: digest("1")},
		{Type: "apply_start", Address: `aws_instance.web["a"]`, Action: "update"},
		{Type: "apply_complete", Address: `aws_instance.web["a"]`, Action: "update", IDKey: "id", IDValue: "i-0abc"},
		{Type: "journal_complete", IDKey: "epoch", IDValue: "1"},
	} {
		e.At = t0.Add(time.Duration(i) * time.Second)
		must(t, c.AppendEvent(ctx, applied, e))
	}
	must(t, c.RecordWrites(ctx, applied, 1, []coord.Write{{
		Address: `aws_instance.web["a"]`, Action: "update", BeforeDigest: digest("1"), AfterDigest: digest("2"),
		ChangedPaths: []string{"tags"}, RollbackClass: "reversible", Outcome: "applied",
	}}))
	advance(t, c, applied, t0.Add(10*time.Second), registry.Applying, registry.Applied, registry.Committed)
	must(t, c.RecordAttempt(ctx, attempt(applied, t0.Add(11*time.Second), coord.AttemptCommitted)))
	advance(t, c, applied, t0.Add(time.Hour), registry.Landed)
	must(t, c.RecordVerification(ctx, coord.Verification{
		Seq: 2, Serial: 43, CommitSHA: strings.Repeat("c", 40), Checked: 5, Drifted: 1, Repaired: 1, ByTransaction: 1,
		Transactions: []string{applied}, At: t0.Add(2 * time.Hour),
	}))

	reserve(t, c, change(failed, "acme/infra#12", "aws_instance.db"), t0.Add(3*time.Hour))
	for i, e := range []coord.Event{
		{Type: "journal_begun", IDKey: "epoch", IDValue: "1"},
		{Type: "apply_start", Address: "aws_instance.db", Action: "create"},
		{Type: "apply_errored", Address: "aws_instance.db", Action: "create"},
		{Type: "journal_complete", IDKey: "epoch", IDValue: "1"},
	} {
		e.At = t0.Add(3*time.Hour + time.Duration(i)*time.Second)
		must(t, c.AppendEvent(ctx, failed, e))
	}
	must(t, c.RecordWrites(ctx, failed, 1, []coord.Write{{Address: "aws_instance.db", Action: "create", RollbackClass: "reversible", Outcome: "failed"}}))
	advance(t, c, failed, t0.Add(3*time.Hour+10*time.Second), registry.Applying, registry.Partial)
	must(t, c.RecordAttempt(ctx, attempt(failed, t0.Add(3*time.Hour+11*time.Second), coord.AttemptPartial)))

	must(t, c.RecordAttempt(ctx, attempt(refused, t0.Add(4*time.Hour), coord.AttemptBlocked)))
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
		return err
	}
	return schema.Validate(value)
}

func marshal(t *testing.T, d Document) []byte {
	t.Helper()
	out, err := json.MarshalIndent(d, "", "  ")
	must(t, err)
	return append(out, '\n')
}

func read(t *testing.T, c coord.Coordinator, id string) Record {
	t.Helper()
	d, err := Read(ctx, c, id, Options{Now: t0.Add(5 * time.Hour), ObjectIDs: true})
	if err != nil || len(d.Transactions) != 1 || d.SchemaVersion != SchemaVersion {
		t.Fatalf("%s: %+v, %v", id, d, err)
	}
	return d.Transactions[0]
}

func codes(r Record) (out []string) {
	for _, n := range r.Notes {
		out = append(out, n.Code)
	}
	return out
}

func types(r Record) (out []string) {
	for _, e := range r.Events {
		out = append(out, e.Type)
	}
	return out
}

func TestRecord(t *testing.T) {
	c := open(t)
	aLog(t, c)

	r := read(t, c, applied)
	tx := r.Transaction
	if r.Source != FromRegistry || tx == nil || tx.Status != "LANDED" || tx.Kind != "change" || tx.Actor.Name != "claude" || tx.PRRef != "acme/infra#12" ||
		tx.Epoch != 1 || tx.CommittedSeq != 1 || tx.ReleasedSeq != 2 || tx.LandedSHA != strings.Repeat("c", 40) || !slices.Equal(tx.Inputs, []string{"terraform.tfvars"}) ||
		!tx.CreatedAt.Equal(t0) || !tx.UpdatedAt.Equal(t0.Add(time.Hour)) || len(codes(r)) != 0 {
		t.Errorf("the transaction: %+v of %+v", tx, r)
	}
	if want := []Claim{
		{Key: `addr:aws_instance.web["a"]`, Mode: "w", Changed: []string{"tags"}, Reason: "planned update"},
		{Key: "addr:aws_vpc.main#id", Mode: "r", Reason: `read by aws_instance.web["a"]`},
	}; len(tx.Footprint) != 2 || tx.Footprint[0].Key != want[0].Key || tx.Footprint[0].Mode != "w" || !slices.Equal(tx.Footprint[0].Changed, want[0].Changed) ||
		tx.Footprint[1].Key != want[1].Key || tx.Footprint[1].Mode != "r" || tx.Footprint[1].Reason != want[1].Reason {
		t.Errorf("the footprint: %+v", tx.Footprint)
	}
	// The journal in its order, with the numbers of the store.
	if want := []string{"journal_begun", "approval_checked", "write_planned", "apply_start", "apply_complete", "journal_complete"}; !slices.Equal(types(r), want) {
		t.Errorf("the journal: %q", types(r))
	}
	for i, e := range r.Events {
		if e.N != int64(i+1) || !e.At.Equal(t0.Add(time.Duration(i)*time.Second)) || (e.Approval != nil) != (e.Type == "approval_checked") {
			t.Errorf("event %d: %+v", i, e)
		}
	}
	if a := r.Events[1].Approval; a == nil || a.By != "digest" || a.Epoch != 1 || a.Head != strings.Repeat("a", 40) || a.Base != strings.Repeat("b", 40) ||
		a.Tree != strings.Repeat("e", 40) || a.PlanDigest != "sha256:"+strings.Repeat("d", 64) || a.Fetched != digest("f") || !slices.Equal(a.Inputs, []string{"terraform.tfvars"}) ||
		!strings.HasPrefix(r.Events[1].IDValue, `{"epoch":1,`) {
		t.Errorf("the approval: %+v of %+v", a, r.Events[1])
	}
	if e := r.Events[4]; e.Address != `aws_instance.web["a"]` || e.Action != "update" || e.IDKey != "id" || e.IDValue != "i-0abc" {
		t.Errorf("the end of the write: %+v", e)
	}
	if len(r.Writes) != 1 || r.Writes[0].BeforeDigest != digest("1") || r.Writes[0].AfterDigest != digest("2") || r.Writes[0].Outcome != "applied" ||
		len(r.Attempts) != 1 || r.Attempts[0].Outcome != coord.AttemptCommitted || len(r.Verifications) != 1 || r.Verifications[0].Seq != 2 {
		t.Errorf("writes, attempts, verifications: %+v", r)
	}

	// The other transaction has its own, and nothing of the first.
	r = read(t, c, failed)
	if r.Transaction.Status != "PARTIAL" || len(r.Events) != 4 || r.Events[2].Type != "apply_errored" || r.Writes[0].Outcome != "failed" ||
		r.Writes[0].BeforeDigest != "" || r.Attempts[0].Outcome != coord.AttemptPartial || len(r.Verifications) != 0 || r.Transaction.LeaseUntil != nil {
		t.Errorf("the failed one: %+v", r)
	}
}

// What the registry forgot is said, and what is left is shown: the last
// record of the history, the journal, and the writes.
func TestRecordOfAForgottenTransaction(t *testing.T) {
	c := open(t)
	aLog(t, c)
	before := read(t, c, applied)
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, t0.Add(48*time.Hour), opt), nil
	})
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 1 {
		t.Fatalf("the registry still has %+v, %v", reg.Txs, err)
	}
	r := read(t, c, applied)
	tx := r.Transaction
	if r.Source != FromHistory || !slices.Equal(codes(r), []string{NoteForgotten}) || tx == nil || tx.Status != "LANDED" || tx.Actor.Name != "claude" ||
		tx.HeadSHA != strings.Repeat("a", 40) || tx.ReleasedSeq != 2 || len(tx.Footprint) != 2 {
		t.Errorf("after the registry forgot it: %+v, %+v", r, tx)
	}
	// The history is read without these. The note says where they still are.
	if m := r.Notes[0].Message; !strings.Contains(m, "SQLite does not keep these, and object storage has them in the object tx/<id>/record.json") {
		t.Errorf("the note: %s", m)
	}
	if tx.LandedSHA != "" || tx.Inputs != nil || tx.LeaseUntil != nil {
		t.Errorf("more than the history has: %+v", tx)
	}
	if !slices.Equal(types(r), types(before)) || len(r.Events) != 6 || len(r.Writes) != 1 || r.Writes[0].Outcome != "applied" ||
		len(r.Attempts) != 1 || len(r.Verifications) != 1 {
		t.Errorf("the journal and the writes of a forgotten transaction: %+v", r)
	}
	var text bytes.Buffer
	Document{Transactions: []Record{r}}.Text(&text)
	for _, want := range []string{"\n  note FORGOTTEN: The registry no longer has this transaction", "\n  from the history: kind change, status LANDED, epoch 1\n",
		"\n    5  2026-12-24T03:00:04Z  \"apply_complete\"  address=\"aws_instance.web[\\\"a\\\"]\"  action=\"update\"  id_key=\"id\"  id_value=\"i-0abc\"\n"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("no line %q in\n%s", want, text.String())
		}
	}
}

// events is a coordinator whose history has lost the record of every
// transaction, as when somebody deleted it from a bucket.
type recordless struct{ coord.Coordinator }

func (recordless) Transaction(_ context.Context, id string) (registry.Tx, error) {
	return registry.Tx{}, registry.ErrNotFound
}

func TestRecordWithoutATransaction(t *testing.T) {
	c := open(t)
	aLog(t, c)

	// Only attempts name the ID.
	r := read(t, c, refused)
	if r.Source != FromNothing || r.Transaction != nil || !slices.Equal(codes(r), []string{NoteNeverReserved}) || len(r.Attempts) != 1 ||
		r.Attempts[0].Outcome != coord.AttemptBlocked || len(r.Events)+len(r.Writes) != 0 {
		t.Errorf("a run that was refused: %+v", r)
	}
	if err := validate(t, marshal(t, Document{SchemaVersion: SchemaVersion, Transactions: []Record{r}})); err != nil {
		t.Errorf("a record of attempts only: %v", err)
	}

	// Nothing at all, by ID and by pull request.
	for _, id := range []string{"01KD4Z0000000000000000000Z", "nope", "a b\nc", applied + "0", applied[:25]} {
		if d, err := Read(ctx, c, id, Options{Now: t0, ObjectIDs: true}); !errors.Is(err, ErrNotFound) || len(d.Transactions) != 0 {
			t.Errorf("%q: %+v, %v", id, d, err)
		}
	}
	if _, err := Read(ctx, c, "", Options{Now: t0, ObjectIDs: true}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("no ID: %v", err)
	}
	if _, err := ReadPR(ctx, c, "acme/infra#1", Options{Now: t0, ObjectIDs: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another pull request: %v", err)
	}
	if _, err := ReadPR(ctx, c, "", Options{Now: t0, ObjectIDs: true}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("no pull request: %v", err)
	}

	// The registry forgot it and the record of the history is gone: the
	// events and the writes are what is left, and they are shown.
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		return registry.Prune(reg, t0.Add(48*time.Hour), opt), nil
	})
	d, err := Read(ctx, recordless{c}, applied, Options{Now: t0, ObjectIDs: true})
	if err != nil {
		t.Fatal(err)
	}
	r = d.Transactions[0]
	if r.Source != FromNothing || r.Transaction != nil || !slices.Equal(codes(r), []string{NoteNoRecord}) || len(r.Events) != 6 || len(r.Writes) != 1 {
		t.Errorf("events and writes without a record: %+v", r)
	}
	if err := validate(t, marshal(t, d)); err != nil {
		t.Errorf("a record of events only: %v", err)
	}
	var text bytes.Buffer
	d.Text(&text)
	if !strings.Contains(text.String(), "  note NO_RECORD: ") || !strings.Contains(text.String(), "  journal: 6 events\n") || strings.Contains(text.String(), "from the") {
		t.Errorf("%s", text.String())
	}
}

// A run that waits has a ticket and nothing else; a transaction whose process
// fell silent is shown as it is stored, with a note.
func TestRecordOfWhatWaitsAndWhatFellSilent(t *testing.T) {
	c := open(t)
	aLog(t, c)
	const waiting = "01KD4Q0000000000000000000B"
	// The address that the PARTIAL transaction holds.
	update(t, c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, change(waiting, "acme/infra#13", "aws_instance.db"), true, t0.Add(4*time.Hour), opt)
		if err == nil && d.Outcome != registry.Blocked {
			err = errors.New(string(d.Outcome))
		}
		return next, err
	})
	waits, err := Read(ctx, c, waiting, Options{Now: t0.Add(4*time.Hour + time.Minute)})
	must(t, err)
	r := waits.Transactions[0]
	if r.Source != FromNothing || r.Ticket == nil || r.Ticket.PRRef != "acme/infra#13" || !r.Ticket.Since.Equal(t0.Add(4*time.Hour)) ||
		len(r.Ticket.Footprint) != 2 || !slices.Equal(codes(r), []string{NoteWaiting}) {
		t.Errorf("a run that waits: %+v", r)
	}
	if err := validate(t, marshal(t, Document{SchemaVersion: SchemaVersion, Transactions: []Record{r}})); err != nil {
		t.Errorf("a record of a ticket: %v", err)
	}
	if d, err := ReadPR(ctx, c, "acme/infra#13", Options{Now: t0, ObjectIDs: true}); err != nil || len(d.Transactions) != 1 || d.Transactions[0].ID != waiting {
		t.Errorf("the pull request of a run that waits: %+v, %v", d, err)
	}

	const silent = "01KD4R0000000000000000000C"
	reserve(t, c, change(silent, "acme/infra#14", "aws_instance.cache"), t0.Add(4*time.Hour))
	must(t, c.RecordWrites(ctx, silent, 1, []coord.Write{{Address: "aws_instance.cache", Action: "create", RollbackClass: "reversible"}}))
	must(t, c.AppendEvent(ctx, silent, coord.Event{At: t0, Type: "journal_begun", IDKey: "epoch", IDValue: "1"}))
	advance(t, c, silent, t0.Add(4*time.Hour), registry.Applying)
	held, err := Read(ctx, c, silent, Options{Now: t0.Add(4*time.Hour + time.Minute), ObjectIDs: true})
	must(t, err)
	if r := held.Transactions[0]; len(codes(r)) != 0 || r.Transaction.LeaseUntil == nil || !r.Transaction.LeaseUntil.Equal(t0.Add(4*time.Hour+opt.Lease)) {
		t.Errorf("while the lease runs: %+v", r)
	}
	late, err := Read(ctx, c, silent, Options{Now: t0.Add(5 * time.Hour), ObjectIDs: true})
	must(t, err)
	if r := late.Transactions[0]; !slices.Equal(codes(r), []string{NoteLeaseOver}) || r.Transaction.Status != "APPLYING" {
		t.Errorf("after the lease ran out: %+v", r)
	}
}

// The transactions of a pull request, the newest first, with those that the
// registry forgot.
func TestRecordsOfAPullRequest(t *testing.T) {
	c := open(t)
	aLog(t, c)
	reserve(t, c, change("01KD4S0000000000000000000D", "acme/infra#120", "aws_instance.other"), t0)
	for _, forgotten := range []bool{false, true} {
		if forgotten {
			update(t, c, func(reg registry.Registry) (registry.Registry, error) {
				return registry.Prune(reg, t0.Add(48*time.Hour), opt), nil
			})
		}
		d, err := ReadPR(ctx, c, "acme/infra#12", Options{Now: t0, ObjectIDs: true})
		if err != nil || len(d.Transactions) != 2 || d.Transactions[0].ID != failed || d.Transactions[1].ID != applied {
			t.Fatalf("forgotten %t: %+v, %v", forgotten, d, err)
		}
		if got, want := d.Transactions[1].Source, map[bool]string{false: FromRegistry, true: FromHistory}[forgotten]; got != want ||
			len(d.Transactions[1].Events) != 6 || len(d.Transactions[0].Events) != 4 {
			t.Errorf("forgotten %t: the older one is from %s: %+v", forgotten, got, d.Transactions[1])
		}
		if err := validate(t, marshal(t, d)); err != nil {
			t.Errorf("forgotten %t: %v", forgotten, err)
		}
	}
}

func TestDocumentFollowsTheSchema(t *testing.T) {
	c := open(t)
	aLog(t, c)
	d, err := Read(ctx, c, applied, Options{Now: t0.Add(5 * time.Hour)})
	must(t, err)
	full := marshal(t, d)
	example, err := os.ReadFile(exampleFile)
	if err != nil || string(example) != string(full) {
		t.Fatalf("%s is not what the log of this test gives (%v):\n%s", exampleFile, err, full)
	}
	if err := validate(t, example); err != nil {
		t.Errorf("the example: %v", err)
	}
	for name, change := range map[string][2]string{
		"another version":              {`"schema_version": "1"`, `"schema_version": "2"`},
		"no transactions":              {`"transactions": [`, `"records": [`},
		"a source that is none":        {`"source": "registry"`, `"source": "log"`},
		"a transaction from nowhere":   {`"source": "registry"`, `"source": "none"`},
		"no journal":                   {`"events": [`, `"journal": [`},
		"an event without its number":  {`"n": 3,`, ``},
		"a value in place of a digest": {`"before_digest": "hmac-sha256:` + strings.Repeat("1", 64) + `"`, `"before_digest": "t3.micro"`},
		"a digest that is not keyed":   {`"after_digest": "hmac-sha256:`, `"after_digest": "sha256:`},
		"an ID that is withheld":       {`"id_withheld": true`, `"id_withheld": true, "id_value": "i-1"`},
		"a note without a code":        {`"notes": []`, `"notes": [{"message": "m"}]`},
		"an unknown note":              {`"notes": []`, `"notes": [{"code": "OTHER", "message": "m"}]`},
		"a time that is none":          {`"created_at": "2026-12-24T03:00:00Z"`, `"created_at": "yesterday"`},
		"a negative duration":          {`"planning_ns": 21000000000`, `"planning_ns": -1`},
		"an approval without a head":   {`\"head\"`, `\"h\"`},
	} {
		broken := strings.Replace(string(example), change[0], change[1], 1)
		if name == "an approval without a head" {
			// The decoded approval, not the text that is stored.
			broken = regexp.MustCompile(`(?s)("approval": \{.*?)"head": "a+",`).ReplaceAllString(string(example), "$1")
		}
		if broken == string(example) {
			t.Fatalf("%s: the example has no %s", name, change[0])
		}
		if validate(t, []byte(broken)) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The IDs of objects are withheld, and the example shows that the
	// names are: an address with its key, the pull request, the actor.
	for _, name := range []string{`aws_instance.web[\"a\"]`, "acme/infra#12", "claude"} {
		if !strings.Contains(string(example), name) {
			t.Errorf("the example has no %s", name)
		}
	}
}

// A newer tfbraid may write an event of a type that this one does not know.
// It is printed like any other.
func TestRecordWithAnEventOfAnUnknownType(t *testing.T) {
	c := open(t)
	aLog(t, c)
	must(t, c.AppendEvent(ctx, failed, coord.Event{At: t0, Type: "from_a_newer_version", IDKey: "k", IDValue: "v"}))
	d, err := Read(ctx, c, failed, Options{Now: t0, ObjectIDs: true})
	must(t, err)
	if e := d.Transactions[0].Events; len(e) != 5 || e[4].Type != "from_a_newer_version" || e[4].Approval != nil {
		t.Errorf("the journal: %+v", e)
	}
	if err := validate(t, marshal(t, d)); err != nil {
		t.Error(err)
	}
	var text bytes.Buffer
	d.Text(&text)
	if !strings.Contains(text.String(), "\n    5  2026-12-24T03:00:00Z  \"from_a_newer_version\"  id_key=\"k\"  id_value=\"v\"\n") {
		t.Errorf("%s", text.String())
	}
}
