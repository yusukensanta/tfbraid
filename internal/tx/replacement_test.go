//go:build unix

package tx

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The tests in this file are about issue 98: a resource that a transaction
// was to replace, whose process died. The state had an object at the address
// before the transaction as well, so an object there does not say by itself
// that the new one was created; what the state has is compared with the digest
// from before the transaction (DESIGN.md 13.7, "A creation without an event").
//
// They kill a real process at a named point of a replacement, in both orders,
// and then do what a person does who follows the reports.

// The resource that is replaced. Nothing reads it, so that an object which is
// imported by hand, and has no attributes yet, breaks no output.
const (
	replacedName    = "g"
	replacedAddress = "terraform_data." + replacedName
)

// The two orders of a replacement.
const (
	destroyFirst = "destroy, then create"
	createFirst  = "create before destroy"
)

// replacing is the configuration of the resource in a pull request that
// replaces it, as the file l.tf of the fixture.
func replacing(order string) map[string]string {
	lifecycle := ""
	if order == createFirst {
		lifecycle = "  lifecycle {\n    create_before_destroy = true\n  }\n"
	}
	return map[string]string{"l.tf": "locals { l = \"v0\" }\nresource \"terraform_data\" \"g\" {\n  input            = local.l\n  triggers_replace = \"again\"\n" + lifecycle + "}\n"}
}

// doubtAbout returns what a report of recover says about an address that it
// leaves in doubt, and whether it does. The reasons of a finding are numbered
// in the order of its addresses, and name none: an address is data of a
// report, and no part of a message (DESIGN.md 13.10).
func doubtAbout(rep report.Report, address string) (why string, doubt bool) {
	for _, fd := range rep.Findings {
		at := slices.Index(fd.Addresses, address)
		if fd.Code != "IN_DOUBT" || at < 0 {
			continue
		}
		_, why, _ = strings.Cut(fd.Message, fmt.Sprintf("(%d) ", at+1))
		if next := strings.Index(why, fmt.Sprintf("; (%d) ", at+2)); next >= 0 {
			why = why[:next]
		}
		why, _, _ = strings.Cut(why, ". Look for them")
		return why, true
	}
	return "", false
}

func TestRecoverAReplacement(t *testing.T) {
	engineBinary(t)
	deaths := []struct {
		name string
		// point is where the process of the apply is killed.
		point string
		// lost: the coordinator takes no event of the address, and the process
		// dies when its engine has ended, before it commits.
		lost bool
		// only: the order in which the point is what the name says.
		only string
		// created: the journal has the end of the creation, with the ID of the
		// new object. Then the object is known, and only its place in the
		// state is open.
		created bool
		// gone: the person first finds that the old object does not exist any
		// more, and takes it out of the state.
		gone bool
	}{
		{name: "(a) before the engine touched the address", point: "apply:applying"},
		{name: "(b) the old object is destroyed, the creation has no event", point: "apply:apply_complete:delete", only: destroyFirst, gone: true},
		{name: "(b) the creation began and has no end", point: "apply:apply_start:create"},
		{name: "(b) the new object exists, the old one is not destroyed yet", point: "apply:apply_complete:create", only: createFirst, created: true},
		{name: "(c) the new object exists, before the commit", point: "apply:applied", created: true},
		{name: "(c) the new object exists, before the commit, and the journal lost the events of the address", lost: true},
	}
	for _, order := range []string{destroyFirst, createFirst} {
		for _, death := range deaths {
			if death.only != "" && death.only != order {
				continue
			}
			t.Run(order+"/"+death.name, func(t *testing.T) {
				t.Parallel()
				f := newApplyFixture(t)
				f.branch("pr", replacing(order))
				old, before := f.attribute(replacedName, "id"), f.digest(replacedName)

				// 1. The apply, and its death.
				var id string
				if death.lost {
					opt := f.options("pr")
					opt.Coordinator = &gapped{Coordinator: f.c, address: replacedAddress}
					id = f.dies(opt)
				} else {
					f.killedAt(crashRun{Op: "apply", Point: death.point, Head: "pr", PR: "o/r#pr"})
					id = f.onlyTx().ID
				}
				events, err := f.c.Events(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				created, _ := createdIn(events, replacedAddress)
				if (created != "") != death.created || created == old {
					t.Fatalf("the journal has %s for the address", eventsOf(events, replacedAddress))
				}
				// Nothing was committed: the state has the object from before, and
				// the log knows what was to be done and what was there.
				if w := f.recorded(id)[replacedName]; w.Action != "replace" || w.BeforeDigest != before || w.Outcome != "" || f.attribute(replacedName, "id") != old || f.digest(replacedName) != before {
					t.Fatalf("after the death: recorded %+v, the state has ID %q, was %q", w, f.attribute(replacedName, "id"), old)
				}
				has := func() string {
					switch got := f.attribute(replacedName, "id"); got {
					case "":
						return "nothing"
					case old:
						return "the old object"
					case created:
						return "the object of the journal"
					case "g-by-hand":
						return "the imported object"
					default:
						return "another object, " + got
					}
				}
				// look runs recover, and says what it made of the address.
				look := func() (doubt bool, why, cell string) {
					t.Helper()
					rep, _ := f.recoverLogged(id)
					why, doubt = doubtAbout(rep, replacedAddress)
					verdict := "not in doubt"
					if doubt {
						verdict = "IN_DOUBT (" + why + ")"
					}
					for _, fd := range rep.Findings {
						if fd.Code == "PARTIAL_APPLY" {
							verdict += fmt.Sprintf(", PARTIAL_APPLY %v", fd.Addresses)
						}
					}
					w := f.recorded(id)[replacedName]
					// The log says what the state has at the address, and what
					// was there before the transaction, whatever recover made
					// of it.
					if w.BeforeDigest != before || w.AfterDigest != f.digest(replacedName) || w.Outcome == "" {
						t.Errorf("recorded %+v; before the transaction %q, and the state has %q", w, before, f.digest(replacedName))
					}
					return doubt, why, fmt.Sprintf("%s; transaction %s; recorded as %s; the state has %s", verdict, f.status(id), w.Outcome, has())
				}
				inDoubt := func(when, cell string, doubt bool) {
					t.Helper()
					if w := f.recorded(id)[replacedName]; !doubt || f.status(id) != registry.Quarantined || w.Outcome != "in_doubt" {
						t.Errorf("%s: %s", when, cell)
					}
				}
				row := []string{order, death.name, eventsOf(events, replacedAddress)}

				// 2. Recover. The state still has the object from before, and
				// that says nothing about the new one: a person has to look.
				doubt, why, cell := look()
				row = append(row, cell)
				inDoubt("the first recover", cell, doubt)
				if f.attribute(replacedName, "id") != old || f.digest(replacedName) != before {
					t.Errorf("the first recover changed what the state has at the address: %s", cell)
				}
				if !death.created && !strings.Contains(why, "The state still has the object that was to be replaced") {
					t.Errorf("the report does not say what to look for: %s", why)
				}

				// 3. The person does nothing: nothing is known that was not.
				doubt, _, cell = look()
				row = append(row, cell)
				inDoubt("a second recover, nothing done", cell, doubt)

				// 4. The person finds that the old object is gone, and takes it
				// out of the state. The creation is then in doubt as any creation
				// without an event at an address without an object is.
				cell = "-"
				if death.gone {
					f.byHand("pr", replacedAddress, "")
					doubt, _, cell = look()
					inDoubt("recover after the old object was taken out of the state", cell, doubt)
					if f.attribute(replacedName, "id") != "" {
						t.Errorf("the state after the old object was taken out: %s", cell)
					}
				}
				row = append(row, cell)

				// 5. The person finds the new object, and puts it into the state
				// in the place of the old one: by the ID that the journal has, if
				// it has one. The state then has another object than before the
				// transaction, and that settles the replacement.
				imported := cmpOr(created, "g-by-hand")
				f.byHand("pr", replacedAddress, imported)
				doubt, _, cell = look()
				row = append(row, cell)
				settled := !doubt && f.status(id) == registry.Partial
				// The object in the state stands for the creation. The log says
				// that the replacement was carried out if the journal has the
				// end of the destroy as well, and else that one half of it was:
				// nothing says what became of the old object.
				want := "failed"
				if slices.ContainsFunc(events, func(e coord.Event) bool {
					return e.Address == replacedAddress && e.Type == "apply_complete" && e.Action == "delete"
				}) {
					want = "applied"
				}
				if w := f.recorded(id)[replacedName]; !settled || w.Outcome != want || f.attribute(replacedName, "id") != imported {
					t.Errorf("recover after the import of the new object: %s; want %s", cell, want)
				}

				// 6. What the report says next: the retry, which finishes the
				// transaction. Where recover does not get on, only the release
				// and a new apply do.
				end := "apply -tx: COMMITTED"
				if !settled {
					released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
					if err != nil || released.Transaction.Status != "LANDED" {
						t.Fatalf("the release: %+v, %v", released, err)
					}
					end = "recover -release, then a new apply: COMMITTED"
				}
				again := f.apply(f.options("pr"))
				if again.Result != report.OK || again.Transaction.Status != "COMMITTED" || settled && again.Transaction.ID != id {
					t.Fatalf("the apply after recover: %+v %+v", again, again.Findings)
				}
				row = append(row, end)
				t.Logf("TABLE | %s |", strings.Join(row, " | "))
				f.run(f.repo, "git", "merge", "-q", "--no-edit", "pr")
				f.land(LandOptions{PRRef: "o/r#pr"})
				f.run(f.root, f.bin, "plan", "-detailed-exitcode")
				if st, err := Status(ctx, f.c, time.Now()); err != nil || len(st.Transactions) != 0 {
					t.Errorf("something is still held: %+v, %v", st.Transactions, err)
				}
			})
		}
	}
}

// A plain creation, at an address where the state had nothing, is killed while
// it is under way: the journal has its start and no end. A person who finds
// the object imports it, and the state then settles the creation as it
// settles one that has no event at all (DESIGN.md 13.7, "The state decides
// first"). Without the import nothing is known, and it stays in doubt.
func TestRecoverACreationWithAStartAndNoEnd(t *testing.T) {
	engineBinary(t)
	const address, begun = "terraform_data.slow", "its creation began and no end is recorded"
	for _, imports := range []bool{false, true} {
		name := "the person finds nothing"
		if imports {
			name = "the person imports the object"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newApplyFixture(t)
			// The creation takes its time: a provisioner waits for a file.
			gate := filepath.Join(t.TempDir(), "go-on")
			f.branch("pr", map[string]string{"slow.tf": `resource "terraform_data" "slow" {
  input = "slow1"
  provisioner "local-exec" {
    command = "while [ ! -e '` + gate + `' ]; do sleep 0.1; done"
  }
}
`})
			f.killedAt(crashRun{Op: "apply", Point: "apply:apply_start:create", Head: "pr", PR: "o/r#pr"})
			id := f.onlyTx().ID
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if created, started := createdIn(events, address); created != "" || !started {
				t.Fatalf("the journal has %s for the address", eventsOf(events, address))
			}
			if w := f.recorded(id)["slow"]; w.Action != "create" || w.BeforeDigest != "" || w.Outcome != "" || f.attribute("slow", "id") != "" {
				t.Fatalf("after the death: recorded %+v, the state has ID %q", w, f.attribute("slow", "id"))
			}
			// Recover, twice: nothing says whether the object exists.
			for _, run := range []string{"recover", "recover again, nothing done"} {
				rep, log := f.recoverLogged(id)
				why, doubt := doubtAbout(rep, address)
				w := f.recorded(id)["slow"]
				t.Logf("%s: in doubt: %t (%s); transaction %s; recorded as %s; the state has ID %q", run, doubt, why, f.status(id), w.Outcome, f.attribute("slow", "id"))
				if !doubt || why != begun || f.status(id) != registry.Quarantined || w.Outcome != "in_doubt" || w.AfterDigest != "" || f.attribute("slow", "id") != "" {
					t.Fatalf("%s: in doubt: %t (%s), transaction %s, recorded %+v\n%s", run, doubt, why, f.status(id), w, log)
				}
			}
			if !imports {
				// The person finds no object. tfbraid cannot know that, so
				// the release is the way on.
				released, err := Recover(ctx, RecoverOptions{Coordinator: f.c, TxID: id, Release: true})
				if err != nil || released.Transaction.Status != "LANDED" || f.recorded(id)["slow"].Outcome != "in_doubt" {
					t.Errorf("the release: %+v, %v; recorded %+v", released, err, f.recorded(id)["slow"])
				}
				return
			}

			// The person finds the object and imports it. The state has an
			// object where it had none before the transaction.
			f.byHand("pr", address, "slow-by-hand")
			rep, log := f.recoverLogged(id)
			why, doubt := doubtAbout(rep, address)
			w := f.recorded(id)["slow"]
			t.Logf("recover after the import: in doubt: %t (%s); transaction %s; recorded as %s; the state has ID %q", doubt, why, f.status(id), w.Outcome, f.attribute("slow", "id"))
			if doubt || f.status(id) != registry.Partial || len(rep.Findings) != 1 || rep.Findings[0].Code != "PARTIAL_APPLY" ||
				w.Outcome != "applied" || w.BeforeDigest != "" || w.AfterDigest == "" || w.AfterDigest != f.digest("slow") || f.attribute("slow", "id") != "slow-by-hand" {
				t.Fatalf("recover after the import: in doubt: %t (%s), transaction %s, recorded %+v, %+v\n%s", doubt, why, f.status(id), w, rep.Findings, log)
			}
			// The retry gives the object its attributes, and creates nothing.
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			again := f.apply(f.options("pr"))
			if again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" {
				t.Fatalf("the retry: %+v %+v", again, again.Findings)
			}
			for _, w := range again.Writes {
				if w.Action == "create" || w.Action == "replace" {
					t.Errorf("the retry: %s %s", w.Address, w.Action)
				}
			}
			if got := f.attribute("slow", "id"); got != "slow-by-hand" {
				t.Errorf("the object is not the one that was imported: %q", got)
			}
			f.run(f.repo, "git", "merge", "-q", "--no-edit", "pr")
			f.land(LandOptions{PRRef: "o/r#pr"})
			f.run(f.root, f.bin, "plan", "-detailed-exitcode")
			if st, err := Status(ctx, f.c, time.Now()); err != nil || len(st.Transactions) != 0 {
				t.Errorf("something is still held: %+v, %v", st.Transactions, err)
			}
		})
	}
}

// The digest of 13.3 is of the content of an object, not of its identity: an
// object that is read again and has changed outside has another digest, and is
// the same object. Recover reads the object of a replacement in doubt again.
// If it wrote what it read, the state would have another content than before
// the transaction without anything being replaced, and a later run could not
// tell that from a new object. So it does not write there while the
// replacement is in doubt, also not when it dies between its commit and its
// record; what it reads elsewhere is committed as before.
func TestRecoverDoesNotTakeItsOwnReadingForANewObject(t *testing.T) {
	f := newApplyFixture(t)
	change := replacing(destroyFirst)
	change["e.tf"] = `resource "terraform_data" "e" { input = "e1" }`
	f.branch("pr", change)
	old, before := f.attribute(replacedName, "id"), f.digest(replacedName)
	f.killedAt(crashRun{Op: "apply", Point: "apply:applying", Head: "pr", PR: "o/r#pr"})
	id := f.onlyTx().ID

	// Both objects were changed outside since the state was written.
	f.outside(map[string]map[string]string{replacedAddress: {"input": "g-outside"}, "terraform_data.e": {"input": "e-outside"}})
	unchanged := func(when string) {
		t.Helper()
		if f.attribute(replacedName, "id") != old || f.digest(replacedName) != before {
			t.Errorf("%s: the state has another content at %s than before the transaction, and nothing was replaced: %s", when, replacedAddress, f.state())
		}
	}

	// A run of recover that dies when it has committed, before it records.
	f.killedAt(crashRun{Op: "recover", Point: "recover:committed", TxID: id, Later: later})
	if w := f.recorded(id)[replacedName]; w.Outcome != "" || w.AfterDigest != "" {
		t.Fatalf("the killed recover recorded %+v", w)
	}
	// It did commit what it read where nothing is in doubt.
	if got := f.state(); !strings.Contains(got, "e=e-outside") {
		t.Fatalf("the killed recover did not commit what it read: %s", got)
	}
	unchanged("after a recover that was killed")

	for _, run := range []string{"the next recover", "one more recover"} {
		rep, log := f.recoverLogged(id)
		why, doubt := doubtAbout(rep, replacedAddress)
		w := f.recorded(id)[replacedName]
		t.Logf("%s: in doubt: %t (%s); recorded %s; the state has %s", run, doubt, why, w.Outcome, f.state())
		if !doubt || f.status(id) != registry.Quarantined || w.Outcome != "in_doubt" || w.BeforeDigest != before || w.AfterDigest != before {
			t.Errorf("%s: in doubt: %t, transaction %s, recorded %+v\n%s", run, doubt, f.status(id), w, log)
		}
		unchanged("after " + run)
	}
}
