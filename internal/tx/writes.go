package tx

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/state"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// This file keeps the record of what a transaction writes (DESIGN.md 13.3):
// before the apply, each address with a digest of what the state has there,
// and after it, a digest of what the apply left and how it went.

// planned returns the records for the writes of a plan. before holds the
// digests of the snapshot. earlier are the records of the same transaction if
// this is a retry: an address keeps the before-digest that the first attempt
// found, because that is what was there before the transaction, and an address
// that this plan no longer changes keeps its whole record. What an earlier
// attempt says about an address that is planned again is dropped, since this
// attempt is about to change it. The policy gives the rollback classes.
//
// One thing of an earlier attempt stays: its rollback class, where it is the
// stricter one and that attempt did not leave the address alone (untouched).
// The class says what undoing the transaction costs at
// the address, and that is the cost of undoing everything that it did there.
// An attempt that moved an object to the address with a moved block is the
// case: the retry finds the object there and plans a plain change of it,
// which can be undone, while the rollback still destroys the object there and
// creates another under the old address (DESIGN.md 13.8).
func planned(policy *verify.Policy, earlier []coord.Write, writes []discover.Write, before map[string]string) []coord.Write {
	var out []coord.Write
	for _, w := range writes {
		if slices.ContainsFunc(out, func(r coord.Write) bool { return r.Address == w.Address }) {
			// An address has one record. With a deposed object beside the
			// current one, the current one comes first and names the action;
			// the digests cover both.
			continue
		}
		r := coord.Write{
			Address: w.Address, Action: w.Action, BeforeDigest: before[w.Address],
			ChangedPaths: w.Changed, RollbackClass: rollbackClass(policy, w),
		}
		if i := slices.IndexFunc(earlier, func(e coord.Write) bool { return e.Address == w.Address }); i >= 0 {
			r.BeforeDigest = earlier[i].BeforeDigest
			if !untouched(earlier[i]) {
				r.RollbackClass = stricter(earlier[i].RollbackClass, r.RollbackClass)
			}
		}
		out = append(out, r)
	}
	for _, e := range earlier {
		if !slices.ContainsFunc(out, func(r coord.Write) bool { return r.Address == e.Address }) {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b coord.Write) int { return strings.Compare(a.Address, b.Address) })
	return out
}

// stricter returns the one of two rollback classes that asks for more:
// irreversible before any class that is a loss, and that before reversible.
// A class that this version does not know is a loss (lossOf). Of two that
// ask for the same, it is the later one.
func stricter(earlier, later string) string {
	rank := func(class string) int {
		switch verify.Class(class) {
		case verify.Irreversible:
			return 2
		case verify.Reversible:
			return 0
		}
		return 1
	}
	if rank(earlier) > rank(later) {
		return earlier
	}
	return later
}

// progress is what the events of an apply say about one address.
type progress struct{ started, ended, errored int }

func (p progress) with(event string) progress {
	switch event {
	case "apply_start":
		p.started++
	case "apply_complete":
		p.ended++
	case "apply_errored":
		p.ended++
		p.errored++
	}
	return p
}

// rest is what is known to be left of the plan at one address.
type rest int

const (
	// restUnknown: nobody has looked since the apply stopped.
	restUnknown rest = iota
	// restNone: the engine applied the whole plan, or a new plan of the address
	// changes nothing.
	restNone
	// restSome: the real object was read again, and a new plan still changes
	// it.
	restSome
)

// outcome says how the apply of one address went. left: what is known to be
// left of the plan there. changed: the objects at the address are not those
// from before.
//
// An apply knows the events that it saw, and whether the engine succeeded.
// Recover knows the journal, which has the events of every attempt, and what
// a plan says once the real objects have been read again; what it leaves to a
// person is in doubt whatever this says.
//
// seenOutcome is the outcome as an apply records it. If the output of its
// engine was cut, the events that it saw may not be all: an address without a
// start may have begun, and is in doubt.
func seenOutcome(action string, p progress, left rest, changed, cut bool) string {
	if o := outcome(action, p, left, changed); !cut || o != "not_started" {
		return o
	}
	return "in_doubt"
}

func outcome(action string, p progress, left rest, changed bool) string {
	switch {
	case left == restNone:
		return "applied"
	case p.errored > 0:
		return "failed"
	case p.started > p.ended && left == restSome:
		// It began, no end was seen, and what there is now was read: it is not
		// what was planned. The state has what happened.
		return "failed"
	case p.started > p.ended:
		// It began and no end was seen: nobody knows what there is.
		return "in_doubt"
	case p.started == 0 && (left == restSome || !changed):
		return "not_started"
	case action == "replace" && p.ended < 2:
		// Only one half of the replacement ran. The state has what happened.
		return "failed"
	}
	// An end without an error, or, for what the engine reports no events of,
	// such as taking an object out of the state, a state that shows it.
	return "applied"
}

// recovered completes the records of a transaction with what recover found.
// events is the journal, after has the digests of the state that recover
// committed, left says what a plan of that state still changes, and doubt
// names what recover leaves to a person. The digests from before the
// transaction stay.
//
// found has the creates without a recorded end that recover looked for, and
// whether their object exists. That stands in for what the journal lacks: an
// object that exists is a create that began and ended, and one that does not
// means that the create never began. The journal may lack the start as well
// (unjournalled), so the counts are only moved as far as they go. A creation
// that the state settles (settledByState) is among them, as found: the state
// has its object. The destroy of a replacement counts as the journal has it,
// so a replacement without the end of its destroy is recorded as one half of
// a replacement unless a plan has nothing left to do there.
//
// The journal can lack events, and what an earlier record says of an address
// is then more than the journal knows. So an outcome that is on record as
// "applied", "failed", or "in_doubt" is never replaced by "not_started",
// except where recover looked and found that there is no object. Nor is a
// creation that is on record as "in_doubt" replaced by "failed" where nothing
// looked and the journal does not have the end of the creation with its ID:
// only the object ends that doubt, found or named. An update or a delete in
// doubt is read again, and "failed" is then what was read. The state
// can know more than the journal, too: an object at an address where there
// was none before the transaction is a create that ended, whether the
// journal has its end or not.
func recovered(records []coord.Write, events []coord.Event, after map[string]string, left map[string]rest, doubt []string, found map[string]bool) []coord.Write {
	seen := map[string]progress{}
	for _, e := range events {
		seen[e.Address] = seen[e.Address].with(e.Type)
	}
	for address, exists := range found {
		p := seen[address]
		switch {
		case exists:
			p.ended++
			p.started = max(p.started, p.ended)
		case p.started > p.ended:
			p.started--
		}
		seen[address] = p
	}
	said := journal(events)
	out := slices.Clone(records)
	for i, r := range out {
		p := seen[r.Address]
		if r.Action == "create" && r.BeforeDigest == "" && after[r.Address] != "" && p.ended == 0 {
			p.started, p.ended = max(p.started, 1), 1
		}
		out[i].AfterDigest = after[r.Address]
		out[i].Outcome = outcome(r.Action, p, left[r.Address], after[r.Address] != r.BeforeDigest)
		_, looked := found[r.Address]
		if out[i].Outcome == "not_started" && !looked && slices.Contains([]string{"applied", "failed", "in_doubt"}, r.Outcome) {
			out[i].Outcome = r.Outcome
		}
		creates, ended := r.Action == "create" || r.Action == "replace", said[r.Address].created && !said[r.Address].doubt
		if out[i].Outcome == "failed" && r.Outcome == "in_doubt" && creates && !looked && !ended {
			// "failed" says that the state has what happened. For a creation
			// that is on record as in doubt it has not, unless the journal
			// has its end with the ID of the object: the object may exist,
			// and nothing has looked. That is the case with the state that
			// the apply kept, which has what the engine knew and no more.
			out[i].Outcome = "in_doubt"
		}
		if slices.Contains(doubt, r.Address) {
			// The real object may exist without the state knowing it.
			out[i].Outcome = "in_doubt"
		}
	}
	return out
}

// released completes the records of a transaction that a person releases.
// Nothing is looked at then, so what has no outcome yet stays unknown: it is
// in doubt, with the digests that it has.
func released(records []coord.Write) (out []coord.Write, changed bool) {
	out = slices.Clone(records)
	for i, r := range out {
		if r.Outcome == "" {
			out[i].Outcome, changed = "in_doubt", true
		}
	}
	return out, changed
}

func addresses(writes []discover.Write) []string {
	var out []string
	for _, w := range writes {
		out = append(out, w.Address)
	}
	return out
}

// recordPlanned stores what p is about to write, and returns the records.
// Until this has succeeded nothing may be applied: the before-digests are
// what a rollback is checked against (DESIGN.md 13.8), and after a crash only
// the log has them.
//
// private are the digests of the same addresses in the private state as it is
// now, before the apply. They differ from the before-digests where planning
// read an object again (DESIGN.md 13.1 step 5), and they are what tells
// afterwards whether the apply changed anything. For an object that the plan
// moves, they say that its new address had nothing; what the object was is
// stored on p (movedPrivate), by the digest that it keeps under the new
// address.
//
// before are the digests of the snapshot of this attempt. For a retry they
// are not the before-digests of the records, which are from before the first
// attempt: the journal of the attempt keeps them (attemptJournal.begin), with
// the digests of the objects that the plan moves, which are stored on p
// (plannedBefore).
func (opt ApplyOptions) recordPlanned(ctx context.Context, key []byte, id string, epoch int64, p *prepared) (records []coord.Write, private, before map[string]string, err error) {
	earlier, err := opt.Coordinator.Writes(ctx, id)
	if err != nil {
		return nil, nil, nil, err
	}
	// With the addresses that a move leaves: what the state had there tells
	// what a moved object was (movedBefore). They get no record.
	written := p.found.Touched()
	if before, err = state.Digests(p.snapshot, key, written); err != nil {
		return nil, nil, nil, err
	}
	ours, err := readState(p.head.Path, p.headState)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, err
	}
	p.private = ours
	if private, err = state.Digests(ours, key, written); err != nil {
		return nil, nil, nil, err
	}
	if p.movedObjects, err = movedObjects(p.snapshot, key, p.found.Moves); err != nil {
		return nil, nil, nil, err
	}
	if p.movedPrivate, err = movedObjects(ours, key, p.found.Moves); err != nil {
		return nil, nil, nil, err
	}
	records = planned(p.policy, earlier, p.found.Writes, before)
	return records, private, before, opt.Coordinator.RecordWrites(ctx, id, epoch, records)
}

// creations follows the creations of an engine, and the creations of its
// replacements, by the events that its apply saw.
type creations struct {
	// open began and have no end; ended have an end without an error, which
	// tells the ID of the object if the engine knows one; failed have an
	// error.
	open, failed map[string]bool
	ended        map[string]engine.ApplyEvent
	// running are the addresses at which a change of any kind began and has
	// no end: a creation, an update, or a delete.
	running map[string]int
	// lostState: the engine could not write its state, and there is none
	// that has all it knew (engineState.lost).
	lostState bool
	// late are those of failed whose error was read after the engine had been
	// told to stop, and marked those of them at whose address the state had a
	// marked object before the apply (foundMarked).
	late, marked map[string]bool
}

// foundMarked notes at which of the late creations the private state had a
// marked object before the apply, under the address or under the one that the
// plan moves the object from: a mark says nothing about the creation there.
func (c *creations) foundMarked(private []byte, moves []discover.Move) error {
	c.marked = map[string]bool{}
	for address := range c.failed {
		at := []string{address}
		for _, m := range moves {
			if m.To == address {
				at = append(at, m.From)
			}
		}
		for _, a := range at {
			marked, err := state.Tainted(private, a)
			if err != nil {
				return err
			}
			c.marked[address] = c.marked[address] || marked
		}
	}
	return nil
}

func (c *creations) note(e engine.ApplyEvent) {
	if c.open == nil {
		c.open, c.failed, c.late, c.ended, c.running = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]engine.ApplyEvent{}, map[string]int{}
	}
	switch e.Type {
	case "apply_start":
		c.running[e.Address]++
	case "apply_complete", "apply_errored":
		if c.running[e.Address]--; c.running[e.Address] <= 0 {
			delete(c.running, e.Address)
		}
	}
	switch {
	case e.Action != "create":
	case e.Type == "apply_start":
		c.open[e.Address] = true
		delete(c.ended, e.Address)
		delete(c.failed, e.Address)
		delete(c.late, e.Address)
	case e.Type == "apply_complete":
		delete(c.open, e.Address)
		c.ended[e.Address] = e
	case e.Type == "apply_errored":
		delete(c.open, e.Address)
		c.failed[e.Address] = true
		if e.Interrupted {
			c.late[e.Address] = true
		}
	}
}

// unknownTo returns the addresses at which the state of an engine that ended
// with applyErr does not say what its creations left (DESIGN.md 13.7, "An
// engine that ends without an end"). ours is that state, and before has the
// digests of what it had at each address before the apply.
//
//   - A creation that began and has no end. The engine was killed in it, and
//     its state has nothing there, or the object that was to be replaced, set
//     aside for a new one that it does not have.
//   - A creation that ended, and whose object the state does not have. An
//     engine writes its state to disk now and then and when it ends; one that
//     is killed leaves the file as it last wrote it, which can be from before
//     an object that it had reported as created. The state has the object if
//     the attribute that the engine named it by has the value that the engine
//     told. Where the engine told none, or the state does not have that
//     attribute as a string of its own, as for a name in the tags, an object
//     at an address that had none before is the new one, and one at an
//     address that had an object before says nothing: that counts as not
//     having it, which is the safe side and leaves the apply to recover.
//   - A creation that failed, if the engine did not end by itself (stopped).
//     An error is an end, and the state of an engine that ended by itself has
//     what the creation left: nothing, or an object that is marked. One that
//     was stopped can have a file from before that. For a retry that replaces
//     the marked object of an earlier attempt, the file then still has that
//     object, marked, and recover would take it for what this creation left
//     (ownMark), with the new object in no state.
//   - A creation that failed because the provider did not answer, however the
//     engine ended (engine.Unanswered): its process was killed, or the
//     request was taken back. The provider may have made the object, and the
//     engine knows nothing of it. A creation that failed beside it with an
//     error of the provider is none of these.
//   - A creation that failed after the engine had been told to stop, once is
//     enough, and whose object the state does not have. The engine tells its
//     providers to stop as well, and a provider may then drop a request that
//     it has sent, and report that with an error like any other. The object
//     is in the state if there is one at an address that had none, or a
//     marked one at an address that had one without a mark. If only the
//     errors of the engine show that it was told to stop (engine.Error,
//     Halted), nothing says when, and every creation that failed counts.
//
// An engine that ended without an error has written everything, and so has
// one that failed by itself: the first list is empty then, and the second
// has at most a replacement that the engine did not name, at an address
// where one object says nothing (above).
//
// At these addresses the apply commits nothing, and records the write as in
// doubt, whatever events it saw. What the file has there is not what is real,
// and for a replacement it can be another content than before the attempt
// with no new object in it, which recover would take for the new object
// (settledByState). The state keeps what it had, as after a process that
// died, and recover finds each creation as it finds one of such a process: by
// the ID in the journal, by its natural key, or not at all.
func (c creations) unknownTo(ours []byte, before map[string]string, applyErr error) ([]string, error) {
	if applyErr == nil {
		return nil, nil
	}
	out := slices.Collect(maps.Keys(c.open))
	in, err := state.Addresses(ours)
	if err != nil {
		return nil, err
	}
	for address, e := range c.ended {
		id, named, err := state.Attribute(ours, address, e.IDKey)
		if err != nil {
			return nil, err
		}
		has := slices.Contains(in, address) && before[address] == ""
		if e.IDValue != "" && named {
			has = id == e.IDValue
		}
		if !has {
			out = append(out, address)
		}
	}
	if len(c.stopped(applyErr)) > 0 || len(out) > 0 {
		out = slices.AppendSeq(out, maps.Keys(c.failed))
	}
	unanswered, all := engine.Unanswered(applyErr)
	for address := range c.failed {
		if all || slices.Contains(unanswered, address) {
			out = append(out, address)
		}
	}
	var failed *engine.Error
	halted := errors.As(applyErr, &failed) && failed.Halted
	for address := range c.failed {
		if !halted && !c.late[address] {
			continue
		}
		has := slices.Contains(in, address)
		if before[address] != "" {
			now, err := state.Tainted(ours, address)
			if err != nil {
				return nil, err
			}
			has = now && !c.marked[address]
		}
		if !has {
			out = append(out, address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// stopped says what shows that the engine of an apply that ended with
// applyErr did not end by itself: it was killed, or what it printed was not
// read to its end. It returns nothing for an engine that ended by itself. The
// words are for the log of the run, and name addresses, which a report may
// not (DESIGN.md 13.10). Every witness counts, because none is there in
// every case:
//
//   - a change of any kind that began and has no end, a creation, an update,
//     or a delete: an engine that ends by itself ends what it began;
//   - an output that was cut, or a process that a signal ended, or an engine
//     that failed without saying why (engine.EndedByItself). The last is the
//     only one that shows an engine which was killed with nothing under way,
//     after the last end that it reported, when it ran behind a wrapper or
//     on a system that does not tell how a process ended. The same function
//     tells an engine that was interrupted until it gave up;
//   - a state that the engine could not write, with nothing that has all of
//     it (lostState).
//
// An engine that was killed after it had said why it failed, and so after it
// had written its state, shows none of them unless its own process took the
// signal. Its state is the one of an engine that ended.
func (c creations) stopped(applyErr error) (why []string) {
	if applyErr == nil {
		return nil
	}
	if len(c.running) > 0 {
		why = append(why, "it reported no end of what it began at "+strings.Join(slices.Sorted(maps.Keys(c.running)), ", "))
	}
	if how := engine.Stopped(applyErr); how != "" {
		why = append(why, how)
	}
	if c.lostState {
		why = append(why, "it could not write its state, and left no other file that has all of it")
	}
	return why
}

// without returns the addresses that are not among those to leave out.
func without(addresses, out []string) []string {
	return slices.DeleteFunc(slices.Clone(addresses), func(a string) bool { return slices.Contains(out, a) })
}

// recordOutcomes completes the records when the apply has ended, from the
// private state and the events that were seen, and returns the addresses of
// this attempt whose write it records as in doubt. The apply is done whatever
// happens here, so a failure is only a warning: the records then keep their
// before-digests and have no outcome. That is also how it ends for a process
// that lost the transaction: the epoch shuts it out, and recover records.
//
// ours is the state that the engine left (leftState), or readErr says why it
// could not be read.
//
// cut: the output of the engine was not read to its end, so seen may lack
// events. An address without a start is then in doubt and not "not started":
// it may have begun, and recover keeps what is recorded here.
//
// open are the addresses at which the apply committed nothing
// (creations.unknownTo), and before has the digests of its snapshot. There
// the state has what it had, and the record says that and no more: the write
// is in doubt, whatever events were seen. An end that the apply saw is no
// reason to call it applied. The state does not have the object, the journal
// can lack the events, and recover reads "applied, and the state has what
// the record says was left" as settled (unjournalled): the record would take
// away a doubt that the death of the same process leaves.
func (opt ApplyOptions) recordOutcomes(ctx context.Context, key []byte, id string, epoch int64, p *prepared, records []coord.Write, ours []byte, readErr error, private map[string]string, seen map[string]progress, succeeded, cut bool, open []string, before map[string]string) (doubt []string) {
	written := addresses(p.found.Writes)
	left := restUnknown
	if succeeded {
		left = restNone
	}
	err := func() error {
		if readErr != nil {
			return readErr
		}
		after, err := state.Digests(ours, key, written)
		if err != nil {
			return err
		}
		objects, err := state.ObjectDigests(ours, key, written)
		if err != nil {
			return err
		}
		for i, r := range records {
			if !slices.Contains(written, r.Address) {
				continue // of an earlier attempt, and not touched by this one
			}
			unmade := slices.Contains(p.unmade, r.Address) // the state has what it had
			records[i].Outcome = seenOutcome(r.Action, seen[r.Address], left, !unmade && p.changedAt(r.Address, private, after, objects), cut)
			if unmade {
				after[r.Address] = before[r.Address]
			}
			if records[i].AfterDigest = after[r.Address]; slices.Contains(open, r.Address) {
				records[i].Outcome, records[i].AfterDigest = "in_doubt", before[r.Address]
			}
			if records[i].Outcome == "in_doubt" {
				doubt = append(doubt, r.Address)
			}
		}
		return opt.Coordinator.RecordWrites(ctx, id, epoch, records)
	}()
	if err != nil {
		opt.logf("warning: could not record how the writes of transaction %s went: %v", id, err)
	}
	if doubt == nil && !succeeded {
		// The state of the engine could not be read: what the events say
		// alone. Whether a write changed anything does not make it in doubt.
		for _, r := range records {
			if slices.Contains(written, r.Address) && seenOutcome(r.Action, seen[r.Address], left, true, cut) == "in_doubt" {
				doubt = append(doubt, r.Address)
			}
		}
	}
	return doubt
}

// giveUp ends a reservation under which nothing was done, so that nobody has
// to wait for its lease to run out. A retry goes back to PARTIAL.
func (h *holder) giveUp() {
	reg, err := h.opt.update(h.id, func(reg registry.Registry) (registry.Registry, error) {
		to := registry.Aborted
		if tx, _ := reg.Find(h.id); tx.Dirty {
			to = registry.Partial
		}
		return registry.Advance(reg, h.id, h.epoch, to, h.opt.now(), h.opt.Registry)
	})
	if err != nil {
		h.opt.logf("warning: could not give up the reservation of %s; it ends with its lease: %v", h.id, err)
		return
	}
	if tx, ok := reg.Find(h.id); ok {
		h.status = tx.Status
	}
}
