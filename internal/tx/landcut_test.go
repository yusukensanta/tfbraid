//go:build unix

package tx

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// validReport requires that a report follows the published schema.
func validReport(t *testing.T, rep report.Report) {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	schema, err := compiler.Compile("../../docs/spec/report.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Errorf("the report does not follow the schema: %v\n%s", err, doc)
	}
}

// How a landing by pull request comes to stand beside a QUARANTINED
// transaction of its pull request, with an engine. Two transactions of one
// pull request block each other, so the first has to have ended: the first
// commit is applied, and its transaction is landed with -unmerged so that a
// later commit can be applied. The apply of that commit writes the same
// resource again, among others, and is cut off: its transaction is
// QUARANTINED and holds that resource too. Then the pull request is merged,
// and its landing job runs.
//
// The landing finds the first transaction, which has landed, and moves its
// record to the commit of the merge. That is done, and the result is
// needs_attention (exit code 4) with recover for the second transaction,
// which keeps everything that it holds. A recover that cannot settle it
// leaves it QUARANTINED, and the landing says the same again. Once it is
// released, the landing ends ok.
func TestLandByPullRequestAfterALaterApplyWasCutOff(t *testing.T) {
	f := newApplyFixture(t)
	dir := t.TempDir()
	gate, begun, armed := filepath.Join(dir, "gate"), filepath.Join(dir, "begun"), filepath.Join(dir, "armed")
	real := f.bin
	f.branch("pr", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	first := f.ok(f.apply(f.options("pr")), "update terraform_data.d").Transaction.ID
	if rep := f.land(LandOptions{TxID: first, Unmerged: true, Base: "main"}); rep.Transaction.Status != "LANDED" {
		t.Fatalf("%+v", rep)
	}
	before := f.tx(first).LandedSHA

	// The later commit: the same resource again, and one more, whose
	// creation is what the engine is killed in. Nothing else is created
	// before it. An engine that is killed leaves its state as it last wrote
	// it, and engines differ in when they write it: OpenTofu from 1.11 on
	// has not written an earlier creation yet, so that one would be in
	// doubt as well, and the report of the cut would depend on the engine
	// (TestApplyWhoseEngineWasKilledIsLeftToRecover is about that). An
	// update that the state lacks is not in doubt: its object is known.
	f.run(f.repo, "git", "checkout", "-q", "pr")
	f.commit(map[string]string{
		"d.tf":    `resource "terraform_data" "d" { input = "d2" }`,
		"slow.tf": slowAfter(begun, gate, "  depends_on = [terraform_data.d]\n"),
	})
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.killingTheEngine(armed, begun)
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cutOff := f.apply(f.options("pr"))
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(armed)
	f.bin = real
	f.leftToRecoverBy(cutOff, "terraform_data.slow")
	second := cutOff.Transaction.ID
	held := f.tx(second)
	if second == first || !strings.Contains(strings.Join(writtenAddresses(held), " "), "terraform_data.d") {
		t.Fatalf("the second transaction %s (the first is %s) writes %q", second, first, writtenAddresses(held))
	}

	// The merge, and the job that lands by pull request.
	f.run(f.repo, "git", "merge", "-q", "--no-ff", "--no-edit", "pr")
	merged := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main"))
	landing := func(when string) {
		t.Helper()
		rep, err := Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, PRRef: "o/r#pr"})
		if err != nil || rep.Command != "land" || rep.Result != report.NeedsAttention || rep.ExitCode() != 4 ||
			rep.Transaction == nil || rep.Transaction.ID != first || rep.Transaction.Status != "LANDED" || len(rep.Findings) != 1 {
			t.Fatalf("%s: %+v %+v, %v", when, rep, rep.Findings, err)
		}
		passedOverBy(t, rep.Findings[0], second, first, "o/r#pr")
		validReport(t, rep)
		// The record of the first is at the merge, and the second has all
		// that it had: its status, its epoch, and every claim.
		if got := f.tx(first); got.Status != registry.Landed || got.LandedSHA != merged || got.LandedSHA == before {
			t.Errorf("%s: the first transaction is %s, landed at %s; the merge is %s, and it was at %s", when, got.Status, got.LandedSHA, merged, before)
		}
		if got := f.tx(second); !reflect.DeepEqual(got, held) || !got.Status.Holds() {
			t.Errorf("%s: the QUARANTINED transaction changed:\n%+v\nwas\n%+v", when, got, held)
		}
	}
	landing("the landing")
	landing("the job, run again")
	// Another pull request that writes what the second holds is still
	// refused by it, with recover first.
	f.run(f.repo, "git", "checkout", "-q", "-b", "other", "main")
	f.commit(map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d3" }`})
	f.run(f.repo, "git", "checkout", "-q", "main")
	if rep := f.apply(f.options("other")); rep.Result != report.Blocked ||
		!reflect.DeepEqual(finding(rep, "WRITE_WRITE").NextActions[0], report.Action{Action: "recover", Command: []string{"tfbraid", "recover", second}}) {
		t.Errorf("another pull request: %+v %+v", rep, rep.Findings)
	}

	// Recover looks, and cannot say whether the creation that was cut off
	// made an object: the transaction stays QUARANTINED, for a person. The
	// landing answers as before.
	rec, err := f.recover(second, 0)
	if err != nil || rec.Result != report.NeedsAttention || f.status(second) != registry.Quarantined ||
		!reflect.DeepEqual(finding(rec, "IN_DOUBT").NextActions, []report.Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-release", second}}}) {
		t.Fatalf("recover: %+v %+v, %v", rec, rec.Findings, err)
	}
	held = f.tx(second)
	landing("after a recover that left it QUARANTINED")

	// The person releases it. Now the landing of the pull request has
	// nothing to name, and ends ok.
	if rec, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: second, Release: true}); err != nil ||
		rec.Result != report.OK || f.status(second).Holds() {
		t.Fatalf("recover -release: %+v %+v, %v; the transaction is %s", rec, rec.Findings, err, f.status(second))
	}
	rep, err := Land(ctx, LandOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, PRRef: "o/r#pr"})
	if err != nil || rep.Result != report.OK || rep.ExitCode() != 0 || len(rep.Findings) != 0 || rep.Transaction == nil || rep.Transaction.Status != "LANDED" {
		t.Errorf("after the release: %+v %+v, %v", rep, rep.Findings, err)
	}
	validReport(t, rep)
}
