package tx

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

// These tests need no engine: forecast works from a decision of the registry.

// refused is the decision on a reservation of mine while others hold theirs.
func refused(t *testing.T, mine []footprint.Claim, others ...registry.Tx) registry.Decision {
	t.Helper()
	fp, err := footprint.New(mine)
	if err != nil {
		t.Fatal(err)
	}
	d := registry.Decision{Outcome: registry.Blocked}
	for _, other := range others {
		theirs, err := footprint.New(other.Claims)
		if err != nil {
			t.Fatal(err)
		}
		if cs := footprint.Conflicts(fp, theirs); len(cs) > 0 {
			d.Blockers = append(d.Blockers, registry.Blocker{TxID: other.ID, PRRef: other.PRRef, Status: other.Status, Conflicts: cs})
		}
	}
	if len(d.Blockers) == 0 {
		t.Fatal("nothing is in the way")
	}
	return d
}

func onAddress(address string) footprint.Claim {
	return footprint.Claim{Key: footprint.Addr(address), Mode: footprint.Write}
}

// object is the claim that the writes of some addresses make on a real object.
func onObject(id string, mode footprint.Mode, addresses ...string) footprint.Claim {
	return footprint.Claim{Key: footprint.Real("aws", "aws_security_group", id), Mode: mode, Addresses: addresses}
}

func otherTx(id string, claims ...footprint.Claim) registry.Tx {
	// What a coordinator stores has no addresses on its claims.
	doc, _ := json.Marshal(claims)
	var stored []footprint.Claim
	json.Unmarshal(doc, &stored)
	return registry.Tx{ID: id, PRRef: "o/r#" + id, Status: registry.Applying, Claims: stored}
}

func writing(addresses ...string) []report.Write {
	var out []report.Write
	for _, a := range addresses {
		out = append(out, report.Write{Address: a, Action: "update", Origin: "diff"})
	}
	return out
}

// summary lists findings as "CODE keys | addresses | transactions | actions".
func summary(findings []report.Finding) []string {
	var out []string
	for _, f := range findings {
		var keys, txs, actions []string
		for _, k := range f.Keys {
			keys = append(keys, k.Mode+" "+k.Key)
		}
		for _, ref := range f.ConflictsWith {
			txs = append(txs, ref.Tx)
		}
		for _, a := range f.NextActions {
			actions = append(actions, strings.TrimSpace(a.Action+" "+strings.Join(a.SplitAddresses, ",")))
		}
		out = append(out, strings.Join([]string{
			f.Code + " " + strings.Join(keys, ", "), strings.Join(f.Addresses, ","), strings.Join(txs, ","), strings.Join(actions, ", "),
		}, " | "))
	}
	return out
}

func TestForecastOfRealObjects(t *testing.T) {
	const group, rule, queue = "aws_security_group.app", "aws_security_group_rule.in", "aws_sqs_queue.jobs"
	const key = "real:aws/aws_security_group/sg-1"
	for _, tt := range []struct {
		name   string
		mine   []footprint.Claim
		others []registry.Tx
		writes []report.Write
		want   []string
	}{
		{
			// Every write claims its own ID, so a conflict on an address is
			// one on the object behind it too. One finding says it.
			"both write one address: the object behind it is not reported again",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w", group), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(group), onObject("sg-1", "w"))},
			writing(group, queue),
			[]string{"WRITE_WRITE w addr:" + group + " | " + group + " | A | split " + group + ", wait"},
		},
		{
			// Two rules of one group against a change of the group, from
			// either side: nothing else reports it.
			"another address of the other transaction: the group against its rule",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w", group), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(rule), onObject("sg-1", "c"))},
			writing(group, queue),
			[]string{"REAL_RESOURCE w " + key + " | " + group + " | A | split " + group + ", wait"},
		},
		{
			"another address of the other transaction: two rules against the group",
			[]footprint.Claim{onAddress(rule), onAddress("aws_security_group_rule.out"), onObject("sg-1", "c", "aws_security_group_rule.out", rule), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(group), onObject("sg-1", "w"))},
			writing(rule, "aws_security_group_rule.out", queue),
			[]string{"REAL_RESOURCE c " + key + " | aws_security_group_rule.out," + rule + " | A | split aws_security_group_rule.out," + rule + ", wait"},
		},
		{
			// The group and a rule of it in one change, and the other
			// transaction writes the group: splitting the group off leaves
			// the rule in the way, and the report must say so.
			"one address is covered and one is not: the one that is not stays",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w", group), onAddress(rule), onObject("sg-1", "c", rule), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(group), onObject("sg-1", "w"))},
			writing(group, rule, queue),
			[]string{
				"WRITE_WRITE w addr:" + group + " | " + group + " | A | split " + group + ", wait",
				"REAL_RESOURCE c " + key + " | " + rule + " | A | split " + rule + ", wait",
			},
		},
		{
			"a key that two addresses claim is covered only if both are",
			[]footprint.Claim{onAddress(group), onAddress("aws_default_security_group.app"), onObject("sg-1", "w", "aws_default_security_group.app", group), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(group), onObject("sg-1", "w"))},
			writing(group, "aws_default_security_group.app", queue),
			[]string{
				"WRITE_WRITE w addr:" + group + " | " + group + " | A | split " + group + ", wait",
				"REAL_RESOURCE w " + key + " | aws_default_security_group.app," + group + " | A | split aws_default_security_group.app," + group + ", wait",
			},
		},
		{
			// A writes the address, and B changes the object under another
			// address. Waiting for A does not end the conflict with B.
			"covered for one transaction is not covered for another",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w", group), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(group), onObject("sg-1", "w")), otherTx("B", onAddress(rule), onObject("sg-1", "c"))},
			writing(group, queue),
			[]string{
				"WRITE_WRITE w addr:" + group + " | " + group + " | A | split " + group + ", wait",
				"REAL_RESOURCE w " + key + " | " + group + " | B | split " + group + ", wait",
			},
		},
		{
			// A retry holds the claims of its first attempt as they were
			// stored, without the addresses: nothing says that they repeat.
			"a claim that does not say which writes make it stays",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w"), onAddress(queue)},
			[]registry.Tx{otherTx("A", onAddress(group), onObject("sg-1", "w"))},
			writing(group, queue),
			[]string{
				"WRITE_WRITE w addr:" + group + " | " + group + " | A | split " + group + ", wait",
				"REAL_RESOURCE w " + key + " |  | A | wait",
			},
		},
		{
			// The other transaction reads the address and changes the object
			// under another one: that is not the same conflict twice.
			"a read of the address by the other transaction does not cover",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w", group), onAddress(queue)},
			[]registry.Tx{otherTx("A", footprint.Claim{Key: footprint.AddrAttr(group, "id"), Mode: footprint.Read}, onAddress(rule), onObject("sg-1", "c"))},
			writing(group, queue),
			[]string{
				"READ_WRITE w addr:" + group + " | " + group + " | A | split " + group + ", wait",
				"REAL_RESOURCE w " + key + " | " + group + " | A | split " + group + ", wait",
			},
		},
		{
			"every write is in the way: splitting cannot help",
			[]footprint.Claim{onAddress(group), onObject("sg-1", "w", group)},
			[]registry.Tx{otherTx("A", onAddress(rule), onObject("sg-1", "c"))},
			writing(group),
			[]string{"REAL_RESOURCE w " + key + " | " + group + " | A | wait"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := summary(forecast(refused(t, tt.mine, tt.others...), tt.writes, builtinShown(t), nil))
			if !slices.Equal(got, tt.want) {
				t.Errorf("findings:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(tt.want, "\n  "))
			}
		})
	}

	t.Run("after the other transaction has landed, too", func(t *testing.T) {
		d := refused(t, []footprint.Claim{onAddress(group), onObject("sg-1", "w", group), onAddress(queue)}, otherTx("A", onAddress(group), onObject("sg-1", "w")))
		d.Outcome = registry.Stale
		if got := summary(forecast(d, writing(group, queue), builtinShown(t), nil)); !slices.Equal(got, []string{"STALE_SNAPSHOT w addr:" + group + " | " + group + " | A | retry"}) {
			t.Errorf("%q", got)
		}
	})
}

// The published example of a blocked report is what the code gives for the
// case that it shows: a change of a security group while another transaction
// changes rules of that group.
func TestForecastIsTheExample(t *testing.T) {
	doc, err := os.ReadFile("../../docs/spec/examples/blocked.json")
	if err != nil {
		t.Fatal(err)
	}
	var example report.Report
	if err := json.Unmarshal(doc, &example); err != nil {
		t.Fatal(err)
	}
	if len(example.Findings) != 1 || len(example.Findings[0].ConflictsWith) != 1 || len(example.Findings[0].Keys) != 1 {
		t.Fatalf("the example has changed: %+v", example.Findings)
	}
	shown, other := example.Findings[0], example.Findings[0].ConflictsWith[0]
	var mine []footprint.Claim
	for _, w := range example.Writes {
		mine = append(mine, onAddress(w.Address))
	}
	mine = append(mine, footprint.Claim{Key: footprint.Key(shown.Keys[0].Key), Mode: footprint.Mode(shown.Keys[0].Mode), Addresses: shown.Addresses})
	theirs := registry.Tx{ID: other.Tx, PRRef: other.PRRef, Status: registry.Status(other.Status), Claims: []footprint.Claim{
		onAddress("aws_vpc_security_group_ingress_rule.https"), {Key: footprint.Key(shown.Keys[0].Key), Mode: footprint.Change},
	}}
	got := forecast(refused(t, mine, theirs), example.Writes, builtinShown(t), nil)
	if a, b := must(json.Marshal(got)), must(json.Marshal(example.Findings)); string(a) != string(b) {
		t.Errorf("forecast gives\n%s\nand docs/spec/examples/blocked.json shows\n%s", a, b)
	}
}

// The note for a rule that does not fit the objects of its type: one for
// each rule and attribute, not blocking, and without a value in it.
func TestUnfitRules(t *testing.T) {
	if got := unfitRules(nil); got != nil {
		t.Errorf("%+v", got)
	}
	got := unfitRules([]discover.Unfit{
		{Type: "aws_lb_listener", Attribute: "load_balancer_arn", Addresses: []string{"aws_lb_listener.a", "aws_lb_listener.b"}},
		{Type: "aws_s3_bucket", Attribute: "bucket", Addresses: []string{"aws_s3_bucket.logs"}},
	})
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	want := report.Finding{
		Code: "EXCLUSIVE_CHANGE", Blocking: false, Message: got[0].Message,
		Keys: []report.Key{{Key: "*", Mode: "w"}}, Addresses: []string{"aws_lb_listener.a", "aws_lb_listener.b"},
	}
	if a, b := must(json.Marshal(got[0])), must(json.Marshal(want)); string(a) != string(b) {
		t.Errorf("finding = %s\n     want %s", a, b)
	}
	for _, part := range []string{"aws_lb_listener", "load_balancer_arn", "whole state", "every change", policyFile, "built-in rules", "version of the provider"} {
		if !strings.Contains(got[0].Message, part) {
			t.Errorf("the message does not say %q: %s", part, got[0].Message)
		}
	}
	if !strings.Contains(got[1].Message, "aws_s3_bucket names the attribute bucket") || strings.Contains(got[1].Message, "aws_lb") {
		t.Errorf("the second note: %s", got[1].Message)
	}
	// In the comment of a pull request it reads as a note.
	rep := report.New("plan", time.Now())
	rep.Findings = got
	if md := rep.Markdown(); !strings.Contains(md, "**Note: EXCLUSIVE_CHANGE.**") || !strings.Contains(md, "- `aws_lb_listener.b`") || strings.Contains(md, "Blocked") {
		t.Errorf("comment: %s", md)
	}
}

// A plan of a pull request that has a PARTIAL transaction asks the registry
// what the retry will ask: under the ID of that transaction, with the
// footprint that it kept (DESIGN.md 13.7, "Retry"). Its own transaction is
// not in its way, and everything else is.
func TestForecastOfARetry(t *testing.T) {
	t0 := time.Now()
	ropt := registry.DefaultOptions()
	reg := registry.New()
	change := func(id, pr string, addresses ...string) registry.Tx {
		tx := registry.Tx{ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "x"}, PRRef: pr}
		for _, a := range addresses {
			tx.Claims = append(tx.Claims, onAddress(a))
		}
		return tx
	}
	held := func(tx registry.Tx, statuses ...registry.Status) {
		t.Helper()
		next, d, err := registry.Reserve(reg, tx, false, t0, ropt)
		if err != nil || d.Outcome != registry.Granted {
			t.Fatalf("reserve %s: %+v, %v", tx.ID, d, err)
		}
		for _, to := range statuses {
			if next, err = registry.Advance(next, tx.ID, 1, to, t0, ropt); err != nil {
				t.Fatal(err)
			}
		}
		reg = next
	}
	// The first apply of pull request 1 wrote a and failed. Pull request 3 is
	// being applied and writes c; pull request 4 failed, too, and wrote y.
	held(change("FIRST", "o/r#1", "t.a"), registry.Applying, registry.Partial)
	held(change("OTHER", "o/r#3", "t.c"), registry.Applying)
	held(change("THEIRS", "o/r#4", "t.y"), registry.Applying, registry.Partial)

	asked := func(at time.Time, pr string, addresses ...string) (registry.Outcome, []string) {
		t.Helper()
		before := must(json.Marshal(reg))
		// The plan was made after the attempt that the registry shows.
		var after attemptOf
		if old, ok := reg.Find(partialOf(reg, pr)); ok {
			after = attemptOf{id: old.ID, epoch: old.Epoch}
		}
		d, err := PlanOptions{PRRef: pr, Now: func() time.Time { return at }}.wouldReserve(reg, change("NEW", pr, addresses...), after)
		if err != nil {
			t.Fatalf("%s %v: %v", pr, addresses, err)
		}
		if after := must(json.Marshal(reg)); string(after) != string(before) {
			t.Fatalf("asking changed the registry:\n%s\n%s", before, after)
		}
		return d.Outcome, summary(forecast(d, writing(addresses...), builtinShown(t), nil))
	}
	for _, tt := range []struct {
		name, pr  string
		addresses []string
		want      registry.Outcome
		findings  string
	}{
		{"the retry, which writes what the first attempt wrote and more", "o/r#1", []string{"t.a", "t.b"}, registry.Granted, ""},
		{"the retry, which no longer writes it", "o/r#1", []string{"t.b"}, registry.Granted, ""},
		{"another pull request that writes the same", "o/r#2", []string{"t.a", "t.b"}, registry.Blocked,
			"WRITE_WRITE w addr:t.a | t.a | FIRST | split t.a, wait"},
		{"the same change without a pull request", "", []string{"t.a"}, registry.Blocked, "WRITE_WRITE w addr:t.a | t.a | FIRST | wait"},
		// Its own transaction is not in the way. The one of someone else is.
		{"the retry against a transaction that is being applied", "o/r#1", []string{"t.a", "t.c"}, registry.Blocked,
			"WRITE_WRITE w addr:t.c | t.c | OTHER | split t.c, wait"},
		{"the retry against the partial transaction of another pull request", "o/r#1", []string{"t.a", "t.y"}, registry.Blocked,
			"WRITE_WRITE w addr:t.y | t.y | THEIRS | split t.y, wait"},
		// A transaction that runs is not continued: an apply would wait for it.
		{"a pull request whose transaction is being applied", "o/r#3", []string{"t.c"}, registry.Blocked, "WRITE_WRITE w addr:t.c | t.c | OTHER | wait"},
	} {
		got, findings := asked(t0, tt.pr, tt.addresses...)
		if got != tt.want || strings.Join(findings, "; ") != tt.findings {
			t.Errorf("%s: %s %q, want %s %q", tt.name, got, findings, tt.want, tt.findings)
		}
	}

	// Who waits for a part of what the first attempt holds is not in the way
	// of the retry, also when others may no longer overtake it: it cannot start
	// before the retry has ended (13.2, "Fairness").
	at := t0
	for ; at.Sub(t0) <= ropt.OvertakeTime; at = at.Add(time.Minute) {
		next, d, err := registry.Reserve(reg, change("WAITS", "o/r#5", "t.a"), true, at, ropt)
		if err != nil || d.Outcome != registry.Blocked {
			t.Fatalf("queue: %+v, %v", d, err)
		}
		reg = next
	}
	if got, findings := asked(at, "o/r#1", "t.b"); got != registry.Granted {
		t.Errorf("the retry waits for who waits for it: %s %q", got, findings)
	}
	if got, findings := asked(at, "o/r#2", "t.a"); got != registry.Blocked || !strings.Contains(strings.Join(findings, "; "), "WAITS") {
		t.Errorf("another change overtakes: %s %q", got, findings)
	}
	if got, findings := asked(at, "o/r#2", "t.b"); got != registry.Granted {
		t.Errorf("a change that holds nothing of it is blocked: %s %q", got, findings)
	}
}

// builtinShown writes keys as a report does where the repository has no rules
// of its own.
func builtinShown(t *testing.T) verify.Shown {
	t.Helper()
	policy, err := verify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return verify.Shown{Policy: policy}
}
