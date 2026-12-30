package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/yusukensanta/tfbraid/internal/footprint"
)

const schemaFile = "../../docs/spec/report.schema.json"

var now = time.Date(2026, 12, 23, 3, 0, 0, 5, time.FixedZone("JST", 9*3600))

// Validate checks a report against the published schema.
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
		t.Fatal(err)
	}
	return schema.Validate(value)
}

func blocked() Report {
	r := New("plan", now)
	r.Result = Blocked
	r.Transaction = &Transaction{
		ID: "01KD4M5Z8Q0V6T3N2B7C9XHJRW", Kind: "change", Status: "PLANNED", BaseSerial: 3,
		PlanDigest: "sha256:3f79bb7b435b05321651daefd374cdc681dc06faa65e374e38337b88ca046dea",
	}
	r.Writes = []Write{
		{Address: "aws_sqs_queue.jobs", Action: "update", Origin: "diff", ChangedPaths: []string{"tags"}, RollbackClass: "reversible"},
		{Address: "aws_x.y[\"a|b`\n<!-- x -->\"]", Action: "delete", Origin: "drift", RollbackClass: "lossy"},
	}
	r.Footprint = []Key{{Key: "addr:aws_sqs_queue.jobs", Mode: "w", Reason: "diff: update"}, {Key: "*", Mode: "r"}}
	r.Findings = []Finding{{
		Code: "WRITE_WRITE", Blocking: true, Message: "Another transaction changes the same resource.",
		Keys: []Key{{Key: "addr:aws_sqs_queue.jobs", Mode: "w"}}, Addresses: []string{"aws_sqs_queue.jobs"},
		ConflictsWith: []TxRef{{Tx: "01KD4M2Y1F5G8H0J3K6M9P2R4S", Status: "APPLYING", PRRef: "o/r#41"}},
		NextActions:   []Action{{Action: "split", SplitAddresses: []string{"aws_sqs_queue.jobs"}}, {Action: "wait", AfterTx: []string{"01KD4M2Y1F5G8H0J3K6M9P2R4S"}}},
	}}
	return r
}

// reconciled is the report of a reconcile run that found every kind of
// difference.
func reconciled() Report {
	r := New("reconcile", now)
	r.Result = NeedsAttention
	last := int64(4)
	r.Reconciliation = &Reconciliation{
		Seq: 9, LastVerifiedSeq: &last, Serial: 31, Checked: 12, Drifted: 1, Repaired: 1, ConfigDifferences: 2, Skipped: 1, Recorded: true,
	}
	r.Transaction = &Transaction{
		ID: "01KD4N0A7T2M9Q4R6S8V0W1X3Y", Kind: "repair", Status: "LANDED", BaseSerial: 31,
		PlanDigest: "sha256:3f79bb7b435b05321651daefd374cdc681dc06faa65e374e38337b88ca046dea",
	}
	fix := []Action{{Action: "repair_config"}, {Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply"}}}
	r.Findings = []Finding{
		{
			Code: "CONFIG_DRIFT", Blocking: true, Message: "They differ.", Addresses: []string{"aws_sqs_queue.jobs"}, NextActions: fix,
			Cause: &Cause{Kind: "transaction", Tx: "01KD4M2Y1F5G8H0J3K6M9P2R4S", PRRef: "o/r#41", By: "writes"},
		},
		{Code: "CONFIG_DRIFT", Blocking: true, Message: "They differ.", Addresses: []string{"aws_x.y"}, NextActions: fix, Cause: &Cause{Kind: "outside"}},
		{Code: "STATE_DRIFT", Message: "Repaired.", Addresses: []string{"aws_x.y"}, Cause: &Cause{Kind: "unknown"}},
		{
			Code: "NOT_SETTLED", Message: "Left alone.", Addresses: []string{"aws_x.z"},
			ConflictsWith: []TxRef{{Tx: "01KD4M5Z8Q0V6T3N2B7C9XHJRW", Status: "COMMITTED"}},
			NextActions:   []Action{{Action: "wait", AfterTx: []string{"01KD4M5Z8Q0V6T3N2B7C9XHJRW"}, Command: []string{"tfbraid", "reconcile"}}},
		},
	}
	return r
}

// repaired is the report of a reconcile run that applied the base branch to
// one of two differences, and whose repair of the other waits.
func repaired() Report {
	r := New("reconcile", now)
	r.Result = Blocked
	r.Reconciliation = &Reconciliation{
		Seq: 9, Serial: 31, Checked: 12, Drifted: 1, Repaired: 1, ConfigDifferences: 2, Applied: 1, Recorded: true,
		StateRepairTx: "01KD4N0A7T2M9Q4R6S8V0W1X3Y",
	}
	r.Transaction = &Transaction{
		ID: "01KD4N7C3W5X8Y0Z2A4B6D8F9G", Kind: "repair", Status: "PLANNED", BaseSerial: 32,
		PlanDigest: "sha256:3f79bb7b435b05321651daefd374cdc681dc06faa65e374e38337b88ca046dea",
	}
	r.Writes = []Write{{Address: "aws_sqs_queue.jobs", Action: "update", Origin: "pending", ChangedPaths: []string{"delay_seconds"}, RollbackClass: "reversible"}}
	r.Footprint = []Key{{Key: "addr:aws_sqs_queue.jobs", Mode: "w", Reason: "pending: update"}}
	r.Findings = []Finding{
		{
			Code: "CONFIG_DRIFT", Blocking: true, Message: "They differ.", Addresses: []string{"aws_sqs_queue.jobs"}, Cause: &Cause{Kind: "outside"},
			NextActions: []Action{{Action: "repair_config"}, {Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply", "-digest", r.Transaction.PlanDigest}}},
		},
		{Code: "CONFIG_DRIFT", Message: "Applied.", Addresses: []string{"aws_x.y"}, Cause: &Cause{Kind: "unknown"}},
		{Code: "PLAN_CHANGED", Blocking: true, Message: "Planned.", NextActions: []Action{{Action: "reapprove"}}},
	}
	return r
}

// rolledBack is the report of a rollback that is applied, and that left one
// resource other than it was.
func rolledBack() Report {
	r := New("rollback", now)
	r.BaseSHA, r.HeadSHA = "6f1c0e3f6a4c2c9d7f7f3a2b1c0d9e8f7a6b5c4d", "0b7d3e1f5a9c8b2d4e6f7a8b9c0d1e2f3a4b5c6d"
	r.Transaction = &Transaction{
		ID: "01KD4N7C3W5X8Y0Z2A4B6D8F9G", Kind: "rollback", Status: "COMMITTED", BaseSerial: 132,
		PlanDigest: "sha256:3f79bb7b435b05321651daefd374cdc681dc06faa65e374e38337b88ca046dea",
	}
	r.Rollback = &Rollback{
		Reverts: "01KD4M2Y1F5G8H0J3K6M9P2R4S", PRRef: "o/r#41`", RevertCommit: r.HeadSHA, Compared: true, Restored: 1, Differing: 1,
	}
	r.Writes = []Write{{Address: "aws_sns_topic.alerts", Action: "create", Origin: "diff", RollbackClass: "reversible"}}
	r.Findings = []Finding{
		{Code: "NOT_RESTORED", Message: "Not as before.", Addresses: []string{"aws_sns_topic.alerts"}},
		{
			Code: "CONFIG_DRIFT", Message: "The base branch needs the commit.", Addresses: []string{"aws_sns_topic.alerts"},
			NextActions: []Action{{Action: "repair_config", Command: []string{"git", "push", "origin", r.HeadSHA + ":refs/heads/tfbraid-rollback-01KD4M2Y1F5G8H0J3K6M9P2R4S"}}},
		},
	}
	return r
}

func TestReportsFollowTheSchema(t *testing.T) {
	// Every published example, so that a new one cannot be left unchecked.
	examples, err := filepath.Glob("../../docs/spec/examples/*.json")
	if err != nil || len(examples) < 2 {
		t.Fatalf("examples: %v, %v", examples, err)
	}
	docs := map[string][]byte{}
	for _, file := range examples {
		if name := filepath.Base(file); name == "export.json" || name == "transaction.json" {
			continue // not a report: packages metrics and txrecord check them against their own schemas
		}
		if docs[filepath.Base(file)], err = os.ReadFile(file); err != nil {
			t.Fatal(err)
		}
	}
	note := New("plan", now)
	note.Findings = []Finding{{Code: "DRIFT_IN_RANGE", Message: "m"}}
	dry := New("reconcile", now)
	dry.Reconciliation = &Reconciliation{DryRun: true}
	for name, r := range map[string]Report{
		"empty": New("plan", now), "blocked": blocked(), "failed": Failed("plan", now, errors.New("boom")), "note": note,
		"reconciled": reconciled(), "dry run that found nothing": dry, "repair planned": repaired(),
		"rolled back": rolledBack(), "rollback refused": refusedRollback(), "stale base": staleBase(), "base forgotten": forgotBase(),
		"mode": modeReport("aggressive"), "switched": switched(),
		"merged, apply": mergedNotApplied("apply"), "merged, plan": mergedNotApplied("plan"), "merged, in flight": mergedInFlight(),
	} {
		if docs[name], err = json.Marshal(r); err != nil {
			t.Fatal(err)
		}
	}
	for name, doc := range docs {
		if err := validate(t, doc); err != nil {
			t.Errorf("%s: %v\n%s", name, err, doc)
		}
	}
	if !strings.Contains(string(docs["note"]), `"next_actions":[]`) {
		t.Errorf("a finding without next actions: %s", docs["note"])
	}
	// A finding that blocks says what to do next: the schema refuses one that
	// does not, and takes the same finding as a note.
	stuck := New("plan", now)
	stuck.Result = Blocked
	stuck.Findings = []Finding{{Code: "WRITE_WRITE", Blocking: true, Message: "m"}}
	doc, err := json.Marshal(stuck)
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(t, doc); err == nil {
		t.Errorf("the schema takes a finding that blocks and has no next action: %s", doc)
	}
	stuck.Findings[0].NextActions = []Action{{Action: "ask_human"}}
	if doc, err = json.Marshal(stuck); err != nil {
		t.Fatal(err)
	}
	if err := validate(t, doc); err != nil {
		t.Errorf("with a next action: %v\n%s", err, doc)
	}
}

// modeReport is the answer of the mode command after a switch in both ways.
func modeReport(stored string) Report {
	r := New("mode", now)
	toStrict := ModeChange{To: "strict", At: now, Seq: 412, Actor: "system:tfbraid reconcile", Drift: &DriftCount{
		From: now.Add(-672 * time.Hour), To: now, Landed: 180, Drifted: 2, Causes: []string{"01KD4M2Y1F5G8H0J3K6M9P2R4S", "01KD4M5Z8Q0V6T3N2B7C9XHJRW"},
	}}
	back := ModeChange{To: "aggressive", At: now, Seq: 430, Actor: "human:alice", Reason: "both ran a script"}
	r.Mode = &Mode{
		Effective: stored, Stored: stored, Configured: "aggressive", LastChange: &back, Changes: []ModeChange{toStrict, back},
		Current: &DriftCount{From: now.Add(-672 * time.Hour), To: now, Landed: 12, Drifted: 1, Missing: 3},
	}
	return r
}

// switched is the report of a reconcile run that switched strict mode on.
func switched() Report {
	r := reconciled()
	r.Mode = modeReport("strict").Mode
	r.Mode.Changes, r.Mode.LastChange = nil, &r.Mode.Changes[0]
	r.Findings = append(r.Findings, Finding{Code: "STRICT_MODE", Blocking: true, Message: "Switched.", NextActions: []Action{{Action: "ask_human"}}})
	return r
}

func TestMarkdownOfTheMode(t *testing.T) {
	md := modeReport("aggressive").Markdown()
	for _, want := range []string{
		"The mode is aggressive: aggressive in the coordinator, aggressive in the file",
		"Of the 12 changes that landed since 2026-11-24 18:00Z and count for the next switch, 1 were found to have caused drift. The history has lost 3 positions",
		"| strict | 2026-12-22 18:00Z | `system:tfbraid reconcile` | 2 of 180 changes caused drift: `01KD4M2Y1F5G8H0J3K6M9P2R4S`, `01KD4M5Z8Q0V6T3N2B7C9XHJRW` |",
		"| aggressive | 2026-12-22 18:00Z | `human:alice` | `both ran a script` |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in:\n%s", want, md)
		}
	}
	if md := switched().Markdown(); !strings.Contains(md, "**Attention: STRICT_MODE.** Switched.") {
		t.Error(md)
	}
}

// The table is printed to a terminal as well: no name controls it.
func TestNamesDoNotControlTheTerminal(t *testing.T) {
	const name = "human:h\x1b[2J\u202eé"
	mode := modeReport("aggressive")
	mode.Mode.Changes[1].Actor = name
	status := New("status", now)
	status.Transactions = []TxInfo{{ID: "A", Status: "COMMITTED", Actor: name, Since: now}}
	for _, md := range []string{mode.Markdown(), status.Markdown()} {
		if !strings.Contains(md, "`human:h\\x1b[2J\\u202eé`") || strings.ContainsAny(md, "\x1b\u202e") {
			t.Errorf("%q", md)
		}
	}
}

// staleBase is the report of an apply whose base commit is older than two
// transactions that have landed, and has gone apart from the commit of a
// third: nothing was planned.
func staleBase() Report {
	r := New("apply", now)
	r.Result = Blocked
	r.BaseSHA, r.HeadSHA = "5a1c3e7f9b2d4f6081a3c5e7f9b1d3f507294b6d", "c4e6a8b0d2f41638507a9c1e3f5b7d9f1a3c5e70"
	r.Findings = []Finding{{
		Code: "STALE_BASE", Blocking: true, Message: "The base commit is older.",
		ConflictsWith: []TxRef{{Tx: "01KD4M2Y1F5G8H0J3K6M9P2R4S", Status: "LANDED", PRRef: "o/r#41"}, {Tx: "01KD4M5Z8Q0V6T3N2B7C9XHJRW", Status: "LANDED"}},
		NextActions:   []Action{{Action: "fetch", Command: []string{"git", "fetch", "origin", "+refs/heads/main:refs/remotes/origin/main"}}},
	}, {
		Code: "STALE_BASE", Blocking: true, Message: "The record does not fit: land again, or \"tfbraid recover -forget-base\".",
		ConflictsWith: []TxRef{{Tx: "01KD4N0A7T2M9Q4R6S8V0W1X3Y", Status: "LANDED", PRRef: "o/r#43"}},
		NextActions:   []Action{{Action: "ask_human", Command: []string{"tfbraid", "recover", "-forget-base"}}},
	}}
	return r
}

// mergedNotApplied is the report of an apply or a plan of a pull request that
// is in its base branch already, and of which no record says that it was
// applied: an apply is blocked, and a plan has a note.
func mergedNotApplied(command string) Report {
	r := New(command, now)
	r.BaseSHA, r.HeadSHA = "5a1c3e7f9b2d4f6081a3c5e7f9b1d3f507294b6d", "c4e6a8b0d2f41638507a9c1e3f5b7d9f1a3c5e70"
	blocking := command == "apply"
	if blocking {
		r.Result = Blocked
	}
	r.Findings = []Finding{{
		Code: "MERGED_NOT_APPLIED", Blocking: blocking, Message: "The change is in the base branch already.", Addresses: []string{"aws_sqs_queue.jobs"},
		NextActions: []Action{{Action: "apply_base", Command: []string{"tfbraid", "reconcile", "-apply"}}},
	}}
	return r
}

// mergedInFlight is the report of an apply of a pull request that is in its
// base branch already, while a transaction of the pull request has not ended
// and holds what the state lacks: one that is applying, and one that is
// quarantined.
func mergedInFlight() Report {
	r := mergedNotApplied("apply")
	r.Findings = []Finding{{
		Code: "MERGED_NOT_APPLIED", Blocking: true, Message: "Its transaction has not committed.", Addresses: []string{"aws_sqs_queue.jobs"},
		ConflictsWith: []TxRef{{Tx: "01KD4M2Y1F5G8H0J3K6M9P2R4S", Status: "APPLYING", PRRef: "o/r#41"}},
		NextActions:   []Action{{Action: "wait", AfterTx: []string{"01KD4M2Y1F5G8H0J3K6M9P2R4S"}}},
	}, {
		Code: "MERGED_NOT_APPLIED", Blocking: true, Message: "Its transaction was cut off.", Addresses: []string{"aws_x.y"},
		ConflictsWith: []TxRef{{Tx: "01KD4M5Z8Q0V6T3N2B7C9XHJRW", Status: "QUARANTINED", PRRef: "o/r#41"}},
		NextActions:   []Action{{Action: "recover", Command: []string{"tfbraid", "recover", "01KD4M5Z8Q0V6T3N2B7C9XHJRW"}}},
	}}
	return r
}

// forgotBase is the report of recover -forget-base.
func forgotBase() Report {
	r := New("recover", now)
	r.Findings = []Finding{{
		Code: "STALE_BASE", Message: "The records were removed.",
		ConflictsWith: []TxRef{{Tx: "01KD4M2Y1F5G8H0J3K6M9P2R4S", Status: "LANDED", PRRef: "o/r#41"}},
	}}
	return r
}

// refusedRollback is the report of a rollback that nothing was done for.
func refusedRollback() Report {
	r := New("rollback", now)
	r.Result = Blocked
	r.Rollback = &Rollback{Reverts: "01KD4M2Y1F5G8H0J3K6M9P2R4S"}
	r.Findings = []Finding{
		{
			Code: "DEPENDENT_TX", Blocking: true, Message: "Later transactions depend on it.", Addresses: []string{"aws_sqs_queue.jobs"},
			ConflictsWith: []TxRef{{Tx: "01KD4M5Z8Q0V6T3N2B7C9XHJRW", Status: "LANDED", PRRef: "o/r#42"}},
			NextActions:   []Action{{Action: "rollback", Command: []string{"tfbraid", "rollback", "01KD4M5Z8Q0V6T3N2B7C9XHJRW"}}},
		},
		{Code: "NOT_REVERSIBLE", Blocking: true, Message: "It loses something.", Addresses: []string{"aws_x.y"}, NextActions: []Action{{Action: "ask_human"}}},
		{
			Code: "MERGE_CONFLICT", Blocking: true, Message: "It cannot be taken out.", NextActions: []Action{{Action: "ask_human"}},
			Keys: []Key{{Key: "cfg:file:env/prod/a|b`.tf", Mode: "w"}},
		},
	}
	return r
}

func TestSchemaRefusesBrokenReports(t *testing.T) {
	for name, change := range map[string]func(*Report){
		"blocked without findings": func(r *Report) { r.Findings = nil },
		"unknown result":           func(r *Report) { r.Result = "fine" },
		"unknown code":             func(r *Report) { r.Findings[0].Code = "NEW" },
		"short digest":             func(r *Report) { r.Transaction.PlanDigest = "sha256:abc" },
		"lower case ID":            func(r *Report) { r.Transaction.ID = strings.ToLower(r.Transaction.ID) },
		"unknown action":           func(r *Report) { r.Writes[0].Action = "read" },
		"key without namespace":    func(r *Report) { r.Footprint[0].Key = "aws_x.y" },
	} {
		r := blocked()
		change(&r)
		doc, _ := json.Marshal(r)
		if validate(t, doc) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, change := range map[string]func(*Report){
		"unknown kind of cause":           func(r *Report) { r.Findings[1].Cause.Kind = "weather" },
		"a transaction without its ID":    func(r *Report) { r.Findings[0].Cause.Tx = "" },
		"a transaction without the way":   func(r *Report) { r.Findings[0].Cause.By = "" },
		"unknown next action":             func(r *Report) { r.Findings[0].NextActions[0].Action = "apply" },
		"a negative count":                func(r *Report) { r.Reconciliation.Skipped = -1 },
		"a negative count of repairs":     func(r *Report) { r.Reconciliation.Applied = -1 },
		"a repair of the state by no ID":  func(r *Report) { r.Reconciliation.StateRepairTx = "the first" },
		"differences without any finding": func(r *Report) { r.Findings = nil },
	} {
		r := reconciled()
		change(&r)
		doc, _ := json.Marshal(r)
		if validate(t, doc) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, change := range map[string]func(*Report){
		"a commit that is none":          func(r *Report) { r.Rollback.RevertCommit = "main" },
		"a negative count of a rollback": func(r *Report) { r.Rollback.Differing = -1 },
		"an unknown kind of transaction": func(r *Report) { r.Transaction.Kind = "revert" },
		"an unknown code of a rollback":  func(r *Report) { r.Findings[0].Code = "RESTORED" },
	} {
		r := rolledBack()
		change(&r)
		doc, _ := json.Marshal(r)
		if validate(t, doc) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A summary that does not say what is rolled back.
	doc, _ := json.Marshal(rolledBack())
	if doc = bytes.Replace(doc, []byte(`"reverts":"01KD4M2Y1F5G8H0J3K6M9P2R4S",`), nil, 1); validate(t, doc) == nil {
		t.Errorf("a rollback of nothing: accepted\n%s", doc)
	}
}

func TestExitCodes(t *testing.T) {
	for result, want := range map[string]int{OK: 0, Error: 1, Blocked: 3, NeedsAttention: 4, Unsupported: 5, "new": 1} {
		if got := (Report{Result: result}).ExitCode(); got != want {
			t.Errorf("%s: %d, want %d", result, got, want)
		}
	}
}

func TestMarkdown(t *testing.T) {
	got := blocked().Markdown()
	for _, want := range []string{
		Marker + "\n### tfbraid plan: blocked\n",
		"1 to update, 1 to delete.",
		"| update | `aws_sqs_queue.jobs` | `tags` | this change | reversible |",
		"| delete | `aws_x.y[\"a¦b' <!-- x -->\"]` |  | the real resource differs from the state | lossy |",
		"**Blocked: WRITE_WRITE.** Another transaction changes the same resource.",
		"- held by transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` (`APPLYING`) of `o/r#41`",
		"What can be done: split, or wait.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if got := New("plan", now).Markdown(); !strings.Contains(got, "No changes to apply.") {
		t.Error(got)
	}
	// A plan without a write that holds the whole state, as one that only
	// moves objects to other addresses: its apply writes the state, so the
	// comment does not say that there is nothing to apply. The reason has
	// addresses from the pull request.
	moving := New("plan", now)
	moving.Footprint = []Key{{Key: "*", Mode: "w", Reason: "aws_x.old moves to aws_x.new[\"<b>`|\"], and 2 more objects move"}}
	if got := moving.Markdown(); strings.Contains(got, "No changes to apply") || !strings.Contains(got, "No resource is created, changed, or destroyed. "+
		"The change is one of the whole state all the same (`aws_x.old moves to aws_x.new[\"<b>'¦\"], and 2 more objects move`), and it is applied and landed like any other.\n") {
		t.Error(got)
	}
	moving.Footprint = []Key{{Key: "addr:aws_x.new", Mode: "w", Reason: "definition changed"}}
	if got := moving.Markdown(); !strings.Contains(got, "No changes to apply.") {
		t.Error(got)
	}
	// One that gives resources another provider writes the state as well.
	moving.Footprint = []Key{{Key: "addr:a.b", Mode: "w", Reason: footprint.Rebound}, {Key: "addr:a.c", Mode: "w", Reason: footprint.Rebound}, {Key: "cfg:local.x", Mode: "w", Reason: "definition changed"}}
	if got := moving.Markdown(); strings.Contains(got, "No changes to apply") || !strings.Contains(got, "2 resources can get another provider configuration") {
		t.Error(got)
	}
	many := New("plan", now)
	for range maxRows + 5 {
		many.Writes = append(many.Writes, Write{Address: "a.b", Action: "create"})
	}
	if got := many.Markdown(); strings.Count(got, "| create |") != maxRows || !strings.Contains(got, "5 more are in the JSON report.") {
		t.Error("a long report was not cut")
	}
	st := New("status", now)
	if got := st.Markdown(); !strings.Contains(got, "No transaction holds") || strings.Contains(got, "No changes") {
		t.Error(got)
	}
	st.Transactions = []TxInfo{{ID: "T1", Status: "COMMITTED", PRRef: "o/r#1", Actor: "agent:x", Since: now, Writes: []string{"a.b"}}}
	if got := st.Markdown(); !strings.Contains(got, "| `T1` | `COMMITTED` | `o/r#1` | `agent:x` | 2026-12-22 18:00Z | `a.b` |") {
		t.Error(got)
	}
	doc, _ := json.Marshal(st)
	if err := validate(t, doc); err != nil {
		t.Error(err)
	}
	rec := reconciled().Markdown()
	for _, want := range []string{
		"### tfbraid reconcile: needs attention\n",
		"Compared 12 resources at log position 9: 1 were not in the state as they really are (1 repaired), 2 differ from the configuration, 1 were left alone",
		"**Difference: CONFIG_DRIFT.** They differ.\n- `aws_sqs_queue.jobs`\n- likely cause: transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` of `o/r#41`\n",
		"- likely cause: a change that no transaction made\n\nWhat can be done: repair config, or apply base.",
		"**Note: STATE_DRIFT.** Repaired.\n- `aws_x.y`\n- cause not known\n",
		"- held by transaction `01KD4M5Z8Q0V6T3N2B7C9XHJRW` (`COMMITTED`)\n",
		"Transaction `01KD4N0A7T2M9Q4R6S8V0W1X3Y` is `LANDED`.",
	} {
		if !strings.Contains(rec, want) {
			t.Errorf("missing %q in:\n%s", want, rec)
		}
	}
	if strings.Contains(rec, "No changes to apply") || strings.Contains(rec, "Dry run") {
		t.Error(rec)
	}
	dry := New("reconcile", now)
	dry.Reconciliation = &Reconciliation{DryRun: true}
	if got := dry.Markdown(); !strings.Contains(got, "Dry run: nothing was changed or recorded.") {
		t.Error(got)
	}
	// What a repair of the base branch writes comes after what the run found,
	// and what waits for an approval is not called a difference.
	fixed := repaired().Markdown()
	for _, want := range []string{
		"### tfbraid reconcile: blocked\n",
		"2 differ from the configuration (1 repaired by applying the base branch), 0 were left alone because a transaction is in flight.\n\n" +
			"The base branch applied to what differs: 1 to update.\n\n| Action | Resource | Changes | Why | Rollback |\n|---|---|---|---|---|\n" +
			"| update | `aws_sqs_queue.jobs` | `delay_seconds` | already on the base branch, not applied yet | reversible |\n",
		"**Difference: CONFIG_DRIFT.** They differ.",
		"**Note: CONFIG_DRIFT.** Applied.",
		"**Blocked: PLAN_CHANGED.** Planned.\n\nWhat can be done: reapprove.",
		"Transaction `01KD4N7C3W5X8Y0Z2A4B6D8F9G` is `PLANNED`.",
	} {
		if !strings.Contains(fixed, want) {
			t.Errorf("missing %q in:\n%s", want, fixed)
		}
	}
	back := rolledBack().Markdown()
	for _, want := range []string{
		"### tfbraid rollback: ok\n",
		"| create | `aws_sns_topic.alerts` |  | this change | reversible |\n\nRollback of transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` of `o/r#41'`.",
		"Of the 2 resources that it wrote, 1 are in the state as they were before it, and 1 are not.",
		"The base branch without its change is commit `0b7d3e1f5a9c8b2d4e6f7a8b9c0d1e2f3a4b5c6d`.",
		"**Note: NOT_RESTORED.** Not as before.\n- `aws_sns_topic.alerts`\n",
		"**Note: CONFIG_DRIFT.** The base branch needs the commit.\n- `aws_sns_topic.alerts`\n\nWhat can be done: repair config.",
		"Transaction `01KD4N7C3W5X8Y0Z2A4B6D8F9G` is `COMMITTED`.",
	} {
		if !strings.Contains(back, want) {
			t.Errorf("missing %q in:\n%s", want, back)
		}
	}
	if strings.Contains(back, "took over") {
		t.Error(back)
	}
	refused := refusedRollback().Markdown()
	for _, want := range []string{
		"### tfbraid rollback: blocked\n\n\nRollback of transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S`.\n",
		"**Blocked: DEPENDENT_TX.** Later transactions depend on it.\n- `aws_sqs_queue.jobs`\n- transaction `01KD4M5Z8Q0V6T3N2B7C9XHJRW` (`LANDED`) of `o/r#42`\n\nWhat can be done: rollback.",
		"**Blocked: NOT_REVERSIBLE.** It loses something.\n- `aws_x.y`\n\nWhat can be done: ask human.",
		// The files of a conflict are data, and cannot act as Markdown.
		"**Blocked: MERGE_CONFLICT.** It cannot be taken out.\n- `env/prod/a¦b'.tf`\n",
	} {
		if !strings.Contains(refused, want) {
			t.Errorf("missing %q in:\n%s", want, refused)
		}
	}
	if strings.Contains(refused, "Of the 0 resources") || strings.Contains(refused, "No changes to apply") {
		t.Error(refused)
	}
	// The transactions that a base commit lacks have landed: nobody holds
	// anything, and nothing was planned.
	stale := staleBase().Markdown()
	if want := "### tfbraid apply: blocked\n\n\n**Blocked: STALE_BASE.** The base commit is older.\n" +
		"- transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` (`LANDED`) of `o/r#41`\n- transaction `01KD4M5Z8Q0V6T3N2B7C9XHJRW` (`LANDED`)\n\nWhat can be done: fetch.\n"; !strings.Contains(stale, want) {
		t.Errorf("missing %q in:\n%s", want, stale)
	}
	// A record that does not fit the base is for a person, and the message
	// says what the person does.
	if want := "\n**Blocked: STALE_BASE.** The record does not fit: land again, or \"tfbraid recover -forget-base\".\n" +
		"- transaction `01KD4N0A7T2M9Q4R6S8V0W1X3Y` (`LANDED`) of `o/r#43`\n\nWhat can be done: ask human.\n"; !strings.HasSuffix(stale, want) {
		t.Errorf("missing %q in:\n%s", want, stale)
	}
	if strings.Contains(stale, "held by") || strings.Contains(stale, "No changes to apply") {
		t.Error(stale)
	}
	// What recover -forget-base removed is a note.
	if got, want := forgotBase().Markdown(), "### tfbraid recover: ok\n\n\n**Note: STALE_BASE.** The records were removed.\n- transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` (`LANDED`) of `o/r#41`\n"; !strings.HasSuffix(got, want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	// A pull request that is merged and not known to be applied: the apply
	// is blocked, and the plan, which is ok, does not say that there are no
	// changes to apply.
	if got, want := mergedNotApplied("apply").Markdown(), "### tfbraid apply: blocked\n\n\n**Blocked: MERGED_NOT_APPLIED.** The change is in the base branch already.\n- `aws_sqs_queue.jobs`\n\nWhat can be done: apply base.\n"; !strings.HasSuffix(got, want) {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	if got, want := mergedNotApplied("plan").Markdown(), "### tfbraid plan: ok\n\n\n**Note: MERGED_NOT_APPLIED.** The change is in the base branch already.\n- `aws_sqs_queue.jobs`\n\nWhat can be done: apply base.\n"; !strings.HasSuffix(got, want) || strings.Contains(got, "No changes to apply") {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	// And while a transaction of the pull request holds what is missing.
	if got, want := mergedInFlight().Markdown(), "**Blocked: MERGED_NOT_APPLIED.** Its transaction has not committed.\n- `aws_sqs_queue.jobs`\n"+
		"- held by transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` (`APPLYING`) of `o/r#41`\n\nWhat can be done: wait.\n"; !strings.Contains(got, want) ||
		!strings.HasSuffix(got, "- held by transaction `01KD4M5Z8Q0V6T3N2B7C9XHJRW` (`QUARANTINED`) of `o/r#41`\n\nWhat can be done: recover.\n") {
		t.Errorf("missing %q in:\n%s", want, got)
	}
	took := New("rollback", now)
	took.Rollback = &Rollback{Reverts: "T1", TookOver: true, Compared: true, Restored: 1}
	if got := took.Markdown(); !strings.Contains(got, "No changes to apply.\n\nRollback of transaction `T1`. Of the 1 resources that it wrote, 1 are") ||
		!strings.Contains(got, "The rollback took over its reservation.") || strings.Contains(got, "commit") {
		t.Error(got)
	}
	// The text of an error is a code block that the text cannot end: the
	// fence is longer than any run of backticks in it.
	failed := Failed("plan", now, errors.New("bad ``` thing\n````\n@someone ![x](http://example.invalid/x.png)")).Markdown()
	if !strings.HasSuffix(failed, "\n`````\nbad ``` thing\n````\n@someone ![x](http://example.invalid/x.png)\n`````\n") {
		t.Error(failed)
	}
}

// A run of reconcile that found resources in the state in another form than
// their provider reads them: the report has their number apart from what
// drifted, and says so for people. A report without the number, as versions
// before it wrote them, is valid as well.
func TestRepresentationOnlyInTheReport(t *testing.T) {
	r := reconciled()
	if md := r.Markdown(); strings.Contains(md, "another form") {
		t.Errorf("a run that found none says so:\n%s", md)
	}
	r.Reconciliation.RepresentationOnly = 3
	doc, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(doc), `"representation_only":3`) {
		t.Fatalf("%s, %v", doc, err)
	}
	if err := validate(t, doc); err != nil {
		t.Error(err)
	}
	// It is not among what drifted: the sentence about that is as before.
	md := r.Markdown()
	for _, want := range []string{
		"Compared 12 resources at log position 9: 1 were not in the state as they really are (1 repaired), 2 differ from the configuration, 1 were left alone",
		"\n3 more were in the state in another form than the provider reads them, a null value against an empty collection. " +
			"Nobody changed them; the state is up to date there now.\n",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in:\n%s", want, md)
		}
	}
	r.Reconciliation.DryRun = true
	if md := r.Markdown(); !strings.Contains(md, "Nobody changed them.\n") || strings.Contains(md, "up to date there now") {
		t.Errorf("a dry run:\n%s", md)
	}

	without := bytes.Replace(doc, []byte(`"representation_only":3,`), nil, 1)
	if bytes.Equal(without, doc) {
		t.Fatalf("the report has the number in another place than the test assumes: %s", doc)
	}
	if err := validate(t, without); err != nil {
		t.Errorf("a report without the number: %v", err)
	}
	r.Reconciliation.RepresentationOnly = -1
	doc, _ = json.Marshal(r)
	if validate(t, doc) == nil {
		t.Error("a negative number was accepted")
	}
}

// toApprove is the report of a plan that waits for an approval: it names the
// commit and the digest, and says that the change runs a provisioner.
func toApprove() Report {
	r := New("plan", now)
	r.BaseSHA, r.HeadSHA = "5a1c3e7f9b2d4f6081a3c5e7f9b1d3f507294b6d", "c4e6a8b0d2f41638507a9c1e3f5b7d9f1a3c5e70"
	r.Transaction = &Transaction{
		ID: "01KD4M5Z8Q0V6T3N2B7C9XHJRW", Kind: "change", Status: "PLANNED", BaseSerial: 3,
		PlanDigest: "sha256:3f79bb7b435b05321651daefd374cdc681dc06faa65e374e38337b88ca046dea",
	}
	r.ApplyCommand = []string{"tfbraid", "apply", "-head", r.HeadSHA, "-digest", r.Transaction.PlanDigest}
	r.Writes = []Write{{Address: "terraform_data.x[\"k` @someone\"]", Action: "create", Origin: "diff", RollbackClass: "irreversible"}}
	r.Findings = []Finding{{Code: "OPAQUE_EFFECT", Message: "Applying this change runs code.", Addresses: []string{"terraform_data.x[\"k` @someone\"]"}}}
	return r
}

// The comment of a plan shows what an approval of it names: the commit, and
// the apply with the commit and the digest. A report without a plan to
// approve shows neither.
func TestMarkdownOfAPlanToApprove(t *testing.T) {
	r := toApprove()
	doc, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := validate(t, doc); err != nil {
		t.Errorf("%v\n%s", err, doc)
	}
	md := r.Markdown()
	want := "\nTransaction `01KD4M5Z8Q0V6T3N2B7C9XHJRW` is `PLANNED`. Plan digest: `" + r.Transaction.PlanDigest + "`\n" +
		"\nCommit of the change: `c4e6a8b0d2f41638507a9c1e3f5b7d9f1a3c5e70`\n" +
		"\nAn approval is of this plan and this commit together. With the other options of the plan, such as `-base` and `-pr`, this applies them and nothing else:\n" +
		"\n```\ntfbraid apply -head c4e6a8b0d2f41638507a9c1e3f5b7d9f1a3c5e70 -digest " + r.Transaction.PlanDigest + "\n```\n"
	if !strings.HasSuffix(md, want) || !strings.Contains(md, "\n**Note: OPAQUE_EFFECT.** Applying this change runs code.\n- `terraform_data.x[\"k' @someone\"]`\n") {
		t.Errorf("missing %q in:\n%s", want, md)
	}
	// An apply that was approved has the commit, and no command to copy.
	applied := toApprove()
	applied.Command, applied.ApplyCommand, applied.Transaction.Status = "apply", nil, "COMMITTED"
	if md := applied.Markdown(); !strings.HasSuffix(md, "Commit of the change: `c4e6a8b0d2f41638507a9c1e3f5b7d9f1a3c5e70`\n") || strings.Contains(md, "An approval") {
		t.Error(md)
	}
	// Nothing was planned: there is no commit to approve.
	if md := staleBase().Markdown(); strings.Contains(md, "Commit of the change") {
		t.Error(md)
	}
}

// What is not tfbraid's own wording is code in a comment, whatever is in it:
// an address, a file, a pull request, an actor, and the text of an error.
func TestMarkdownHasNoMarkupOfOthers(t *testing.T) {
	const evil = "x` @someone ![i](http://example.invalid/i.png) <img src=x> [l](http://example.invalid/) ``` | **b**"
	plain := func(md string) string {
		// Without the fenced blocks and the code spans. No span of this
		// package has a backtick inside, and its fences are found by their
		// length.
		var out strings.Builder
		fence := 0
		for line := range strings.Lines(md) {
			marks := len(line) - len(strings.TrimLeft(line, "`"))
			switch {
			case fence == 0 && marks >= 3:
				fence = marks
			case fence > 0 && marks >= fence && strings.TrimSpace(strings.TrimLeft(line, "`")) == "":
				fence = 0
			case fence == 0:
				parts := strings.Split(line, "`")
				for i := 0; i < len(parts); i += 2 {
					out.WriteString(parts[i])
				}
			}
		}
		return out.String()
	}
	r := blocked()
	r.Writes = append(r.Writes, Write{Address: evil, Action: "update", Origin: "diff", ChangedPaths: []string{evil}, RollbackClass: "reversible"})
	r.Transaction.PRRef = evil
	r.Findings = append(r.Findings,
		Finding{Code: "UNSUPPORTED", Blocking: true, Message: "The configuration uses something. The key names the file.", Keys: []Key{{Key: "cfg:file:" + evil, Mode: "r"}}},
		Finding{Code: "MERGE_CONFLICT", Blocking: true, Message: "It does not merge.", Keys: []Key{{Key: "cfg:file:" + evil, Mode: "w"}}},
		Finding{
			Code: "STATE_DRIFT", Message: "It differs.", Addresses: []string{evil}, ConflictsWith: []TxRef{{Tx: evil, Status: "LANDED", PRRef: evil}},
			Cause: &Cause{Kind: "transaction", Tx: evil, PRRef: evil},
		})
	r.Rollback = &Rollback{Reverts: evil, PRRef: evil, RevertCommit: evil}
	r.Error = evil + "\n````\n" + evil
	status := New("status", now)
	status.Transactions = []TxInfo{{ID: evil, Status: "COMMITTED", PRRef: evil, Actor: "agent:" + evil, Since: now, Writes: []string{evil}}}
	mode := modeReport("aggressive")
	mode.Mode.Changes[1].Reason, mode.Mode.Changes[1].Actor = evil, "human:"+evil
	for name, md := range map[string]string{"a plan": r.Markdown(), "status": status.Markdown(), "mode": mode.Markdown()} {
		if !strings.Contains(md, "someone") {
			t.Fatalf("%s: the comment does not show the names at all:\n%s", name, md)
		}
		text := plain(md)
		for _, mark := range []string{"`", "@someone", "![", "](", "<img", "example.invalid", "**b**"} {
			if strings.Contains(text, mark) {
				t.Errorf("%s: %q is outside of code:\n%s", name, mark, md)
			}
		}
	}
	// The file that an UNSUPPORTED finding is about is shown, as code.
	if md := r.Markdown(); !strings.Contains(md, "**Blocked: UNSUPPORTED.** The configuration uses something. The key names the file.\n- `x' @someone") {
		t.Error(md)
	}
}

// The command of an approval is copied into a shell, and a key can hold what a
// shell would run.
func TestMarkdownQuotesTheApplyCommand(t *testing.T) {
	r := New("plan", time.Now())
	r.ApplyCommand = []string{"tfbraid", "apply", "-accept-loss", `a.b["$(id)'x"]`}
	if md := r.Markdown(); !strings.Contains(md, `tfbraid apply -accept-loss 'a.b["$(id)'\''x"]'`+"\n") {
		t.Error(md)
	}
}
