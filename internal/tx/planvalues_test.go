//go:build unix

package tx

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests in this file are about issue 155: the region of a provider comes
// from an option that the environment gives a plan alone, and whatever reads
// objects beside a plan must look there, too.

const importsByName = "version: 1\nrules:\n  - type: stub_object\n    natural_key: [name]\n    import_id: \"{name}\"\n"

// withPlanValues runs a test with the region in a file and as a value. The
// variable has a default, with which nothing is found.
func withPlanValues(t *testing.T, test func(t *testing.T, f *applyFixture, p plugin)) {
	for name, option := range map[string]string{
		"a file":  `--var-file "envs/the prod.tfvars" -parallelism=5`,
		"a value": `-var-file=envs/wrong.tfvars -var 'r=us' -var='note=it'\''s $(a) "note"; '`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TF_VAR_r", "us") // the apply of the fixture is a plain one
			f, p := newSettingsFixture(t, stubUSWith("var.r"), map[string]string{
				"l.tf":                 "variable \"r\" { default = \"wrong\" }\nvariable \"note\" { default = \"\" }\n",
				"envs/the prod.tfvars": "r = \"us\"\n",
				"envs/wrong.tfvars":    "r = \"wrong\"\n",
				policyFile:             importsByName,
			})
			os.Unsetenv("TF_VAR_r")
			t.Setenv("TF_CLI_ARGS_plan", option)
			p.will("wrong", "empty")
			test(t, f, p)
		})
	}
}

func TestRepeatedPlanReadsWithTheValuesOfThePlan(t *testing.T) {
	withPlanValues(t, func(t *testing.T, f *applyFixture, p plugin) {
		p.will("us", "named") // somebody renamed it, so the plan is repeated
		f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2")})
		old := p.objects("p")
		f.ok(f.apply(f.options("other")), "update stub_object.p")
		if !strings.Contains(f.raw(), old[0]) || len(p.objects("p2")) != 0 {
			t.Errorf("another object was made: %s", f.raw())
		}
	})
}

func TestRecoverReadsWithTheValuesOfThePlan(t *testing.T) {
	withPlanValues(t, func(t *testing.T, f *applyFixture, p plugin) {
		f.branch("other", map[string]string{"p.tf": renamed(stubObject("p", inUS), "p", "p2"), "q.tf": stubObject("q", inUS)})
		id := f.dies(f.options("other"))
		rep, err := f.recover(id, 24*time.Hour)
		// The provider of the tests forgets an update, so that is left to do.
		if err != nil || len(rep.Findings) != 1 || !slices.Equal(finding(rep, "PARTIAL_APPLY").Addresses, []string{"stub_object.p"}) {
			t.Fatalf("%v: %s %+v", err, f.status(id), rep.Findings)
		}
		// The one is read again, and the other, which was created, imported.
		if now := f.raw(); !strings.Contains(now, p.objects("p")[0]) || !strings.Contains(now, p.objects("q")[0]) {
			t.Errorf("the state: %s", now)
		}
	})
}

func TestReconcileReadsWithTheValuesOfThePlan(t *testing.T) {
	withPlanValues(t, func(t *testing.T, f *applyFixture, p plugin) {
		p.will("us", "named")
		rep := f.reconcile(ReconcileOptions{Engine: f.bin})
		if fd := finding(rep, "STATE_DRIFT"); !slices.Equal(fd.Addresses, []string{"stub_object.p"}) || rep.Reconciliation.Repaired != 1 {
			t.Errorf("%+v", rep.Findings)
		}
		if now := f.raw(); !strings.Contains(now, p.objects("p")[0]) || !strings.Contains(now, "somebody") {
			t.Errorf("the state: %s", now)
		}
	})
}

// Options that contradict each other stop an apply before it reserves anything,
// and every other command that runs an engine. The error has no value in it.
func TestContradictingValuesReserveNothing(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("other", map[string]string{"x.tf": "resource \"terraform_data\" \"x\" {}\n"})
	t.Setenv("TF_CLI_ARGS_plan", "-var=p=secret")
	t.Setenv("TF_CLI_ARGS_import", "-var=p=secret2")
	before := f.raw()
	_, err := Apply(ctx, f.options("other"))
	_, again := Reconcile(ctx, ReconcileOptions{Dir: f.root, Base: "main", Coordinator: f.c, Engine: f.bin})
	for _, err := range []error{err, again} {
		if err == nil || !strings.Contains(err.Error(), "TF_CLI_ARGS_import") || strings.Contains(err.Error(), "secret") {
			t.Errorf("err = %v", err)
		}
	}
	if txs := f.txs(); len(txs) != 0 || f.raw() != before {
		t.Errorf("%+v", txs)
	}
}
