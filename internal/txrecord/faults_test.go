package txrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// stub is a coordinator whose parts are what a test says.
type stub struct {
	coord.NoLog
	regs          []registry.Registry // one for each Load, the last one stays
	loads         *int
	history       []registry.Tx
	journal       []coord.Numbered
	writes        []coord.Write
	attempts      []coord.Attempt
	verifications []coord.Verification
	attemptsErr   error
	digestKey     []byte
}

func (s stub) DigestKey(context.Context) ([]byte, error) {
	if s.digestKey == nil {
		return nil, coord.ErrReadOnly
	}
	return s.digestKey, nil
}

func (s stub) Load(context.Context) (registry.Registry, coord.Version, error) {
	if len(s.regs) == 0 {
		return registry.New(), "", nil
	}
	i := min(*s.loads, len(s.regs)-1)
	*s.loads++
	return s.regs[i], "", nil
}
func (s stub) Journal(context.Context, string) ([]coord.Numbered, error) { return s.journal, nil }
func (s stub) Writes(context.Context, string) ([]coord.Write, error)     { return s.writes, nil }
func (s stub) Attempts(context.Context, time.Time) ([]coord.Attempt, error) {
	return s.attempts, s.attemptsErr
}
func (s stub) Verifications(context.Context) ([]coord.Verification, error) {
	return s.verifications, nil
}
func (s stub) Transactions(context.Context, time.Time) ([]registry.Tx, error) { return s.history, nil }
func (s stub) Transaction(_ context.Context, id string) (registry.Tx, error) {
	for _, tx := range s.history {
		if tx.ID == id {
			return tx, nil
		}
	}
	return registry.Tx{}, registry.ErrNotFound
}

const one = "01KD4T0000000000000000000E"

func events(types ...string) (out []coord.Numbered) {
	for i, typ := range types {
		out = append(out, coord.Numbered{N: int64(i + 1), Event: coord.Event{At: t0, Type: typ}})
	}
	return out
}

func held(status registry.Status, kind string) registry.Tx {
	return registry.Tx{ID: one, Kind: kind, Status: status, Actor: registry.Actor{Kind: "agent", Name: "a"}, PRRef: "o/r#1", Epoch: 1, CreatedAt: t0, UpdatedAt: t0}
}

func registryOf(txs ...registry.Tx) registry.Registry {
	reg := registry.New()
	reg.Txs = txs
	return reg
}

// of reads the one record of what the stub holds, and checks it against the
// schema.
func of(t *testing.T, s stub, opt Options) Record {
	t.Helper()
	if s.loads == nil {
		s.loads = new(int)
	}
	if opt.Now.IsZero() {
		opt.Now = t0
	}
	d, err := Read(ctx, s, one, opt)
	must(t, err)
	out, err := d.JSON()
	must(t, err)
	if err := validate(t, out); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
	return d.Transactions[0]
}

// The ID of an object can be a secret, as that of a x_generated is. It is
// not printed unless it is asked for, whatever stores it.
func TestObjectIDsAreWithheld(t *testing.T) {
	const secret = "S3cretValue"
	claims := []footprint.Claim{
		{Key: footprint.Real("x", "x_generated", secret), Mode: footprint.Write, Reason: "id of x_generated.a"},
		{Key: footprint.Real("aws", "aws_x", "name="+secret+"/b"), Mode: footprint.Change},
		{Key: "real:" + secret, Mode: footprint.Change},
		{Key: footprint.Opaque, Mode: footprint.Write},
		{Key: footprint.Addr("x_generated.a"), Mode: footprint.Write},
	}
	tx := held(registry.Committed, "change")
	tx.Claims = claims
	reg := registryOf(tx)
	reg.Tickets = []registry.Ticket{{TxID: one, Claims: claims, Since: t0, Until: t0.Add(time.Hour)}}
	journal := events("apply_start", "apply_complete", "apply_errored", "from_a_newer_version", "write_planned", "state_base", "state_kept",
		"journal_begun", "journal_complete", "journal_settled", "approval_checked")
	for i := range journal {
		journal[i].IDKey, journal[i].IDValue = "id", secret
		if i >= 4 {
			journal[i].IDValue = "mark-" + journal[i].Type
		}
	}
	s := stub{regs: []registry.Registry{reg}, journal: journal, writes: []coord.Write{{Address: "x_generated.a", Action: "create", RollbackClass: "lossy"}}}

	r := of(t, s, Options{})
	d := Document{SchemaVersion: SchemaVersion, Transactions: []Record{r}}
	var text bytes.Buffer
	must(t, d.Text(&text))
	doc, err := d.JSON()
	must(t, err)
	if strings.Contains(text.String()+string(doc), secret) {
		t.Fatalf("the ID is printed:\n%s\n%s", text.String(), doc)
	}
	for i, e := range r.Events {
		if i < 4 && (e.IDValue != "" || !e.IDWithheld) || i >= 4 && (e.IDValue != "mark-"+e.Type || e.IDWithheld) {
			t.Errorf("%s: %q, withheld %t", e.Type, e.IDValue, e.IDWithheld)
		}
	}
	want := []string{"real:x/x_generated/(withheld)", "real:aws/aws_x/(withheld)", "real:(withheld)", "real:opaque", "addr:x_generated.a"}
	for _, claims := range [][]Claim{r.Transaction.Footprint, r.Ticket.Footprint} {
		for i, c := range claims {
			if c.Key != want[i] || c.IDWithheld != (i < 3) {
				t.Errorf("key %d: %q, withheld %t", i, c.Key, c.IDWithheld)
			}
		}
	}
	for _, line := range []string{"  IDs of objects are withheld, as they can be secrets: -object-ids prints them\n",
		`  "apply_complete"  id_key="id"  id_value=(withheld)` + "\n", `  w "real:x/x_generated/(withheld)", reason "id of x_generated.a"` + "\n"} {
		if !strings.Contains(text.String(), line) {
			t.Errorf("no %q in\n%s", line, text.String())
		}
	}

	r = of(t, s, Options{ObjectIDs: true})
	if r.Events[1].IDValue != secret || r.Events[1].IDWithheld || r.Events[3].IDValue != secret ||
		r.Transaction.Footprint[0].Key != "real:x/x_generated/"+secret || r.Ticket.Footprint[0].IDWithheld {
		t.Errorf("with -object-ids: %+v", r)
	}
	// What was read from the store is as it was.
	if reg.Txs[0].Claims[0].Key != footprint.Real("x", "x_generated", secret) {
		t.Error("the registry was changed")
	}
}

// With a policy and the digest key, a key reads as a report has it: the ID of
// a type that a rule names, a digest for any other.
func TestKeysReadAsInAReport(t *testing.T) {
	policy, err := verify.Builtin()
	must(t, err)
	shown := verify.Shown{Policy: policy, Secret: []byte("0123456789abcdef0123456789abcdef")}
	group, secret := footprint.Real("aws", "aws_security_group", "sg-0abc"), footprint.Real("x", "x_generated", "S3cretValue")
	tx := held(registry.Committed, "change")
	tx.Claims = []footprint.Claim{{Key: group, Mode: footprint.Write}, {Key: secret, Mode: footprint.Write}}
	r := of(t, stub{regs: []registry.Registry{registryOf(tx)}, digestKey: shown.Secret}, Options{Policy: policy})
	got := r.Transaction.Footprint
	if got[0].Key != string(group) || got[0].IDWithheld || got[1].Key != shown.Key(secret) || !got[1].IDWithheld ||
		!strings.HasPrefix(got[1].Key, "real:x/x_generated/hmac:") {
		t.Errorf("%+v", got)
	}
}

// A record that says a run applied something was reserved, whatever else is
// gone.
func TestOnlyRunsNameTheID(t *testing.T) {
	for _, outcome := range coord.Outcomes {
		want := NoteNeverReserved
		if outcome == coord.AttemptCommitted || outcome == coord.AttemptPartial || outcome == coord.AttemptNeedsAttention {
			want = NoteNoRecord
		}
		r := of(t, stub{attempts: []coord.Attempt{attempt(one, t0, outcome)}}, Options{})
		if !slices.Equal(codes(r), []string{want}) {
			t.Errorf("%s: %q, want %s", outcome, codes(r), want)
		}
	}
	// A verification alone is something, and says that there was a
	// transaction.
	r := of(t, stub{verifications: []coord.Verification{{Seq: 1, CommitSHA: "c", ByTransaction: 1, Transactions: []string{one}, At: t0}}}, Options{})
	if !slices.Equal(codes(r), []string{NoteNoRecord}) || len(r.Verifications) != 1 {
		t.Errorf("a verification alone: %+v", r)
	}
	// A run that waits and ran before has both, and nothing was reserved.
	reg := registry.New()
	reg.Tickets = []registry.Ticket{{TxID: one, Since: t0, Until: t0.Add(time.Hour)}}
	r = of(t, stub{regs: []registry.Registry{reg}, attempts: []coord.Attempt{attempt(one, t0, coord.AttemptBlocked)}}, Options{})
	if !slices.Equal(codes(r), []string{NoteWaiting}) || r.Ticket == nil || len(r.Attempts) != 1 {
		t.Errorf("a ticket and an attempt: %+v", r)
	}
}

// A transaction that was reserved after the registry was read, and before the
// history was, is not one that the registry forgot.
func TestReservedWhileReading(t *testing.T) {
	tx := held(registry.Committed, "change")
	s := stub{regs: []registry.Registry{registry.New(), registryOf(tx)}, history: []registry.Tx{coord.History(tx)},
		journal: events("journal_begun"), writes: []coord.Write{{Address: "t.a", Action: "create", RollbackClass: "lossy"}}}
	if r := of(t, s, Options{}); r.Source != FromRegistry || len(r.Notes) != 0 {
		t.Errorf("by ID: %+v", r)
	}
	s.loads = new(int)
	d, err := ReadPR(ctx, s, "o/r#1", Options{Now: t0})
	must(t, err)
	if r := d.Transactions[0]; r.Source != FromRegistry || len(r.Notes) != 0 {
		t.Errorf("by pull request: %+v", r)
	}
}

func TestExpiredTicket(t *testing.T) {
	ticket := registry.Ticket{TxID: one, Since: t0, Until: t0.Add(time.Minute)}
	for _, tx := range [][]registry.Tx{nil, {held(registry.Partial, "change")}} {
		reg := registryOf(tx...)
		reg.Tickets = []registry.Ticket{ticket}
		s := stub{regs: []registry.Registry{reg}}
		if tx != nil {
			s.journal, s.writes = events("journal_begun"), []coord.Write{{Address: "t.a", Action: "create", RollbackClass: "lossy"}}
		}
		r := of(t, s, Options{Now: t0.Add(2 * time.Minute)})
		if !slices.Equal(codes(r), []string{NoteTicketExpired}) {
			t.Errorf("%d transactions: %q", len(tx), codes(r))
		}
	}
}

// What a transaction of this status has and the store lacks is said.
func TestWhatIsMissing(t *testing.T) {
	writes := []coord.Write{{Address: "t.a", Action: "create", RollbackClass: "lossy"}}
	gapped := events("journal_begun", "apply_start", "journal_complete")
	gapped[1].N, gapped[2].N = 3, 4
	for name, c := range map[string]struct {
		tx      registry.Tx
		journal []coord.Numbered
		writes  []coord.Write
		notes   int
		says    string
	}{
		"committed with nothing":   {tx: held(registry.Committed, "change"), notes: 2, says: "No journal"},
		"landed without writes":    {tx: held(registry.Landed, "change"), journal: events("journal_begun"), notes: 1, says: "No record of writes"},
		"partial without journal":  {tx: held(registry.Partial, "rollback"), writes: writes, notes: 1, says: "No journal"},
		"a gap":                    {tx: held(registry.Committed, "change"), journal: gapped, writes: writes, notes: 1, says: "leave some out"},
		"the first event is gone":  {tx: held(registry.Committed, "change"), journal: gapped[1:], writes: writes, notes: 1, says: "leave some out"},
		"all there":                {tx: held(registry.Committed, "change"), journal: events("journal_begun"), writes: writes},
		"reserved":                 {tx: held(registry.Reserved, "change")},
		"aborted":                  {tx: held(registry.Aborted, "change")},
		"a repair that read again": {tx: held(registry.Landed, "repair")},
		"a repair released":        {tx: held(registry.Landed, "repair"), journal: events(coord.EventReleaseRun)},
		"only who ran recover":     {tx: held(registry.Committed, "change"), journal: events(coord.EventRecoverRun), writes: writes, notes: 1, says: "No journal"},
		"a repair that applied":    {tx: held(registry.Landed, "repair"), journal: events("journal_begun"), notes: 1, says: "No record of writes"},
	} {
		r := of(t, stub{regs: []registry.Registry{registryOf(c.tx)}, journal: c.journal, writes: c.writes}, Options{})
		var found []Note
		for _, n := range r.Notes {
			if n.Code == NoteIncomplete {
				found = append(found, n)
			}
		}
		if len(found) != c.notes || c.notes > 0 && !strings.Contains(found[0].Message, c.says) {
			t.Errorf("%s: %+v", name, r.Notes)
		}
	}
}

func TestWhatBecomesOfALeaseThatRanOut(t *testing.T) {
	for name, c := range map[string]struct {
		status registry.Status
		dirty  bool
		says   string
	}{
		"a first reservation": {registry.Reserved, false, "ABORTED, and its footprint is free"},
		"a retry":             {registry.Reserved, true, "PARTIAL again and keeps its footprint"},
		"applying":            {registry.Applying, false, "QUARANTINED, which keeps its footprint"},
		"applied":             {registry.Applied, false, "QUARANTINED, which keeps its footprint"},
	} {
		tx := held(c.status, "change")
		tx.Dirty, tx.LeaseUntil = c.dirty, t0
		r := of(t, stub{regs: []registry.Registry{registryOf(tx)}, journal: events("journal_begun"),
			writes: []coord.Write{{Address: "t.a", Action: "create", RollbackClass: "lossy"}}}, Options{Now: t0.Add(time.Second)})
		if !slices.Equal(codes(r), []string{NoteLeaseOver}) || !strings.Contains(r.Notes[0].Message, c.says) {
			t.Errorf("%s: %+v", name, r.Notes)
		}
		// What the note says is what a reservation does.
		after, _ := registry.Expire(registryOf(tx), t0.Add(time.Second)).Find(one)
		if !strings.Contains(c.says, string(after.Status)) {
			t.Errorf("%s: the registry makes it %s", name, after.Status)
		}
	}
}

// A list that could be read in part is shown, and said to be a part.
func TestDamagedRecords(t *testing.T) {
	damaged := errors.Join(coord.ErrDamaged, errors.New("decode attempts/x.json"))
	s := stub{loads: new(int), attempts: []coord.Attempt{attempt(one, t0, coord.AttemptBlocked)}, attemptsErr: damaged}
	d, err := Read(ctx, s, one, Options{Now: t0})
	must(t, err)
	if r := d.Transactions[0]; len(r.Attempts) != 1 || !slices.Contains(codes(r), NoteUnreadable) || len(d.Damaged) != 1 {
		t.Errorf("%+v %v", r.Notes, d.Damaged)
	}
	// Nothing found then is not certain, and says so.
	s.attempts = nil
	if _, err := Read(ctx, s, one, Options{Now: t0}); !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "not certain") {
		t.Errorf("%v", err)
	}
	s.attemptsErr = errors.New("no network")
	if _, err := Read(ctx, s, one, Options{Now: t0}); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("another error: %v", err)
	}
}

// Stored values that are not in their form do not get out, and the JSON stays
// what the schema says.
func TestValuesThatAreNotInTheirForm(t *testing.T) {
	bad := attempt(one, t0, coord.AttemptBlocked)
	bad.Claims = -1
	s := stub{
		writes:        []coord.Write{{Address: "t.a", Action: "update", RollbackClass: "lossy", BeforeDigest: "S3cretValue"}},
		attempts:      []coord.Attempt{bad},
		verifications: []coord.Verification{{Seq: -1, ByTransaction: 1, Transactions: []string{one}, At: t0}},
	}
	r := of(t, s, Options{})
	out, err := json.Marshal(r)
	must(t, err)
	if len(r.Writes)+len(r.Attempts)+len(r.Verifications) != 0 || !slices.Contains(codes(r), NoteUnreadable) || bytes.Contains(out, []byte("S3cret")) {
		t.Errorf("%s", out)
	}
}

// An approval is decoded only if every field is there in its form. Anything
// else is printed as it is stored, and the JSON follows its schema.
func TestApprovalIsDecodedOnlyInItsForm(t *testing.T) {
	good := map[string]any{"epoch": 1, "by": "digest", "base": strings.Repeat("b", 40), "head": strings.Repeat("a", 64),
		"tree": strings.Repeat("e", 40), "plan_digest": "sha256:" + strings.Repeat("d", 64)}
	broken := map[string]any{"": nil, "epoch": 0, "by": "someone", "base": "main", "head": nil, "tree": "", "plan_digest": "d", "fetched": "x"}
	for field, value := range broken {
		a := map[string]any{}
		for k, v := range good {
			a[k] = v
		}
		if field != "" {
			a[field] = value
			if value == nil {
				delete(a, field)
			}
		}
		text, err := json.Marshal(a)
		must(t, err)
		journal := events("approval_checked")
		journal[0].IDValue = string(text)
		r := of(t, stub{journal: journal}, Options{})
		if got := r.Events[0].Approval != nil; got != (field == "") || r.Events[0].IDValue != string(text) {
			t.Errorf("broken %q: decoded %t, %q", field, got, r.Events[0].IDValue)
		}
	}
}

// An attempt that ran with no inputs is told apart from one that does not say.
func TestApprovalSaysWhetherItHadInputs(t *testing.T) {
	const rest = `{"epoch":1,"by":"digest","base":"%[1]s","head":"%[1]s","tree":"%[1]s","plan_digest":"sha256:%[1]s%[2]s"%[3]s}`
	id := strings.Repeat("a", 40)
	for stored, want := range map[string]string{"": "", `,"inputs":[]`: `"inputs":[]`, `,"inputs":["x"]`: `"inputs":["x"]`} {
		journal := events("approval_checked")
		journal[0].IDValue = fmt.Sprintf(rest, id, strings.Repeat("a", 24), stored)
		a := of(t, stub{journal: journal}, Options{}).Events[0].Approval
		if a == nil {
			t.Fatalf("%q is not decoded", journal[0].IDValue)
		}
		text, err := json.Marshal(a)
		must(t, err)
		if got := string(text); !strings.Contains(got, want) || strings.Contains(got, "inputs") != (want != "") {
			t.Errorf("%q: %s", stored, got)
		}
	}
}

// The JSON has nothing that a terminal acts on, and says where bytes were no
// UTF-8.
func TestJSONForATerminal(t *testing.T) {
	const hostile = "a\u009b2J\x7f\u202e\u200b\U000e0001z"
	journal := events("apply_start")
	journal[0].Address = hostile
	r := of(t, stub{journal: journal}, Options{})
	d := Document{SchemaVersion: SchemaVersion, Transactions: []Record{r}}
	out, err := d.JSON()
	must(t, err)
	for _, c := range []rune{0x9b, 0x7f, 0x202e, 0x200b, 0xe0001} {
		if bytes.ContainsRune(out, c) {
			t.Errorf("%U is in the output", c)
		}
	}
	for _, escaped := range []string{`\u009b`, `\u007f`, `\u202e`, `\u200b`, `\udb40\udc01`} {
		if !bytes.Contains(out, []byte(escaped)) {
			t.Errorf("no %s in\n%s", escaped, out)
		}
	}
	var back Document
	must(t, json.Unmarshal(out, &back))
	if back.Transactions[0].Events[0].Address != hostile {
		t.Errorf("another value: %q", back.Transactions[0].Events[0].Address)
	}
	if slices.Contains(codes(r), NoteInvalidUTF8) {
		t.Error("a note for a text that is UTF-8")
	}
	journal[0].Address = "t.\xff"
	if r := of(t, stub{journal: journal}, Options{}); !slices.Contains(codes(r), NoteInvalidUTF8) {
		t.Errorf("%q", codes(r))
	}
}

type brim struct{ after int }

func (w *brim) Write(p []byte) (int, error) {
	if w.after--; w.after < 0 {
		return 0, errors.New("the disk is full")
	}
	return len(p), nil
}

func TestTextThatCannotBeWritten(t *testing.T) {
	d := full(func(s string) string { return s })
	for _, after := range []int{0, 5} {
		if err := d.Text(&brim{after}); err == nil || !strings.Contains(err.Error(), "full") {
			t.Errorf("after %d lines: %v", after, err)
		}
	}
}

// Two transactions of one time come in the order of their IDs, the later one
// first.
func TestTwoOfOneTime(t *testing.T) {
	older, newer := held(registry.Committed, "change"), held(registry.Committed, "change")
	newer.ID = "01KD4T0000000000000000000F"
	for range 20 {
		d, err := ReadPR(ctx, stub{history: []registry.Tx{older, newer}}, "o/r#1", Options{Now: t0})
		must(t, err)
		if d.Transactions[0].ID != newer.ID || d.Transactions[1].ID != older.ID {
			t.Fatalf("%s before %s", d.Transactions[0].ID, d.Transactions[1].ID)
		}
	}
}

// Who ran recover or recover -release is printed: it is what tfbraid wrote,
// and no ID of an object.
func TestWhoRanRecoverIsShown(t *testing.T) {
	journal := events(coord.EventRecoverRun, coord.EventReleaseRun)
	for i := range journal {
		journal[i].IDKey, journal[i].IDValue = coord.EventActor, "human:operator"
	}
	for _, e := range of(t, stub{journal: journal}, Options{}).Events {
		if e.IDValue != "human:operator" || e.IDWithheld {
			t.Errorf("%s: %q, withheld %t", e.Type, e.IDValue, e.IDWithheld)
		}
	}
}
