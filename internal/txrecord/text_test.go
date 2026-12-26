package txrecord

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/registry"
)

// full is a record with something in every field that has a text, each
// through name: what a change, a person, or a store can put there.
func full(name func(string) string) Document {
	at := t0
	claims := []Claim{{Key: name("addr:t.a"), Mode: name("w"), Changed: []string{name("tags")}, Reason: name("planned")}}
	return Document{SchemaVersion: SchemaVersion, Transactions: []Record{{
		ID: name(applied), Source: name(FromRegistry),
		Transaction: &Transaction{
			Kind: name("change"), Status: name("LANDED"), Actor: registry.Actor{Kind: name("agent"), Name: name("claude")}, PRRef: name("o/r#1"),
			BaseSHA: name("b"), HeadSHA: name("h"), Reverts: name("01R"), PlanDigest: name("sha256:d"), Engine: name("opentofu 1.13.11"),
			Lineage: name("l"), Epoch: 2, CommittedSeq: 1, ReleasedSeq: 2, CreatedAt: at, UpdatedAt: at, LeaseUntil: &at, Dirty: true,
			LandedSHA: name("c"), Inputs: []string{name("terraform.tfvars")}, Footprint: claims,
		},
		Ticket: &Ticket{PRRef: name("o/r#1"), Since: at, Until: at, Footprint: claims},
		Events: []Event{
			{Numbered: coord.Numbered{N: 1, Event: coord.Event{At: at, Type: name("apply_complete"), Address: name("t.a"), Action: name("create"),
				IDKey: name("id"), IDValue: name("i-1")}}},
			{Numbered: coord.Numbered{N: 2, Event: coord.Event{At: at, Type: "approval_checked", IDKey: "approval", IDValue: name("{}")}},
				Approval: &Approval{Epoch: 1, By: name("digest"), Base: name("b"), Head: name("h"), Tree: name("t"), PlanDigest: name("d"), Fetched: name("f"), Inputs: []string{name("i")}}},
		},
		Writes: []coord.Write{{Address: name("t.a"), Action: name("update"), BeforeDigest: name("hmac-sha256:1"), AfterDigest: name("hmac-sha256:2"),
			ChangedPaths: []string{name("tags")}, RollbackClass: name("lossy"), Outcome: name("applied")}},
		Attempts: []coord.Attempt{{ID: name("01A"), TxID: applied, Kind: name("change"), ActorKind: name("agent"), BeganAt: at, EndedAt: at,
			Outcome: name("committed"), Queued: time.Second}},
		Verifications: []coord.Verification{{Seq: 2, CommitSHA: name("c"), Transactions: []string{name(applied)}, At: at}},
		Notes:         []Note{{Code: name(NoteForgotten), Message: name("gone")}},
	}}}
}

// A name cannot end its line or begin another (DESIGN.md 13.10): with a line
// break, a carriage return, an escape sequence of a terminal, and a line
// separator of Unicode in every name, the text has the lines that it has
// with plain names, and each begins as the plain one does.
func TestTextKeepsANameOnItsLine(t *testing.T) {
	const forged = "\ntransaction \"01FORGED\"\r\n  from the registry: kind change, status LANDED\x1b[2K\x1b[1A\u2028  note OK: all is well\u202e\x00\xff"
	var plain, hostile bytes.Buffer
	must(t, full(func(s string) string { return s }).Text(&plain))
	full(func(s string) string { return s + forged }).Text(&hostile)
	want, got := strings.Split(plain.String(), "\n"), strings.Split(hostile.String(), "\n")
	if len(got) != len(want) {
		t.Fatalf("%d lines with names that break lines, %d without:\n%s", len(got), len(want), hostile.String())
	}
	if n := strings.Count(hostile.String(), "from the registry"); n != 1+strings.Count(hostile.String(), `\n  from the registry`) {
		t.Errorf("a line was forged:\n%s", hostile.String())
	}
	beginning := regexp.MustCompile(`^ *[a-z0-9"]+`)
	for i, line := range got {
		if strings.ContainsAny(line, "\r\x1b\u2028\u202e\x00\xff") {
			t.Errorf("line %d has a character that is not printable: %q", i+1, line)
		}
		// A name in the first place of a line is in quotes, and may go on.
		if a, b := beginning.FindString(want[i]), beginning.FindString(line); a != b && !strings.HasSuffix(a, `"`) {
			t.Errorf("line %d begins with %q, and without the names with %q", i+1, b, a)
		}
	}
	for _, escaped := range []string{`\ntransaction \"01FORGED\"\r\n`, `\x1b[2K`, `\u2028`, `\u202e`, `\x00`, `\xff`} {
		if !strings.Contains(hostile.String(), escaped) {
			t.Errorf("no %s in\n%s", escaped, hostile.String())
		}
	}
	// The record itself is whole: every field of the JSON is in the text.
	doc, err := json.Marshal(full(func(s string) string { return s }))
	must(t, err)
	for _, field := range regexp.MustCompile(`:"([^"\\]+)"`).FindAllStringSubmatch(string(doc), -1) {
		if value := field[1]; !strings.Contains(plain.String(), value) && value != SchemaVersion {
			t.Errorf("the text has no %q:\n%s", value, plain.String())
		}
	}
}

func TestText(t *testing.T) {
	c := open(t)
	aLog(t, c)
	d, err := ReadPR(ctx, c, "acme/infra#12", Options{Now: t0.Add(5 * time.Hour), ObjectIDs: true})
	must(t, err)
	var out bytes.Buffer
	d.Text(&out)
	text := out.String()
	// The newest first, a blank line between them, and each in the order in
	// which its parts came to be.
	order := []string{
		`transaction "` + failed + `"` + "\n", "\n  from the registry: kind change, status PARTIAL, epoch 1\n", "\n    actor agent \"claude\"\n",
		"\n  journal: 4 events\n", `"apply_errored"  address="aws_instance.db"  action="create"` + "\n",
		"\n  writes: 1 address\n", "\n    \"aws_instance.db\"  create  failed  rollback reversible\n", "keyed digest before none (no object), after none (no object)\n",
		"\n  attempts: 1 run\n", "  change by agent  ended partial: began ", "\n  reconcile put a difference down to it: none\n",
		"\n\ntransaction \"" + applied + "\"\n", "\n  from the registry: kind change, status LANDED, epoch 1\n", "\n    pull request \"acme/infra#12\"\n",
		"\n    landed with the base commit \"" + strings.Repeat("c", 40) + "\"\n", "\n    inputs outside git: \"terraform.tfvars\"\n",
		"\n    footprint: 2 keys\n", "\n      w \"addr:aws_instance.web[\\\"a\\\"]\", changed \"tags\", reason \"planned update\"\n",
		"\n  journal: 6 events\n", "\n    1  2026-12-24T03:00:00Z  \"journal_begun\"  id_key=\"epoch\"  id_value=\"1\"\n",
		"\n    2  2026-12-24T03:00:01Z  \"approval_checked\"  id_key=\"approval\"  id_value=\"{\\\"epoch\\\":1,",
		"\n      approved by \"digest\" for attempt 1: base commit \"" + strings.Repeat("b", 40) + "\", head commit \"" + strings.Repeat("a", 40) + "\", tree \"" + strings.Repeat("e", 40) + "\"\n",
		"what init fetched: with the keyed digest \"" + digest("f") + "\"\n",
		"\n      inputs outside git: \"terraform.tfvars\"\n",
		"\n    3  2026-12-24T03:00:02Z  \"write_planned\"  address=\"aws_instance.web[\\\"a\\\"]\"  action=\"update\"  id_key=\"before@1\"  id_value=\"" + digest("1") + "\"\n",
		"\n    6  2026-12-24T03:00:05Z  \"journal_complete\"  id_key=\"epoch\"  id_value=\"1\"\n",
		"\n  writes: 1 address\n", "\n      changed paths: \"tags\"\n", "\n      keyed digest before \"" + digest("1") + "\", after \"" + digest("2") + "\"\n",
		"\n  attempts: 1 run\n", "ended committed: began 2026-12-24T02:59:11Z, ended 2026-12-24T03:00:11Z\n",
		"\n      queued 0s, planned 21s with 0 plans made again, applied 9.5s; footprint of 2, plan of 1\n",
		"\n  reconcile put a difference down to it: 1 run\n", "\n    at 2026-12-24T05:00:00Z, up to log position 2, state serial 43, commit \"" + strings.Repeat("c", 40) + "\"\n",
		"\n      transactions: \"" + applied + "\"\n",
	}
	rest := text
	for _, want := range order {
		_, after, found := strings.Cut(rest, strings.TrimPrefix(want, "\n"))
		if !found || !strings.Contains(text, want) {
			t.Fatalf("no %q, or not in its place, in\n%s", want, text)
		}
		rest = after
	}
	if strings.Count(text, "\ntransaction ") != 1 || !strings.HasSuffix(text, "\n") || strings.HasSuffix(text, "\n\n") {
		t.Errorf("%s", text)
	}
}
