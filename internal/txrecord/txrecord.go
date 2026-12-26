// Package txrecord reads everything that a coordinator has about one
// transaction and writes it as JSON and as text: what `tfbraid show` prints
// (DESIGN.md 13.11). It only reads, and decides nothing.
//
// A coordinator holds no value of an attribute (13.3), so none can get out
// here. It does hold names that a change chose: addresses with their instance
// keys, pull requests, actors, paths. The text form writes every line through
// package logline, so that no name can end its line or begin another.
package txrecord

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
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
	// Notes say what is not there, and why.
	Notes []Note `json:"notes"`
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
	// These four are in the registry only: the history does not keep them.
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
	Fetched    string `json:"fetched,omitempty"`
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
	// NoteNeverReserved: only attempts name the ID.
	NoteNeverReserved = "NEVER_RESERVED"
	// NoteWaiting: a run waits under the ID and holds nothing.
	NoteWaiting = "WAITING"
	// NoteLeaseOver: the lease of the transaction has run out.
	NoteLeaseOver = "LEASE_OVER"
)

const eventApprovalChecked = "approval_checked"

// log is what is read once for all records of a document.
type log struct {
	c             coord.Coordinator
	reg           registry.Registry
	attempts      []coord.Attempt
	verifications []coord.Verification
	now           time.Time
}

func load(ctx context.Context, c coord.Coordinator, now time.Time) (*log, error) {
	l := &log{c: c, now: now}
	var err error
	if l.reg, _, err = c.Load(ctx); err != nil {
		return nil, fmt.Errorf("read the coordinator: %w", err)
	}
	// Both lists are short records without a way to ask for one transaction,
	// so all are read: an attempt can have ended at any time after the
	// transaction began.
	if l.attempts, err = c.Attempts(ctx, time.Time{}); err != nil {
		return nil, fmt.Errorf("read the attempts: %w", err)
	}
	if l.verifications, err = c.Verifications(ctx); err != nil {
		return nil, fmt.Errorf("read the verifications: %w", err)
	}
	return l, nil
}

// Read returns the record of the transaction with the given ID. The error is
// ErrNotFound if the coordinator has nothing under it: no transaction in the
// registry or the history, no event, no write, and no attempt or verification
// that names it.
func Read(ctx context.Context, c coord.Coordinator, id string, now time.Time) (Document, error) {
	if id == "" {
		return Document{}, errors.New("the ID of the transaction is empty")
	}
	l, err := load(ctx, c, now)
	if err != nil {
		return Document{}, err
	}
	r, found, err := l.record(ctx, id, nil)
	if err != nil {
		return Document{}, err
	}
	if !found {
		return Document{}, fmt.Errorf("this coordinator has nothing of a transaction %q: no transaction that holds something or has ended, "+
			"no event, no write, and no attempt. Check the ID, and that -coordinator or -dir names the coordinator that the apply used: %w", id, ErrNotFound)
	}
	return Document{SchemaVersion: SchemaVersion, Transactions: []Record{r}}, nil
}

// ReadPR returns the records of every transaction of a pull request that the
// coordinator knows, in the registry or in the history, the newest first.
func ReadPR(ctx context.Context, c coord.Coordinator, pr string, now time.Time) (Document, error) {
	if pr == "" {
		return Document{}, errors.New("the pull request is empty")
	}
	l, err := load(ctx, c, now)
	if err != nil {
		return Document{}, err
	}
	// All of the history: a pull request can have been applied at any time.
	past, err := c.Transactions(ctx, time.Time{})
	if err != nil {
		return Document{}, fmt.Errorf("read the history of the coordinator: %w", err)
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
		return Document{}, fmt.Errorf("this coordinator knows no transaction of the pull request %q. Check how it is written, as -pr of the apply had it, "+
			"and that -coordinator or -dir names the coordinator that the apply used: %w", pr, ErrNotFound)
	}
	doc := Document{SchemaVersion: SchemaVersion}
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
			case !errors.Is(err, registry.ErrNotFound):
				return r, false, fmt.Errorf("read the history of the coordinator: %w", err)
			}
		}
		if kept != nil {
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
	r.Writes = append(r.Writes, writes...)
	for _, a := range l.attempts {
		if a.TxID == id {
			r.Attempts = append(r.Attempts, a)
		}
	}
	for _, v := range l.verifications {
		if slices.Contains(v.Transactions, id) {
			r.Verifications = append(r.Verifications, v)
		}
	}
	r.Notes = l.notes(r)
	found := r.Transaction != nil || r.Ticket != nil || len(r.Events)+len(r.Writes)+len(r.Attempts)+len(r.Verifications) > 0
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

// eventOf decodes what is known to be more than a text. An event of a type
// that this version does not know, and a value that is not what it expects,
// stay as they are stored.
func eventOf(e coord.Numbered) Event {
	out := Event{Numbered: e}
	if e.Type == eventApprovalChecked {
		var a Approval
		if json.Unmarshal([]byte(e.IDValue), &a) == nil && a.By != "" {
			out.Approval = &a
		}
	}
	return out
}

// notes says what a record lacks. The registry forgets a transaction that
// holds nothing a day after it ended (DESIGN.md 13.2, "Forgetting"); the
// history keeps its last record, and nothing deletes events or writes.
func (l *log) notes(r Record) []Note {
	notes := []Note{}
	note := func(code, message string) { notes = append(notes, Note{Code: code, Message: message}) }
	switch {
	case r.Source == FromHistory:
		note(NoteForgotten, "The registry no longer has this transaction: it forgets a transaction that holds nothing a day after it ended. "+
			"What is left is shown: the last record of the transaction in the history, its journal, and its writes. "+
			"The history does not keep the inputs, the lease, and the commit that a landing recorded.")
	case r.Source == FromNothing && len(r.Events)+len(r.Writes)+len(r.Verifications) > 0:
		note(NoteNoRecord, "Neither the registry nor the history has a record of this transaction, which tfbraid never deletes: somebody removed it. "+
			"What is left under its ID is shown. A coordinator in object storage shows no writes then: the record says which list of them counts.")
	case r.Source == FromNothing && r.Ticket == nil && len(r.Attempts) > 0:
		note(NoteNeverReserved, "No transaction was ever reserved under this ID: the runs that are listed asked for a reservation and got none, "+
			"or were refused before they asked. Nothing was applied under it.")
	}
	if r.Ticket != nil && r.Source != FromRegistry {
		note(NoteWaiting, "A run waits in the queue under this ID. It holds nothing and has applied nothing.")
	}
	if tx, ok := l.reg.Find(r.ID); ok && !tx.LeaseUntil.IsZero() && l.now.After(tx.LeaseUntil) {
		note(NoteLeaseOver, "The lease of this transaction has run out: its process fell silent. The status is as it is stored. "+
			"The next command that reserves takes a transaction that is RESERVED as given up, and any other as QUARANTINED, which \"tfbraid recover\" resolves.")
	}
	return notes
}
