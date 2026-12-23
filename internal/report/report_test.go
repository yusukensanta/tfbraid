package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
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

func TestReportsFollowTheSchema(t *testing.T) {
	example, err := os.ReadFile("../../docs/spec/examples/blocked.json")
	if err != nil {
		t.Fatal(err)
	}
	note := New("plan", now)
	note.Findings = []Finding{{Code: "DRIFT_IN_RANGE", Message: "m"}}
	docs := map[string][]byte{"example": example}
	for name, r := range map[string]Report{
		"empty": New("plan", now), "blocked": blocked(), "failed": Failed("plan", now, errors.New("boom")), "note": note,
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
		"- held by transaction `01KD4M2Y1F5G8H0J3K6M9P2R4S` (APPLYING) of `o/r#41`",
		"What can be done: split, or wait.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if got := New("plan", now).Markdown(); !strings.Contains(got, "No changes to apply.") {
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
	if got := st.Markdown(); !strings.Contains(got, "| `T1` | COMMITTED | `o/r#1` | `agent:x` | 2026-12-22 18:00Z | `a.b` |") {
		t.Error(got)
	}
	doc, _ := json.Marshal(st)
	if err := validate(t, doc); err != nil {
		t.Error(err)
	}
	failed := Failed("plan", now, errors.New("bad ``` thing")).Markdown()
	if strings.Count(failed, "```") != 2 {
		t.Error(failed)
	}
}
