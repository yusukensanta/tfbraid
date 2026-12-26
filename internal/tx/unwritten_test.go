//go:build unix

package tx

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// The tests in this file are about issue 117: an engine that ends by itself
// and says why, and whose state lacks what a failed creation left. Such an
// apply used to end PARTIAL, and the retry made a second object.

// wrapped puts a program in front of the engine of f that runs the lines of
// apply in place of the apply of a plan. There, "$engine" is the engine.
func (f *applyFixture) wrapped(apply string) {
	f.t.Helper()
	script := "#!/bin/sh\nengine='" + f.bin + "'\nif [ \"$1\" = apply ]; then\n  case \" $* \" in\n  *' -refresh-only '*) ;;\n  *)\n" + apply + "\n  ;;\n  esac\nfi\nexec \"$engine\" \"$@\"\n"
	f.bin = filepath.Join(f.t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
}

// partialWithRetry requires the report of an apply whose engine ended by
// itself: PARTIAL, and the retry as the next action.
func (f *applyFixture) partialWithRetry(rep report.Report, failed string) {
	f.t.Helper()
	fd := finding(rep, "PARTIAL_APPLY")
	if rep.Transaction == nil || f.status(rep.Transaction.ID) != registry.Partial || len(rep.Findings) != 1 || !slices.Contains(fd.Addresses, failed) ||
		!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "retry", Command: []string{"tfbraid", "apply", "-tx", rep.Transaction.ID}}}) {
		f.t.Fatalf("the report: %+v %+v", rep, rep.Findings)
	}
	for name, w := range f.recorded(rep.Transaction.ID) {
		if w.Outcome == "in_doubt" || w.Outcome == "" {
			f.t.Errorf("%s: recorded %+v", name, w)
		}
	}
}

// The engine cannot write its state: d is updated, ok is created, and the
// creation of bad fails and leaves a marked object. With the file for errors
// whole, all of that is known and is in the shared state afterwards. Without
// it, nothing that the state lacks is taken for done or for failed. Either
// way recover comes before a retry, and nothing is created twice.
func TestApplyWhoseEngineCouldNotWriteItsState(t *testing.T) {
	engineBinary(t)
	const secret = "not-for-any-report"
	for _, tt := range []struct {
		name, apply string
		whole       bool
		real        bool // needs a file system that can lock a file
	}{
		{name: "it left the file for errors", whole: true, apply: `    cp terraform.tfstate saved
    "$engine" "$@"
    status=$?
    mv terraform.tfstate errored.tfstate
    mv saved terraform.tfstate
    exit $status`},
		{name: "it left the file for errors, by itself", whole: true, real: true, apply: `    "$engine" "$@"
    status=$?
    chattr -i terraform.tfstate
    [ -e errored.tfstate ] || echo "no file for errors" >&2
    exit $status`},
		// As on a full disk: no file can grow beyond what the state has now
		// and a little more. The state file is cut off, and the one for errors
		// as well.
		{name: "it could write no file", apply: `    ulimit -f $(($(wc -c <terraform.tfstate) / 512 + 2))
    trap "" XFSZ
    exec "$engine" "$@"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lock := ""
			if tt.real {
				probe := filepath.Join(t.TempDir(), "probe")
				if err := os.WriteFile(probe, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := exec.Command("chattr", "+i", probe).Run(); err != nil {
					t.Skip("needs chattr +i, so Linux and root")
				}
				exec.Command("chattr", "-i", probe).Run()
				lock = "chattr +i terraform.tfstate; "
			}
			f := newApplyFixture(t)
			real := f.bin
			f.branch("pr", map[string]string{
				"d.tf":   `resource "terraform_data" "d" { input = "d1" }`,
				"new.tf": `resource "terraform_data" "ok" { input = "ok1" }` + "\n",
				"bad.tf": "resource \"terraform_data\" \"bad\" {\n  input = \"" + strings.Repeat(secret, 300) + "\"\n" +
					"  provisioner \"local-exec\" {\n    command = \"sleep 1; " + lock + "exit 3\"\n  }\n}\n",
			})
			f.wrapped(tt.apply)
			private := t.TempDir()
			t.Setenv("TMPDIR", private)
			opt, said := f.options("pr"), strings.Builder{}
			opt.Log = &said
			rep := f.apply(opt)
			f.bin = real
			id := rep.Transaction.ID
			events, err := f.c.Events(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			first, _ := createdIn(events, "terraform_data.ok")
			w := f.recorded(id)
			if tt.whole {
				f.leftToRecoverBy(rep)
				if !strings.Contains(rep.Findings[0].Message, "could not write its state") {
					t.Errorf("the report: %s", rep.Findings[0].Message)
				}
				if first == "" || f.attribute("ok", "id") != first || !strings.Contains(f.state(), "d=d1") || !f.marked("bad") ||
					w["ok"].Outcome != "applied" || w["d"].Outcome != "applied" || w["bad"].Outcome != "failed" || w["bad"].AfterDigest != f.digest("bad") {
					t.Fatalf("after the apply: ok has ID %q, was created as %q; bad marked: %t; recorded %+v", f.attribute("ok", "id"), first, f.marked("bad"), w)
				}
			} else {
				f.leftToRecoverBy(rep, "terraform_data.bad", "terraform_data.ok")
				if !strings.Contains(said.String(), "it could not write its state") || first == "" || f.attribute("ok", "id") != "" || f.digest("bad") != "" ||
					w["ok"].Outcome != "in_doubt" || w["bad"].Outcome != "in_doubt" {
					t.Fatalf("after the apply: ok has ID %q; recorded %+v\n%s", f.attribute("ok", "id"), w, said.String())
				}
			}
			// The secret of the state, which the engine printed or left in a
			// file, is in no report, in no log, and in no file.
			if doc, err := json.Marshal(rep); err != nil || strings.Contains(string(doc), secret) || strings.Contains(said.String(), secret) {
				t.Errorf("the report or the log has the secret, %v:\n%s\n%s", err, doc, said.String())
			}
			if left, err := filepath.Glob(filepath.Join(private, "tfbraid-*")); err != nil || len(left) != 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}

			rec, log := f.recoverLogged(id)
			if f.attribute("ok", "id") != first {
				t.Fatalf("recover: ok has ID %q, was created as %q; the state has %s\n%s", f.attribute("ok", "id"), first, f.state(), log)
			}
			if why, doubt := doubtAbout(rec, "terraform_data.bad"); doubt == tt.whole || tt.whole && f.status(id) != registry.Partial || !tt.whole && f.status(id) != registry.Quarantined {
				t.Fatalf("recover: bad in doubt: %t (%s); transaction %s; %+v\n%s", doubt, why, f.status(id), rec.Findings, log)
			}
			if !tt.whole {
				return
			}
			f.run(f.repo, "git", "checkout", "-q", "pr")
			f.commit(map[string]string{"bad.tf": `resource "terraform_data" "bad" { input = "good" }`})
			f.run(f.repo, "git", "checkout", "-q", "main")
			if again := f.apply(f.options("pr")); again.Result != report.OK || again.Transaction.ID != id || again.Transaction.Status != "COMMITTED" || f.attribute("ok", "id") != first {
				t.Fatalf("the retry: %+v %+v; ok has ID %q, was created as %q", again, again.Findings, f.attribute("ok", "id"), first)
			}
		})
	}
}

// Which of the files counts as the state of an engine that failed.
func TestLeftState(t *testing.T) {
	st := func(lineage, name string) string {
		return `{"version":4,"serial":2,"lineage":"` + lineage + `","resources":[{"mode":"managed","type":"t","name":"` + name + `","provider":"p","instances":[{"attributes":{}}]}]}`
	}
	failed := &engine.Error{Command: "tofu apply", Err: errors.New("exit status 1")}
	dumped := &engine.Error{Command: "tofu apply", Err: errors.New("exit status 1"), StateDumped: true}
	for _, tt := range []struct {
		name, state, errored, lineage string
		err                           error
		want                          string
		unwritten, lost               bool
	}{
		{"no file for errors", st("l", "new"), "", "l", failed, st("l", "new"), false, false},
		{"a whole one", st("l", "part"), st("l", "all"), "l", failed, st("l", "all"), true, false},
		{"a whole one beside half a state", st("l", "part")[:40], st("l", "all"), "l", failed, st("l", "all"), true, false},
		{"a whole one, and no state before", "", st("l", "all"), "", failed, st("l", "all"), true, false},
		{"half a one", st("l", "part"), st("l", "all")[:60], "l", failed, st("l", "part"), true, true},
		{"half of both", st("l", "part")[:40], st("l", "all")[:60], "l", failed, "before", true, true},
		{"one of another lineage", st("l", "part"), st("other", "all"), "l", failed, st("l", "part"), true, true},
		{"an engine that printed its state as well", st("l", "part"), st("l", "all"), "l", dumped, st("l", "part"), true, true},
		{"an engine that printed its state, and no file", st("l", "part"), "", "l", dumped, st("l", "part"), true, true},
		{"an engine that did not fail wrote its state", st("l", "new"), st("l", "all"), "l", nil, st("l", "new"), false, false},
	} {
		root := t.TempDir()
		p := &prepared{head: &engine.Dir{Path: root}, headState: filepath.Join(root, stateFile), lineage: tt.lineage, private: []byte("before")}
		for name, content := range map[string]string{stateFile: tt.state, erroredFile: tt.errored} {
			if content == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := p.leftState(tt.err); err != nil || string(got.data) != tt.want || got.unwritten != tt.unwritten || got.lost != tt.lost {
			t.Errorf("%s: %s, unwritten %t, lost %t, %v", tt.name, got.data, got.unwritten, got.lost, err)
		}
	}
}

// A file under the name of the one for errors that was there before the
// engine ran, such as one that a program made while planning, is not taken
// for the state of the engine.
func TestAFileForErrorsFromBeforeTheApplyIsNotUsed(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	real := f.bin
	script := "#!/bin/sh\nif [ \"$1\" = plan ]; then cp terraform.tfstate errored.tfstate; fi\nexec '" + real + "' \"$@\"\n"
	f.bin = filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.partialWithRetry(f.apply(f.options("pr")), "terraform_data.bad")
	if f.attribute("ok", "id") == "" || !f.marked("bad") {
		t.Errorf("the state lacks what the engine did: %s", f.state())
	}
}

// The process of the provider is killed when it has made the object, and the
// engine lives: it reports the creation as failed, and its state has nothing.
// Only that creation is in doubt. One that failed beside it with an error of
// its own is not.
func TestApplyWhoseProviderWasKilledIsLeftToRecover(t *testing.T) {
	engineBinary(t)
	p := newPlugin(t)
	f := newApplyFixture(t)
	const address = "stub_object.x[0]"
	f.branch("pr", map[string]string{
		"x.tf":   pluginTF + "resource \"stub_object\" \"x\" {\n  count      = 1\n  name       = \"x\"\n  depends_on = [terraform_data.ok]\n}\n",
		"bad.tf": strings.Replace(failing, "%d", "3", 1),
	})
	p.will("x", "killed")
	rep := f.apply(f.options("pr"))
	f.leftToRecoverBy(rep, address)
	id := rep.Transaction.ID
	w := f.recorded(id)
	if len(p.objects("x")) != 1 || w[address].Outcome != "in_doubt" || w["ok"].Outcome != "applied" || w["bad"].Outcome != "failed" || !f.marked("bad") || f.attribute("ok", "id") == "" {
		t.Fatalf("objects %v; recorded %+v; bad marked: %t", p.objects("x"), w, f.marked("bad"))
	}
	doc, err := json.Marshal(rep)
	if err != nil || strings.Contains(string(doc), "Plugin") || strings.Contains(string(doc), "Request cancelled") {
		t.Errorf("the report has the words of the engine, %v: %s", err, doc)
	}
	if again := f.apply(f.options("pr")); again.Result != report.Blocked {
		t.Errorf("an apply beside the transaction: %+v", again)
	}
	rec, log := f.recoverLogged(id)
	if why, doubt := doubtAbout(rec, address); !doubt || !strings.HasPrefix(why, "its creation was reported as failed, and the state does not have what it left") || f.status(id) != registry.Quarantined {
		t.Fatalf("recover: in doubt: %t (%s), transaction %s\n%+v\n%s", doubt, why, f.status(id), rec.Findings, log)
	}
	if _, doubt := doubtAbout(rec, "terraform_data.bad"); doubt || len(p.objects("x")) != 1 {
		t.Errorf("recover: %+v; objects %v", rec.Findings, p.objects("x"))
	}
}

// What fails with an error of the provider stays PARTIAL with the retry: a
// creation, an update, and a delete. So does an update whose provider was
// killed: the state has the object, and the next plan reads it again.
func TestAProviderThatSaysNoLeavesNothingInDoubt(t *testing.T) {
	engineBinary(t)
	object := func(name string) map[string]string {
		return map[string]string{"x.tf": pluginTF + "resource \"stub_object\" \"x\" { name = \"" + name + "\" }\n"}
	}
	none := map[string]string{"x.tf": pluginTF}
	for _, tt := range []struct {
		name, how, of string
		exists        bool
		change        map[string]string
		objects       int // after the retry
	}{
		{"a creation that failed", "fails", "x", false, object("x"), 1},
		{"an update that failed", "fails", "y", true, object("y"), 1},
		{"a delete that failed", "fails", "x", true, none, 0},
		{"an update whose provider was killed", "killed", "y", true, object("y"), 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPlugin(t)
			f := newApplyFixture(t)
			if tt.exists {
				f.commit(object("x"))
				f.run(f.root, f.bin, "init")
				f.run(f.root, f.bin, "apply", "-auto-approve")
				f.commit(nil) // the lock file of the providers
			}
			f.branch("pr", tt.change)
			p.will(tt.of, tt.how)
			rep := f.apply(f.options("pr"))
			f.partialWithRetry(rep, "stub_object.x")
			p.wont(tt.of, tt.how)
			opt, said := f.options("pr"), strings.Builder{}
			opt.Log = &said
			if again := f.apply(opt); again.Result != report.OK || again.Transaction.ID != rep.Transaction.ID || again.Transaction.Status != "COMMITTED" || len(p.objects("x")) != tt.objects {
				t.Fatalf("the retry: %+v %+v; objects %v\n%s", again, again.Findings, p.objects("x"), said.String())
			}
		})
	}
}

// interrupted runs an apply in a process of its own, sends that many
// interrupts to the whole process group of it, as a terminal does for a
// Ctrl-C, while the provider creates x, and then lets the provider answer.
func (f *applyFixture) interrupted(p plugin, times int) (output string) {
	f.t.Helper()
	p.will("x", "waits")
	raw, err := json.Marshal(crashRun{Op: "apply", Head: "pr", PR: "o/r#pr", Dir: f.root, Engine: f.bin, DB: f.db, Interrupts: true})
	if err != nil {
		f.t.Fatal(err)
	}
	var out strings.Builder
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), crashEnv+"="+string(raw))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	f.t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	for start := time.Now(); len(p.objects("x")) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			f.t.Fatal("the apply never got to the creation")
		}
	}
	time.Sleep(300 * time.Millisecond) // the engine waits for the provider
	for range times {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		time.Sleep(500 * time.Millisecond)
	}
	if times > 1 {
		// By force: the engine does not wait for the provider.
		select {
		case <-ended:
		case <-time.After(30 * time.Second):
			f.t.Fatal("the apply did not end")
		}
		p.wont("x", "waits")
		return out.String()
	}
	p.wont("x", "waits")
	<-ended
	return out.String()
}

// One Ctrl-C reaches the engine once, and the engine ends in order: what the
// provider was creating is in the state, and nothing is in doubt.
func TestOneInterruptEndsAnApplyInOrder(t *testing.T) {
	engineBinary(t)
	p := newPlugin(t)
	f := newApplyFixture(t)
	// The base branch has the provider too: the retry plans it on a state that
	// has x.
	f.commit(map[string]string{"p.tf": pluginTF})
	f.run(f.root, f.bin, "init")
	f.commit(nil)
	f.branch("pr", map[string]string{"x.tf": pluginTF + "resource \"stub_object\" \"x\" { name = \"x\" }\nresource \"terraform_data\" \"after\" { input = stub_object.x.id }\n", "p.tf": ""})
	out := f.interrupted(p, 1)
	tx := f.onlyTx()
	w := f.recorded(tx.ID)
	in, err := state.Addresses(f.sharedState())
	if err != nil || tx.Status != registry.Partial || !slices.Contains(in, "stub_object.x") || w["stub_object.x"].Outcome != "applied" || w["after"].Outcome != "not_started" {
		t.Fatalf("transaction %s; the state has %v, %v; recorded %+v\n%s", tx.Status, in, err, w, out)
	}
	if again := f.apply(f.options("pr")); again.Result != report.OK || again.Transaction.ID != tx.ID || len(p.objects("x")) != 1 {
		t.Fatalf("the retry: %+v %+v; objects %v", again, again.Findings, p.objects("x"))
	}
}

// Whoever goes on pressing it stops the engine by force. The provider may
// have made the object, and nothing in the state says so: it is in doubt.
// OpenTofu 1.13.11 takes three interrupts for that, the others two.
func TestMoreInterruptsLeaveTheApplyToRecover(t *testing.T) {
	engineBinary(t)
	p := newPlugin(t)
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"x.tf": pluginTF + "resource \"stub_object\" \"x\" { name = \"x\" }\n"})
	out := f.interrupted(p, 3)
	tx := f.onlyTx()
	if w := f.recorded(tx.ID); tx.Status != registry.Quarantined || w["stub_object.x"].Outcome != "in_doubt" || len(p.objects("x")) != 1 {
		t.Fatalf("transaction %s; recorded %+v; objects %v\n%s", tx.Status, w, p.objects("x"), out)
	}
}
