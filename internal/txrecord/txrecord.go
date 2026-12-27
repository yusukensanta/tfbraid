// Package txrecord reads everything that a coordinator has about one
// transaction and writes it as JSON and as text: what `tfbraid show` prints
// (DESIGN.md 13.11). It only reads, and decides nothing.
//
// A coordinator holds no attribute as such (13.3), but it holds the IDs of
// objects, in the journal and in the keys on real objects, and for some types
// the ID is itself a secret value. They are withheld unless they are asked for
// (withhold.go); a key on a real object is written as a report writes it. It
// also holds names that a change chose: addresses with their instance keys, pull requests, actors,
// paths. The text form writes every line through package logline, so that no
// name can end its line or begin another.
package txrecord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// SchemaVersion is the version of the JSON of a Document:
// docs/spec/transaction.schema.json.
const SchemaVersion = "1"

// ErrNotFound means that the coordinator has nothing under an ID, or no
// transaction of a pull request.
var ErrNotFound = errors.New("not found")

// Document is what `tfbraid show -json` prints.
type Document struct {
	SchemaVersion string `json:"schema_version"`
	// Damaged are the errors of the records that could not be read. A record
	// with such a gap has a note; these are for standard error.
	Damaged []error `json:"-"`
	// Transactions has one record for a transaction that was asked for by its
	// ID, and those of a pull request with the newest first.
	Transactions []Record `json:"transactions"`
}

// Where the fields of a transaction come from.
const (
	FromRegistry = "registry" // the registry has the transaction
	FromHistory  = "history"  // the registry forgot it, and the history has its last record
	FromNothing  = "none"     // neither has it
)

// Record is all that a coordinator has under the ID of one transaction.
type Record struct {
	ID string `json:"id"`
	// Source is FromRegistry, FromHistory, or FromNothing, and says where
	// Transaction comes from.
	Source      string       `json:"source"`
	Transaction *Transaction `json:"transaction"`
	// Ticket is the place in the queue of a run that waits under this ID.
	Ticket *Ticket `json:"ticket,omitempty"`
	// Events is the journal in its order, Writes what the transaction
	// recorded as written, by address. Attempts are the runs that name the
	// ID, in the order in which they ended, and Verifications the runs of
	// reconcile that put a difference down to it, by position.
	Events        []Event              `json:"events"`
	Writes        []coord.Write        `json:"writes"`
	Attempts      []coord.Attempt      `json:"attempts"`
	Verifications []coord.Verification `json:"verifications"`
	// Notes say what is not there, or not as it looks, and why.
	Notes []Note `json:"notes"`
}

// Options say how to read a record.
type Options struct {
	// Now is the time that leases and tickets are held against.
	Now time.Time
	// ObjectIDs keeps the IDs of objects, which can be secrets.
	ObjectIDs bool
	// Policy is that of the base branch: it says which keys on real objects
	// are written as reports write them (verify.Shown). Without one, none
	// is written with its ID.
	Policy *verify.Policy
}

// Transaction is what the registry has of a transaction, or what the history
// kept of it.
type Transaction struct {
	Kind         string         `json:"kind"`
	Status       string         `json:"status"`
	Actor        registry.Actor `json:"actor"`
	PRRef        string         `json:"pr_ref,omitempty"`
	BaseSHA      string         `json:"base_sha"`
	HeadSHA      string         `json:"head_sha"`
	Reverts      string         `json:"reverts,omitempty"`
	PlanDigest   string         `json:"plan_digest"`
	Engine       string         `json:"engine"`
	Lineage      string         `json:"lineage"`
	BaseSerial   int64          `json:"base_serial"`
	SnapshotSeq  int64          `json:"snapshot_seq"`
	Epoch        int64          `json:"epoch"`
	CommittedSeq int64          `json:"committed_seq,omitempty"`
	ReleasedSeq  int64          `json:"released_seq,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	// These four come from the registry only: the history does not give them.
	LeaseUntil *time.Time `json:"lease_until,omitempty"`
	Dirty      bool       `json:"dirty,omitempty"`
	LandedSHA  string     `json:"landed_sha,omitempty"`
	Inputs     []string   `json:"inputs,omitempty"`
	Footprint  []Claim    `json:"footprint"`
}

// Claim is one key of a footprint.
type Claim struct {
	Key     string   `json:"key"`
	Mode    string   `json:"mode"` // r, c, or w
	Changed []string `json:"changed,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	// IDWithheld: the ID in a key on a real object is not printed; a digest
	// or "(withheld)" stands for it.
	IDWithheld bool `json:"id_withheld,omitempty"`
}

// Ticket is a place in the queue.
type Ticket struct {
	PRRef     string    `json:"pr_ref,omitempty"`
	Since     time.Time `json:"since"`
	Until     time.Time `json:"until"`
	Footprint []Claim   `json:"footprint"`
}

// Event is an event of the journal as it is stored, with its number.
type Event struct {
	coord.Numbered
	// Approval is the value of an approval_checked event, decoded. The value
	// itself stays in id_value as it is stored.
	Approval *Approval `json:"approval,omitempty"`
	// IDWithheld: an ID value is recorded and is not printed.
	IDWithheld bool `json:"id_withheld,omitempty"`
}

// Approval is what an attempt was approved for (DESIGN.md 13.3): the JSON
// that package tx stores as the value of an approval_checked event.
type Approval struct {
	Epoch      int64  `json:"epoch"`
	By         string `json:"by"` // digest or auto-approve
	Base       string `json:"base"`
	Head       string `json:"head"`
	Tree       string `json:"tree"`
	PlanDigest string `json:"plan_digest"`
	Merged     string `json:"merged,omitempty"`
	Fetched    string `json:"fetched,omitempty"`
	// Inputs are paths of files outside git: empty if the attempt ran with
	// none, and nil, which is not printed, if the event does not say.
	Inputs []string `json:"inputs,omitzero"`
}

// Note says in tfbraid's own words what a record lacks. Its message names
// nothing of a change.
type Note struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// The codes of the notes.
const (
	// NoteForgotten: the registry no longer has the transaction.
	NoteForgotten = "FORGOTTEN"
	// NoteNoRecord: neither the registry nor the history has a record.
	NoteNoRecord = "NO_RECORD"
	// NoteNeverReserved: only runs name the ID, and none of them applied.
	NoteNeverReserved = "NEVER_RESERVED"
	// NoteWaiting: a run waits under the ID and holds nothing.
	NoteWaiting = "WAITING"
	// NoteTicketExpired: the time of a place in the queue is over.
	NoteTicketExpired = "TICKET_EXPIRED"
	// NoteLeaseOver: the lease of the transaction has run out.
	NoteLeaseOver = "LEASE_OVER"
	// NoteIncomplete: something that the transaction should have is not there.
	NoteIncomplete = "INCOMPLETE"
	// NoteUnreadable: a stored record could not be read, or is not in a form
	// that can be shown.
	NoteUnreadable = "UNREADABLE"
	// NoteInvalidUTF8: a text has bytes that are no UTF-8.
	NoteInvalidUTF8 = "INVALID_UTF8"
)

const eventApprovalChecked = "approval_checked"

// log is what is read once for all records of a document.
type log struct {
	c             coord.Coordinator
	reg           registry.Registry
	attempts      []coord.Attempt
	verifications []coord.Verification
	opt           Options
	// shown writes the keys of a record without -object-ids.
	shown verify.Shown
	// damaged are the errors of lists that could be read in part only.
	damaged []error
}

// partly takes the error of a list: one that was read in part is used as far
// as it goes, and remembered. Any other error ends the command.
func (l *log) partly(err error, what string) error {
	if errors.Is(err, coord.ErrDamaged) {
		l.damaged = append(l.damaged, fmt.Errorf("read the %s: %w", what, err))
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the %s: %w", what, err)
	}
	return nil
}

func (l *log) reload(ctx context.Context) (err error) {
	if l.reg, _, err = l.c.Load(ctx); err != nil {
		return fmt.Errorf("read the coordinator: %w", err)
	}
	return nil
}

func load(ctx context.Context, c coord.Coordinator, opt Options) (*log, error) {
	l := &log{c: c, opt: opt, shown: verify.Shown{Policy: opt.Policy}}
	if err := l.reload(ctx); err != nil {
		return nil, err
	}
	// Both lists are short records without a way to ask for one transaction,
	// so all are read: an attempt can have ended at any time after the
	// transaction began.
	var err error
	l.attempts, err = c.Attempts(ctx, time.Time{})
	if err = l.partly(err, "attempts"); err != nil {
		return nil, err
	}
	l.verifications, err = c.Verifications(ctx)
	if err = l.partly(err, "verifications"); err != nil {
		return nil, err
	}
	// A command that only reads makes no key (13.6). Without one the IDs
	// are left out.
	if secret, err := c.DigestKey(ctx); err == nil {
		l.shown.Secret = secret
	}
	return l, nil
}

// Read returns the record of the transaction with the given ID. The error is
// ErrNotFound if the coordinator has nothing under it: no transaction in the
// registry or the history, no event, no write, and no attempt or verification
// that names it.
func Read(ctx context.Context, c coord.Coordinator, id string, opt Options) (Document, error) {
	if id == "" {
		return Document{}, errors.New("the ID of the transaction is empty")
	}
	l, err := load(ctx, c, opt)
	if err != nil {
		return Document{}, err
	}
	r, found, err := l.record(ctx, id, nil)
	if err != nil {
		return Document{}, err
	}
	if !found {
		return Document{}, fmt.Errorf("this coordinator has nothing of a transaction %q: no transaction that holds something or has ended, "+
			"no event, no write, and no attempt.%s Check the ID, and that -coordinator or -dir names the coordinator that the apply used: %w", id, l.but(), ErrNotFound)
	}
	return Document{SchemaVersion: SchemaVersion, Transactions: []Record{r}, Damaged: l.damaged}, nil
}

// ReadPR returns the records of every transaction of a pull request that the
// coordinator knows, in the registry or in the history, the newest first.
func ReadPR(ctx context.Context, c coord.Coordinator, pr string, opt Options) (Document, error) {
	if pr == "" {
		return Document{}, errors.New("the pull request is empty")
	}
	l, err := load(ctx, c, opt)
	if err != nil {
		return Document{}, err
	}
	// All of the history: a pull request can have been applied at any time.
	past, err := c.Transactions(ctx, time.Time{})
	if err = l.partly(err, "history of the coordinator"); err != nil {
		return Document{}, err
	}
	// The registry is read again after the history: a transaction that was
	// reserved in between is in the history and was not in what was read
	// first, and would pass for one that the registry has forgotten.
	if err := l.reload(ctx); err != nil {
		return Document{}, err
	}
	began := map[string]time.Time{}
	kept := map[string]*registry.Tx{}
	for _, tx := range past {
		if tx.PRRef == pr {
			began[tx.ID], kept[tx.ID] = tx.CreatedAt, &tx
		}
	}
	for _, t := range l.reg.Tickets {
		if _, known := began[t.TxID]; t.PRRef == pr && !known {
			began[t.TxID] = t.Since
		}
	}
	for _, tx := range l.reg.Txs {
		if tx.PRRef == pr {
			began[tx.ID] = tx.CreatedAt
		}
	}
	if len(began) == 0 {
		return Document{}, fmt.Errorf("this coordinator knows no transaction of the pull request %q.%s Check how it is written, as -pr of the apply had it, "+
			"and that -coordinator or -dir names the coordinator that the apply used: %w", pr, l.but(), ErrNotFound)
	}
	doc := Document{SchemaVersion: SchemaVersion, Damaged: l.damaged}
	for id := range began {
		r, _, err := l.record(ctx, id, kept[id])
		if err != nil {
			return Document{}, err
		}
		doc.Transactions = append(doc.Transactions, r)
	}
	slices.SortFunc(doc.Transactions, func(a, b Record) int {
		return cmp.Or(began[b.ID].Compare(began[a.ID]), cmp.Compare(b.ID, a.ID))
	})
	return doc, nil
}

// record collects what there is under one ID, and reports whether there is
// anything. kept is the record of the history, if the caller has read it.
func (l *log) record(ctx context.Context, id string, kept *registry.Tx) (Record, bool, error) {
	r := Record{ID: id, Source: FromNothing, Events: []Event{}, Writes: []coord.Write{}, Attempts: []coord.Attempt{},
		Verifications: []coord.Verification{}, Notes: []Note{}}
	if tx, ok := l.reg.Find(id); ok {
		r.Source, r.Transaction = FromRegistry, transactionOf(tx)
	} else {
		if kept == nil {
			tx, err := l.c.Transaction(ctx, id)
			switch {
			case err == nil:
				kept = &tx
				// Reserved since the registry was read? See ReadPR.
				if err := l.reload(ctx); err != nil {
					return r, false, err
				}
			case !errors.Is(err, registry.ErrNotFound):
				return r, false, fmt.Errorf("read the history of the coordinator: %w", err)
			}
		}
		if tx, ok := l.reg.Find(id); ok {
			r.Source, r.Transaction = FromRegistry, transactionOf(tx)
		} else if kept != nil {
			r.Source, r.Transaction = FromHistory, transactionOf(*kept)
		}
	}
	for _, t := range l.reg.Tickets {
		if t.TxID == id {
			r.Ticket = &Ticket{PRRef: t.PRRef, Since: t.Since, Until: t.Until, Footprint: claimsOf(t.Claims)}
		}
	}
	journal, err := l.c.Journal(ctx, id)
	if err != nil {
		return r, false, fmt.Errorf("read the journal of transaction %s: %w", id, err)
	}
	for _, e := range journal {
		r.Events = append(r.Events, eventOf(e))
	}
	writes, err := l.c.Writes(ctx, id)
	if err != nil {
		return r, false, fmt.Errorf("read the writes of transaction %s: %w", id, err)
	}
	unshown := 0
	for _, w := range writes {
		// Only a keyed digest may stand for a value (13.10). Something else
		// in its place was not written by tfbraid, and is not printed.
		if coord.CheckWrites([]coord.Write{{Address: "a", Action: "update", RollbackClass: "lossy", BeforeDigest: w.BeforeDigest, AfterDigest: w.AfterDigest}}) != nil {
			unshown++
			continue
		}
		r.Writes = append(r.Writes, w)
	}
	for _, a := range l.attempts {
		if a.TxID != id {
			continue
		}
		if a.Queued < 0 || a.Planning < 0 || a.Applying < 0 || min(a.Replans, a.Claims, a.Writes) < 0 {
			unshown++
			continue
		}
		r.Attempts = append(r.Attempts, a)
	}
	for _, v := range l.verifications {
		if !slices.Contains(v.Transactions, id) {
			continue
		}
		if v.Seq < 0 || min(v.Checked, v.Drifted, v.Repaired, v.ConfigDifferences, v.Skipped, v.ByTransaction, v.ByOutside, v.ByUnknown) < 0 {
			unshown++
			continue
		}
		r.Verifications = append(r.Verifications, v)
	}
	r.Notes = l.notes(r, len(writes), unshown)
	found := r.Transaction != nil || r.Ticket != nil || len(r.Events)+len(writes)+len(r.Attempts)+len(r.Verifications)+unshown > 0
	if !l.opt.ObjectIDs {
		r.withhold(l.shown)
	}
	if !validText(reflect.ValueOf(r)) {
		r.Notes = append(r.Notes, Note{NoteInvalidUTF8, "A text of this record has bytes that are no UTF-8. In JSON each is written as U+FFFD; " +
			"the text form shows the bytes, as \\x and two digits."})
	}
	return r, found, nil
}

func transactionOf(tx registry.Tx) *Transaction {
	t := &Transaction{
		Kind: tx.Kind, Status: string(tx.Status), Actor: tx.Actor, PRRef: tx.PRRef, BaseSHA: tx.BaseSHA, HeadSHA: tx.HeadSHA,
		Reverts: tx.Reverts, PlanDigest: tx.PlanDigest, Engine: tx.Engine, Lineage: tx.Lineage, BaseSerial: tx.BaseSerial,
		SnapshotSeq: tx.SnapshotSeq, Epoch: tx.Epoch, CommittedSeq: tx.CommittedSeq, ReleasedSeq: tx.ReleasedSeq,
		CreatedAt: tx.CreatedAt, UpdatedAt: tx.UpdatedAt, Dirty: tx.Dirty, LandedSHA: tx.LandedSHA, Inputs: tx.Inputs,
		Footprint: claimsOf(tx.Claims),
	}
	if !tx.LeaseUntil.IsZero() {
		t.LeaseUntil = &tx.LeaseUntil
	}
	return t
}

func claimsOf(claims []footprint.Claim) []Claim {
	out := make([]Claim, 0, len(claims))
	for _, c := range claims {
		out = append(out, Claim{Key: string(c.Key), Mode: string(c.Mode), Changed: c.Changed, Reason: c.Reason})
	}
	return out
}

// The forms that the parts of an approval have.
var (
	commitForm = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	planForm   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	keyedForm  = regexp.MustCompile(`^(hmac-sha256:[0-9a-f]{64})?$`)
)

// eventOf decodes what is known to be more than a text. An event of a type
// that this version does not know, and a value that is not an approval with
// every field in its form, stay as they are stored.
func eventOf(e coord.Numbered) Event {
	out := Event{Numbered: e}
	var a Approval
	if e.Type == eventApprovalChecked && json.Unmarshal([]byte(e.IDValue), &a) == nil &&
		a.Epoch >= 1 && (a.By == "digest" || a.By == "auto-approve") &&
		commitForm.MatchString(a.Base) && commitForm.MatchString(a.Head) && commitForm.MatchString(a.Tree) &&
		planForm.MatchString(a.PlanDigest) && keyedForm.MatchString(a.Fetched) {
		out.Approval = &a
	}
	return out
}

// but says, after "nothing was found", that not everything could be read.
func (l *log) but() string {
	if len(l.damaged) == 0 {
		return ""
	}
	return " Some stored records could not be read, so this is not certain: " + errors.Join(l.damaged...).Error() + "."
}

// changedSomething reports whether a run says that it changed something.
func changedSomething(a coord.Attempt) bool {
	return a.Outcome == coord.AttemptCommitted || a.Outcome == coord.AttemptPartial || a.Outcome == coord.AttemptNeedsAttention
}

// gap reports whether the numbers of a journal leave one out. tfbraid counts
// them from 1 without a gap (13.3).
func gap(events []Event) bool {
	var next int64 = 1
	for _, e := range events {
		if e.N == 0 {
			continue // an object that tfbraid did not name
		}
		if e.N != next {
			return true
		}
		next++
	}
	return false
}

// notes says what a record lacks. written is how many writes are stored,
// unshown how many stored records of this ID are not in a form to be shown.
func (l *log) notes(r Record, written, unshown int) []Note {
	notes := []Note{}
	note := func(code, message string) { notes = append(notes, Note{Code: code, Message: message}) }
	ran := slices.ContainsFunc(r.Attempts, changedSomething)
	switch {
	case r.Source == FromHistory:
		note(NoteForgotten, "The registry no longer has this transaction: it forgets a transaction that holds nothing a day after it ended. "+
			"The last record of the history is shown, with what is left of the journal and the writes. That record is read without the lease, "+
			"the inputs, the mark of an earlier attempt, and the commit that the landing recorded: SQLite does not keep these, and object storage "+
			"has them in the object tx/<id>/record.json.")
	case r.Source == FromNothing && (len(r.Events)+written+len(r.Verifications) > 0 || ran):
		note(NoteNoRecord, "Neither the registry nor the history has a record of this transaction, which was reserved or applied: tfbraid never deletes "+
			"a record, so it was removed, as a lifecycle rule on tx/ does. What is left under the ID is shown. A coordinator in object storage "+
			"shows no writes then: the record says which list of them counts.")
	case r.Source == FromNothing && r.Ticket == nil && len(r.Attempts) > 0:
		note(NoteNeverReserved, "Only runs name this ID, and none of the runs listed applied anything. That is what a run leaves that got no "+
			"reservation: the registry never knew its ID. Records that were removed from the store are not listed.")
	}
	if t := r.Ticket; t != nil {
		switch {
		case l.opt.Now.After(t.Until):
			note(NoteTicketExpired, "The time of this place in the queue is over: the run stopped renewing it, and the next reservation drops it. Nothing waits under it.")
		case r.Source != FromRegistry:
			note(NoteWaiting, "A run waits in the queue under this ID. It holds nothing and has applied nothing.")
		}
	}
	if tx, ok := l.reg.Find(r.ID); ok && !tx.LeaseUntil.IsZero() && l.opt.Now.After(tx.LeaseUntil) {
		next := "The next command that reserves takes it as QUARANTINED, which keeps its footprint and which \"tfbraid recover\" resolves."
		switch {
		case tx.Status == registry.Reserved && tx.Dirty:
			next = "The next command that reserves takes this retry as given up: the transaction is PARTIAL again and keeps its footprint."
		case tx.Status == registry.Reserved:
			next = "The next command that reserves takes it as given up: ABORTED, and its footprint is free. Nothing was applied."
		}
		note(NoteLeaseOver, "The lease of this transaction has run out: its process fell silent. The status is as it is stored. "+next)
	}
	// A transaction stores its writes and opens its journal before it is
	// APPLYING. A repair of reconcile that only read resources again has
	// neither, so nothing is expected of a repair that has neither.
	// Who ran recover says nothing about what a transaction did.
	journalled := slices.ContainsFunc(r.Events, func(e Event) bool { return !coord.Asked(e.Type) })
	if t := r.Transaction; t != nil && t.Status != string(registry.Reserved) && t.Status != string(registry.Aborted) &&
		(t.Kind != "repair" || journalled || written > 0) {
		if !journalled {
			note(NoteIncomplete, "No journal is under this ID, which a transaction with this status has as a rule: it may have been removed from the store.")
		}
		if written == 0 {
			note(NoteIncomplete, "No record of writes is under this ID, which a transaction with this status has as a rule: it may have been removed from the store.")
		}
	}
	if gap(r.Events) {
		note(NoteIncomplete, "The numbers of the journal leave some out: events were removed from the store.")
	}
	if unshown > 0 {
		note(NoteUnreadable, "Some stored writes, attempts, or verifications of this ID are not in the form that tfbraid writes, and are not shown: look at them in the store.")
	}
	if len(l.damaged) > 0 {
		note(NoteUnreadable, "Some stored records could not be read. A list here may lack an entry, also one of this transaction; standard error names them.")
	}
	return notes
}
