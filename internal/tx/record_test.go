package tx

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/go-version"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// approvalsOf returns what the journal of a transaction says its attempts
// were approved for, and checks where the events stand: each after the mark
// that begins the journal of its attempt, and before anything was applied.
func (f *applyFixture) approvalsOf(id string) []approval {
	f.t.Helper()
	events, err := f.c.Events(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []approval
	for i, e := range events {
		if e.Type != eventApprovalChecked {
			continue
		}
		var a approval
		if err := json.Unmarshal([]byte(e.IDValue), &a); err != nil || e.Address != "" || e.Action != "" || e.IDKey != "approval" {
			f.t.Fatalf("the event %+v: %v", e, err)
		}
		if i == 0 || events[i-1].Type != eventJournalBegun {
			f.t.Errorf("the event does not follow the mark that begins the journal: %+v", events[:i+1])
		}
		for _, later := range events[i+1:] {
			if later.Type == eventJournalBegun {
				break
			}
			if strings.HasPrefix(later.Type, "apply_") && later.At.Before(e.At) {
				f.t.Errorf("%s of %s is older than the approval", later.Type, later.Address)
			}
		}
		out = append(out, a)
	}
	return out
}

// What an apply was approved for is in the journal of its transaction before
// anything is applied, and in the log of the run: enough to check afterwards,
// against the repository, that what ran is what was approved.
func TestApplyRecordsWhatItWasApprovedFor(t *testing.T) {
	f := newApplyFixture(t)
	tree := func(commit string) string {
		return strings.TrimSpace(f.run(f.repo, "git", "rev-parse", commit+"^{tree}"))
	}

	// On the approval of a plan.
	planned := f.plan("d", f.c)
	var log strings.Builder
	opt := f.options("d")
	opt.Head, opt.AutoApprove, opt.Digest, opt.Log = planned.HeadSHA, false, planned.Transaction.PlanDigest, &log
	rep := f.apply(opt)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v", rep)
	}
	want := approval{Epoch: 1, By: "digest", Base: f.sha("main"), Head: f.sha("d"), Tree: tree("d"), Merged: tree("d"), PlanDigest: planned.Transaction.PlanDigest, Inputs: []string{}}
	if got := f.approvalsOf(rep.Transaction.ID); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("the journal says %+v, want %+v", got, want)
	}
	for _, line := range []string{
		"tfbraid: applying as transaction " + rep.Transaction.ID + ":\n",
		"tfbraid:   head commit " + want.Head + ", tree " + want.Tree + "\n",
		"tfbraid:   base commit " + want.Base + "\n",
		"tfbraid:   the digest given is " + want.PlanDigest + "; the digest of the plan is " + want.PlanDigest + "\n",
		"tfbraid:   engine " + rep.Engine + "\n",
		"tfbraid:   init selected no provider from a registry\n",
		"tfbraid:   init downloaded no module\n",
	} {
		if !strings.Contains(log.String(), line) {
			t.Errorf("the log lacks %q:\n%s", line, log.String())
		}
	}
	// The block comes before the engine applies.
	if block, applying := strings.Index(log.String(), "head commit"), strings.Index(log.String(), "applying 1 changes"); block < 0 || applying < block {
		t.Errorf("the block is not before the apply:\n%s", log.String())
	}

	// With -auto-approve, and with a module that init downloads.
	_, source := moduleRepo(f.fixture)
	t.Setenv("TFBRAID_TEST_RAN", t.TempDir()+"/ran")
	f.branch("module", map[string]string{"call.tf": "module \"m\" {\n  source = \"" + source + "\"\n}\n"})
	log.Reset()
	auto := f.options("module")
	auto.Log = &log
	rep = f.apply(auto)
	if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" {
		t.Fatalf("%+v %+v\n%s", rep, rep.Findings, log.String())
	}
	got := f.approvalsOf(rep.Transaction.ID)
	if len(got) != 1 || got[0].By != "auto-approve" || got[0].Head != f.sha("module") || got[0].Tree != tree("module") ||
		got[0].PlanDigest != rep.Transaction.PlanDigest || !regexp.MustCompile(`^hmac-sha256:[0-9a-f]{64}$`).MatchString(got[0].Fetched) {
		t.Errorf("the journal says %+v", got)
	}
	// The source is quoted and whole: it has no user, and of its query only
	// the ref that was asked for, which is kept.
	for _, line := range []string{
		"tfbraid:   no digest was given (-auto-approve); the digest of the plan is " + rep.Transaction.PlanDigest + "\n",
		"tfbraid:   module \"m\" from " + strconv.Quote(source) + "\n",
	} {
		if !strings.Contains(log.String(), line) {
			t.Errorf("the log lacks %q:\n%s", line, log.String())
		}
	}
	if !strings.Contains(source, "?ref=") || strings.Contains(log.String(), sourceCut) {
		t.Errorf("the source %s, of which nothing is cut:\n%s", source, log.String())
	}

	// A rollback is an apply, and says the same of itself.
	undo := f.rollback(f.rollbackOptions(f.txs()[0].ID))
	if undo.Result != report.OK || undo.Transaction == nil {
		t.Fatalf("%+v %+v", undo, undo.Findings)
	}
	if got := f.approvalsOf(undo.Transaction.ID); len(got) != 1 || got[0].By != "auto-approve" || got[0].Head != undo.HeadSHA || got[0].Base != undo.BaseSHA ||
		got[0].Tree != tree(undo.HeadSHA) || got[0].PlanDigest != undo.Transaction.PlanDigest {
		t.Errorf("the journal of the rollback says %+v, of %+v", got, undo)
	}
}

// So does the repair of reconcile, on the approval of its plan.
func TestRepairRecordsWhatItWasApprovedFor(t *testing.T) {
	f := newApplyFixture(t)
	actor := registry.Actor{Kind: "agent", Name: "test"}
	f.commit(map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e9" }`})
	planned := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor})
	if planned.Transaction == nil {
		t.Fatalf("%+v", planned)
	}
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor, Digest: planned.Transaction.PlanDigest})
	if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Kind != "repair" {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	head := f.sha("main")
	tree := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "main^{tree}"))
	want := approval{
		Epoch: 1, By: "digest", Base: head, Head: head, PlanDigest: planned.Transaction.PlanDigest,
		Tree: tree, Merged: tree, Inputs: []string{},
	}
	if got := f.approvalsOf(rep.Transaction.ID); len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Errorf("the journal of the repair says %+v, want %+v", got, want)
	}
}

// The record comes first: an apply whose coordinator does not take it
// applies nothing, like one whose journal cannot be begun.
func TestApplyNeedsItsApprovalOnRecord(t *testing.T) {
	f, ran := hookFixture(t)
	before := f.state()
	opt := f.options("hook")
	opt.Coordinator = &dropping{Coordinator: f.c, typ: eventApprovalChecked}
	rep, err := Apply(ctx, opt)
	if err == nil || !strings.Contains(err.Error(), "record what the transaction was approved for") {
		t.Fatalf("apply: %+v, %v", rep, err)
	}
	if ran() != "" || f.state() != before {
		t.Errorf("something was applied: ran %q, state %s", ran(), f.state())
	}
	if status := f.status(rep.Transaction.ID); status.Holds() {
		t.Errorf("the transaction holds its reservation: %s", status)
	}
	events, _ := f.c.Events(ctx, rep.Transaction.ID)
	for _, e := range events {
		if strings.HasPrefix(e.Type, "apply_") {
			t.Errorf("the engine reported %s", e.Type)
		}
	}
}

// The log of what an apply runs with has no credential of a module source:
// neither the user information of a URL nor what follows its question mark.
func TestLogOfAnApprovalHasNoCredential(t *testing.T) {
	for source, want := range map[string]string{
		"git::https://user:tok3n@example.invalid/org/mod.git?ref=v1&token=s3cr3t": "git::https://example.invalid/org/mod.git?ref=v1",
		"https://oauth2:tok3n@example.invalid/a.zip":                              "https://example.invalid/a.zip",
		// A password with an "@" of its own: the last one ends the user
		// information, as a URL is read.
		"git::https://user:p@ss-s3cr3t@example.invalid/repo.git": "git::https://example.invalid/repo.git",
		"hg::http://user:s3cr3t@example.invalid/repo":            "hg::http://example.invalid/repo",
		// Without a password, and the form of scp.
		"git::ssh://git@example.invalid/org/repo.git//modules/x?ref=main": "git::ssh://example.invalid/org/repo.git//modules/x?ref=main",
		"git@github.com:org/repo.git":                                     "github.com:org/repo.git",
		"git::tok3n@github.com:org/repo.git?ref=v2.0.1":                   "git::github.com:org/repo.git?ref=v2.0.1",
		// An "@" of the path is no user.
		"git::https://example.invalid/org/repo.git//sub@dir/x?ref=a": "git::https://example.invalid/org/repo.git//sub@dir/x?ref=a",
		// Of a query only ref, and only one that looks like a ref.
		"s3::https://s3.amazonaws.com/bucket/mod.zip?aws_access_key_id=AKIA1&aws_access_key_secret=s3cr3t": "s3::https://s3.amazonaws.com/bucket/mod.zip",
		"git::https://example.invalid/mod.git?sshkey=s3cr3t&ref=0123abc":                                   "git::https://example.invalid/mod.git?ref=0123abc",
		"git::https://example.invalid/mod.git?ref=s3cr3t%20x":                                              "git::https://example.invalid/mod.git",
		"git::https://example.invalid/mod.git?ref=a b":                                                     "git::https://example.invalid/mod.git",
		"git::https://example.invalid/mod.git?xref=s3cr3t":                                                 "git::https://example.invalid/mod.git",
		"git::https://example.invalid/repo.git#frag-s3cr3t":                                                "git::https://example.invalid/repo.git",
		"registry.terraform.io/acme/net/aws":                                                               "registry.terraform.io/acme/net/aws",
		"git::https://example.invalid/org/mod.git":                                                         "git::https://example.invalid/org/mod.git",
		"git::https://example.invalid/org/mod.git?ref=v1.2.3":                                              "git::https://example.invalid/org/mod.git?ref=v1.2.3",
	} {
		got, cut := withoutCredentials(source)
		if got != want || cut != (got != source) || strings.Contains(got, "s3cr3t") || strings.Contains(got, "tok3n") {
			t.Errorf("%s: %q (shortened %t), want %q", source, got, cut, want)
		}
	}
	var log strings.Builder
	opt := ApplyOptions{PlanOptions: PlanOptions{Log: &log}}
	p := &prepared{
		shared: &engine.Dir{Kind: engine.OpenTofu, Version: version.Must(version.NewVersion("1.13.11"))},
		fetchedBy: fetchedSet{
			providers: [][2]string{{"registry.opentofu.org/hashicorp/aws", "6.1.0"}, {"example.invalid/x/y\ntfbraid: forged", "1.0.0\u202e"}},
			modules: []fetchedModule{
				{Key: "net", Source: "registry.terraform.io/acme/net/aws", Version: "1.2.3"},
				{Key: "priv", Source: "git::https://user:tok3n@example.invalid/org/mod.git?ref=v1&token=s3cr3t"},
				// Names that try to write lines of their own.
				{Key: "k\ntfbraid: forged", Source: "git::https://example.invalid/mo d\u2028tfbraid:   head commit 0000, tree 0000", Version: "1\r2"},
			},
		},
	}
	opt.logApproval("TX1", "applying", approval{By: "digest", Base: "b", Head: "h", Tree: "t", PlanDigest: "sha256:p"}, "sha256:p", p)
	for _, line := range []string{
		"tfbraid:   engine opentofu 1.13.11\n",
		`tfbraid:   provider "registry.opentofu.org/hashicorp/aws", version "6.1.0"` + "\n",
		`tfbraid:   provider "example.invalid/x/y\ntfbraid: forged", version "1.0.0\u202e"` + "\n",
		`tfbraid:   module "net" from "registry.terraform.io/acme/net/aws", version "1.2.3"` + "\n",
		`tfbraid:   module "priv" from "git::https://example.invalid/org/mod.git?ref=v1"` + "\n",
		`tfbraid:   module "k\ntfbraid: forged" from "git::https://example.invalid/mo d\u2028tfbraid:   head commit 0000, tree 0000", version "1\r2"` + "\n",
		"tfbraid:   (" + sourceCut + ")\n",
	} {
		if !strings.Contains(log.String(), line) {
			t.Errorf("the log lacks %q:\n%s", line, log.String())
		}
	}
	for _, secret := range []string{"tok3n", "s3cr3t", "user:"} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("the log has %q:\n%s", secret, log.String())
		}
	}
	// Every line of the block is a line of tfbraid: no name made one.
	for line := range strings.Lines(log.String()) {
		if !strings.HasPrefix(line, "tfbraid: applying as transaction TX1:") && !strings.HasPrefix(line, "tfbraid:   ") {
			t.Errorf("a line that the block did not write: %q", line)
		}
	}
	if n := strings.Count(log.String(), "\n"); n != 11 {
		t.Errorf("%d lines:\n%s", n, log.String())
	}
	// The record of the journal has the keyed digest that the plan digest
	// covers, and nothing of the sources.
	key := []byte("key")
	p.bound.fetched, p.headTree = "what init fetched", "t"
	a := opt.approvalOf(key, 3, "b", "h", "sha256:p", p)
	if a.Fetched != "hmac-sha256:"+fetchedDigest(key, "what init fetched") || a.Epoch != 3 || a.Tree != "t" || a.By != "digest" {
		t.Errorf("%+v", a)
	}
	var stored []coord.Event
	j := &attemptJournal{c: recorder{events: &stored}, id: "TX1", epoch: 3, now: opt.now}
	if err := j.approved(ctx, a); err != nil || len(stored) != 1 || stored[0].Type != "approval_checked" || strings.Contains(stored[0].IDValue, "example.invalid") {
		t.Errorf("%+v, %v", stored, err)
	}
}

// recorder is a coordinator that only takes events.
type recorder struct {
	coord.Coordinator
	events *[]coord.Event
}

func (r recorder) AppendEvent(_ context.Context, _ string, e coord.Event) error {
	*r.events = append(*r.events, e)
	return nil
}
