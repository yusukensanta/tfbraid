package tx

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// RecoverOptions says which transaction to recover.
type RecoverOptions struct {
	// Dir is the initialized root module. The commits of the transaction must
	// be in its repository.
	Dir         string
	Engine      string
	Coordinator coord.Coordinator
	TxID        string
	// Base names the commit of the base branch. It is needed where the state
	// was moved to another backend since the transaction was applied: the
	// work tree must then have the backend of that commit.
	Base string
	// Show only reports what the journal knows.
	Show bool
	// Release ends the transaction and frees its footprint without looking at
	// anything. It is for a person who has made sure that the state matches
	// the real resources. The log then says of every write whose end nobody
	// recorded that it is in doubt.
	Release bool
	// Actor is who runs this, for the journal: with Show nothing is written.
	// The zero value, which the command never gives, is recorded as
	// system:unknown.
	Actor registry.Actor
	Now   func() time.Time
	Log   io.Writer
	// Inputs are the inputs outside git to plan with (PlanOptions.Inputs).
	// Without any, and with DefaultInputs (PlanOptions.DefaultInputs), those
	// that the transaction recorded are used.
	Inputs        []string
	DefaultInputs bool
	// State is the file in which the apply of the transaction kept its state
	// when the backend refused it (ApplyOptions.KeepState). What the
	// transaction wrote is then taken from the file, and not read again from
	// the real resources.
	State string
}

// journalled is what the journal says about one address.
type journalled struct {
	started bool
	// A create that ended tells the ID of the new object.
	idKey, id string
	// created: the last create has an end without an error, so its object
	// exists, whether the end tells an ID or not.
	created bool
	// doubt: a create began and no end is recorded, so an object may exist that
	// nothing knows the ID of.
	doubt bool
	// errored: the create was reported as failed. The engine then keeps the
	// object, if there is one, in its state and marks it.
	errored bool
	// unseen: the journal has no event of the create, and the rest stands in
	// for what it lacks (unjournalled). It says, for a report, why the object
	// may exist all the same.
	unseen string
	// settled: the journal has no end of the create, and the state settles it
	// (journalAndState): it has an object where it had none before the
	// transaction, or another object than before at the address of a
	// replacement. That object is the new one, and nothing is in doubt.
	settled bool
}

// journal reads the events of an apply. A replacement shows as a delete and a
// create of the same address, in either order.
func journal(events []coord.Event) map[string]journalled {
	out := map[string]journalled{}
	for _, e := range events {
		j := out[e.Address]
		switch {
		case e.Type == "apply_start":
			j.started = true
			if e.Action == "create" {
				j.doubt, j.errored, j.created = true, false, false
			}
		case e.Type == "apply_complete" && e.Action == "create":
			j.idKey, j.id, j.doubt, j.created = e.IDKey, e.IDValue, e.IDValue == "", true
		case e.Type == "apply_errored" && e.Action == "create":
			// It can leave an object behind, too. Its ID is only in the state
			// of the process that applied.
			j.errored = true
		case !strings.HasPrefix(e.Type, "apply_"):
			// What the journal says about itself, and what an attempt said
			// that it was about to write: no action of the engine.
			continue
		}
		out[e.Address] = j
	}
	return out
}

// lastAttempt returns the events of the last attempt of a transaction, and
// whether its journal is known to be complete (DESIGN.md 13.7).
//
// An attempt opens its journal with journal_begun before its engine starts,
// and nothing is applied if that event is not stored. So the last such event
// is of the last attempt that can have changed anything, and what follows it
// is the journal of that attempt. It is complete if a journal_complete of the
// same epoch follows: the engine of that attempt has ended, and every event
// that it reported was stored. The mark of an earlier attempt comes before
// the event and does not count; a process that lost the transaction and still
// writes its own mark afterwards names another epoch, and does not count
// either. A journal without the first event is from before there was one:
// all of it is taken, and nothing says that it is complete.
func lastAttempt(events []coord.Event) (own []coord.Event, complete bool) {
	begun := -1
	for i, e := range events {
		if e.Type == eventJournalBegun {
			begun = i
		}
	}
	if begun < 0 {
		return events, false
	}
	epoch := events[begun]
	own = events[begun+1:]
	for _, e := range own {
		if e.Type == eventJournalComplete && e.IDKey == epochKey && epoch.IDKey == epochKey && e.IDValue != "" && e.IDValue == epoch.IDValue {
			complete = true
		}
	}
	return own, complete
}

// lastPlan is what the journal of the last attempt says that the attempt was
// about to write (write_planned).
type lastPlan struct {
	// listed: the journal says so. It does not for an attempt of a tfbraid from
	// before these events, and then nothing is concluded from the list.
	listed bool
	// before has, for each address on the list, the digest of what the state
	// had there when the attempt began.
	before map[string]string
}

// wrote reports whether the last attempt planned to write the address.
func (p lastPlan) wrote(address string) bool {
	_, ok := p.before[address]
	return ok
}

// builtin is the provider of terraform_data, which has no real objects: it
// answers for whatever it is asked, also for what was deleted.
const builtin = "terraform.io/builtin/terraform"

// asItWasFound reports whether the object that the private state, ours, has at
// an address after reading it again is just the one that the attempt found
// there (was). Where the shared state, snapshot, still has that one, null for
// an empty collection is no difference: providers write the one after a
// creation and read the other later.
func asItWasFound(was origin, snapshot, ours, key []byte, address string) bool {
	if !was.said || was.digest == "" {
		return false
	}
	has := func(data []byte) bool {
		now, err := state.Digests(data, key, []string{address})
		if err != nil {
			return false
		}
		object, err := state.ObjectDigests(data, key, []string{address})
		return err == nil && (now[address] == was.digest || object[address] == was.digest)
	}
	if has(ours) {
		return true
	}
	differ, err := state.Changed(snapshot, ours, []string{address}, discover.SameButEmpty)
	return err == nil && len(differ) == 0 && has(snapshot)
}

// deletedByLast reports whether the last attempt deleted the object that the
// state has at an address, by an end in its journal (DESIGN.md 13.7, "What the
// change deleted"). from is the address at which the state, snapshot, has the
// object: another one if the change moves it.
//
// A deposed object is deleted under the address of the current one, and the
// events do not tell the two apart but by the ID that the start has. So the
// current object counts as deleted only if more deletions of its ID began than
// deposed objects have it, or more ended than there are deposed objects, and
// if every deletion that began at the address has an end.
func deletedByLast(events []coord.Event, snapshot []byte, address, from string) (bool, error) {
	own, _ := lastAttempt(events)
	began, ended, key := 0, 0, "id"
	var ids []string
	for _, e := range own {
		switch {
		case e.Address != address || e.Action != "delete":
		case e.Type == "apply_start":
			began++
			ids, key = append(ids, e.IDValue), cmpOr(e.IDKey, key)
		case e.Type == "apply_complete":
			ended++
		}
	}
	if ended == 0 || ended < began {
		return false, nil
	}
	current, exists, deposed, err := state.IDs(snapshot, from, key)
	if err != nil || !exists {
		return false, err
	}
	same := func(ids []string) (n int) {
		for _, id := range ids {
			if id != "" && id == current {
				n++
			}
		}
		return n
	}
	// Or more went than there are deposed ones, whatever the starts tell.
	return same(ids) > same(deposed) || ended > len(deposed), nil
}

// planOfLast reads what the last attempt said that it was about to write
// (DESIGN.md 13.7, "The last attempt"). An attempt stores the whole list
// before it starts its engine (attemptJournal.begin), so the engine of the
// last attempt did nothing at an address that is not on it; a list that ends
// early is of an attempt that never started its engine.
//
// The list is what follows the last journal_begun and names the epoch of that
// event. It counts only if the event names a later epoch than every
// journal_begun before it. If it does not, a process that had lost the
// transaction opened its journal late (lastAttempt), the list that follows
// is its own, and the attempt that applied last may have planned more:
// nothing is concluded then. An event of another epoch among the list is one
// that such a process wrote late, and is not read.
func planOfLast(events []coord.Event) lastPlan {
	plan := lastPlan{before: map[string]string{}}
	// The last journal_begun, and whether it names a later epoch than every
	// one before it.
	begun, newest, latest := -1, false, int64(-1)
	for i, e := range events {
		if e.Type != eventJournalBegun {
			continue
		}
		epoch, err := strconv.ParseInt(e.IDValue, 10, 64)
		if begun, newest = i, e.IDKey == epochKey && err == nil && epoch > latest; newest {
			latest = epoch
		}
	}
	if !newest {
		return plan
	}
	own := beforeKey + strconv.FormatInt(latest, 10)
	for _, e := range events[begun+1:] {
		if e.Type == eventWritePlanned && e.IDKey == own {
			plan.before[e.Address], plan.listed = e.IDValue, true
		}
	}
	return plan
}

// attemptEvents returns the journal as the attempts and recover wrote it:
// without the events that say who ran a command (coord.Asked). Whatever
// concludes something from a journal reads it through this, because some of
// that goes by where an event is: what was kept last, which events are next to
// each other. A mark of recover counts the events that it had read, those
// among them, so its count is translated with them.
func attemptEvents(all []coord.Event) []coord.Event {
	if !slices.ContainsFunc(all, func(e coord.Event) bool { return coord.Asked(e.Type) }) {
		return all
	}
	var out []coord.Event
	// kept[n] is how many of the first n events are not left out.
	kept := make([]int, len(all)+1)
	for i, e := range all {
		kept[i] = len(out)
		if coord.Asked(e.Type) {
			continue
		}
		if e.Type == eventJournalSettled && e.IDKey == eventsKey {
			// A count of more events than precede the mark counts for
			// nothing, before and after.
			if n, err := strconv.Atoi(e.IDValue); err == nil && n >= 0 && n <= i {
				e.IDValue = strconv.Itoa(kept[n])
			}
		}
		out = append(out, e)
	}
	return out
}

// settledEvents returns how many events at the beginning of a journal a run of
// recover has settled (journal_settled): the largest number that a mark
// names. A mark speaks of what recover had read, which came before the mark:
// one that names more events than precede it counts for nothing.
func settledEvents(events []coord.Event) int {
	settled := 0
	for i, e := range events {
		if e.Type != eventJournalSettled || e.IDKey != eventsKey {
			continue
		}
		if n, err := strconv.Atoi(e.IDValue); err == nil && n <= i {
			settled = max(settled, n)
		}
	}
	return settled
}

// unsettled returns the events from which recover reads what a transaction
// left open (DESIGN.md 13.7, "The last attempt"). The journal of a retried
// transaction has the events of every attempt, and only the last one died:
//
//   - The journal of the last attempt, which is what follows the last
//     journal_begun (lastAttempt), is read whole.
//   - Nothing is read of what a run of recover has settled (settledEvents),
//     of the last attempt either: that run went through those events and left
//     nothing in doubt, and it recorded how each write went. The records
//     stand in for what is not read (unjournalled).
//   - What follows the settled events up to the next journal_begun is read
//     whole. No attempt wrote it: an attempt begins with that event. It is
//     what a process that had lost the transaction appended while recover
//     worked or after it, and such a process never committed its state. In a
//     journal that no run has settled, it is what a tfbraid from before
//     journal_begun wrote, which is read as it always was.
//   - Of the attempts between that and the last one, the start of a creation
//     that has no end in its own attempt is read. An attempt begins on a
//     transaction that is PARTIAL, and a transaction becomes PARTIAL in two
//     ways. Its own process ends the attempt, after it has committed the
//     state of its engine: what the engine created or failed to create is in
//     the state as the engine left it. Or recover ends it, with nothing in
//     doubt. Either way an ID that such an attempt recorded is not imported
//     again, and an object of it that the state has no more was deleted
//     since. What neither says anything about is a creation that the engine
//     began and never ended, as when the engine is killed and the process
//     lives: it stays open until a run of recover settles it, or until a
//     later attempt creates at the address and records the ID, which then
//     says which object is the new one. A later creation that failed, or
//     that ended without an ID, closes its own start and no earlier one.
//   - An end of a creation in such an attempt that has no start there is not
//     known to be of that attempt: a process that had lost the transaction
//     may have appended it. It is read like the events of such a process.
//
// Where the end of a creation is read and its start is not, because a run of
// recover had settled the start before the end came in, the start is read
// with it: an end without its start says less than the two together.
//
// A journal without journal_begun is from before that event, and nothing
// tells its attempts apart: all of it is read, as before.
func unsettled(events []coord.Event) []coord.Event {
	begun := -1
	for i, e := range events {
		if e.Type == eventJournalBegun {
			begun = i
		}
	}
	if begun < 0 {
		return events
	}
	settled := settledEvents(events)
	read := map[int]bool{}
	// What no attempt wrote: from the settled events to the next attempt.
	i := min(settled, begun)
	for ; i < begun && events[i].Type != eventJournalBegun; i++ {
		read[i] = true
	}
	// The attempts before the last one. current has the creations that the
	// attempt at hand began and did not end, and open those of the attempts
	// before it.
	open, current := map[string]int{}, map[string]int{}
	for ; i < begun; i++ {
		e := events[i]
		switch _, own := current[e.Address]; {
		case e.Type == eventJournalBegun:
			maps.Copy(open, current)
			clear(current)
		case e.Action != "create":
			// Only the end of a creation says anything about a creation.
		case e.Type == "apply_start":
			current[e.Address] = i
		case e.Type != "apply_complete" && e.Type != "apply_errored":
		case !own:
			read[i] = true
		default:
			if delete(current, e.Address); e.Type == "apply_complete" && e.IDValue != "" {
				delete(open, e.Address)
			}
		}
	}
	maps.Copy(open, current)
	for _, i := range open {
		read[i] = true
	}
	// The last attempt, or what follows the settled events of it.
	for i := max(settled, begun+1); i < len(events); i++ {
		read[i] = true
	}
	// The start of each creation whose end is read.
	started := map[string]int{}
	for i, e := range events {
		switch {
		case e.Action != "create":
		case e.Type == "apply_start":
			started[e.Address] = i
		case e.Type == "apply_complete" || e.Type == "apply_errored":
			if start, ok := started[e.Address]; ok && read[i] {
				read[start] = true
			}
			delete(started, e.Address)
		}
	}
	out := make([]coord.Event, 0, len(read))
	for _, i := range slices.Sorted(maps.Keys(read)) {
		out = append(out, events[i])
	}
	return out
}

// Why the object of a creation may exist of which the journal has no event.
const (
	unseenUnknown = "its creation has no recorded start, and the journal of the apply is not known to be complete, so it may have begun all the same"
	unseenApplied = "the apply recorded that it was created, and neither the journal nor the state has its object"
	unseenFailed  = "the apply recorded that its creation failed, the journal has no event of it, and the state has not what the apply left"
	unseenDoubt   = "its creation is recorded as in doubt, and the journal has no event of it"
)

// What a report says about a replacement in doubt at whose address the state
// has an object, and how a person settles it.
const (
	stillOld     = ". The state still has the object that was to be replaced: look whether it still exists, and whether a new one exists beside it or in its place"
	stillEarlier = ". The state has the object that an earlier attempt of the transaction left there: look whether it still exists, and whether a new one exists beside it or in its place"
	// A creation of a retry that found an entry in the state, and read no
	// object for it.
	stillFound = ". The state has the object that it had when the apply that died began, and that this apply had read again and not found: " +
		"look whether it exists, and whether a second one was created"
	// Where the log says what the state had when the apply that died began,
	// the state settles the replacement (settledByState).
	settleAdvice = " Where a new object that this change made, as you know for example by when it was created, has taken the place of the one in the state, " +
		"you can instead put it into the state in that place " +
		"(terraform state rm, then terraform import, with the configuration of the change) and run recover again: " +
		"it takes a resource off this list when the state has another object there than it had when the apply that died began. " +
		"Write the state at such an address in no other way, and delete the old object yourself where it is left over beside the new one. " +
		"Where there is no other object, or you deleted it, leave the state as it is and release the transaction: " +
		"the state cannot show that nothing else was made, so recover goes on listing the resource, and only the release ends that."
)

// unjournalled finds the creations that the transaction planned and of which
// the journal of its last attempt has neither a start nor an end, and returns
// for each that may have happened all the same what stands in for the events
// that the journal lacks (DESIGN.md 13.7). The journal is written beside the
// engine, which does not wait for it, so a missing start alone does not say
// that nothing began.
//
// records are the writes of the transaction as the log has them. digests has,
// for every written address, the digest of what the state that recover works
// with has there; nil says that the state was not looked at, and then nothing
// counts as being in it.
//
// A creation is planned where a record says create or replace. Of those
// without an event:
//
//   - A create that the state settles is done (settledByState): at an
//     address where the state had nothing before, it has an object now, which
//     is the one that was created, pushed by the apply or imported by an
//     earlier run of recover. Where the state had an object before, as for a
//     replacement, an object says nothing by itself, and the creation is
//     listed here; journalAndState compares what the state has with what it
//     had.
//   - What a record says of its own stands. An outcome is there only if the
//     last attempt lived to record it, or if no attempt planned the address
//     again since. "not_started" is not begun. "applied" and "failed" are
//     settled if the state has what the record says was left there; otherwise
//     the object exists, or may exist, without the state knowing it.
//     "in_doubt" stays in doubt.
//   - Unless the last attempt did not plan the address, which its journal
//     says (planOfLast). Then "applied" and "failed" are of an earlier attempt
//     or of recover, and the transaction was PARTIAL in between: the state had
//     what the record says. If it has not now, the object was deleted outside
//     since, or the state was written by hand. The last attempt did nothing
//     there, so nothing is in doubt because of it: reading again takes an
//     object that is gone out of the state, and a plan says what is left.
//   - Without an outcome, the creation was not begun if the journal of the
//     attempt is known to be complete (lastAttempt), and may have begun
//     otherwise.
//
// Recover treats the result like a create that the journal has a start and no
// end of: it looks for the object if the policy says how, and else leaves it
// to a person.
func unjournalled(records []coord.Write, events []coord.Event, digests map[string]string, retried bool) map[string]journalled {
	own, complete := lastAttempt(events)
	plan := planOfLast(events)
	seen := map[string]bool{}
	for _, e := range own {
		if e.Action == "create" && (e.Type == "apply_start" || e.Type == "apply_complete") {
			seen[e.Address] = true
		}
	}
	out := map[string]journalled{}
	for _, r := range records {
		if r.Action != "create" && r.Action != "replace" || seen[r.Address] {
			continue
		}
		looked, now := digests != nil, digests[r.Address]
		if looked && r.Action == "create" && settledByState(r, now, "", originOf(r, plan, retried)) {
			continue
		}
		left := looked && r.AfterDigest == now
		switch {
		case plan.listed && !plan.wrote(r.Address) && (r.Outcome == "applied" || r.Outcome == "failed"):
			// The last attempt did not plan the address, so the row is as an
			// earlier attempt or recover left it, and the state had what it
			// says when the last attempt began. What the state has no more
			// was deleted since: that is drift, and no doubt about this apply.
		case r.Outcome == "applied" && !left:
			// As an end that tells no ID.
			out[r.Address] = journalled{started: true, created: true, doubt: true, unseen: unseenApplied}
		case r.Outcome == "failed" && !left:
			out[r.Address] = journalled{started: true, doubt: true, errored: true, unseen: unseenFailed}
		case (r.Outcome == "" || r.Outcome == "in_doubt") && !complete:
			out[r.Address] = journalled{doubt: true, unseen: unseenUnknown}
		case r.Outcome == "in_doubt":
			out[r.Address] = journalled{started: true, doubt: true, unseen: unseenDoubt}
		}
	}
	return out
}

// settledByState reports whether the state settles a planned creation of
// which the journal has no end: it has the new object at the address
// (DESIGN.md 13.7, "The state decides first"). now is the digest of what the
// state has there as recover finds it.
//
// Nobody writes an address that a transaction holds but the apply itself,
// which pushes the state of its engine when the engine has ended, recover,
// and a person who was told to look. So what the state has there and did not
// have before is taken for the object that is real now.
//
// A create, at an address where the state had nothing before the transaction:
// any object is one that was put there since. For a retry that needs two
// more conditions.
//
//   - The object must still exist, which Recover sees to before it asks. A
//     retry plans on its own state, in which it has read everything again. An
//     object that an earlier attempt created and that was deleted outside
//     since is gone from that state, and the retry plans its creation anew,
//     while the shared state keeps the old entry until something is
//     committed. So "now" is the digest of what the state has and what
//     reading again still found: an entry of an object that is gone settles
//     nothing.
//   - It must not be the object that the retry itself found (origin). A retry
//     that planned a creation where the state had an entry had read that
//     object and not found it. If recover finds it after all, because the
//     cloud answered late, the error was passing, or the credentials differ,
//     the entry is the one from before the retry, and says nothing about the
//     creation that the retry began. Only another object than that settles
//     it. Where the journal of the retry does not say what the retry found,
//     nothing settles the creation: a tfbraid from before that list wrote
//     it. Where it says that the retry did not plan the address, the doubt
//     is older than the retry, and any object settles it as before.
//
// A replacement had an object before, and is compared with what the state
// had at the address when the attempt that died began: for a first attempt
// the digest of the record (13.3), and for a retry the one that the journal
// of the retry keeps. A state that has that content still has the object
// from before the attempt, and one that has nothing says only that this
// object is gone: neither says whether a new one exists. Any other content
// is taken for the new object, except in two cases, in which the replacement
// stays open:
//
//   - The log does not say what the state had when the attempt began: the
//     transaction was retried, by a tfbraid from before the journal kept that
//     digest, or the last attempt did not plan the address. The digest in the
//     record is from before the first attempt, and the state has what the
//     attempts before the last one left, such as the marked object of a
//     creation that failed.
//   - A run that left the replacement in doubt recorded what the state had
//     then, and the state still has it: nothing was written since. A digest is
//     of the content of an object and not of its identity, so the old object,
//     read again and written with what was read, would differ from before as
//     a new one does. Recover therefore writes nothing at an address that it
//     leaves in doubt (heldBack), and a record of a run that did, before that
//     rule, is caught here.
//
// A replacement of an object that the plan of the attempt moved to the
// address found nothing there, and the record says so, by address. What it
// replaced is the object from the other address, and the journal of the
// attempt has its digest, without the key of its instance (plannedBefore):
// object is that digest of what the state has now. The state settles such a
// replacement when it has another object than the one that was moved, and
// never where the journal does not have that digest (originOf).
func settledByState(r coord.Write, now, object string, before origin) bool {
	switch {
	case now == "":
		return false
	case r.Action == "create":
		return r.BeforeDigest == "" && (before.idle || before.another(now, object))
	case r.Action != "replace" || !before.another(now, object):
		return false
	}
	return !(r.Outcome == "in_doubt" && now == r.AfterDigest)
}

// origin is what the log says that the state had at an address when the last
// attempt of a transaction began.
type origin struct {
	// said: the log has the digest of it. For a first attempt that is the
	// digest of the record, and for a retry the one in its journal
	// (planOfLast). No digest is no object.
	said   bool
	digest string
	// idle: the journal of the last attempt says what the attempt planned, and
	// the address is not on that list. The attempt did nothing there.
	idle bool
}

// another reports whether what the state has now is known to be other
// objects than the attempt found. now is the digest of what the state has at
// the address, and object the same without the key of the instance
// (state.ObjectDigests), or empty if that was not asked. The digest of what
// the attempt found is of one of the two kinds: of the address, or, for an
// object that its plan moved to the address, of the object without its key
// (plannedBefore). The same objects have one of the two in common.
func (o origin) another(now, object string) bool {
	return o.said && now != o.digest && (object == "" || object != o.digest)
}

// originOf returns what the last attempt of the transaction of a record found
// in the state at its address.
//
// For a replacement at an address where the attempt found nothing, that is
// the object which the plan of the attempt moved there: nothing else can be
// replaced where nothing is. The journal of the attempt has the digest of
// that object (plannedBefore), for a first attempt as for a retry. A journal
// that says "nothing" there is of a tfbraid from before that digest, and then
// the log does not say what the attempt found.
func originOf(r coord.Write, plan lastPlan, retried bool) origin {
	digest, planned := plan.before[r.Address]
	var o origin
	switch {
	case !retried && r.Action == "replace" && r.BeforeDigest == "":
		o = origin{said: plan.listed && planned, digest: digest}
	case !retried:
		return origin{said: true, digest: r.BeforeDigest}
	case !plan.listed:
		return origin{}
	default:
		o = origin{said: planned, digest: digest, idle: !planned}
	}
	if r.Action == "replace" && o.said && o.digest == "" {
		o.said = false
	}
	return o
}

// journalAndState returns what is known about the written addresses of a
// transaction whose process is gone: what its journal says (journal), with the
// planned creations that the journal has no event of (unjournalled), and
// without the creations that the state settles (settledByState). digests has
// the digest of what the state has at every written address as recover finds
// it, and retried says that the last attempt continued an earlier one.
//
// The state is asked only where the journal leaves a creation open: a start
// without an end, an end that tells no ID, or no event in a journal that is
// not known to be complete. Where the journal has the ID of the new object,
// that ID says which object is the new one; and where the journal is complete
// and has no event, nothing began, whatever the state has. A create without
// any event that the state has is not listed at all (unjournalled).
//
// objects has the digests of the same without the keys of their instances, by
// which an object that a plan moved is known again (settledByState); nil if
// they were not asked.
func journalAndState(records []coord.Write, events []coord.Event, digests, objects map[string]string, retried bool) map[string]journalled {
	known := journal(unsettled(events))
	for a, j := range unjournalled(records, events, digests, retried) {
		known[a] = j
	}
	plan := planOfLast(events)
	for _, r := range records {
		if j := known[r.Address]; j.doubt && settledByState(r, digests[r.Address], objects[r.Address], originOf(r, plan, retried)) {
			known[r.Address] = journalled{started: j.started, settled: true}
		}
	}
	return known
}

// ownMark reports whether a marked object in the state is what a creation
// that failed left there, so that nothing of that creation is in doubt. r is
// the record of the address, if recorded says that there is one, from is what
// the attempt found in the state there, and now is the digest of what the
// state has.
//
//   - It is another object than the attempt found. A retry that replaces the
//     marked object of an earlier attempt, fails its creation, and dies
//     before it pushes leaves the state with the object that it found: what
//     its own creation left is in no state. For a first attempt, what it
//     found is in the record: an object that was marked before the
//     transaction is not what the transaction left.
//   - Or the attempt itself recorded the creation as failed, with the digest
//     of what the state has. An apply records when its engine has ended and
//     its state is pushed, from the state of the engine, and what it planned
//     had no outcome before. It records a creation that failed as "failed"
//     only if its engine ended by itself, by everything that can show that
//     it did not (creations.stopped): otherwise the creation is left out of
//     the commit and recorded as "in_doubt" (creations.unknownTo). So the
//     state has what the engine left, also where that is what the attempt
//     found: the creation failed and left nothing new. Recover records
//     "failed" for a creation only where it leaves no doubt about it
//     (recovered).
//   - Without a record nothing says what was there, and the mark decides
//     alone, as it always did.
//
// object is the digest of what the state has without the key of its instance,
// for an attempt that found the object under another address (another).
func ownMark(r coord.Write, recorded bool, from origin, now, object string) bool {
	return !recorded || from.another(now, object) || r.Outcome == "failed" && r.AfterDigest == now
}

// heldBack returns the addresses among those left in doubt at which recover
// writes nothing, with the digest of what the state has there: the state had
// an object when recover began (before), and reading it again found that it
// still exists (after).
//
// Recover reads such an object again like every other, and what it reads can
// differ from the state: the object was changed outside, or the engine writes
// it in another form under the configuration of the change, as it does for
// create_before_destroy. Committed, that would give the address another
// content than before the transaction with the old object still in it, and a
// later run could not tell it from a new object that a person put there
// (settledByState): a run that dies between its commit and its record leaves
// no trace of having written. So the state keeps what it has until the doubt
// is settled. An object that reading again found gone is taken out of the
// state as before: a state without an object is told apart from both.
func heldBack(doubt, before, after []string, digests map[string]string) map[string]string {
	out := map[string]string{}
	for _, a := range doubt {
		if slices.Contains(before, a) && slices.Contains(after, a) {
			out[a] = digests[a]
		}
	}
	return out
}

// heldBackMoved does for an object that the change moves what heldBack does
// for one that stays: where recover leaves the write at the new address in
// doubt and reading again found that the object still exists, it writes
// nothing, and the state keeps the object as it has it, which is under the
// address that the object comes from. It adds those new addresses to held,
// with the digest of what the state has there, which is nothing, and returns
// the addresses that the objects come from: nothing is written there either.
// moved has the address from which each object came. Taken out of the state
// under the old address alone, the object would be under neither.
func heldBackMoved(held map[string]string, doubt, after []string, moved, digests map[string]string) (origins []string) {
	for _, a := range doubt {
		if from, came := moved[a]; came && slices.Contains(after, a) {
			held[a] = digests[a]
			origins = append(origins, from)
		}
	}
	return origins
}

// What a report says about a creation in doubt at an address to which the
// change moves an object that still exists. The state has that object under
// the address that it is to leave, and that address is a key of the finding
// (Recover, underOld): the reason names nothing.
const (
	stillUnderOld = ". The change moves that object to this address, and the state has it under the address that it is to leave: " +
		"the keys of this finding are those entries of the state, in the order of the reasons that say this, " +
		"and such an entry is the one to take out of the state"
	movedEntry = "the state has an object under this address that the change moves to another, where its replacement is in doubt"
)

// mayMove reports whether the plan of a transaction can have moved an object
// to another address. A plan that moves holds the whole state (DESIGN.md
// 13.1); the repair of the state by reconcile holds both addresses of what
// the base branch moves (13.9), and nothing else.
func mayMove(tx registry.Tx) bool {
	return tx.Kind == "repair" || slices.ContainsFunc(tx.Claims, func(c footprint.Claim) bool { return c.Key == footprint.All })
}

// pendingMoves plans the configuration of dir on its state, without reading a
// real object, and returns the objects that the plan moves: for each new
// address the one that the state has the object under.
func pendingMoves(ctx context.Context, dir *engine.Dir, file string) (map[string]string, error) {
	plan, err := planAndShow(ctx, dir, file, engine.PlanOptions{})
	if err != nil {
		return map[string]string{}, err
	}
	return origins(plan), nil
}

// Recover deals with a transaction whose process stopped during the apply: its
// state is lost, and the shared state does not have what it changed. Recover
// changes no real resource. It makes the shared state follow reality as far
// as the journal allows (DESIGN.md 13.7):
//
//   - What the state knows is read again, which covers updates and deletes,
//     finished or not.
//   - An object that the change moves, and that the state still has under
//     the address that it is to leave, is read again under both addresses
//     and committed under both: the object under the new one, nothing under
//     the old one. Which objects those are, a plan of the change says
//     (pendingMoves). Where the write at the new address stays in doubt,
//     nothing is written at either (heldBackMoved).
//   - What was created with a recorded ID is imported, by that ID or by the
//     one that the policy gives for its type.
//   - A create without a recorded end is looked for, if the policy tells how:
//     by the name that the configuration gives the object. Otherwise, and
//     whenever that gives no certain answer, it is left to a person: the
//     object may exist, and creating it again blindly could make a second one.
//   - So is a planned create that the journal has no event of, unless the
//     journal is known to be complete: the engine does not wait for the
//     journal, and may have begun what the journal does not have
//     (unjournalled).
//   - A creation that the journal leaves open is settled when the state has
//     its object: one where there was none before the transaction, or for a
//     replacement another one than when the attempt that died began
//     (settledByState). Until then recover writes nothing at the address of a
//     replacement (heldBack).
//   - Of a transaction that was retried, only the last attempt died. What is
//     open is what that attempt began and did not end, and of the attempts
//     before it a creation with a start and no end that no run of recover has
//     settled (unsettled). At an address that the last attempt did not plan,
//     nothing is in doubt because of it (unjournalled).
//
// Then it says in the log how each write went (DESIGN.md 13.3), and, if
// nothing is in doubt, that the journal is settled up to what it read
// (settle). The transaction becomes COMMITTED if the plan of its change has
// nothing left to do, and PARTIAL if a retry has to finish it.
//
// With the state that the apply kept (State), nothing is read again and
// nothing is imported: the file has what the apply wrote, and it is committed
// as the apply would have committed it (keptState).
func Recover(ctx context.Context, opt RecoverOptions) (report.Report, error) {
	plan := PlanOptions{Now: opt.Now, Log: opt.Log}
	now, logf, c := plan.now(), plan.logf, opt.Coordinator
	if opt.State != "" && (opt.Show || opt.Release) {
		return report.Report{}, errors.New("a kept state is for recovering: it goes with neither -show nor -release")
	}
	inputs, err := opt.inputs(ctx, logf)
	if err != nil {
		return report.Report{}, err
	}
	var tx registry.Tx
	// A dead process is only noticed when its lease is looked at.
	expire := func(reg registry.Registry) (registry.Registry, error) {
		reg = registry.Expire(reg, now)
		var err error
		tx, err = find(reg, opt.TxID, "")
		return reg, err
	}
	if opt.Show {
		// Showing only reads (DESIGN.md 13.6): a lease that has run out is
		// told as the next command that writes will record it.
		var reg registry.Registry
		if reg, _, err = c.Load(ctx); err == nil {
			_, err = expire(reg)
		} else {
			err = fmt.Errorf("load registry: %w", err)
		}
	} else {
		_, err = coord.Update(ctx, c, expire)
	}
	if errors.Is(err, registry.ErrNotFound) {
		// The registry forgets only what has ended: say that it has.
		tx, err = findAnywhere(ctx, c, registry.Registry{}, opt.TxID)
	}
	if err != nil {
		return report.Report{}, err
	}
	rep := txReport("recover", now, tx)
	switch {
	case !tx.Status.Holds():
		return rep, fmt.Errorf("transaction %s has ended, it is %s: there is nothing to recover", tx.ID, tx.Status)
	case tx.Status == registry.Quarantined, tx.Status == registry.Partial && (opt.Release || opt.Show):
	case tx.Status == registry.Partial:
		return rep, fmt.Errorf("transaction %s is PARTIAL: what it did is in the state already. Apply its change again, or end it as it is with \"tfbraid land -unfinished -base origin/main\"", tx.ID)
	default:
		return rep, fmt.Errorf("transaction %s is %s: there is nothing to recover. "+
			"One that stops being renewed becomes QUARANTINED when its lease runs out, at %s",
			tx.ID, tx.Status, tx.LeaseUntil.Format(time.RFC3339))
	}
	all, err := c.Events(ctx, tx.ID)
	if err != nil {
		return rep, err
	}
	events := attemptEvents(all)
	known := journal(unsettled(events))
	// A retried transaction holds the claims of every attempt, so an address
	// that two attempts wrote is there twice.
	written := slices.Compact(writtenAddresses(tx))

	if opt.Show {
		records, err := c.Writes(ctx, tx.ID)
		if err != nil {
			return rep, err
		}
		rep.Result = report.NeedsAttention
		rep.Findings = []report.Finding{shown(tx, written, records, events)}
		return rep, nil
	}
	if opt.Release {
		if err := opt.recordActor(ctx, tx.ID, coord.EventReleaseRun); err != nil {
			return rep, fmt.Errorf("record who releases transaction %s; it is not released: %w", tx.ID, err)
		}
		if tx.Epoch, err = opt.recordReleased(ctx, tx); err != nil {
			return rep, fmt.Errorf("record how the writes of transaction %s went; it is not released: %w", tx.ID, err)
		}
		err = opt.finish(ctx, &rep, tx, registry.Landed)
		return rep, err
	}
	key, err := c.DigestKey(ctx)
	if err != nil {
		return rep, fmt.Errorf("read the coordinator: %w", err)
	}
	// A file that is not the one of this transaction is refused before
	// anything is changed.
	var kept *keptState
	if opt.State != "" {
		if kept, err = readKept(opt.State, key, tx.ID, events); err != nil {
			return rep, err
		}
	} else if n := len(events); n > 0 && events[n-1].Type == eventStateKept {
		logf("the apply kept its state in a file, tfbraid-%s.tfstate: recover -state <file> takes what it wrote from there. "+
			"Going on without it, from the log and the real resources; the file is then yours to delete", tx.ID)
	}

	at, err := config.Locate(ctx, opt.Dir)
	if err != nil {
		return rep, err
	}
	repo, rootDir := at.Repo, at.Dir
	// The configuration that was applied: it has the blocks of what was created.
	tree, err := mergedTree(ctx, repo, tx.BaseSHA, tx.HeadSHA)
	if err != nil {
		return rep, fmt.Errorf("the commits of the transaction are needed (for a pull request: git fetch origin pull/N/head): %w", err)
	}
	// The rules that the change was planned with: those of its base commit.
	policy, err := policyAt(ctx, repo, tx.BaseSHA)
	if err != nil {
		return rep, err
	}
	shared, err := engine.Open(ctx, opt.Engine, opt.Dir)
	if err != nil {
		return rep, err
	}
	tmp, err := os.MkdirTemp("", "tfbraid-")
	if err != nil {
		return rep, err
	}
	defer removeWorkspace(tmp, logf)
	// The checkout is made and checked as for a plan (stagedRoot, supported),
	// before the transaction is taken over and before a kept state is
	// committed: up to here recover has changed nothing, and it says so. A
	// transaction of a version that did not check, whose commit has a name
	// of the private workspace or an override file with a backend, cannot be
	// recovered by an engine in a checkout of that commit.
	checkout := filepath.Join(tmp, "head")
	// What need not be there is said by the base branch, as it was when the
	// change was planned and as the operator names it now. HEAD can be a
	// checkout of the change, which must not say it for itself.
	plan.LeaveLFS = leftByBase(ctx, opt.Dir, logf, tx.BaseSHA, opt.Base)
	files, err := plan.extract(ctx, repo, tree, checkout, "the change")
	if err != nil {
		rep.Findings = append(rep.Findings, refusedFile(tx.ID, err)...)
		return rep, noContent(tx.ID, err)
	}
	root := filepath.Join(checkout, rootDir)
	refuse := func(why error) error {
		rep.Findings = append(rep.Findings, refusedFile(tx.ID, why)...)
		return fmt.Errorf("the configuration that transaction %s applied cannot be made a private workspace: %w. "+
			"Recover has done nothing: the transaction stays %s, nobody took it over, no resource was read, and no state was written, "+
			"a kept state included. An engine cannot recover it. Compare the real resources of the transaction with the state yourself "+
			"(tfbraid recover -show %s lists what the journal has), put the state right with the engine (import, state rm), "+
			"and then end the transaction with \"tfbraid recover -release %s\": that frees what it reserved and looks at nothing, "+
			"so it is for when the state is known to be right",
			tx.ID, why, tx.Status, tx.ID, tx.ID)
	}
	if err := stagedRoot(checkout, rootDir); err != nil {
		return rep, refuse(err)
	}
	if err := copyInputs(opt.Dir, root, inputs); err != nil {
		return rep, err
	}
	tofu := shared.Kind == engine.OpenTofu
	if err := supported(checkout, rootDir, tofu); err != nil {
		return rep, refuse(err)
	}
	// Before init only the root module is known; the others follow below.
	if _, err := readsPointer(checkout, rootDir, tofu); err != nil {
		rep.Findings = append(rep.Findings, refusedFile(tx.ID, err)...)
		return rep, noContent(tx.ID, err)
	}
	if err := files.configuration(checkout, rootDir); err != nil {
		rep.Findings = append(rep.Findings, refusedFile(tx.ID, err)...)
		return rep, convertedChange("recover has done nothing", tx.ID, err)
	}
	// And the state of this work tree is the one that it was applied to.
	applied, err := backendOf(repo, checkout, rootDir, tofu)
	if err != nil {
		return rep, refuse(err)
	}
	if err := (workTree{repo: repo, rootDir: rootDir, tofu: tofu, logf: logf}).hasStateOf(ctx, tx, applied, opt.Base, shared, inputs, tmp); err != nil {
		return rep, fmt.Errorf("recover has done nothing, and transaction %s stays %s: %w. "+
			"Where the real resources and the state are known to agree, \"tfbraid recover -release %s\" ends the transaction and looks at neither",
			tx.ID, tx.Status, err, tx.ID)
	}
	baseLock, err := lockAt(ctx, repo, tx.BaseSHA, rootDir)
	if err != nil {
		return rep, err
	}
	used, err := sharedSelection(opt.Dir)
	if err != nil {
		return rep, err
	}

	// Who takes it over is on record before anyone is shut out.
	if err := opt.recordActor(ctx, tx.ID, coord.EventRecoverRun); err != nil {
		return rep, fmt.Errorf("record who recovers transaction %s; it is not taken over: %w", tx.ID, err)
	}

	// Shut out the process that held it, should it still run.
	var epoch int64
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (next registry.Registry, err error) {
		next, epoch, err = registry.TakeOver(reg, tx.ID, now)
		return next, err
	}); err != nil {
		return rep, err
	}
	tx.Epoch = epoch
	crash("recover:taken-over")

	workspace, err := shared.Workspace(ctx)
	if err != nil {
		return rep, err
	}
	snapshot, err := pullState(ctx, shared)
	if err != nil {
		return rep, err
	}
	// 0. With the state that the apply kept, commit what it wrote from there.
	// The private workspace then starts from a state that has it, and there
	// is nothing to read again or to import.
	rebuild := written
	records, err := c.Writes(ctx, tx.ID)
	if err != nil {
		return rep, err
	}
	if kept != nil {
		logf("taking %d resources from the state that was kept in %s", len(kept.written), kept.file)
		if err := kept.commit(ctx, shared, tmp, snapshot, key, records); err != nil {
			rep.Findings = append(rep.Findings, foreignWrite(err, report.Action{Action: "ask_human", Command: []string{"tfbraid", "recover", "-show", tx.ID}})...)
			return rep, fmt.Errorf("commit the state that was kept in %s, which stays: %w", kept.file, err)
		}
		if snapshot, err = pullState(ctx, shared); err != nil {
			return rep, err
		}
		rebuild = nil
	}
	head, _, err := private(ctx, opt.Engine, root, workspace, snapshot, selections{side: "head", others: []selection{{"the lock file of base", baseLock}, used}, logf: logf})
	if err != nil {
		return rep, err
	}
	soFar := "No resource was read again, and the state was not written"
	if kept != nil {
		soFar = "No resource was read again. The state that the apply kept is committed, and its file stays"
	}
	cfg, err := readsPointer(checkout, rootDir, tofu)
	if err != nil {
		logf("%s", err)
		rep.Findings = append(rep.Findings, refusedFile(tx.ID, err)...)
		return rep, fmt.Errorf("transaction %s is taken over and has not ended: a module of the change reads %s. %s. "+
			"Correct lfs.leave of %s on the base branch, and run recover again", tx.ID, pointerLeft, soFar, config.Path)
	}
	if err := files.configuration(checkout, modules(cfg)...); err != nil {
		rep.Findings = append(rep.Findings, refusedFile(tx.ID, err)...)
		return rep, convertedChange("the transaction is taken over, and a module of the change cannot be used. "+soFar, tx.ID, err)
	}
	stateFile := statePath(root, workspace)
	// unread is the first reason why the private state could not be read. It
	// is not there if the shared state is empty and nothing was made. Anything
	// else must not pass for a state without objects, which would take their
	// entries out of the shared one.
	var unread error
	ours := func() []byte {
		data, err := readState(root, stateFile)
		if err != nil && unread == nil && (len(snapshot) > 0 || !errors.Is(err, fs.ErrNotExist)) {
			unread = err
		}
		return data
	}

	// 1. What the state knows: read it again.
	inState, err := state.Addresses(snapshot)
	if err != nil {
		return rep, err
	}
	var touched []string
	for _, a := range rebuild {
		if slices.Contains(inState, a) {
			touched = append(touched, a)
		}
	}
	// An object that the change moves is in this state under the address that
	// it leaves, if the apply died before its commit. The engine reads such an
	// object only if it is told both of its addresses, and while one is left
	// out it reads nothing else either. So both addresses of every such
	// object are read, and committed below: the object, read again, under the
	// new address, and nothing under the old one (DESIGN.md 13.7, "Moves").
	// With the state that the apply kept, the commit above took both.
	moved, movesErr := map[string]string{}, error(nil)
	if kept == nil && mayMove(tx) {
		if moved, movesErr = pendingMoves(ctx, head, filepath.Join(tmp, "moves.plan")); movesErr != nil {
			logf("warning: could not plan the change to learn which objects it moves: %v", movesErr)
		}
	}
	for _, to := range slices.Sorted(maps.Keys(moved)) {
		logf("%s is in the state as %s: the change moves it", to, moved[to])
		for _, a := range []string{moved[to], to} {
			if !slices.Contains(touched, a) {
				touched = append(touched, a)
			}
		}
	}
	if len(touched) > 0 {
		// Addresses, not resources: an object that the change moves is one
		// resource and two of them.
		logf("reading again what is at %d addresses", len(touched))
		if err := head.Refresh(ctx, touched); err != nil && movesErr != nil {
			// Both errors are of an engine: wrapped, so that a report has
			// neither of what it printed (errtext.Public).
			return rep, fmt.Errorf("read the real resources: %w\nThe change could not be planned either, so nothing says whether it moves resources to other addresses: %w\n"+
				"The engine reads a moved resource only if it is told both addresses, and no other resource while one is left out. "+
				"If the plan cannot be made, look at what \"tfbraid recover -show %s\" lists, and release the transaction with \"tfbraid recover -release %s\"",
				err, movesErr, tx.ID, tx.ID)
		} else if err != nil {
			return rep, fmt.Errorf("read the real resources: %w", err)
		}
	}
	crash("recover:refreshed")

	// 2. What was created: import it, by the recorded ID or by the one that
	// the policy gives for the type. What may have been created: look for it.
	// That includes a creation of which the journal has no event and may lack
	// one. With the state that the apply kept there is none: the file has what
	// the apply wrote.
	// And a creation that the journal leaves open is settled if the state has
	// its object.
	// digests are of what the state has at each written address, and objects
	// of the same without the keys of the instances, by which an object that
	// a plan moved is known again (settledByState).
	var digests, objects map[string]string
	// The entries that reading again found no object for, although nothing was
	// begun there: the change gives them another provider than the state names,
	// or that one other settings, and it can have looked in another region.
	// They stay (entries), unless the object
	// that the change created is found below.
	// another are those of them at which it found another object than the state
	// has.
	keep, another := map[string]string{}, map[string]string{}
	if kept == nil {
		if digests, err = state.Digests(snapshot, key, written); err != nil {
			return rep, err
		}
		if objects, err = state.ObjectDigests(snapshot, key, written); err != nil {
			return rep, err
		}
		// Only an object that is still there can settle anything. The state
		// can have one that was deleted outside since an earlier attempt
		// created it: the retry read it again in its own state, planned the
		// creation anew, and died in it, and the shared state still has the
		// old entry. Reading again has just found it gone. Taken for the
		// object of the creation, it would end the doubt with nothing looked
		// for, and the retry would create blindly.
		// A deposed object at the address is none that settles anything, here
		// and below.
		stillThere, err := state.Current(ours())
		if err != nil {
			return rep, err
		}
		left := slices.Collect(maps.Values(moved))
		earlier := applications{
			plan: plan, c: c, binary: opt.Engine, dir: opt.Dir, repo: repo, rootDir: rootDir, tmp: tmp, tofu: tofu,
			inputs: inputs, otherInputs: opt.otherInputs(tx), tx: tx, events: events, applied: tree, others: []selection{used}, workspace: workspace,
		}
		now := discover.Side{Config: cfg, Checkout: checkout, Root: rootDir, Workspace: workspace}
		if keep, another, err = earlier.entries(ctx, head, now, snapshot, ours(), key, moved, stillThere, without(touched, left)); err != nil {
			return rep, err
		}
		for _, a := range touched {
			switch from, came := moved[a]; {
			case keeps(another, a):
				logf("%s: what was read is not what the state has, and the log has no sign that the change began there. The change gives it another provider "+
					"than the state names, or that provider other settings, or it is not known whether it does: its entry stays as it is, for what was read can be another object", a)
			case slices.Contains(stillThere, a), slices.Contains(left, a):
				// It is there, or it is the address that a moved object left.
			case keeps(keep, a):
				logf("%s: reading again found no object, and the log has no sign that the change found one there. The change gives it another provider "+
					"than the state names, or that provider other settings, or it is not known whether it does: its entry stays in the state, for the object may be where the provider looked before. "+
					"The same holds if a change from before this one did so and was not applied", a)
			case came:
				logf("%s: reading again found no object, and its entry, %s, goes out of the state", a, from)
			default:
				// Deleted by the transaction or by someone else: the log
				// and the plan say which, not this line.
				logf("%s: reading again found no object, and its entry goes out of the state", a)
			}
		}
		for a := range digests {
			if !slices.Contains(stillThere, a) {
				digests[a], objects[a] = "", ""
			}
		}
		known = journalAndState(records, events, digests, objects, tx.Dirty)
	}
	// What the last attempt found in the state at each address, as far as the
	// log says.
	actions, origins, rows, last := map[string]string{}, map[string]origin{}, map[string]coord.Write{}, planOfLast(events)
	for _, r := range records {
		actions[r.Address], origins[r.Address], rows[r.Address] = r.Action, originOf(r, last, tx.Dirty), r
	}
	// What the last attempt deleted, as its journal says. Reading again can
	// have found an object there all the same: where the name is the ID, that
	// is whatever has the name since. Of the built-in provider it says nothing.
	gone, taken := map[string]bool{}, []string(nil)
	if kept == nil {
		of, _, err := state.Providers(snapshot)
		if err != nil {
			return rep, err
		}
		for _, a := range rebuild {
			at := cmpOr(moved[a], a)
			if act := actions[a]; act != "delete" && act != "replace" || of[at].Source == builtin {
				continue
			}
			// An entry that somebody put there since is not the one of the
			// object that was deleted.
			if digests[a] != "" && origins[a].another(digests[a], objects[a]) {
				continue
			}
			if gone[a], err = deletedByLast(events, snapshot, a, at); err != nil {
				return rep, err
			}
		}
	}
	// An object that was moved was in the state before, under either address.
	look := &lookup{ctx: ctx, logf: logf, head: head, policy: policy, ours: ours, before: slices.AppendSeq(slices.Clone(inState), maps.Keys(moved))}
	look.plan = sync.OnceValues(func() (*tfjson.Plan, error) {
		plan, err := planAndShow(ctx, head, filepath.Join(tmp, "lookup.plan"), engine.PlanOptions{Targets: look.templated(written)})
		if err != nil {
			logf("warning: could not plan the change to learn the values that its objects are imported by: %v", err)
		}
		return plan, err
	})
	look.action = func(address string) string { return actions[address] }
	look.set = func(data []byte) error {
		if len(data) == 0 {
			return removeState(root, workspace)
		}
		return replaceState(root, workspace, data)
	}
	plans := 0
	look.without = func(address string) (*tfjson.Plan, error) {
		all := ours()
		less, err := state.Without(all, address)
		if err != nil {
			return nil, err
		}
		defer look.write(all)
		look.write(less)
		if look.broken != nil {
			return nil, look.broken
		}
		plans++
		return planAndShow(ctx, head, filepath.Join(tmp, fmt.Sprintf("without%d.plan", plans)), engine.PlanOptions{Targets: []string{address}})
	}
	look.untouched = func(address string) bool {
		return !gone[address] && asItWasFound(origins[address], snapshot, ours(), key, address)
	}
	var doubt, notes []string
	// advice: the report says how a person settles a creation at an address
	// that has an object.
	advice := false
	// underOld adds to the reason of a doubt at an address to which the change
	// moves an object, where reading again found that object: the state has
	// it under the address that it is to leave, and a person who puts the new
	// object into the state takes the old one out there. Which address that
	// is, is a name of the change: a key of the finding has it, and the log,
	// and the reason says no more than that (DESIGN.md 13.10).
	var entries []report.Key
	underOld := func(address string, after []string) string {
		from, came := moved[address]
		if !came || !slices.Contains(after, address) {
			return ""
		}
		logf("%s: the state has the object that the change moves there as %s", address, from)
		entries = append(entries, report.Key{Key: string(footprint.Addr(from)), Mode: string(footprint.Write), Reason: movedEntry})
		return stillUnderOld
	}
	found := map[string]bool{}
	// drop takes what reading again found at an address, where the change has
	// deleted the object, out of the private state.
	drop := func(address string) error {
		logf("%s: the log has the end of its deletion, so what reading again found there is not the object that the state had: it stays out of the state", address)
		less, err := state.Without(ours(), address)
		if err == nil {
			look.write(less)
		}
		return err
	}
	for _, a := range rebuild {
		j := known[a]
		current, exists, err := state.Attribute(ours(), a, j.idKey)
		if err != nil {
			return rep, err
		}
		after, _ := state.Current(ours())
		// A creation that failed leaves its object marked in the state. If that
		// state was pushed before the process died, the object is known.
		tainted, err := state.Tainted(ours(), a)
		if err != nil {
			return rep, err
		}
		from, recorded := origins[a]
		marked := j.errored && tainted && ownMark(rows[a], recorded, from, digests[a], objects[a])
		there := slices.Contains(after, a)
		if there && gone[a] && !j.settled && !j.doubt && !marked && !(j.id != "" && current == j.id) {
			// Nothing was created there, or under another ID.
			if err := drop(a); err != nil {
				return rep, err
			}
			taken, there, exists = append(taken, a), false, false
		}
		// Whether the state settles a creation, also one that the journal has
		// no word of: a person can have put another object there.
		settled := j.settled || j.id == "" && !j.doubt && !j.errored && actions[a] == "create" && settledByState(rows[a], digests[a], objects[a], from)
		if settled && there {
			rule, _ := policy.Rule(typeOf(a))
			if why, differs := look.checked(a, rule); differs {
				look.told(a)
				doubt = append(doubt, a)
				notes = append(notes, "the state has an object at the address since, and "+why+adviceInState(actions[a]))
				continue
			}
		}
		switch {
		case j.settled:
			// The state has the new object. It counts as a create that began
			// and ended.
			found[a] = true
		case j.doubt && !marked:
			seen, why := look.forDoubt(a, j, there)
			if seen == unsure && there && gone[a] {
				// It is not the old object, which is gone. Look for the new
				// one as where the state had none.
				if err := drop(a); err != nil {
					return rep, err
				}
				there = false
				delete(look.advised, a)
				after = slices.DeleteFunc(after, func(b string) bool { return b == a })
				seen, why = look.forDoubt(a, j, false)
			}
			switch seen {
			case imported:
				touched = append(touched, a)
				found[a] = true
			case held:
				found[a] = true
			case absent:
				found[a] = false
			default:
				if why == "" && actions[a] == "replace" && there {
					// What to look for, and how the state settles it: it can
					// where the log says what the state had when the attempt
					// that died began (settledByState).
					if why = stillEarlier; !tx.Dirty {
						why = stillOld
					}
					advice = advice || from.said
				} else if why == "" && actions[a] == "create" && from.said && there {
					why, advice = stillFound, true
				}
				if j.errored {
					why += adviceFailed
					look.told(a)
				}
				doubt = append(doubt, a)
				said := "its creation began and no end is recorded"
				if j.errored {
					said = "its creation was reported as failed, and the state does not have what it left"
				}
				notes = append(notes, cmpOr(j.unseen, said)+why+underOld(a, after))
			}
		case j.id == "":
			// Nothing was created.
		case exists && current == j.id:
			// The state has it, unless the ID is a name that an object of
			// another kind has since.
			if rule, _ := policy.Rule(typeOf(a)); len(rule.ImportCheck) > 0 {
				if why, differs := look.checked(a, rule); differs {
					look.told(a)
					doubt = append(doubt, a)
					advice := adviceInState(actions[a])
					if gone[a] {
						// The entry is of the old object, which went before
						// the new one was made.
						if err := drop(a); err != nil {
							return rep, err
						}
						advice = adviceOther
					}
					notes = append(notes, "its object was created, and the object that has the ID now is another one: "+why+advice)
				}
			}
		case there:
			// The replacement was created, and the object it replaces is still
			// there. One address cannot hold both.
			doubt = append(doubt, a)
			notes = append(notes, "a new object exists beside the one in the state, and the log of this run says how to see its ID"+underOld(a, after))
			logf("%s: a new object exists beside the one in the state; %s", a, look.idOf(a, j, tx.ID))
		default:
			id, err := look.importID(a, j)
			if err != nil {
				// The template needs a value that no plan has, such as a name
				// that the provider made up. The ID in the journal is the
				// provider's own name for the object that was created, and it
				// is what every type without a template is imported by: try
				// it. For a type that is imported by something else, the
				// import fails, and the object is in doubt as before.
				logf("%s: the ID that its type is imported by could not be made (%v); importing by the ID that was recorded", a, err)
				id = j.id
			}
			logf("importing %s", a)
			before := ours()
			if err := head.Import(ctx, a, id); err != nil {
				doubt = append(doubt, a)
				notes = append(notes, "its object was created but could not be imported, and the log of this run says how to see its ID and how the import failed")
				logf("%s: an object was created but could not be imported: %s; %s", a, look.failure(a, j.id, err), look.idOf(a, j, tx.ID))
				continue
			}
			// The journal says that the object was created. Only an object that
			// is certainly of another kind is not taken for it: where nothing
			// can be compared, the ID counts.
			rule, _ := policy.Rule(typeOf(a))
			if why, differs := look.checked(a, rule); differs {
				look.undo(before)
				look.told(a)
				doubt = append(doubt, a)
				notes = append(notes, "its object was created, and the object that has its name now is another one: "+why+adviceOther)
				continue
			}
			touched = append(touched, a)
		}
	}

	if look.broken != nil {
		return rep, fmt.Errorf("write the private state: %w", look.broken)
	}
	crash("recover:imported")

	// 3. Commit what is known now, as an apply does. What is in doubt and has
	// an object in the state stays as the state has it.
	private := ours()
	if unread != nil {
		return rep, fmt.Errorf("read the private state: %w", unread)
	}
	after, err := state.Current(private)
	if err != nil {
		return rep, err
	}
	// An object that the change did create, and that was found and imported
	// since, takes the place of the entry that was to stay.
	for _, a := range slices.Sorted(maps.Keys(keep)) {
		if slices.Contains(after, a) && !slices.Contains(doubt, a) && (!keeps(another, a) || found[a]) {
			delete(keep, a)
			delete(another, a)
			logf("%s: the object that the change created takes the place of the entry in the state; the old one may still be where the provider looked before", a)
		}
	}
	asFound := heldBack(doubt, inState, after, digests)
	cameFrom := heldBackMoved(asFound, doubt, after, moved, digests)
	for a, digest := range keep {
		asFound[a] = digest
		if from, came := moved[a]; came {
			cameFrom = append(cameFrom, from)
		}
	}
	touched = slices.DeleteFunc(touched, func(a string) bool { _, held := asFound[a]; return held || slices.Contains(cameFrom, a) })
	if len(touched) > 0 {
		if err := commit(ctx, shared, tmp, snapshot, private, touched); err != nil {
			rep.Findings = append(rep.Findings, foreignWrite(err, report.Action{Action: "ask_human", Command: []string{"tfbraid", "recover", "-show", tx.ID}})...)
			return rep, fmt.Errorf("commit the recovered state: %w", err)
		}
	}
	crash("recover:committed")
	committed := private

	// 4. What is left of the change? The plan of its own writes says so.
	check, planErr := planAndShow(ctx, head, filepath.Join(tmp, "check.plan"), engine.PlanOptions{Targets: written})
	// The state does not have what recover read there, so nothing that this
	// plan says of it holds: a retry looks again.
	pending := union(pendingChanges(check), slices.Collect(maps.Keys(another)))
	left := map[string]rest{}
	if planErr != nil {
		logf("warning: could not plan the change again, so a retry has to find out what is left of it: %v", planErr)
	} else {
		for _, a := range written {
			left[a] = restNone
			if slices.Contains(pending, a) {
				left[a] = restSome
			}
		}
	}

	// 5. Say in the log how the writes went, before the transaction can end.
	// The state is safe by now. Without this record the log would be silent
	// about a transaction that looks finished, so a failure stops here, and
	// recover is run again.
	if err := opt.recordRecovered(ctx, key, tx, events, committed, asFound, left, doubt, found); err != nil {
		return rep, fmt.Errorf("the state is recovered, but how the writes of transaction %s went could not be recorded. Run recover again: %w", tx.ID, err)
	}
	crash("recover:recorded")
	if len(doubt) > 0 {
		// The reasons are numbered and name no resource: an address is a name
		// from the change, and such a name is data, which the list has, and
		// no part of a message (DESIGN.md 13.10). Nor is the ID of an object,
		// or what an engine printed: the log of the run has those.
		for i, why := range notes {
			logf("%s is in doubt: %s", doubt[i], why)
			notes[i] = fmt.Sprintf("(%d) %s", i+1, why)
		}
		message := "The rest is recovered and in the state. For these resources the real object may exist without the state knowing it. " +
			"Why, in the order in which they are listed: " + strings.Join(notes, "; ") + "." + whatToDo(len(doubt), len(look.advised))
		if advice {
			message += settleAdvice
		}
		rep.Result = report.NeedsAttention
		rep.Transaction.Status = string(registry.Quarantined)
		rep.Findings = []report.Finding{{
			Code: "IN_DOUBT", Blocking: true, Addresses: doubt, Keys: entries, Message: message,
			NextActions: []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-release", tx.ID}}},
		}}
		rep.Findings = append(rep.Findings, entriesKept(keep, another)...)
		rep.Findings = append(rep.Findings, nameTaken(taken)...)
		return rep, nil
	}

	// Nothing is in doubt, and the log says how each write went: the journal
	// up to here is settled. With the state that the apply kept, nothing of
	// the journal was looked at, and nothing is said about it.
	if kept == nil {
		settle(ctx, c, tx.ID, len(all), now, logf)
	}
	crash("recover:settled")

	// 6. Is the change done? A transaction that ends PARTIAL needs attention,
	// whether the plan says what is left or could not be made (13.11).
	final := registry.Partial
	retry := []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", tx.ID}}}
	switch {
	case planErr != nil:
		// Nothing says what is left, so the finding names no address: the
		// retry plans the change again and finds out. Why the plan failed is
		// what the engine printed, which the log has and no report (failedApply).
		rep.Result = report.NeedsAttention
		rep.Findings = []report.Finding{{
			Code: "PARTIAL_APPLY", Blocking: true, NextActions: retry,
			Message: "The state follows the real resources again. Whether the change was applied completely is not known, " +
				"because it could not be planned again. Why is not in this report: " + engine.InTheLog + ". " +
				"The transaction keeps its footprint until it is retried or landed; a retry finds out what is left.",
		}}
	case len(pending) == 0:
		final = registry.Committed
	default:
		rep.Result = report.NeedsAttention
		rep.Findings = []report.Finding{{
			Code: "PARTIAL_APPLY", Blocking: true, Addresses: pending, NextActions: retry,
			Message: "The state follows the real resources again. The change was not applied completely: these are left.",
		}}
	}
	rep.Findings = append(rep.Findings, entriesKept(keep, another)...)
	rep.Findings = append(rep.Findings, nameTaken(taken)...)
	if err := opt.finish(ctx, &rep, tx, final); err != nil {
		return rep, err
	}
	if kept != nil {
		// The shared state has all that the file was kept for.
		if err := os.Remove(kept.file); err != nil {
			logf("warning: the kept state %s could not be removed, and it holds the state without encryption. Remove it: %v", kept.file, err)
		} else {
			logf("removed the kept state %s", kept.file)
		}
	}
	return rep, nil
}

// whatToDo ends the message about resources in doubt: what a person does about
// those whose reason does not say it. advised is the number of the others.
func whatToDo(doubt, advised int) string {
	switch {
	case advised == 0:
		return " Look for them. Import or delete only what you know that this change made, for example by when it was created, and then release the transaction."
	case advised < doubt:
		return " Where a reason says what to do, do that and nothing else. Look for the others, import or delete only what you know that this change made, for example by when it was created, and then release the transaction."
	}
	return " Do what the reasons say, and then release the transaction."
}

// foreignWrite is the finding for an error by which nothing was written to the
// shared state, because someone else had changed what was to be written there.
// The error itself does not name the resources in a report.
func foreignWrite(err error, next report.Action) []report.Finding {
	var foreign *state.ForeignWriteError
	if !errors.As(err, &foreign) {
		return nil
	}
	return []report.Finding{{
		Code: "FOREIGN_WRITE", Blocking: true, Addresses: foreign.Addresses,
		Message:     "These resources changed in the shared state while this run worked with them. It wrote nothing of them there.",
		NextActions: []report.Action{next},
	}}
}

// refusedFile is the finding for the file of the change that a recover cannot
// work with: its key names the file, which the error does not in a report.
func refusedFile(id string, err error) []report.Finding {
	var why unsupported
	var failed *filterError
	switch {
	case errors.As(err, &why):
		why.fix = "" // is for a plan; the error says what helps here
	case errors.As(err, &failed):
		why = unsupported{file: failed.file, what: "a file that git could not make as a checkout has it"}
	default:
		return nil
	}
	f := why.finding()
	f.NextActions = []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-show", id}}}
	return []report.Finding{f}
}

func keeps(keep map[string]string, address string) bool { _, ok := keep[address]; return ok }

// entries returns those of the addresses at which recover writes nothing of
// what it read, with the digest of what the state has there. At each of them the
// provider can have looked in another place than before (movedAway,
// notWhereItWas), so the entry is all that is known of an object that may be
// alive (DESIGN.md 13.7, "Recover" and "The settings of the provider"). another are those among keep of
// the second kind.
//
//   - Reading again found no object. An update, a delete, or a replacement that
//     the last attempt began there was of an object that the provider of the
//     change had found, so what is not there now is gone. A creation says the
//     opposite: the provider had found none. If recover finds what it made, that
//     takes the place of the entry.
//   - What was read (ours) differs from what the state has, and the last
//     attempt had not begun there: it can be another object. One whose ID is its
//     name can be there more than once, in two regions.
//
// there are the addresses at which reading again found an object.
func (from applications) entries(ctx context.Context, head *engine.Dir, now discover.Side, snapshot, ours, key []byte, moved map[string]string, there, addresses []string) (keep, another map[string]string, err error) {
	own, _ := lastAttempt(from.events)
	began := func(address string, creations bool) bool {
		return slices.ContainsFunc(own, func(e coord.Event) bool {
			return e.Address == address && strings.HasPrefix(e.Type, "apply_") && (creations || e.Action != "create")
		})
	}
	gone := filter(addresses, func(a string) bool { return !slices.Contains(there, a) && !began(a, false) })
	found := filter(addresses, func(a string) bool { return slices.Contains(there, a) && !began(a, true) })
	differ, err := state.Changed(snapshot, ours, filter(found, func(a string) bool { return moved[a] == "" }), discover.SameButEmpty)
	if err != nil {
		return nil, nil, err
	}
	was, err := state.ObjectDigests(snapshot, key, slices.Collect(maps.Values(moved)))
	if err != nil {
		return nil, nil, err
	}
	is, err := state.ObjectDigests(ours, key, found)
	if err != nil {
		return nil, nil, err
	}
	differ = append(differ, filter(found, func(a string) bool { return moved[a] != "" && was[moved[a]] != is[a] })...)
	away, err := from.movedAway(ctx, head, now, snapshot, moved, slices.Concat(gone, differ))
	if err != nil {
		return nil, nil, err
	}
	before, err := from.notWhereItWas(ctx, now, snapshot, ours, moved, without(gone, away))
	if err != nil {
		return nil, nil, err
	}
	if keep, err = state.Digests(snapshot, key, union(away, before)); err != nil {
		return nil, nil, err
	}
	another = maps.Clone(keep)
	maps.DeleteFunc(another, func(a, _ string) bool { return !slices.Contains(differ, a) })
	return keep, another, nil
}

// movedAway returns those of the addresses at which the configuration of the
// change has another provider than the state names, or gives that one other
// settings than a configuration that the object can have been made with: it can
// then look in another region or account.
//
// Where the change cannot be planned, its plan does not say which provider a
// module inherits, or nothing says what the settings were, the address counts
// as such a one: an entry too many is found by the next plan, and one that is
// lost by nobody.
func (from applications) movedAway(ctx context.Context, head *engine.Dir, now discover.Side, snapshot []byte, moved map[string]string, addresses []string) ([]string, error) {
	if len(addresses) == 0 {
		return nil, nil
	}
	made, _, err := state.Providers(snapshot)
	if err != nil {
		return nil, err
	}
	plan, planErr := planAndShow(ctx, head, filepath.Join(from.tmp, "providers.plan"), engine.PlanOptions{})
	if planErr != nil {
		from.plan.logf("warning: could not plan the change to learn which providers it uses: %v", planErr)
	}
	var out, same []string // same: the provider that the state names
	for _, a := range addresses {
		by := made[cmpOr(moved[a], a)]
		other := planErr != nil && !builtIn(by.Source)
		if !other && planErr == nil {
			if other, err = otherProvider(plan, a, by, from.tofu); err != nil {
				return nil, err
			}
		}
		if other {
			out = append(out, a)
		} else if !builtIn(by.Source) {
			same = append(same, a)
		}
	}
	if len(same) == 0 {
		return out, nil
	}
	before, all, err := from.sides(ctx)
	if err != nil {
		return nil, err
	}
	return append(out, filter(same, func(a string) bool {
		return !all || slices.ContainsFunc(before, func(s discover.Side) bool {
			return !sameSettings(s, now, made[cmpOr(moved[a], a)], from.tofu)
		})
	})...), nil
}

// entriesKept returns the notes for the entries that recover keeps: another
// has those of keep at which it read something else than the state has.
func entriesKept(keep, another map[string]string) (out []report.Finding) {
	if missing := filter(slices.Sorted(maps.Keys(keep)), func(a string) bool { return !keeps(another, a) }); len(missing) > 0 {
		out = append(out, keptEntries(missing))
	}
	if len(another) > 0 {
		out = append(out, otherObject(slices.Sorted(maps.Keys(another))))
	}
	return out
}

// nameTaken is the note for the addresses whose object the change deleted and
// at which reading again found one all the same.
func nameTaken(addresses []string) []report.Finding {
	if len(addresses) == 0 {
		return nil
	}
	return []report.Finding{{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "The change deleted the objects of these resources, and the log has the end of it. Reading them again found an object all the same, " +
			"which is not in the state: one that this change does not know has the name since, or the provider answers so for whatever it is asked. " +
			"If the change creates the resource again, it will meet that object. Look whose it is before you apply the change again, and do not import or delete it unless it is yours.",
	}}
}

// keptEntries is the note for what elsewhere returns.
func keptEntries(addresses []string) report.Finding {
	return report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: addresses,
		Message: "Reading these resources again found no object, and the log has no sign that the change had found one there. The change gives them another " +
			"provider configuration than the state names, such as another alias, or that one other settings, such as another region or account, " +
			"or a change from before this one did so and was merged without an apply, or tfbraid could not tell whether one did. " +
			"So the objects may still be where the provider looked before, and the state keeps its entries. " +
			"Where the change is applied later, what it creates takes the place of such an entry.",
	}
}

// readsPointer refuses a configuration that reads a pointer of Git LFS in the
// checkout. Modules count once init has recorded them.
func readsPointer(checkout, rootDir string, tofu bool) (discover.Config, error) {
	cfg, err := discover.Load(checkout, rootDir, tofu)
	if err != nil {
		return nil, err
	}
	if file := lfsPointerRead(checkout, cfg); file != "" {
		return nil, unsupported{file: file, what: pointerRead}
	}
	return cfg, nil
}

// convertedChange is the error of a recover whose change has configuration that a
// filter made (conversions.configuration). far says how far recover got.
func convertedChange(far, id string, err error) error {
	return fmt.Errorf("%s. Transaction %s has not ended: %w. "+
		"Compare its resources with the state yourself (tfbraid recover -show %s), put the state right, and end it with \"tfbraid recover -release %s\"", far, id, err, id, id)
}

// noContent is the error of a recover that has no checkout of the change.
//
// Recover does not go on with a pointer in place of the content. It would
// believe a plan that was made from it (DESIGN.md 13.7, "Filters").
func noContent(id string, err error) error {
	ways := ""
	pointer, failed := unsupported{}, (*filterError)(nil)
	lfs := func() bool {
		return errors.As(err, &pointer) && (pointer.what == pointerLeft || pointer.what == pointerRead) || errors.As(err, &failed) && failed.lfs
	}
	if errors.As(err, &pointer) {
		pointer.fix = "" // is for a plan: the ways on from here follow
		err = pointer
	}
	if errors.As(err, &failed) {
		ways = " Make the filter work here, and run recover again."
	}
	if lfs() {
		ways = fmt.Sprintf(" There are two ways on. Make Git LFS reach its server from here, and run recover again. "+
			"Or, if neither the configuration nor a provider reads the file, name it or its directory in lfs.leave of %s, merge that, "+
			"and run recover again with -base and the base branch, such as origin/main after a fetch.", config.Path)
	}
	return fmt.Errorf("recover has done nothing, and transaction %s is as it was: the files of its change cannot be had.%s The reason: %w", id, ways, err)
}

// settle says in the journal that a run of recover went through its first n
// events and left nothing in doubt (journal_settled). A later run, after a
// retry that died as well, then does not take up again what the attempts
// before that retry left open (unsettled). Without the mark the journal is as
// good as before, and the later run reads the open creations of those
// attempts once more: a mark that is not stored is only a warning.
func settle(ctx context.Context, c coord.Coordinator, id string, n int, now time.Time, logf func(format string, args ...any)) {
	mark := coord.Event{At: now, Type: eventJournalSettled, IDKey: eventsKey, IDValue: strconv.Itoa(n)}
	if err := c.AppendEvent(ctx, id, mark); err != nil {
		logf("warning: could not record that the journal of transaction %s is settled: %v", id, err)
	}
}

// shown is the finding of recover -show: what the log says about a
// transaction, and what it does not say. Nothing but the log is read, so a
// creation is listed whenever its object may exist without the state knowing
// it; recover itself looks at the state and at the real resources.
//
// A transaction that is PARTIAL has ended its attempt, by itself or through
// recover, and what it did is in the state: of its creations without an event
// only one that is recorded as in doubt is listed. For any other, a creation
// without a start in the journal is listed as well, unless the journal is
// known to be complete (unjournalled). A creation with a start and no end is listed if it
// is open as recover reads the journal (unsettled): not one that a run of
// recover has settled.
func shown(tx registry.Tx, written []string, records []coord.Write, events []coord.Event) report.Finding {
	// What every attempt did, and what is open of it (unsettled).
	known, left := journal(events), journal(unsettled(events))
	_, complete := lastAttempt(events)
	unseen := map[string]journalled{}
	for a, j := range unjournalled(records, events, nil, tx.Dirty) {
		switch i := slices.IndexFunc(records, func(r coord.Write) bool { return r.Address == a }); {
		case tx.Status == registry.Partial && records[i].Outcome != "in_doubt":
			// What the attempt did is in the state. Only what it recorded as
			// in doubt itself is not: an apply by a tfbraid that ended
			// PARTIAL although its engine had not ended a creation.
		case j.unseen == unseenApplied && known[a].created:
			// What an earlier attempt created, and recorded, has its end in
			// the journal of that attempt. Its object is in the state, which
			// is not read here.
		default:
			unseen[a] = j
		}
	}
	var doubt []string
	started, open, silent := 0, 0, 0
	for _, a := range written {
		if known[a].started {
			started++
		}
		_, gap := unseen[a]
		switch {
		case gap:
			silent++
		case left[a].doubt:
			open++
		default:
			continue
		}
		doubt = append(doubt, a)
	}
	message := fmt.Sprintf("The transaction is %s. Of the %d resources that it was to change, the journal has a start for %d. ", tx.Status, len(written), started)
	switch {
	case tx.Status == registry.Partial:
		message += "What it did is in the state. "
	case complete:
		message += "The apply recorded that its journal is complete: what has no start in it was not begun. "
	default:
		message += "The journal is not known to be complete: the apply did not record that every event of its engine was stored. " +
			"So a resource without a start may have been changed all the same. "
	}
	message += fmt.Sprintf("The listed ones are creations whose real objects may or may not exist: for %d the journal has a start and no end", open)
	if silent > 0 {
		message += fmt.Sprintf(", and for %d it has no event that says whether the creation began", silent)
	}
	message += ". This reads the log only. Recover looks at the state and at the real resources, " +
		"and for the object of such a creation if the rule of its type has a natural key and an import ID."
	return report.Finding{
		Code: "IN_DOUBT", Blocking: true, Addresses: doubt, Message: message,
		NextActions: []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", tx.ID}}},
	}
}

// keptState is the private state that an apply kept when the backend refused
// it (ApplyOptions.KeepState), checked against the log.
type keptState struct {
	file string
	data []byte
	// written are the addresses that the apply was to write, and base has the
	// digests of what its snapshot had there.
	written []string
	base    map[string]string
}

// readKept reads the file that the apply of a transaction kept, and refuses
// any other: the journal has a digest of the file, keyed and bound to the ID
// of the transaction (keepState). A file that was changed since, the file of
// another transaction, and a file of which the log knows nothing all fail
// here. So does one that is older than what the transaction did last: after a
// later attempt applied, the file no longer says what there is.
func readKept(file string, key []byte, id string, events []coord.Event) (*keptState, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read the kept state: %w", err)
	}
	last := -1
	for i, e := range events {
		if e.Type == eventStateKept {
			last = i
		}
	}
	switch {
	case last < 0:
		return nil, fmt.Errorf("the log has no digest of a kept state for transaction %s, so %s cannot be taken for one. "+
			"Only the file that an apply with -keep-state wrote for this transaction is taken. Without -state, recover works from the log and the real resources", id, file)
	case !hmac.Equal([]byte(keptDigest(key, id, data)), []byte(events[last].IDValue)):
		return nil, fmt.Errorf("%s is not the state that the apply of transaction %s kept: its digest is not the one in the log. "+
			"It was changed after it was written, or it is the file of another transaction. Without -state, recover works from the log and the real resources", file, id)
	case last != len(events)-1:
		return nil, fmt.Errorf("transaction %s went on after %s was kept: the file is older than what was applied last. "+
			"Without -state, recover works from the log and the real resources", id, file)
	}
	k := &keptState{file: file, data: data, base: map[string]string{}}
	for i := last - 1; i >= 0 && events[i].Type == eventStateBase; i-- {
		k.base[events[i].Address] = events[i].IDValue
		k.written = append(k.written, events[i].Address)
	}
	if len(k.written) == 0 {
		return nil, fmt.Errorf("the log of transaction %s does not say what the apply was to write when it kept %s. "+
			"Without -state, recover works from the log and the real resources", id, file)
	}
	slices.Sort(k.written)
	return k, nil
}

// commit merges the instances that the apply wrote from the kept state into
// the shared state, like the commit that the backend refused (DESIGN.md 13.7).
// theirs is the shared state now, and records are the writes of the
// transaction as the log has them.
//
// The snapshot of the apply is gone, and the log has its digests. A written
// instance of the shared state must be what the snapshot had, what the file
// has, because a push got through after all, or what this transaction
// recorded there itself, when a recover without the file committed what it
// read. Anything else was written by someone else, and nothing is pushed.
// From here on the merge is the one of any commit, against the shared state
// as it is now, so that a change during the merge is found, too. Nothing but
// the written instances is taken from the file: its data sources are older
// than those of the shared state.
func (k *keptState) commit(ctx context.Context, shared *engine.Dir, tmp string, theirs, key []byte, records []coord.Write) error {
	now, err := state.Digests(theirs, key, k.written)
	if err != nil {
		return err
	}
	ours, err := state.Digests(k.data, key, k.written)
	if err != nil {
		return fmt.Errorf("%s: %w", k.file, err)
	}
	var foreign []string
	for _, a := range k.written {
		i := slices.IndexFunc(records, func(r coord.Write) bool { return r.Address == a && r.Outcome != "" })
		if now[a] != k.base[a] && now[a] != ours[a] && (i < 0 || now[a] != records[i].AfterDigest) {
			foreign = append(foreign, a)
		}
	}
	if foreign != nil {
		return &state.ForeignWriteError{Addresses: foreign}
	}
	snapshot, err := state.WithoutData(theirs)
	if err != nil {
		return err
	}
	mine, err := state.WithoutData(k.data)
	if err != nil {
		return fmt.Errorf("%s: %w", k.file, err)
	}
	return commit(ctx, shared, tmp, snapshot, mine, k.written)
}

// sighting is what looking for the object of a create without a recorded end
// gave.
type sighting int

const (
	// unsure: nothing certain. A person has to look.
	unsure sighting = iota
	// held: the state has the object that the configuration names.
	held
	// imported: the object exists, and the private state has it now.
	imported
	// absent: there is no such object, so the create did not happen.
	absent
)

// lookup finds real objects for recover by what the policy says about their
// type (DESIGN.md 13.4, 13.7): the ID that the type is imported by, made from
// planned values, and for a create without a recorded end the natural key,
// which says that at most one object has those values.
//
// The values come from a plan of the configuration that was applied, in the
// private workspace. They go into the import ID, which goes to the engine and
// nowhere else: not into the log, a report, or a message.
type lookup struct {
	ctx    context.Context
	logf   func(format string, args ...any)
	head   *engine.Dir
	policy *verify.Policy
	ours   func() []byte
	// before are the addresses that the state had before recover imported
	// anything.
	before []string
	// plan makes the plan when the first value is asked for: most transactions
	// need none.
	plan func() (*tfjson.Plan, error)
	// without makes a plan as if the state had no object at the address.
	without func(address string) (*tfjson.Plan, error)
	// untouched reports whether the object that the private state has at an
	// address, read again, is just what the last attempt found there.
	untouched func(address string) bool
	// set writes the private state, and broken is why it could not be written:
	// nothing may be committed from it then.
	set    func(data []byte) error
	broken error
	// action returns what the change does at an address.
	action func(address string) string
	// advised are the addresses whose reason says what a person does.
	advised map[string]bool
}

// typeOf returns the resource type of the instance at an address, or "".
func typeOf(address string) string {
	tokens, err := footprint.SplitAddress(address)
	if n := len(tokens); err == nil && n > 0 && strings.HasPrefix(tokens[n-1], "[") {
		tokens = tokens[:n-1]
	}
	if err != nil || len(tokens) < 2 {
		return ""
	}
	return tokens[len(tokens)-2]
}

// templated returns the addresses whose type the policy gives an import ID.
func (l *lookup) templated(addresses []string) []string {
	var out []string
	for _, a := range addresses {
		if rule, _ := l.policy.Rule(typeOf(a)); rule.ImportID != "" {
			out = append(out, a)
		}
	}
	return out
}

// change returns what the plan says about the current object at an address.
func (l *lookup) change(address string) (*tfjson.Change, error) {
	plan, err := l.plan()
	if err != nil {
		return nil, errors.New("the change could not be planned")
	}
	return changeAt(plan, address)
}

// changeAt returns what a plan says about the current object at an address.
func changeAt(plan *tfjson.Plan, address string) (*tfjson.Change, error) {
	for _, rc := range plan.ResourceChanges {
		if rc.Address == address && rc.Mode == tfjson.ManagedResourceMode && rc.DeposedKey == "" && rc.Change != nil {
			return rc.Change, nil
		}
	}
	return nil, errors.New("a plan of the change does not have the resource")
}

// importID returns the ID to import the object at an address by: the one that
// the journal has, or for a type with a template the template filled in. An
// attribute that the journal tells comes from there, because the plan cannot
// know it before the object exists. All others are planned values.
func (l *lookup) importID(address string, j journalled) (string, error) {
	rule, _ := l.policy.Rule(typeOf(address))
	if rule.ImportID == "" {
		return j.id, nil
	}
	return rule.FillImportID(func(attribute string) (string, error) {
		if attribute == j.idKey && j.id != "" {
			return j.id, nil
		}
		change, err := l.creation(address)
		if err != nil {
			return "", fmt.Errorf("has no value to take: %w", err)
		}
		return verify.Value(change.After, change.AfterUnknown, change.AfterSensitive, attribute)
	})
}

// idOf says for the log of the run which object the journal has for an
// address: with its ID for a type whose ID a report has as well
// (verify.Shown), and for any other with the command that prints it.
func (l *lookup) idOf(address string, j journalled, tx string) string {
	if (verify.Shown{Policy: l.policy}).ID(typeOf(address)) {
		return "its ID is " + j.id
	}
	return "\"tfbraid show -object-ids " + tx + "\" prints its ID"
}

// failure says why an import failed, for the log of the run. What the engine
// printed names the ID that it was asked for, so for an ID that was made from
// planned values only the command and how it ended are told, in the log as
// well. An ID from the journal, id, is left out of it unless the log may have
// it (idOf). A report gets none of it.
func (l *lookup) failure(address, id string, err error) string {
	if rule, _ := l.policy.Rule(typeOf(address)); rule.ImportID == "" {
		said := firstLine(err)
		if id != "" && !(verify.Shown{Policy: l.policy}).ID(typeOf(address)) {
			said = strings.ReplaceAll(said, id, "(withheld)")
		}
		return said
	}
	var failed *engine.Error
	if errors.As(err, &failed) {
		return fmt.Sprintf("%s: %v", failed.Command, failed.Err)
	}
	return "the import failed"
}

// forDoubt looks for the object of a create that has no usable end in the
// journal. exists says whether the state has an object at the address. Only
// a certain answer counts; why says, for the report, what stood in the way of
// one, and holds no value of the resource.
func (l *lookup) forDoubt(address string, j journalled, exists bool) (seen sighting, why string) {
	rule, _ := l.policy.Rule(typeOf(address))
	switch {
	case len(rule.NaturalKey) == 0 || rule.ImportID == "":
		// Nothing says that at most one object has these values, or how to
		// find it.
		return unsure, ""
	case j.errored:
		// A create that failed can leave an object that is not complete. The
		// engine marks it for replacement in its state, and an import would
		// bring it back without the mark.
		return unsure, ""
	}
	doubtful := func(format string, args ...any) (sighting, string) {
		return unsure, ", and looking for the object gave no certain answer: " + fmt.Sprintf(format, args...)
	}
	if exists {
		// As after an earlier run of recover that found it, or when the ID of
		// the type is its name.
		change, err := l.change(address)
		if err == nil {
			err = named(change, rule)
		}
		if err != nil {
			return doubtful("the state has an object at the address, and %v", err)
		}
		// Where the name is the ID, reading again finds whichever object has
		// the name now, and that can be of another kind. The old object, as
		// the attempt found it, is none of that: it was not replaced.
		if l.untouched == nil || !l.untouched(address) {
			if why, _ := l.checked(address, rule); why != "" {
				l.told(address)
				action := ""
				if l.action != nil {
					action = l.action(address)
				}
				return doubtful("the state has an object at the address, and %s%s", why, adviceInState(action))
			}
		}
		return held, ""
	}
	id, err := l.importID(address, journalled{})
	if err != nil {
		return doubtful("the ID that its type is imported by could not be made: %v", err)
	}
	l.logf("looking for %s, whose creation has no recorded end", address)
	before := l.ours()
	switch err := l.head.Import(l.ctx, address, id); {
	case errors.Is(err, engine.ErrNoObject) && j.created && j.unseen != "":
		return doubtful("no object was found. Does recover run with the account and region of the apply?")
	case errors.Is(err, engine.ErrNoObject) && j.created:
		return doubtful("the journal has the end of its creation, and no object was found. Does recover run with the account and region of the apply?")
	case errors.Is(err, engine.ErrNoObject):
		l.logf("%s does not exist: its creation did not happen", address)
		return absent, ""
	case err != nil:
		l.logf("looking for %s failed: %s", address, l.failure(address, "", err))
		return doubtful("the import that looks for it failed, and the log of this run says how")
	}
	if other := l.twice(address); other != "" {
		l.undo(before)
		l.told(address)
		l.logf("the object that was found for %s is in the state already, as %s", address, other)
		return doubtful("the object that was found is in the state already, at another address, which the log of this run names%s", adviceElsewhere)
	}
	if why, differs := l.checked(address, rule); why != "" {
		l.undo(before)
		l.told(address)
		l.logf("an object was found by the name of %s, and it is not taken for the one that was to be created: %s", address, why)
		if differs {
			return doubtful("an object of that name was found, and %s%s", why, adviceOther)
		}
		return doubtful("an object of that name was found, and %s%s", why, adviceCompare)
	}
	l.logf("%s exists: it is imported", address)
	return imported, ""
}

// checked compares the object that the private state has at address with what
// the creation there was to make: the attributes that the rule of the type
// lists in `import_check` (DESIGN.md 13.7). why is empty if each has the
// planned value. differs says that one certainly has another; otherwise the
// comparison could not be made. No value is in why.
func (l *lookup) checked(address string, rule verify.Rule) (why string, differs bool) {
	if len(rule.ImportCheck) == 0 {
		return "", false
	}
	change, err := l.creation(address)
	for _, attribute := range rule.ImportCheck {
		if err != nil {
			why = cmpOr(why, "its "+attribute+" could not be compared: "+err.Error())
			continue
		}
		want, err := verify.Value(change.After, change.AfterUnknown, change.AfterSensitive, attribute)
		if err != nil {
			why = cmpOr(why, "the planned "+attribute+" "+err.Error())
			continue
		}
		switch have, ok, err := state.Attribute(l.ours(), address, attribute); {
		case err != nil || !ok:
			why = cmpOr(why, "its "+attribute+" could not be compared: the object does not have it as a text")
		case have != want:
			return "its " + attribute + " is not the planned one", true
		}
	}
	return why, false
}

// creation returns what a plan says of the creation of the object at address.
// Where the state has an object there, the plan is made without it: beside an
// object, an attribute that the configuration leaves to the provider would have
// the value of that very object as its planned one.
func (l *lookup) creation(address string) (*tfjson.Change, error) {
	if change, err := l.change(address); err != nil || change.Actions.Create() {
		return change, err
	}
	if l.without == nil {
		return nil, errors.New("a plan of the change does not create the resource")
	}
	plan, err := l.without(address)
	if err != nil {
		return nil, errors.New("the change could not be planned")
	}
	change, err := changeAt(plan, address)
	if err == nil && !change.Actions.Create() {
		return nil, errors.New("a plan of the change does not create the resource")
	}
	return change, err
}

// undo takes an object out of the private state that an import has just put
// there and that is not the one of the change: before is the state from before
// the import. Left there, it would count as an object at the address, and the
// shared state would keep the entry of an object that is gone (heldBack).
func (l *lookup) undo(before []byte) {
	if l.set != nil {
		l.write(before)
	}
}

// write writes the private state. The first failure stays: the file can be cut
// off after it, whatever is written later.
func (l *lookup) write(data []byte) {
	if err := l.set(data); err != nil && l.broken == nil {
		l.broken = err
	}
}

// told keeps that the reason of a doubt says itself what a person does.
func (l *lookup) told(address string) {
	if l.advised == nil {
		l.advised = map[string]bool{}
	}
	l.advised[address] = true
}

// What a person does about an object that was found and not taken. The advice
// for every other doubt, to import or delete what is found, would harm an
// object of somebody else.
const (
	adviceOther = ". It is probably not what this change made: do not import or delete it. " +
		"Give the resource of the change another name, and release the transaction"
	adviceCompare = ". It can be what this change made or somebody else's: compare it with the change first. " +
		"Import it only if it is the right one, and delete it only if this change made it"
	adviceElsewhere = ". It is managed there: do not import or delete it. " +
		"Give the resource of the change another name, or take it out of the change, and release the transaction"
	// A creation that failed. That its name is taken is an ordinary reason.
	adviceFailed = ". The name can be taken, which is an ordinary reason for that: do not import or delete an object that has it, " +
		"unless you know that this change made it, for example by when it was created. If it is somebody else's, " +
		"give the resource of the change another name, or take it out of the change. Then release the transaction"
	otherInState = "If it is somebody else's, take the entry of exactly this address out of the state (terraform state rm), which changes no real object, " +
		"give the resource of the change another name, and release the transaction. Delete no object"
)

// adviceInState says what a person does about an object that the state has at
// an address, where it is not known which one it is. action is what the change
// does there.
func adviceInState(action string) string {
	if action == "create" {
		return ". Look whose it is. If this change made it, leave the object and its entry as they are, and release the transaction. " + otherInState
	}
	return ". Look which one it is. If it is the old object, or the right new one, leave the object and its entry as they are, and release the transaction. " + otherInState
}

// named checks that the object which a plan finds in the state at an address
// is the one that the configuration names: every part of the natural key has
// the value that is planned. The natural key is what at most one object has,
// so no second object can be behind the create. The error holds no value.
func named(change *tfjson.Change, rule verify.Rule) error {
	for _, attribute := range rule.NaturalKey {
		have, err := verify.Value(change.Before, nil, change.BeforeSensitive, attribute)
		if err != nil {
			return fmt.Errorf("its %s %w", attribute, err)
		}
		want, err := verify.Value(change.After, change.AfterUnknown, change.AfterSensitive, attribute)
		if err != nil {
			return fmt.Errorf("the planned %s %w", attribute, err)
		}
		if have != want {
			return fmt.Errorf("its %s is not the planned one", attribute)
		}
	}
	return nil
}

// twice returns another address at which the state already had the object
// that was just imported at address, or "". Such an object existed before the
// create: it is someone else's, and one object must not be at two addresses.
func (l *lookup) twice(address string) string {
	ours := l.ours()
	id, ok, err := state.Attribute(ours, address, "id")
	if err != nil || !ok || id == "" {
		return ""
	}
	for _, other := range l.before {
		if other == address || typeOf(other) != typeOf(address) {
			continue
		}
		if have, ok, _ := state.Attribute(ours, other, "id"); ok && have == id {
			return other
		}
	}
	return ""
}

// recordRecovered completes the records of what the transaction writes
// (DESIGN.md 13.3) with what recover found: for each address a digest of what
// the committed state has there, and how its write went. committed is the
// state of recover, and asFound has the digests of the addresses at which
// recover wrote nothing (heldBack): there the state has what it had. found
// says of the creates without a recorded end that recover looked for, or that
// the state settles, whether their object exists. It writes at the
// epoch that recover took the transaction over with, so the process that lost
// the transaction cannot replace it. A transaction without records gets none:
// nothing knows what was there before it.
func (opt RecoverOptions) recordRecovered(ctx context.Context, key []byte, tx registry.Tx, events []coord.Event, committed []byte, asFound map[string]string, left map[string]rest, doubt []string, found map[string]bool) error {
	earlier, err := opt.Coordinator.Writes(ctx, tx.ID)
	if err != nil || len(earlier) == 0 {
		return err
	}
	var recorded []string
	for _, r := range earlier {
		recorded = append(recorded, r.Address)
	}
	after, err := state.Digests(committed, key, recorded)
	if err != nil {
		return err
	}
	for address, digest := range asFound {
		after[address] = digest
	}
	return opt.Coordinator.RecordWrites(ctx, tx.ID, tx.Epoch, recovered(earlier, events, after, left, doubt, found))
}

// recordReleased completes the records before a person's release ends the
// transaction. A quarantined one is taken over first, as recover does, so that
// the process that held it cannot replace them should it wake up. It returns
// the epoch at which the release holds the transaction from then on: the one
// of tx, or the one of the take-over.
func (opt RecoverOptions) recordReleased(ctx context.Context, tx registry.Tx) (epoch int64, err error) {
	c := opt.Coordinator
	epoch = tx.Epoch
	earlier, err := c.Writes(ctx, tx.ID)
	if err != nil {
		return epoch, err
	}
	records, changed := released(earlier)
	if !changed {
		return epoch, nil
	}
	if tx.Status == registry.Quarantined {
		now := PlanOptions{Now: opt.Now}.now()
		var taken int64
		if _, err := coord.Update(ctx, c, func(reg registry.Registry) (next registry.Registry, err error) {
			next, taken, err = registry.TakeOver(reg, tx.ID, now)
			return next, err
		}); err != nil {
			return epoch, err
		}
		epoch = taken
	}
	return epoch, c.RecordWrites(ctx, tx.ID, epoch, records)
}

// recordActor adds to the journal of a transaction that the actor of this run
// ran the command that typ names. What cannot be recorded is not done: the
// answer to "who released this" must not depend on luck.
func (opt RecoverOptions) recordActor(ctx context.Context, id, typ string) error {
	who := opt.Actor
	if who == (registry.Actor{}) {
		// The command always names somebody. A caller that does not is on
		// record all the same, so that every run leaves the same journal.
		who = registry.Actor{Kind: "system", Name: "unknown"}
	}
	err := opt.Coordinator.AppendEvent(ctx, id, coord.Event{
		At: PlanOptions{Now: opt.Now}.now(), Type: typ, IDKey: coord.EventActor, IDValue: who.Kind + ":" + who.Name,
	})
	crash("recover:asked")
	return err
}

// pendingChanges returns the addresses among targets that a plan without
// refresh would still change.
func pendingChanges(plan *tfjson.Plan) []string {
	var out []string
	if plan == nil {
		return nil
	}
	for _, rc := range plan.ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			out = append(out, rc.Address)
		}
	}
	slices.Sort(out)
	return out
}

// finish moves a recovered transaction to its final status, at the epoch at
// which this run holds it: tx.Epoch, which is the epoch that recover took the
// transaction over with, and for a release the epoch that it found or took
// over with (recordReleased). If the registry has another epoch by now,
// another process has taken the transaction over or retried it since, and the
// status is its to set: this run ends with an error and changes nothing
// (DESIGN.md 13.2, "Leases", and 13.3).
//
// A quarantined transaction is released by way of PARTIAL. The release is the
// word of a person and holds whoever has the transaction: it takes the
// transaction over in the very swap that ends it, so there is no time in
// between at which another process could.
func (opt RecoverOptions) finish(ctx context.Context, rep *report.Report, tx registry.Tx, to registry.Status) error {
	now := PlanOptions{Now: opt.Now}.now()
	_, err := coord.Update(ctx, opt.Coordinator, func(reg registry.Registry) (registry.Registry, error) {
		current, ok := reg.Find(tx.ID)
		if !ok {
			return reg, registry.ErrNotFound
		}
		epoch := tx.Epoch
		var err error
		if to == registry.Landed && current.Status == registry.Quarantined {
			if reg, epoch, err = registry.TakeOver(reg, tx.ID, now); err != nil {
				return reg, err
			}
			if reg, err = registry.Advance(reg, tx.ID, epoch, registry.Partial, now, registry.DefaultOptions()); err != nil {
				return reg, err
			}
		}
		return registry.Advance(reg, tx.ID, epoch, to, now, registry.DefaultOptions())
	})
	switch {
	case errors.Is(err, registry.ErrStaleEpoch):
		return fmt.Errorf("transaction %s was taken over or retried by another process while this one worked on it, so its status is not set to %s here. "+
			"tfbraid status shows what became of it: %w", tx.ID, to, err)
	case err != nil && !(to == registry.Landed && errors.Is(err, registry.ErrNotFound)):
		return err
	}
	rep.Transaction.Status = string(to)
	return nil
}
