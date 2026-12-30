package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/coordtest"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/txrecord"
)

func TestShowUsage(t *testing.T) {
	for _, tt := range []struct {
		name           string
		args           []string
		code           int
		stdout, stderr string
	}{
		{"help names show", []string{"help"}, exitOK, "show       Print everything that the coordinator has about one transaction", ""},
		{"show help", []string{"show", "-help"}, exitOK, "", "show [options] <transaction>"},
		{"show help has the pull request", []string{"show", "-help"}, exitOK, "", "-pr string"},
		{"show help says what an ID can be", []string{"show", "-help"}, exitOK, "", "An ID can itself be a secret value"},
		{"show help has the JSON", []string{"show", "-help"}, exitOK, "", "docs/spec/transaction.schema.json"},
		{"show help has the directory", []string{"show", "-help"}, exitOK, "", "-dir directory"},
		{"show of nothing", []string{"show"}, exitError, "", "tfbraid show: name the transaction, or its pull request with -pr"},
		{"show of both", []string{"show", "tx1", "-pr", "o/r#1"}, exitError, "", "not both"},
		{"show of two transactions", []string{"show", "tx1", "-json", "tx2"}, exitError, "", `unexpected argument "tx2"`},
		{"show without a coordinator", []string{"show", "tx1"}, exitError, "", "tfbraid show: -coordinator is required"},
		{"show with an unknown coordinator", []string{"show", "tx1", "-json", "-coordinator", "redis://x"}, exitError, "", "want s3://bucket/prefix"},
		{"show writes no report", []string{"show", "tx1", "-markdown", "x"}, exitError, "", "not defined: -markdown"},
		{"show in a directory that does not exist", []string{"show", "tx1", "-dir", "nowhere"}, exitError, "", "nowhere"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr lockedBuffer
			plainEnvironment(t)
			t.Chdir(t.TempDir())
			if code := run(context.Background(), tt.args, &stdout, &stderr); code != tt.code {
				t.Errorf("exit code = %d, want %d", code, tt.code)
			}
			for _, s := range []struct{ name, got, want string }{{"stdout", stdout.String(), tt.stdout}, {"stderr", stderr.String(), tt.stderr}} {
				if !strings.Contains(s.got, s.want) || (s.want == "" && s.got != "") {
					t.Errorf("%s = %q, want it to contain %q", s.name, s.got, s.want)
				}
			}
		})
	}
}

// The tests change the working directory, so the schema is found before.
var transactionSchema, _ = filepath.Abs("../../docs/spec/transaction.schema.json")

// follows checks what show -json printed against the published schema.
func follows(t *testing.T, doc string) txrecord.Document {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	schema, err := compiler.Compile(transactionSchema)
	if err != nil {
		t.Fatal(err)
	}
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(doc))
	if err == nil {
		err = schema.Validate(value)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, doc)
	}
	var d txrecord.Document
	if err := json.Unmarshal([]byte(doc), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

const (
	shownOld = "01KD4M2Y1F5G8H0J3K6M9P2R4S" // landed, and the registry forgot it
	shownNew = "01KD4N7Q2W8E4R6T0Y1V3J5K7P" // committed; its names break lines
	// A name that a change can choose, with what would begin a line of the
	// output and what a terminal would act on.
	hostile = "x\"]\ntransaction \"01FORGED\"\r\n  from the registry: kind change, status LANDED\x1b[2K"
)

// shownLog is what a scope recorded about two transactions of one pull
// request, and the objects that hold the same in object storage.
func shownLog(t *testing.T, now time.Time) (path string, objects map[string]any) {
	t.Helper()
	ctx := t.Context()
	path = filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	opt := registry.DefaultOptions()
	update := func(change func(registry.Registry) (registry.Registry, error)) registry.Registry {
		t.Helper()
		reg, err := coord.Update(ctx, c, change)
		must(err)
		return reg
	}
	objects = map[string]any{}
	type entry struct {
		Write string `json:"write"`
		coord.Event
	}
	// The key of a footprint has the quoting of HCL and takes no line break.
	// An address of an event or of a write, the ID of an object, and the name
	// of an actor are stored as they come.
	record := func(id, actor, address string, began time.Time, events []coord.Event, write coord.Write) {
		t.Helper()
		resource, _, _ := strings.Cut(address, "[")
		tx := registry.Tx{
			ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: actor}, PRRef: "o/r#7", BaseSHA: strings.Repeat("b", 40),
			HeadSHA: strings.Repeat("a", 40), Lineage: "l", BaseSerial: 3, PlanDigest: "sha256:" + strings.Repeat("d", 64), Engine: "opentofu 1.13.11",
			Claims: []footprint.Claim{{Key: footprint.Addr(resource), Mode: footprint.Write, Reason: "planned"}},
		}
		update(func(reg registry.Registry) (registry.Registry, error) {
			next, _, err := registry.Reserve(reg, tx, false, began, opt)
			return next, err
		})
		for i, e := range events {
			e.At = began.Add(time.Duration(i) * time.Second)
			must(c.AppendEvent(ctx, id, e))
			objects[fmt.Sprintf("tx/%s/events/%08d.json", id, i+1)] = entry{"w", e}
		}
		write.Address, write.RollbackClass = address, "reversible"
		must(c.RecordWrites(ctx, id, 1, []coord.Write{write}))
		objects["tx/"+id+"/writes-00000000000000000001.json"] = map[string]any{"writes": []coord.Write{write}}
		for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
			update(func(reg registry.Registry) (registry.Registry, error) {
				return registry.Advance(reg, id, 1, to, began.Add(time.Minute), opt)
			})
		}
	}
	digest := func(of string) string { return "hmac-sha256:" + strings.Repeat(of, 64) }
	long := now.Add(-72 * time.Hour)
	record(shownOld, "claude", "terraform_data.old", long, []coord.Event{
		{Type: "journal_begun", IDKey: "epoch", IDValue: "1"},
		{Type: "apply_start", Address: "terraform_data.old", Action: "update"},
		{Type: "apply_complete", Address: "terraform_data.old", Action: "update"},
		{Type: "journal_settled", IDKey: "events", IDValue: "3"},
	}, coord.Write{Action: "update", BeforeDigest: digest("1"), AfterDigest: digest("2"), ChangedPaths: []string{"input"}, Outcome: "applied"})
	landed := update(func(reg registry.Registry) (registry.Registry, error) {
		return registry.Land(reg, shownOld, 1, strings.Repeat("c", 40), long.Add(time.Hour), opt)
	})
	old, _ := landed.Find(shownOld)
	objects["tx/"+shownOld+"/record.json"] = old

	address := `terraform_data.new["` + hostile + `"]`
	approval, err := json.Marshal(txrecord.Approval{Epoch: 1, By: "auto-approve", Base: strings.Repeat("b", 40), Head: strings.Repeat("a", 40), Tree: strings.Repeat("e", 40),
		PlanDigest: "sha256:" + strings.Repeat("d", 64)})
	must(err)
	record(shownNew, "claude"+hostile, address, now.Add(-time.Hour), []coord.Event{
		{Type: "journal_begun", IDKey: "epoch", IDValue: "1"},
		{Type: "approval_checked", IDKey: "approval", IDValue: string(approval)},
		{Type: "apply_start", Address: address, Action: "create"},
		{Type: "apply_complete", Address: address, Action: "create", IDKey: "id", IDValue: hostile},
		{Type: "journal_complete", IDKey: "epoch", IDValue: "1"},
	}, coord.Write{Action: "create", AfterDigest: digest("3"), Outcome: "applied"})
	attempt := coord.Attempt{ID: coord.IDTime(now.Add(-58*time.Minute)) + "0000000000000001", TxID: shownNew, Kind: "change", ActorKind: "agent",
		BeganAt: now.Add(-time.Hour), EndedAt: now.Add(-58 * time.Minute), Outcome: coord.AttemptCommitted, Planning: 3 * time.Second, Claims: 1, Writes: 1}
	must(c.RecordAttempt(ctx, attempt))
	objects["attempts/"+attempt.ID+".json"] = attempt
	verification := coord.Verification{Seq: 2, Serial: 5, CommitSHA: strings.Repeat("c", 40), Checked: 4, Drifted: 1, ByTransaction: 1,
		Transactions: []string{shownOld}, At: long.Add(2 * time.Hour).UTC()}
	must(c.RecordVerification(ctx, verification))
	objects["verifications/00000000000000000002.json"] = verification

	// The registry forgets the one that landed three days ago.
	reg := update(func(reg registry.Registry) (registry.Registry, error) { return registry.Prune(reg, now, opt), nil })
	if _, kept := reg.Find(shownOld); kept || len(reg.Txs) != 1 {
		t.Fatalf("the registry has %+v", reg.Txs)
	}
	objects["registry.json"] = map[string]any{"writes": []string{}, "registry": reg}
	return path, objects
}

// TestShowCommand prints the record of a transaction from both coordinators:
// the same record from each, as JSON that follows the schema and as text.
func TestShowCommand(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path, objects := shownLog(t, now)
	printed := map[string]string{}
	for _, name := range []string{"sqlite", "s3"} {
		t.Run(name, func(t *testing.T) {
			plainEnvironment(t)
			t.Chdir(t.TempDir())
			where := "sqlite:" + path
			if name == "s3" {
				// Anything but a read is an error of the test.
				readOnlyStore(t, "/log/team/scope/", objects)
				where = "s3://log/team/scope"
			}
			show := func(wantCode int, args ...string) (string, string) {
				t.Helper()
				var stdout bytes.Buffer
				var stderr lockedBuffer
				if code := run(context.Background(), append([]string{"show", "-coordinator", where}, args...), &stdout, &stderr); code != wantCode {
					t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, wantCode, stdout.String(), stderr.String())
				}
				return stdout.String(), stderr.String()
			}

			// The registry forgot the first one. What is left is shown, and
			// a note says what is not.
			doc, stderr := show(exitOK, shownOld, "-json")
			printed[name] += doc
			r := follows(t, doc).Transactions[0]
			if stderr != "" || r.Source != txrecord.FromHistory || r.Notes[0].Code != txrecord.NoteForgotten || r.Transaction.Status != "LANDED" ||
				r.Transaction.Actor.Name != "claude" || r.Transaction.PRRef != "o/r#7" || r.Transaction.ReleasedSeq != 2 || r.Transaction.LandedSHA != "" ||
				len(r.Transaction.Footprint) != 1 || r.Transaction.Footprint[0].Key != "addr:terraform_data.old" || r.Transaction.Footprint[0].Mode != "w" {
				t.Errorf("the forgotten one: %s%s", doc, stderr)
			}
			var types []string
			for i, e := range r.Events {
				types = append(types, e.Type)
				if e.N != int64(i+1) {
					t.Errorf("event %d has the number %d", i+1, e.N)
				}
			}
			if want := []string{"journal_begun", "apply_start", "apply_complete", "journal_settled"}; !slices.Equal(types, want) {
				t.Errorf("the journal: %q", types)
			}
			if len(r.Writes) != 1 || r.Writes[0].Outcome != "applied" || r.Writes[0].BeforeDigest != "hmac-sha256:"+strings.Repeat("1", 64) ||
				!slices.Equal(r.Writes[0].ChangedPaths, []string{"input"}) || len(r.Attempts) != 0 ||
				len(r.Verifications) != 1 || r.Verifications[0].Seq != 2 || r.Verifications[0].Drifted != 1 {
				t.Errorf("writes and verifications: %s", doc)
			}
			text, _ := show(exitOK, "-dir", ".", shownOld)
			printed[name] += text
			for _, want := range []string{"transaction \"" + shownOld + "\"\n  note FORGOTTEN: The registry no longer has this transaction",
				"\n  from the history: kind change, status LANDED, epoch 1\n", "\n    4  ", "  \"journal_settled\"  id_key=\"events\"  id_value=\"3\"\n",
				"\n    \"terraform_data.old\"  update  applied  rollback reversible\n", "\n  reconcile put a difference down to it: 1 run\n"} {
				if !strings.Contains(text, want) {
					t.Errorf("no %q in\n%s", want, text)
				}
			}

			// The second one, from the registry, with its approval decoded.
			doc, _ = show(exitOK, "-json", "-object-ids", shownNew)
			printed[name] += doc
			r = follows(t, doc).Transactions[0]
			if r.Source != txrecord.FromRegistry || len(r.Notes) != 0 || r.Transaction.Status != "COMMITTED" || len(r.Events) != 5 || len(r.Attempts) != 1 ||
				r.Events[1].Approval == nil || r.Events[1].Approval.By != "auto-approve" || r.Events[1].Approval.Tree != strings.Repeat("e", 40) ||
				r.Events[3].IDValue != hostile || r.Writes[0].Address != `terraform_data.new["`+hostile+`"]` || len(r.Verifications) != 0 {
				t.Errorf("the committed one: %s", doc)
			}
			// Without -object-ids the ID of the object is not there.
			held, _ := show(exitOK, "-json", shownNew)
			if e := follows(t, held).Transactions[0].Events[3]; e.IDValue != "" || !e.IDWithheld || strings.Contains(held, `"id_value": "x`) {
				t.Errorf("the ID is printed: %+v\n%s", e, held)
			}
			if text, _ := show(exitOK, shownNew); !strings.Contains(text, `"apply_complete"  address=`) || !strings.Contains(text, "  id_value=(withheld)\n") {
				t.Errorf("as text:\n%s", text)
			}
			// Its address and the ID of its object break lines and clear
			// them. In the text each stays on the line that names it.
			text, _ = show(exitOK, "-object-ids", shownNew)
			printed[name] += text
			if strings.ContainsAny(text, "\r\x1b") || strings.Count(text, "\ntransaction ") != 0 || strings.Count(text, "\n  from the registry") != 1 ||
				strings.Count(text, "\n") != 28 {
				t.Errorf("a name broke a line (%d lines):\n%s", strings.Count(text, "\n"), text)
			}
			for _, want := range []string{
				"\n    3  " + now.Add(-time.Hour+2*time.Second).Format(time.RFC3339) + `  "apply_start"  address="terraform_data.new[\"x\"]\ntransaction \"01FORGED\"\r\n  from the registry: kind change, status LANDED\x1b[2K\"]"  action="create"` + "\n",
				`  id_key="id"  id_value="x\"]\ntransaction \"01FORGED\"\r\n  from the registry: kind change, status LANDED\x1b[2K"` + "\n",
				"\n      approved by \"auto-approve\" for attempt 1: base commit ", "what init fetched: nothing\n",
			} {
				if !strings.Contains(text, want) {
					t.Errorf("no %q in\n%s", want, text)
				}
			}

			// By pull request: both, the newest first.
			doc, _ = show(exitOK, "-pr", "o/r#7", "-json")
			printed[name] += doc
			if d := follows(t, doc); len(d.Transactions) != 2 || d.Transactions[0].ID != shownNew || d.Transactions[1].ID != shownOld ||
				d.Transactions[1].Source != txrecord.FromHistory || len(d.Transactions[1].Events) != 4 {
				t.Errorf("the pull request: %s", doc)
			}
			text, _ = show(exitOK, "-pr", "o/r#7")
			if first, second := strings.Index(text, `transaction "`+shownNew+`"`), strings.Index(text, "\n\ntransaction \""+shownOld+`"`); first != 0 || second < first {
				t.Errorf("the pull request as text:\n%s", text)
			}

			// What is not there: exit code 1, a message, and nothing printed.
			for _, args := range [][]string{{"01KD4Z0000000000000000000Z"}, {"01KD4Z0000000000000000000Z", "-json"}, {shownOld[:25]}, {"no/such id"}, {"-pr", "o/r#70"}, {"-pr", "o/r#7 "}} {
				stdout, stderr := show(exitError, args...)
				if stdout != "" || !strings.HasPrefix(stderr, "tfbraid show: this coordinator ") || strings.Count(stderr, "\n") != 1 ||
					!strings.Contains(stderr, "Check ") {
					t.Errorf("%v: %q %q", args, stdout, stderr)
				}
			}
		})
	}
	if printed["sqlite"] != printed["s3"] || printed["s3"] == "" {
		t.Errorf("the coordinators print different records:\n%s\n%s", printed["sqlite"], printed["s3"])
	}
}

// show, like status and export, needs git for nothing but the configuration
// file, so it goes on where git is not installed and the coordinator is named.
func TestShowWithoutGit(t *testing.T) {
	path, _ := shownLog(t, time.Now().UTC().Truncate(time.Second))
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	var stdout bytes.Buffer
	var stderr lockedBuffer
	if code := run(context.Background(), []string{"show", shownOld, "-coordinator", "sqlite:" + path}, &stdout, &stderr); code != exitOK ||
		!strings.Contains(stdout.String(), shownOld) {
		t.Errorf("exit code %d, %q %q", code, stdout.String(), stderr.String())
	}
}

// A coordinator that has no log has nothing of any transaction.
func TestShowWithoutALog(t *testing.T) {
	for name, where := range map[string]func(t *testing.T) string{
		"sqlite": func(t *testing.T) string { return "sqlite:" + filepath.Join(t.TempDir(), "new.db") },
		"s3": func(t *testing.T) string {
			readOnlyStore(t, "/log/team/scope/", nil)
			return "s3://log/team/scope"
		},
	} {
		t.Run(name, func(t *testing.T) {
			plainEnvironment(t)
			t.Chdir(t.TempDir())
			for _, args := range [][]string{{shownOld}, {"-pr", "o/r#7", "-json"}} {
				var stdout bytes.Buffer
				var stderr lockedBuffer
				code := run(context.Background(), append([]string{"show", "-coordinator", where(t)}, args...), &stdout, &stderr)
				if code != exitError || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "tfbraid show: ") {
					t.Errorf("%v: exit code %d, %q %q", args, code, stdout.String(), stderr.String())
				}
			}
		})
	}
}

// TestShowCommandWithEngine applies three changes with a real engine, which
// TFBRAID_TEST_ENGINE names, and reads the record of each: one that went
// through, one whose apply failed in part, and one whose state the backend
// refused, before and after it was recovered.
func TestShowCommandWithEngine(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the engine that refuses a push is a shell script")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	t.Setenv("TFBRAID_ENGINE", bin)
	repo := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b good main
echo 'resource "terraform_data" "a" { input = "VALUE-OF-A" }' > a.tf
git commit -q -a -m 'change a'
git checkout -q -b bad main
cat > bad.tf <<'END'
resource "terraform_data" "ok" { input = "VALUE-OF-OK" }
resource "terraform_data" "bad" {
  input = terraform_data.ok.output
  provisioner "local-exec" {
    command = "echo PRINTED-BY-THE-PROVISIONER; exit 3"
  }
}
END
git add -A && git commit -q -m 'a provisioner that fails'
git checkout -q -b refused main
echo 'resource "terraform_data" "c" { input = "VALUE-OF-C" }' > c.tf
git add -A && git commit -q -m 'add c'
git checkout -q main`)
	head := func(branch string) string {
		t.Helper()
		out, err := exec.Command("git", "-C", repo, "rev-parse", branch, branch+"^{tree}").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	offline, down := filepath.Join(t.TempDir(), "engine"), filepath.Join(t.TempDir(), "down")
	script := "#!/bin/sh\nif [ \"$1 $2\" = \"state push\" ] && [ -e '" + down + "' ]; then\n" +
		"  echo 'Error: Failed to save state: the backend does not answer' >&2\n  exit 1\nfi\nexec '" + bin + "' \"$@\"\n"
	if err := os.WriteFile(offline, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	log := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	tfbraid := func(wantCode int, args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), append(args, "-dir", repo, "-coordinator", log), &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, wantCode, stdout.String(), stderr.String())
		}
		return stdout.String()
	}
	// reported are the keys on real objects of the reports of the applies.
	reported := map[string][]string{}
	applied := func(wantCode int, branch string, options ...string) string {
		t.Helper()
		args := append([]string{"apply", "-base", "main", "-head", branch, "-auto-approve", "-pr", "o/r#" + branch, "-actor", "agent:" + branch, "-json"}, options...)
		var rep struct {
			Transaction struct{ ID string }
			Footprint   []struct{ Key string }
		}
		if err := json.Unmarshal([]byte(tfbraid(wantCode, args...)), &rep); err != nil || rep.Transaction.ID == "" {
			t.Fatalf("%s: %v, %+v", branch, err, rep)
		}
		for _, k := range rep.Footprint {
			if strings.HasPrefix(k.Key, "real:terraform/") {
				reported[rep.Transaction.ID] = append(reported[rep.Transaction.ID], k.Key)
			}
		}
		return rep.Transaction.ID
	}
	shown := func(id string) (txrecord.Record, string) {
		t.Helper()
		doc := tfbraid(exitOK, "show", id, "-object-ids", "-json")
		d := follows(t, doc)
		if len(d.Transactions) != 1 || d.Transactions[0].ID != id {
			t.Fatalf("%s", doc)
		}
		text := tfbraid(exitOK, "show", id, "-object-ids")
		// The ID of an object is printed only where it is asked for.
		held := tfbraid(exitOK, "show", id, "-json") + tfbraid(exitOK, "show", id)
		for _, e := range d.Transactions[0].Events {
			if strings.HasPrefix(e.Type, "apply_") && e.IDValue != "" && strings.Contains(held, e.IDValue) {
				t.Errorf("the ID of %s is printed without -object-ids:\n%s", e.Address, held)
			}
		}
		// What an engine or a provisioner printed is in the log of the job
		// and nowhere else (DESIGN.md 13.10); and the value of an attribute
		// is not in the coordinator, though its path is.
		for _, printed := range []string{"PRINTED-BY-THE-PROVISIONER", "local-exec", "Error:", "does not answer", "VALUE-OF"} {
			if strings.Contains(doc+text, printed) {
				t.Errorf("the record of %s has %q:\n%s", id, printed, doc)
			}
		}
		return d.Transactions[0], text
	}
	types := func(r txrecord.Record, address string) (out []string) {
		for _, e := range r.Events {
			if e.Address == address {
				out = append(out, e.Type)
			}
		}
		return out
	}
	write := func(r txrecord.Record, address string) coord.Write {
		t.Helper()
		for _, w := range r.Writes {
			if w.Address == address {
				return w
			}
		}
		t.Fatalf("no write of %s in %+v", address, r.Writes)
		return coord.Write{}
	}
	keyed := func(d string) bool { return strings.HasPrefix(d, "hmac-sha256:") && len(d) == 76 }

	// An apply that went through.
	good, text := shown(applied(exitOK, "good"))
	tx := good.Transaction
	commit, tree, _ := strings.Cut(strings.TrimSpace(head("good")), "\n")
	if good.Source != txrecord.FromRegistry || tx.Status != "COMMITTED" || tx.Kind != "change" || tx.Actor != (registry.Actor{Kind: "agent", Name: "good"}) ||
		tx.PRRef != "o/r#good" || tx.HeadSHA != commit || tx.Epoch != 1 || tx.CommittedSeq == 0 || !strings.HasPrefix(tx.PlanDigest, "sha256:") ||
		!slices.ContainsFunc(tx.Footprint, func(c txrecord.Claim) bool { return c.Key == "addr:terraform_data.a" && c.Mode == "w" }) {
		t.Errorf("the transaction of the apply: %+v", tx)
	}
	if len(good.Events) < 5 || good.Events[0].Type != "journal_begun" || good.Events[1].Type != "approval_checked" ||
		good.Events[len(good.Events)-1].Type != "journal_complete" || !slices.Equal(types(good, "terraform_data.a"), []string{"write_planned", "apply_start", "apply_complete"}) {
		t.Errorf("the journal of the apply: %+v", good.Events)
	}
	if a := good.Events[1].Approval; a == nil || a.By != "auto-approve" || a.Epoch != 1 || a.Head != commit || a.Tree != tree || a.Base != tx.BaseSHA || a.PlanDigest != tx.PlanDigest {
		t.Errorf("the approval of the apply: %+v, of commit %s with tree %s", a, commit, tree)
	}
	if w := write(good, "terraform_data.a"); len(good.Writes) != 1 || w.Action != "update" || w.Outcome != "applied" || !keyed(w.BeforeDigest) || !keyed(w.AfterDigest) ||
		w.BeforeDigest == w.AfterDigest || !slices.Equal(w.ChangedPaths, []string{"input", "output"}) {
		t.Errorf("the writes of the apply: %+v", good.Writes)
	}
	if len(good.Attempts) != 1 || good.Attempts[0].Outcome != coord.AttemptCommitted || good.Attempts[0].Writes != 1 || len(good.Notes) != 0 {
		t.Errorf("the attempts of the apply: %+v, %+v", good.Attempts, good.Notes)
	}
	for _, want := range []string{"  from the registry: kind change, status COMMITTED, epoch 1\n", "    actor agent \"good\"\n", "    head commit \"" + commit + "\"\n",
		"      approved by \"auto-approve\" for attempt 1: base commit \"" + tx.BaseSHA + "\", head commit \"" + commit + "\", tree \"" + tree + "\"\n",
		"    \"terraform_data.a\"  update  applied  rollback reversible\n", "ended committed: began "} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}

	// Without -object-ids a key on a real object reads as in the report of
	// the apply, a digest for this type without a rule. The key of the type
	// has no ID, and is written as it is.
	var same []string
	for _, c := range follows(t, tfbraid(exitOK, "show", good.ID, "-json")).Transactions[0].Transaction.Footprint {
		if strings.HasPrefix(c.Key, "real:terraform/") {
			same = append(same, c.Key)
		}
	}
	if len(same) != 2 || !slices.Equal(same, reported[good.ID]) || same[0] != "real:terraform/terraform_data/*" || !strings.HasPrefix(same[1], "real:terraform/terraform_data/hmac:") {
		t.Errorf("show has the keys %q, the report of the apply %q", same, reported[good.ID])
	}

	// An apply that failed in part: the record says which write failed.
	bad, text := shown(applied(4, "bad"))
	if bad.Transaction.Status != "PARTIAL" || !slices.Equal(types(bad, "terraform_data.ok"), []string{"write_planned", "apply_start", "apply_complete"}) ||
		!slices.Equal(types(bad, "terraform_data.bad"), []string{"write_planned", "apply_start", "apply_errored"}) || bad.Events[len(bad.Events)-1].Type != "journal_complete" ||
		write(bad, "terraform_data.ok").Outcome != "applied" || write(bad, "terraform_data.bad").Outcome != "failed" ||
		len(bad.Attempts) != 1 || bad.Attempts[0].Outcome != coord.AttemptPartial {
		t.Errorf("the failed apply: %+v\n%s", bad, text)
	}
	if !strings.Contains(text, "status PARTIAL") || !strings.Contains(text, "\"apply_errored\"  address=\"terraform_data.bad\"  action=\"create\"\n") ||
		!strings.Contains(text, "    \"terraform_data.bad\"  create  failed  rollback ") {
		t.Errorf("the failed apply as text:\n%s", text)
	}

	// An apply whose state the backend refused: applied, and not committed.
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	kept := t.TempDir()
	id := applied(4, "refused", "-engine", offline, "-lease", "1s", "-keep-state", kept)
	stuck, _ := shown(id)
	if stuck.Transaction.Status != "APPLIED" || stuck.Transaction.Epoch != 1 || stuck.Transaction.LeaseUntil == nil || stuck.Transaction.CommittedSeq != 0 ||
		!slices.Equal(types(stuck, "terraform_data.c"), []string{"write_planned", "apply_start", "apply_complete", "state_base"}) ||
		!slices.ContainsFunc(stuck.Events, func(e txrecord.Event) bool { return e.Type == "state_kept" && keyed(e.IDValue) }) ||
		len(stuck.Attempts) != 1 || stuck.Attempts[0].Outcome != coord.AttemptNeedsAttention {
		t.Errorf("before the recovery: %+v", stuck)
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond) // the lease runs out
	if silent, text := shown(id); len(silent.Notes) != 1 || silent.Notes[0].Code != txrecord.NoteLeaseOver || silent.Transaction.Status != "APPLIED" ||
		!strings.Contains(text, "  note LEASE_OVER: The lease of this transaction has run out") {
		t.Errorf("after the lease ran out: %+v", silent)
	}
	tfbraid(exitOK, "recover", id, "-state", filepath.Join(kept, "tfbraid-"+id+".tfstate"), "-engine", bin, "-actor", "agent:fixer")
	recovered, text := shown(id)
	// Who recovered it is on record, and finds it beside who applied it.
	if !strings.Contains(text, "\"recover_run\"  id_key=\"actor\"  id_value=\"agent:fixer\"\n") {
		t.Errorf("who recovered is not shown:\n%s", text)
	}
	for actor, role := range map[string]string{"agent:fixer": "ran_recover", "agent:refused": "started"} {
		var list struct {
			Transactions []struct {
				ID    string
				Roles []string
			}
		}
		if err := json.Unmarshal([]byte(tfbraid(exitOK, "status", "-actor", actor, "-json")), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Transactions) != 1 || list.Transactions[0].ID != id || !slices.Equal(list.Transactions[0].Roles, []string{role}) {
			t.Errorf("the transactions of %s: %+v", actor, list.Transactions)
		}
	}
	if recovered.Transaction.Status != "COMMITTED" || recovered.Transaction.Epoch != 2 || recovered.Transaction.CommittedSeq == 0 || len(recovered.Notes) != 0 ||
		len(recovered.Events) < len(stuck.Events) || recovered.Transaction.LeaseUntil != nil {
		t.Errorf("after the recovery: %+v", recovered)
	}
	if w := write(recovered, "terraform_data.c"); w.Action != "create" || w.Outcome != "applied" || w.BeforeDigest != "" || !keyed(w.AfterDigest) {
		t.Errorf("the writes after the recovery: %+v", recovered.Writes)
	}
	if !strings.Contains(text, "status COMMITTED, epoch 2\n") || !strings.Contains(text, "keyed digest before none (no object), after \"hmac-sha256:") {
		t.Errorf("the recovered one as text:\n%s", text)
	}

	// All three by their pull requests, and nothing under another ID.
	if doc := tfbraid(exitOK, "show", "-pr", "o/r#bad", "-json"); follows(t, doc).Transactions[0].ID != bad.ID {
		t.Errorf("%s", doc)
	}
	tfbraid(exitError, "show", "01KD4Z0000000000000000000Z")
}

// show only reads, so on a hosted runner it warns about a SQLite coordinator,
// as status does, and goes on.
func TestShowOnAHostedRunner(t *testing.T) {
	path, _ := shownLog(t, time.Now().UTC())
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	var stdout bytes.Buffer
	var stderr lockedBuffer
	if code := run(t.Context(), []string{"show", "-coordinator", "sqlite:" + path, shownNew}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d\n%s%s", code, stdout.String(), stderr.String())
	}
	if !strings.HasPrefix(stderr.String(), "tfbraid show: warning: a SQLite coordinator") {
		t.Errorf("no warning: %s", stderr.String())
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("the disk is full") }

// A record that could not be written is an error, as text and as JSON.
func TestShowWhereTheOutputCannotBeWritten(t *testing.T) {
	path, _ := shownLog(t, time.Now().UTC())
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	for _, extra := range [][]string{nil, {"-json"}} {
		var stderr lockedBuffer
		code := run(t.Context(), append([]string{"show", "-coordinator", "sqlite:" + path, shownNew}, extra...), fullDisk{}, &stderr)
		if code != exitError || !strings.Contains(stderr.String(), "tfbraid show: write the record: the disk is full") {
			t.Errorf("%v: exit code %d, %s", extra, code, stderr.String())
		}
	}
}

// The torn record of one run does not hide every other record, and export,
// which counts them, still refuses.
func TestShowBesideADamagedRecord(t *testing.T) {
	_, objects := shownLog(t, time.Now().UTC())
	objects["attempts/"+coord.IDTime(time.Now())+"0000000000000009.json"] = "torn"
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	readOnlyStore(t, "/log/team/scope/", objects)
	var stdout bytes.Buffer
	var stderr lockedBuffer
	if code := run(t.Context(), []string{"show", "-coordinator", "s3://log/team/scope", "-json", shownNew}, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code %d: %s", code, stderr.String())
	}
	r := follows(t, stdout.String()).Transactions[0]
	if len(r.Attempts) != 1 || !slices.ContainsFunc(r.Notes, func(n txrecord.Note) bool { return n.Code == txrecord.NoteUnreadable }) ||
		!strings.Contains(stderr.String(), "tfbraid show: warning: read the attempts: stored records are damaged: decode attempts/") {
		t.Errorf("%s\n%s", stdout.String(), stderr.String())
	}
	stderr.Reset()
	if code := run(t.Context(), []string{"export", "-coordinator", "s3://log/team/scope"}, io.Discard, &stderr); code != exitError {
		t.Errorf("export: exit code %d: %s", code, stderr.String())
	}
}

// show writes the ID in a key for the types that the rules name: those of
// tfbraid, and those of the repository's policy as the commit has it that the
// settings are read from. That is HEAD, and in a job for a pull request the
// base of the pull request.
func TestShowGoesByThePolicy(t *testing.T) {
	plainEnvironment(t)
	repo := gitRepository(t, `
mkdir .tfbraid
printf 'version: 1\nrules:\n  - type: x_mine\n' > .tfbraid/policy.yaml
git add -A && git commit -q -m base`)
	path := filepath.Join(t.TempDir(), "log.db")
	c, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	tx := coordtest.Tx(shownNew, "t.a")
	tx.Claims = []footprint.Claim{
		{Key: footprint.Real("aws", "aws_security_group", "sg-0abc"), Mode: footprint.Write},
		{Key: footprint.Real("x", "x_mine", "mine-1"), Mode: footprint.Write},
		{Key: footprint.Real("x", "x_other", "other-1"), Mode: footprint.Write},
	}
	if out, err := coordtest.Reserve(t.Context(), c, tx, time.Now()); err != nil || out != registry.Granted {
		t.Fatal(out, err)
	}
	keys := func(dir string) (out []string) {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(t.Context(), []string{"show", "-coordinator", "sqlite:" + path, "-dir", dir, "-json", shownNew}, &stdout, &stderr); code != exitOK {
			t.Fatalf("exit code %d: %s", code, stderr.String())
		}
		for _, claim := range follows(t, stdout.String()).Transactions[0].Transaction.Footprint {
			out = append(out, claim.Key)
		}
		slices.Sort(out)
		return out
	}
	// Outside the repository only the rules of tfbraid are there.
	for dir, mine := range map[string]string{repo: "real:x/x_mine/mine-1", t.TempDir(): "real:x/x_mine/hmac:"} {
		got := keys(dir)
		if len(got) != 3 || got[0] != "real:aws/aws_security_group/sg-0abc" || !strings.HasPrefix(got[1], mine) ||
			!strings.HasPrefix(got[2], "real:x/x_other/hmac:") {
			t.Errorf("in %s: %q", dir, got)
		}
	}

	// In a job for a pull request the rules are those of its base. What is
	// checked out has a rule for another type, and none for the first.
	gitScript(t, repo, `
git update-ref refs/remotes/origin/main HEAD
git checkout -q --detach
printf 'version: 1\nrules:\n  - type: x_other\n' > .tfbraid/policy.yaml
git commit -q -a -m change`)
	t.Setenv("GITHUB_BASE_REF", "main")
	if got := keys(repo); len(got) != 3 || !strings.HasPrefix(got[1], "real:x/x_mine/mine-1") || !strings.HasPrefix(got[2], "real:x/x_other/hmac:") {
		t.Errorf("in a job for a pull request: %q", got)
	}
	// Outside of such a job it is what is checked out, as before.
	t.Setenv("GITHUB_BASE_REF", "")
	if got := keys(repo); len(got) != 3 || !strings.HasPrefix(got[1], "real:x/x_mine/hmac:") || !strings.HasPrefix(got[2], "real:x/x_other/other-1") {
		t.Errorf("outside of a job for a pull request: %q", got)
	}
}
