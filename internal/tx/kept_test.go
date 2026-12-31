package tx

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/state"
)

// This file tests what DESIGN.md 13.7 says about a push that is refused when
// the user named a place for the state: the file, its tie to the transaction
// in the log, and recover with it.

// tfstate builds a state from "name=value" pairs of resources of type t.
func tfstate(serial int, pairs ...string) []byte {
	var resources []map[string]any
	for _, pair := range pairs {
		name, value, _ := strings.Cut(pair, "=")
		resources = append(resources, map[string]any{
			"mode": "managed", "type": "t", "name": name, "provider": "p",
			"instances": []map[string]any{{"schema_version": 0, "attributes": map[string]any{"id": "id-" + name, "secret": value}}},
		})
	}
	doc, err := json.Marshal(map[string]any{"version": 4, "serial": serial, "lineage": "L", "outputs": map[string]any{}, "resources": resources})
	if err != nil {
		panic(err)
	}
	return doc
}

// keeper is a coordinator with reserved transactions and no engine: enough to
// keep a state and to read it back.
type keeper struct {
	t   *testing.T
	c   coord.Coordinator
	key []byte
	db  string
}

func newKeeper(t *testing.T, ids ...string) *keeper {
	t.Helper()
	k := &keeper{t: t, db: filepath.Join(t.TempDir(), "log.db")}
	c, err := sqlite.Open(ctx, k.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for _, id := range ids {
		if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			next, _, err := registry.Reserve(reg, registry.Tx{
				ID: id, Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "test"},
				Claims: []footprint.Claim{claim(footprint.Write, "addr:t."+id)},
			}, false, time.Now(), registry.DefaultOptions())
			return next, err
		}); err != nil {
			t.Fatal(err)
		}
	}
	k.c = c
	if k.key, err = c.DigestKey(ctx); err != nil {
		t.Fatal(err)
	}
	return k
}

func (k *keeper) options(dir string) ApplyOptions {
	return ApplyOptions{PlanOptions: PlanOptions{Coordinator: k.c}, KeepState: dir, Registry: registry.DefaultOptions()}
}

func (k *keeper) events(id string) []coord.Event {
	k.t.Helper()
	events, err := k.c.Events(ctx, id)
	if err != nil {
		k.t.Fatal(err)
	}
	return events
}

// ownerOnly reports whether a file or directory is for its owner alone.
func ownerOnly(t *testing.T, path string) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0
}

func TestKeepState(t *testing.T) {
	k := newKeeper(t, "TX1", "TX2")
	snapshot := tfstate(5, "a=hunter2-old", "b=b0", "c=c0")
	ours := tfstate(6, "a=hunter2-new", "c=c0", "d=d1")
	written := []string{"t.d", "t.a", "t.b", "t.a"} // a has a deposed object, too

	// The directory does not exist yet. It and what leads to it are made for
	// the owner alone, and so is the file.
	dir := filepath.Join(t.TempDir(), "runner", "kept")
	file, err := k.options(dir).keepState(ctx, k.key, "TX1", snapshot, ours, written)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "tfbraid-TX1.tfstate"); file != want {
		t.Errorf("kept in %s, want %s", file, want)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("in the directory: %v, %v", entries, err)
	}
	if !ownerOnly(t, file) || !ownerOnly(t, dir) || !ownerOnly(t, filepath.Dir(dir)) {
		t.Error("the file or its directory can be read by others")
	}
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, ours) {
		t.Errorf("the file is not the state of the transaction: %v", err)
	}

	// The log has one digest for each written address, of what the snapshot
	// had there, and then the digest of the file. All are keyed digests, and
	// no value of the state is in the log.
	events := k.events("TX1")
	base, err := state.Digests(snapshot, k.key, written)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[3].Type != "state_kept" || events[3].Address != "" || events[3].IDValue != keptDigest(k.key, "TX1", ours) {
		t.Fatalf("journal: %+v", events)
	}
	keyed := regexp.MustCompile(`^hmac-sha256:[0-9a-f]{64}$`)
	for i, address := range []string{"t.a", "t.b", "t.d"} {
		e := events[i]
		if e.Type != "state_base" || e.Address != address || e.IDValue != base[address] || e.IDKey != "" || e.Action != "" {
			t.Errorf("event %d: %+v, want the digest of %s in the snapshot", i, e, address)
		}
		if e.IDValue != "" && !keyed.MatchString(e.IDValue) {
			t.Errorf("event %d: %q is not a keyed digest", i, e.IDValue)
		}
	}
	if events[2].IDValue != "" || !keyed.MatchString(events[3].IDValue) {
		t.Errorf("the snapshot had no t.d, and the digest of the file is keyed: %+v", events[2:])
	}
	if log, err := os.ReadFile(k.db); err != nil || bytes.Contains(log, []byte("hunter2")) || bytes.Contains(log, []byte("id-a")) {
		t.Errorf("the log holds a value of the state (%v)", err)
	}

	// Recover takes the file for this transaction, with what its log says.
	kept, err := readKept(file, k.key, "TX1", events)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(kept.written, []string{"t.a", "t.b", "t.d"}) || !reflect.DeepEqual(kept.base, base) || !bytes.Equal(kept.data, ours) || kept.file != file {
		t.Errorf("read back: %+v", kept)
	}

	// Refused: any other file.
	other, err := k.options(dir).keepState(ctx, k.key, "TX2", snapshot, tfstate(6, "a=other"), []string{"t.a"})
	if err != nil {
		t.Fatal(err)
	}
	changed := filepath.Join(t.TempDir(), "changed.tfstate")
	if err := os.WriteFile(changed, bytes.Replace(ours, []byte("hunter2-new"), []byte("hunter3-new"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	// The same bytes under the name of the other transaction: the digest is
	// bound to the ID, not only to the content.
	same := filepath.Join(t.TempDir(), "tfbraid-TX2.tfstate")
	if err := os.WriteFile(same, ours, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, file, id string
		events         []coord.Event
		want           string
	}{
		{"changed after it was written", changed, "TX1", events, "its digest is not the one in the log"},
		{"of another transaction", other, "TX1", events, "is not the state that the apply of transaction TX1 kept"},
		{"this one's content for another transaction", same, "TX2", k.events("TX2"), "its digest is not the one in the log"},
		{"not there", filepath.Join(dir, "tfbraid-NONE.tfstate"), "TX1", events, "read the kept state"},
		{"nothing was kept", file, "TX1", events[:3], "the log has no digest of a kept state for transaction TX1"},
		{"the transaction applied again since", file, "TX1",
			append(slices.Clone(events), coord.Event{Type: "apply_start", Address: "t.a", Action: "update"}), "went on after"},
		{"a later attempt began to keep its own", file, "TX1",
			append(slices.Clone(events), coord.Event{Type: "state_base", Address: "t.a"}), "went on after"},
		{"the log does not say what was written", file, "TX1", events[3:], "does not say what the apply was to write"},
	} {
		if _, err := readKept(tt.file, k.key, tt.id, tt.events); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want one with %q", tt.name, err, tt.want)
		}
	}
	if _, err := readKept(other, k.key, "TX2", k.events("TX2")); err != nil {
		t.Errorf("the file of the other transaction, for that one: %v", err)
	}

	// A later attempt of the transaction keeps its state over the file of
	// the earlier one, whatever mode that has by now, and the newest digest
	// counts.
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	later := tfstate(7, "a=hunter2-newer")
	if _, err := k.options(dir).keepState(ctx, k.key, "TX1", ours, later, []string{"t.a"}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 || !ownerOnly(t, file) {
		t.Errorf("after the second attempt: %v", entries)
	}
	if kept, err := readKept(file, k.key, "TX1", k.events("TX1")); err != nil || !slices.Equal(kept.written, []string{"t.a"}) || !bytes.Equal(kept.data, later) {
		t.Errorf("the second file: %+v, %v", kept, err)
	}
}

func TestStateNotCommittedFinding(t *testing.T) {
	k := newKeeper(t, "TX1")
	snapshot, ours, written := tfstate(5, "a=a0"), tfstate(6, "a=a1"), []string{"t.a"}
	refused := errorString("the backend does not answer")
	plain := []string{"tfbraid", "recover", "TX1"}
	dir := filepath.Join(t.TempDir(), "kept")
	file := filepath.Join(dir, "tfbraid-TX1.tfstate")
	inTheWay := filepath.Join(t.TempDir(), "a file")
	if err := os.WriteFile(inTheWay, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deaf := k.options(dir)
	deaf.Coordinator = &dropping{Coordinator: k.c, typ: "state_kept"}

	// The finding says what happened in words of tfbraid. Why, which is what
	// an engine or a file system said, and the paths that someone chose are in
	// the log of the run; the path of the file is data, in the command.
	const named = "the directory that was named for it (-keep-state, or keep_state of the file)"
	tests := []struct {
		name    string
		opt     ApplyOptions
		id      string
		ours    []byte
		command []string
		file    bool // the file is there afterwards
		parts   []string
		logged  []string
		// open: the state of the engine does not say what a creation left at
		// these addresses.
		open []string
	}{
		{"no place was named", k.options(""), "TX1", ours, plain, false,
			[]string{"Nothing of the state of this transaction was kept on disk", "from the log and the real resources"}, nil, nil},
		{"kept", k.options(dir), "TX1", ours, append(slices.Clone(plain), "-state", file), true,
			[]string{"The state of this transaction is in " + named + ", as the file tfbraid-TX1.tfstate", "not encrypted", "the command of the next action has its path",
				"tfbraid recover TX1 with -state and that file", "removes the file", "Without -state"},
			[]string{"the state of transaction TX1 is in " + file}, nil},
		{"the directory cannot be made", k.options(filepath.Join(inTheWay, "kept")), "TX1", ours, plain, false,
			[]string{"could not be kept in " + named, "Nothing of it is on disk", "from the log and the real resources"},
			[]string{"could not be kept in " + filepath.Join(inTheWay, "kept")}, nil},
		{"there is no state", k.options(dir), "TX1", nil, plain, false,
			[]string{"could not be kept", "Nothing of it is on disk"}, []string{"the transaction has no state of its own"}, nil},
		{"an ID that is no file name", k.options(dir), "../TX1", ours, []string{"tfbraid", "recover", "../TX1"}, false,
			[]string{"could not be kept", "Nothing of it is on disk"}, []string{"cannot be part of a file name"}, nil},
		{"the log does not take the digest", deaf, "TX1", ours, plain, true,
			[]string{"The state of this transaction is in " + named + ", as the file tfbraid-TX1.tfstate", "the log did not take its digest", "recover will not take the file", "to delete"},
			[]string{"the state of transaction TX1 is in " + file + ", but the log did not take its digest: not reachable"}, nil},
		// The engine was killed. Its state is not what the apply wrote, and
		// recover with a file looks for nothing: no file is kept, wherever
		// the user said, and recover works from the log and reality. Which
		// resources those are is in the log: an address is no part of a
		// message.
		{"the state of the engine does not say what a creation left", k.options(dir), "TX1", ours, plain, false,
			[]string{"ended without its state saying what it had created at some of the resources listed here", "nothing of that state was kept on disk", "from the log and the real resources"},
			[]string{"the state of the engine does not say what it created at t.b, t.c"}, []string{"t.b", "t.c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.RemoveAll(dir)
			var log strings.Builder
			tt.opt.Log = &log
			fd := tt.opt.notCommitted(ctx, k.key, tt.id, snapshot, tt.ours, written, tt.open, refused)
			if fd.Code != "STATE_NOT_COMMITTED" || !fd.Blocking || !slices.Equal(fd.Addresses, written) ||
				!reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: tt.command}}) {
				t.Errorf("%+v", fd)
			}
			for _, part := range append([]string{"The changes are applied, but the shared state was not written", "in the log of this run", "lease"}, tt.parts...) {
				if !strings.Contains(fd.Message, part) {
					t.Errorf("the message lacks %q: %s", part, fd.Message)
				}
			}
			for _, part := range append([]string{"the shared state was not written: the backend does not answer"}, tt.logged...) {
				if !strings.Contains(log.String(), part) {
					t.Errorf("the log lacks %q: %s", part, log.String())
				}
			}
			for _, part := range []string{"the backend does not answer", filepath.Dir(dir), filepath.Dir(inTheWay), "not reachable", "t.b", "t.c"} {
				if strings.Contains(fd.Message, part) {
					t.Errorf("the message has %q, which is not tfbraid's to say: %s", part, fd.Message)
				}
			}
			if _, err := os.Stat(file); (err == nil) != tt.file {
				t.Errorf("the file is there: %t, want %t", err == nil, tt.file)
			}
			if found, _ := filepath.Glob(filepath.Join(filepath.Dir(inTheWay), "*TX1*")); len(found) != 0 {
				t.Errorf("left beside the file in the way: %v", found)
			}
		})
	}
	// A file whose digest the log did not take is no kept state for recover.
	if _, err := readKept(file, k.key, "TX1", k.events("TX1")); err == nil {
		t.Error("a file without its digest in the log was taken")
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

// keeping returns the options of an apply whose backend refuses the state and
// that keeps its own in dir, and the file that stands for the refusal.
func (f *applyFixture) keeping(head, dir string) (opt ApplyOptions, down string) {
	f.t.Helper()
	opt = f.options(head)
	opt.Engine, down = f.offline()
	opt.KeepState = dir
	return opt, down
}

// keptFile returns the file that the finding of a refused push names, and
// checks that the finding sends recover to it.
func keptFile(t *testing.T, rep report.Report, dir string) string {
	t.Helper()
	if rep.Result != report.NeedsAttention || len(rep.Findings) != 1 || rep.Findings[0].Code != "STATE_NOT_COMMITTED" || rep.Transaction == nil {
		t.Fatalf("%+v %+v", rep, rep.Findings)
	}
	id, fd := rep.Transaction.ID, rep.Findings[0]
	file := filepath.Join(dir, "tfbraid-"+id+".tfstate")
	// With the time from which recover takes it (TestApplyKeepsNoStateWhenThePushIsRefused).
	if len(fd.NextActions) != 1 || !fd.NextActions[0].NotBefore.After(rep.GeneratedAt) {
		t.Fatalf("the next action has no time after the report: %+v", fd.NextActions)
	}
	fd.NextActions[0].NotBefore = time.Time{}
	if !reflect.DeepEqual(fd.NextActions, []report.Action{{Action: "recover", Command: []string{"tfbraid", "recover", id, "-state", file}}}) ||
		!strings.Contains(fd.Message, "as the file "+filepath.Base(file)) || strings.Contains(fd.Message, dir) {
		t.Fatalf("the finding does not name %s in its command, and only there: %+v", file, fd)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	return file
}

// recoverKept runs recover with a kept state, when the lease has run out.
func (f *applyFixture) recoverKept(id, file string) (report.Report, string, error) {
	var log strings.Builder
	rep, err := Recover(ctx, RecoverOptions{
		Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, State: file, Log: &log,
		Now: func() time.Time { return time.Now().Add(10 * time.Minute) },
	})
	return rep, log.String(), err
}

// The backend refuses the state for good, and the user named a place: the
// state of the transaction is kept there and nowhere else, and recover commits
// what the apply wrote from it, as the apply would have (DESIGN.md 13.7).
// Compare TestApplyKeepsNoStateWhenThePushIsRefused and
// TestRecoverAfterARefusedPush, where nothing is kept.
func TestApplyKeepsItsStateWhereTheUserSays(t *testing.T) {
	f := newApplyFixture(t)
	head := f.mixed()
	before := f.state()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir := filepath.Join(t.TempDir(), "kept") // not there yet
	opt, down := f.keeping(head, dir)
	rep := f.apply(opt)
	file := keptFile(t, rep, dir)
	id := rep.Transaction.ID
	if rep.ExitCode() != 4 || rep.Transaction.Status != "APPLIED" || f.status(id) != registry.Applied || f.state() != before {
		t.Errorf("%+v, status %s, state %s", rep, f.status(id), f.state())
	}
	// Exactly one file, for the owner alone, and it is the only copy: the
	// private workspace is gone, and the repository has nothing.
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || !ownerOnly(t, file) || !ownerOnly(t, dir) {
		t.Errorf("in %s: %v, %v", dir, entries, err)
	}
	created := map[string]string{"ok": createdID(t, f.c, id, "terraform_data.ok"), "bad": createdID(t, f.c, id, "terraform_data.bad")}
	if found := holding(t, dir, created["ok"]); len(found) != 1 {
		t.Errorf("the kept state does not have what was created: %v", found)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
	if found := holding(t, f.repo, created["ok"]); len(found) != 0 {
		t.Errorf("state of the transaction is in the repository: %v", found)
	}
	// The log knows the file by keyed digests only.
	if log, err := os.ReadFile(f.db); err != nil || !bytes.Contains(log, []byte("state_kept")) || bytes.Contains(log, []byte("ok1")) {
		t.Errorf("the log has no kept state, or a value of an attribute (%v)", err)
	}

	// Until the lease runs out, the process that applied may still be at work.
	if _, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: f.bin, Coordinator: f.c, TxID: id, State: file}); err == nil || !strings.Contains(err.Error(), "APPLIED") {
		t.Errorf("recovering a transaction with a live lease: %v", err)
	}
	// While the backend refuses, recover cannot commit either. The file stays,
	// and recover is run again.
	_, err := Recover(ctx, RecoverOptions{Dir: f.root, Engine: opt.Engine, Coordinator: f.c, TxID: id, State: file,
		Now: func() time.Time { return time.Now().Add(10 * time.Minute) }})
	if err == nil || !strings.Contains(err.Error(), "commit the state that was kept in "+file) || f.status(id) != registry.Quarantined {
		t.Fatalf("recover without a backend: %v, status %s", err, f.status(id))
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the file after a recover that failed: %v", err)
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	planned := f.recorded(id)
	recovered, log, err := f.recoverKept(id, file)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	// Nothing is left to a retry or to a person: the shared state has what
	// the apply wrote, updates and deletes included, which reading the
	// resources again cannot give for terraform_data. The output is not taken
	// from the file: it waits for land, as after any apply.
	if recovered.Result != report.OK || len(recovered.Findings) != 0 || recovered.Transaction.Status != "COMMITTED" || f.status(id) != registry.Committed {
		t.Fatalf("%+v %+v\n%s", recovered, recovered.Findings, log)
	}
	if got := f.state(); got != "a=a0 b=b0 bad=bad1 d=d1 e=e0 ok=ok1 both=d0+e0" || f.attribute("f", "id") != "" {
		t.Errorf("state: %s, f has ID %q", got, f.attribute("f", "id"))
	}
	for name, want := range created {
		if got := f.attribute(name, "id"); got != want {
			t.Errorf("%s has ID %q, the created object has %q", name, got, want)
		}
	}
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.BeforeDigest != planned[name].BeforeDigest || w.AfterDigest != f.digest(name) || w.AfterDigest != planned[name].AfterDigest {
			t.Errorf("%s after recover: recorded %+v, the state has %q, the apply recorded %+v", name, w, f.digest(name), planned[name])
		}
	}
	// Nothing was read again or imported, and the file is gone with the
	// private workspace.
	if strings.Contains(log, "reading") || strings.Contains(log, "importing") || !strings.Contains(log, "removed the kept state "+file) {
		t.Errorf("log: %s", log)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("in %s after recover: %v, %v", dir, entries, err)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("left in the temporary directory: %v", left)
	}
	// The change is done: it lands, and a plan of the base branch has nothing
	// left to do.
	f.run(f.repo, "git", "merge", "-q", "--no-edit", head)
	f.land(LandOptions{TxID: id})
	if got := f.state(); got != "a=a0 b=b0 bad=bad1 d=d1 e=e0 ok=ok1 both=d1+e0" {
		t.Errorf("state after landing: %s", got)
	}
	f.run(f.root, f.bin, "plan", "-detailed-exitcode")
}

// What recover cannot rebuild without the private state
// (TestRecoverAfterARefusedPushLeavesAReplacementInDoubt): the replacement of
// a resource that has no object outside the state. With the kept state the
// shared state gets the new object, and nothing is in doubt. Only the file of
// the transaction is taken, as the apply wrote it.
func TestRecoverTakesAReplacementFromTheKeptState(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("replaced", map[string]string{"d.tf": "resource \"terraform_data\" \"d\" {\n  input            = \"d0\"\n  triggers_replace = \"again\"\n}\n"})
	old := f.attribute("d", "id")
	dir := t.TempDir()
	opt, down := f.keeping("replaced", dir)
	rep := f.apply(opt)
	file := keptFile(t, rep, dir)
	id := rep.Transaction.ID
	if writes(rep) != "d replace diff" {
		t.Fatalf("%+v", rep.Writes)
	}
	// Another transaction whose state was kept in the same place.
	second, _ := f.keeping("e", dir)
	second.Engine = opt.Engine
	other := f.apply(second)
	otherFile := keptFile(t, other, dir)
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	before := f.state()

	// Refused, with nothing changed: the file of the other transaction, and
	// the right file after someone changed it.
	changed := filepath.Join(t.TempDir(), filepath.Base(file))
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(changed, bytes.Replace(data, []byte(`"again"`), []byte(`"never"`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, wrong := range map[string]string{"of another transaction": otherFile, "changed": changed} {
		_, _, err := f.recoverKept(id, wrong)
		if err == nil || !strings.Contains(err.Error(), "is not the state that the apply of transaction "+id+" kept") {
			t.Errorf("a file %s: %v", name, err)
		}
		// The transaction was not taken over, and waits as it was.
		if tx := f.tx(id); tx.Status != registry.Quarantined || tx.Epoch != 1 || f.state() != before {
			t.Errorf("after the file %s: %+v, state %s", name, tx, f.state())
		}
		if _, err := os.Stat(wrong); err != nil {
			t.Errorf("the refused file: %v", err)
		}
	}
	// A kept state is for recovering.
	for _, opt := range []RecoverOptions{{Show: true}, {Release: true}} {
		opt.Coordinator, opt.TxID, opt.State = f.c, id, file
		if _, err := Recover(ctx, opt); err == nil || !strings.Contains(err.Error(), "neither -show nor -release") {
			t.Errorf("%+v: %v", opt, err)
		}
	}

	recovered, log, err := f.recoverKept(id, file)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if recovered.Result != report.OK || len(recovered.Findings) != 0 || recovered.Transaction.Status != "COMMITTED" || f.status(id) != registry.Committed {
		t.Fatalf("%+v %+v\n%s", recovered, recovered.Findings, log)
	}
	created := createdID(t, f.c, id, "terraform_data.d")
	if got := f.attribute("d", "id"); got != created || created == old {
		t.Errorf("d has ID %q, had %q, and the journal has %q", got, old, created)
	}
	if w := f.recorded(id)["d"]; w.Outcome != "applied" || w.AfterDigest != f.digest("d") {
		t.Errorf("recorded %+v", w)
	}
	// With the file, recover looked at no event of the journal, and does not
	// say that it has settled any (DESIGN.md 13.7, "The last attempt").
	if n := settledMarks(t, f.c, id); n != 0 {
		t.Errorf("the journal says %d times that it is settled, after a recover with the kept state", n)
	}
	// Its file is gone, and the one of the other transaction is not touched:
	// neither the file nor what that transaction wrote.
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the file after recover: %v", err)
	}
	if got := f.state(); !strings.Contains(got, "e=e0") || f.status(other.Transaction.ID) != registry.Quarantined {
		t.Errorf("state %s, the other transaction is %s", got, f.status(other.Transaction.ID))
	}
	// A file that was used cannot be used again: the transaction has ended.
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.recoverKept(id, file); err == nil || !strings.Contains(err.Error(), "COMMITTED") {
		t.Errorf("recover of a committed transaction: %v", err)
	}
	if recovered, log, err := f.recoverKept(other.Transaction.ID, otherFile); err != nil || recovered.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "e=e1") {
		t.Errorf("the other transaction: %+v, %v, state %s\n%s", recovered, err, f.state(), log)
	}
}

// Someone writes one of the resources to the shared state between the apply
// and the recover. The kept state must not replace that: recover stops as a
// commit does, and the file stays for a person.
func TestRecoverWithAKeptStateStopsAtAForeignWrite(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("de", map[string]string{
		"d.tf": `resource "terraform_data" "d" { input = "d1" }`, "e.tf": `resource "terraform_data" "e" { input = "e1" }`,
	})
	dir := t.TempDir()
	opt, down := f.keeping("de", dir)
	rep := f.apply(opt)
	file := keptFile(t, rep, dir)
	id := rep.Transaction.ID
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	f.run(f.root, f.bin, "taint", "terraform_data.d")
	before := f.state()

	failed, log, err := f.recoverKept(id, file)
	if len(failed.Findings) != 1 || failed.Findings[0].Code != "FOREIGN_WRITE" || strings.Join(failed.Findings[0].Addresses, " ") != "terraform_data.d" ||
		strings.Contains(errtext.Public(err), "terraform_data.d") {
		t.Errorf("the report: %+v, %s", failed.Findings, errtext.Public(err))
	}
	if err == nil || !strings.Contains(err.Error(), "commit the state that was kept in "+file+", which stays") ||
		!strings.Contains(err.Error(), "changed by someone else since the snapshot: terraform_data.d") || strings.Contains(err.Error(), "terraform_data.e") {
		t.Fatalf("err = %v\n%s", err, log)
	}
	if got := f.state(); got != before || !strings.Contains(got, "d=d0tainted") || !strings.Contains(got, "e=e0") {
		t.Errorf("the foreign write was overwritten, or half of the file was committed: %s", got)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file after the refusal: %v", err)
	}
	if f.status(id) != registry.Quarantined {
		t.Errorf("the transaction is %s", f.status(id))
	}
	// Run again, it stops again: nothing was learned in between.
	if _, _, err := f.recoverKept(id, file); err == nil || !strings.Contains(err.Error(), "changed by someone else") {
		t.Errorf("again: %v", err)
	}
}

// Recover was run without the file first, and left the replacement to a
// person. What it committed on the way is the transaction's own, recorded in
// its log, and not the write of someone else: the kept state is still taken.
func TestRecoverWithTheKeptStateAfterARecoverWithout(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("pr", map[string]string{"new.tf": twoNew,
		"d.tf": "resource \"terraform_data\" \"d\" {\n  input            = \"d0\"\n  triggers_replace = \"again\"\n}\n"})
	old := f.attribute("d", "id")
	dir := t.TempDir()
	opt, down := f.keeping("pr", dir)
	rep := f.apply(opt)
	file := keptFile(t, rep, dir)
	id := rep.Transaction.ID
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}

	// Without -state recover works as without a file, and says that there is
	// one. The file is not touched.
	doubt, log := f.recoverLogged(id)
	if doubt.Result != report.NeedsAttention || doubt.Findings[0].Code != "IN_DOUBT" || strings.Join(doubt.Findings[0].Addresses, " ") != "terraform_data.d" ||
		f.status(id) != registry.Quarantined || f.attribute("d", "id") != old {
		t.Fatalf("%+v %+v\n%s", doubt, doubt.Findings, log)
	}
	if !strings.Contains(log, "the apply kept its state in a file, tfbraid-"+id+".tfstate") {
		t.Errorf("log: %s", log)
	}
	created := createdID(t, f.c, id, "terraform_data.ok")
	if got := f.attribute("ok", "id"); got != created {
		t.Fatalf("ok was not imported: ID %q, the journal has %q", got, created)
	}
	// What was imported is not what the apply wrote: the import cannot know
	// the input.
	imported := f.digest("ok")
	if strings.Contains(f.state(), "ok=ok1") {
		t.Fatalf("the import gave the whole object, so this test shows nothing: %s", f.state())
	}

	recovered, log, err := f.recoverKept(id, file)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" || f.status(id) != registry.Committed {
		t.Fatalf("%+v %+v\n%s", recovered, recovered.Findings, log)
	}
	if got := f.state(); got != "a=a0 b=b0 bad=bad1 d=d0 e=e0 ok=ok1 both=d0+e0" || f.digest("ok") == imported {
		t.Errorf("state: %s", got)
	}
	if got := f.attribute("d", "id"); got != createdID(t, f.c, id, "terraform_data.d") || got == old {
		t.Errorf("d has ID %q, had %q", got, old)
	}
	for name, w := range f.recorded(id) {
		if w.Outcome != "applied" || w.AfterDigest != f.digest(name) {
			t.Errorf("%s: recorded %+v", name, w)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the file after recover: %v", err)
	}
}

// The retry of a transaction that failed part way finds what the first
// attempt left, and replaces it. When its push is refused, the kept state is
// checked against the snapshot of the retry, not against what was there
// before the transaction.
func TestRecoverWithTheKeptStateOfARetry(t *testing.T) {
	f := newApplyFixture(t)
	f.branch("bad", map[string]string{"bad.tf": strings.Replace(failing, "%d", "3", 1)})
	rep := f.apply(f.options("bad"))
	if rep.Transaction.Status != "PARTIAL" || !strings.Contains(f.state(), "bad=ok1tainted") {
		t.Fatalf("%+v, state %s", rep, f.state())
	}
	id := rep.Transaction.ID
	f.run(f.repo, "git", "checkout", "-q", "bad")
	f.commit(map[string]string{"bad.tf": strings.Replace(failing, "%d", "0", 1)})
	f.run(f.repo, "git", "checkout", "-q", "main")

	dir := t.TempDir()
	opt, down := f.keeping("bad", dir)
	again := f.apply(opt)
	file := keptFile(t, again, dir)
	if again.Transaction.ID != id || !strings.Contains(f.state(), "bad=ok1tainted") {
		t.Fatalf("%+v, state %s", again, f.state())
	}
	if w := f.recorded(id)["bad"]; w.BeforeDigest != "" || w.AfterDigest == f.digest("bad") {
		t.Fatalf("recorded %+v", w)
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	recovered, log, err := f.recoverKept(id, file)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if recovered.Result != report.OK || recovered.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "bad=ok1 ") {
		t.Fatalf("%+v %+v, state %s\n%s", recovered, recovered.Findings, f.state(), log)
	}
	if w := f.recorded(id); w["bad"].Outcome != "applied" || w["bad"].AfterDigest != f.digest("bad") || w["ok"].Outcome != "applied" {
		t.Errorf("recorded %+v", w)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("the file after recover: %v", err)
	}
}

// A rollback is an apply: without a place nothing of its state is kept, and
// with one the file is there for recover.
func TestRollbackKeepsItsStateWhereTheUserSays(t *testing.T) {
	for _, keep := range []bool{false, true} {
		f := newApplyFixture(t)
		d := f.appliedAndLanded("d")
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		dir := filepath.Join(t.TempDir(), "kept")
		opt := f.rollbackOptions(d)
		var down string
		opt.Engine, down = f.offline()
		if keep {
			opt.KeepState = dir
		}
		rep := f.rollback(opt)
		fd := finding(rep, "STATE_NOT_COMMITTED")
		if rep.Result != report.NeedsAttention || rep.Transaction.Status != "APPLIED" || !strings.Contains(f.state(), "d=d1") {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		id := rep.Transaction.ID
		if found, _ := filepath.Glob(filepath.Join(f.root, "tfbraid-*")); len(found) != 0 {
			t.Errorf("state of the rollback beside the root module: %v", found)
		}
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("left in the temporary directory: %v", left)
		}
		if !keep {
			if !strings.Contains(fd.Message, "Nothing of the state of this transaction was kept on disk") ||
				!slices.Equal(fd.NextActions[0].Command, []string{"tfbraid", "recover", id}) {
				t.Errorf("%+v", fd)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("a place that nobody named was made: %v", err)
			}
			continue
		}
		file := keptFile(t, report.Report{Result: rep.Result, Transaction: rep.Transaction, Findings: []report.Finding{fd}}, dir)
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || !ownerOnly(t, file) {
			t.Errorf("in %s: %v, %v", dir, entries, err)
		}
		if err := os.Remove(down); err != nil {
			t.Fatal(err)
		}
		recovered, log, err := f.recoverKept(id, file)
		if err != nil || recovered.Transaction.Status != "COMMITTED" || !strings.Contains(f.state(), "d=d0") {
			t.Fatalf("%+v, %v, state %s\n%s", recovered, err, f.state(), log)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("the file after recover: %v", err)
		}
	}
}

// A private workspace holds the state and the saved plan. One that cannot be
// removed when the command ends is said aloud (DESIGN.md 13.10).
func TestRemoveWorkspace(t *testing.T) {
	var log strings.Builder
	logf := PlanOptions{Log: &log}.logf
	dir := filepath.Join(t.TempDir(), "tfbraid-1")
	if err := os.MkdirAll(filepath.Join(dir, "head"), 0o700); err != nil {
		t.Fatal(err)
	}
	removeWorkspace(dir, logf)
	if _, err := os.Stat(dir); !os.IsNotExist(err) || log.Len() != 0 {
		t.Errorf("after removing: %v, log %q", err, log.String())
	}
	// No file system removes a path with a zero byte in it.
	removeWorkspace("tfbraid-\x00", logf)
	if got := log.String(); !strings.Contains(got, "warning: the private workspace") || !strings.Contains(got, "could not be removed") {
		t.Errorf("log: %q", got)
	}
}

// A state is kept where the user said, and a place in the work tree is a
// place in the checkout of the change: no link of the checkout may lead to
// it. Outside the work tree the place is the user's own.
func TestKeepStatePlace(t *testing.T) {
	repo := gitRepo(t, `mkdir -p env/prod real; echo x > env/prod/main.tf; git add -A; git commit -q -m base`)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(repo, "env", "prod")
	for name, target := range map[string]string{
		filepath.Join(root, "out"):          outside,                     // a link of the checkout that leaves it
		filepath.Join(root, "in"):           filepath.Join(repo, "real"), // one that stays in it
		filepath.Join(root, "nowhere"):      filepath.Join(outside, "missing"),
		filepath.Join(repo, "envs"):         "env",
		filepath.Join(outside, "to-tree"):   root, // a link of the user's, into the work tree
		filepath.Join(outside, "elsewhere"): outside,
	} {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	for _, keep := range []string{
		filepath.Join(root, "out"), filepath.Join(root, "out", "kept"), filepath.Join(root, "in"), filepath.Join(root, "in", "deeper", "kept"),
		filepath.Join(root, "nowhere"), filepath.Join(repo, "envs", "prod", "kept"), filepath.Join(outside, "to-tree", "out", "kept"),
	} {
		// The link is the file of the refusal, as the repository has it, and
		// where it points is for the log.
		var feature unsupported
		_, err := keepStatePlace(ctx, root, keep)
		if !errors.As(err, &feature) || !strings.Contains(feature.what, "a symbolic link in the work tree") ||
			!slices.Contains([]string{"env/prod/out", "env/prod/in", "env/prod/nowhere", "envs"}, feature.file) ||
			!strings.Contains(feature.detail, "the link points to ") || strings.Contains(feature.finding().Message, outside) {
			t.Errorf("%s: %+v, %v", keep, feature, err)
		}
	}
	for keep, want := range map[string]keepPlace{
		filepath.Join(root, "kept"):               {tree: repo, rel: filepath.Join("env", "prod", "kept")},
		filepath.Join(root, "kept", "deeper"):     {tree: repo, rel: filepath.Join("env", "prod", "kept", "deeper")},
		root:                                      {tree: repo, rel: filepath.Join("env", "prod")},
		filepath.Join(repo, "real"):               {tree: repo, rel: "real"},
		filepath.Join(outside, "to-tree", "kept"): {tree: repo, rel: filepath.Join("env", "prod", "kept")},
		outside:                               {},
		filepath.Join(outside, "new", "kept"): {},
		filepath.Join(outside, "elsewhere", "kept"):    {},
		filepath.Join(outside, "elsewhere", "to-tree"): {tree: repo, rel: filepath.Join("env", "prod")},
	} {
		want.dir = keep
		if got, err := keepStatePlace(ctx, root, keep); err != nil || got != want {
			t.Errorf("%s: %+v, %v, want %+v", keep, got, err, want)
		}
	}
	// Without a repository there is no checkout to guard against.
	plain := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(plain, "link")); err != nil {
		t.Fatal(err)
	}
	if got, err := keepStatePlace(ctx, plain, filepath.Join(plain, "link", "kept")); err != nil || got.tree != "" {
		t.Errorf("outside a repository: %+v, %v", got, err)
	}
}

// The file of a kept state is written into the directory that was checked,
// and nowhere else: a link that appears on the way after the check, as code
// of the change can make one while it is applied, is not followed, and a link
// under the name of the file is replaced.
func TestKeepStateFollowsNoLink(t *testing.T) {
	k := newKeeper(t, "TX1")
	snapshot, ours := tfstate(5, "a=a0"), tfstate(6, "a=secret")
	repo := gitRepo(t, `echo x > main.tf; git add -A; git commit -q -m base`)
	outside := t.TempDir()
	leaked := func() []string {
		t.Helper()
		var found []string
		filepath.WalkDir(outside, func(path string, d os.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if data, _ := os.ReadFile(path); bytes.Contains(data, []byte("secret")) || len(data) == 0 {
					found = append(found, path)
				}
			}
			return nil
		})
		return found
	}
	// A link in place of the directory.
	if err := os.Symlink(outside, filepath.Join(repo, "kept")); err != nil {
		t.Fatal(err)
	}
	opt := k.options(filepath.Join(repo, "kept"))
	opt.Dir = repo
	if file, err := opt.keepState(ctx, k.key, "TX1", snapshot, ours, []string{"t.a"}); err == nil || file != "" || len(leaked()) != 0 {
		t.Errorf("through a link of the work tree: %q, %v; outside: %v", file, err, leaked())
	}
	// A link under the name of the file is replaced by the file.
	if err := os.Remove(filepath.Join(repo, "kept")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "target")
	if err := os.Symlink(target, filepath.Join(repo, "kept", "tfbraid-TX1.tfstate")); err != nil {
		t.Fatal(err)
	}
	file, err := opt.keepState(ctx, k.key, "TX1", snapshot, ours, []string{"t.a"})
	if err != nil || file != filepath.Join(repo, "kept", "tfbraid-TX1.tfstate") || !ownerOnly(t, file) || len(leaked()) != 0 {
		t.Errorf("over a link: %q, %v; outside: %v", file, err, leaked())
	}
	if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() {
		t.Errorf("the kept state: %v, %v", info, err)
	}
	if left, _ := os.ReadDir(filepath.Join(repo, "kept")); len(left) != 1 {
		t.Errorf("left beside the file: %v", left)
	}
}

// The reported case, with an engine: the job has the commit of the change
// checked out, as its workflow does, the state is to be kept in a directory
// of the root module, and the commit has a link of that name. The apply ends
// before it plans, and nothing is written where the link points.
func TestApplyRefusesToKeepStateBehindALinkOfTheChange(t *testing.T) {
	f := newApplyFixture(t)
	outside := t.TempDir()
	f.onBranch("leak", func(dir string) {
		if err := os.Symlink(outside, filepath.Join(dir, "kept")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "d.tf"), []byte(`resource "terraform_data" "d" { input = "secret-d1" }`), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	before := f.state()
	f.run(f.repo, "git", "checkout", "-q", "--detach", "leak")
	opt, _ := f.keeping(f.sha("leak"), filepath.Join(f.root, "kept"))
	var log strings.Builder
	opt.Log = &log
	// It is refused like any content of a commit that tfbraid cannot work
	// with: the finding has the link as a key, and the log says where the
	// link points.
	refusedForTheLink := func(command string, rep report.Report, err error) {
		t.Helper()
		if err != nil || rep.Result != report.Unsupported || rep.Command != command || len(rep.Findings) != 1 || rep.Findings[0].Code != "UNSUPPORTED" ||
			len(rep.Findings[0].Keys) != 1 || rep.Findings[0].Keys[0].Key != "cfg:file:kept" || strings.Contains(rep.Findings[0].Message, outside) {
			t.Errorf("%s: %+v, %v", command, rep, err)
		}
	}
	rep, err := Apply(ctx, opt)
	refusedForTheLink("apply", rep, err)
	if strings.Contains(log.String(), "planning") || !strings.Contains(log.String(), "the link points to "+strconv.Quote(outside)) {
		t.Errorf("the log of an apply that must not plan, and says where the link points:\n%s", log.String())
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("written where the link of the commit points: %v", left)
	}
	if got := f.state(); got != before {
		t.Errorf("the state changed from [%s] to [%s]", before, got)
	}
	if reg, _, err := f.c.Load(ctx); err != nil || len(reg.Txs) != 0 {
		t.Errorf("transactions: %+v, %v", reg.Txs, err)
	}
	// A rollback takes the same option, and asks the same.
	f.run(f.repo, "git", "checkout", "-q", "main")
	id := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "checkout", "-q", "--detach", "leak")
	undo := f.rollbackOptions(id)
	undo.KeepState = filepath.Join(f.root, "kept")
	rep, err = Rollback(ctx, undo)
	refusedForTheLink("rollback", rep, err)
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("written where the link of the commit points: %v", left)
	}
	// And so does a reconcile that applies the base branch, before it reads
	// the coordinator or plans. One that applies nothing keeps nothing, and
	// asks nothing of the place.
	log.Reset()
	repair := ReconcileOptions{Dir: f.root, Base: "main", Engine: f.bin, Coordinator: f.c, Apply: true, AutoApprove: true, KeepState: filepath.Join(f.root, "kept"), Log: &log}
	rep, err = Reconcile(ctx, repair)
	refusedForTheLink("reconcile", rep, err)
	if strings.Contains(log.String(), "planning") || len(f.verifications()) != 0 {
		t.Errorf("a reconcile that must not plan:\n%s", log.String())
	}
	repair.Apply, repair.AutoApprove, repair.DryRun = false, false, true
	if rep, err := Reconcile(ctx, repair); err != nil || rep.Result == report.Unsupported {
		t.Errorf("a reconcile that applies nothing: %+v, %v", rep, err)
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("written where the link of the commit points: %v", left)
	}
}

// The repair of a reconcile is an apply: where its changes are made and the
// backend refuses the state, it loses what an apply loses, and keeps its
// state where the user says, for "recover -state".
func TestReconcileApplyKeepsItsStateWhereTheUserSays(t *testing.T) {
	for _, keep := range []bool{false, true} {
		f := newApplyFixture(t)
		f.commit(map[string]string{"n.tf": resourceN}) // on the base branch, and not applied
		before := f.raw()
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		dir := filepath.Join(t.TempDir(), "kept") // not there yet
		engine, down := f.offline()
		opt := ReconcileOptions{Engine: engine, Apply: true, AutoApprove: true, Actor: registry.Actor{Kind: "human", Name: "ops"}}
		if keep {
			opt.KeepState = dir
		}
		rep := f.reconcile(opt)
		fd := finding(rep, "STATE_NOT_COMMITTED")
		if rep.Result != report.NeedsAttention || rep.ExitCode() != 4 || rep.Transaction == nil || rep.Transaction.Status != "APPLIED" || rep.Transaction.Kind != "repair" ||
			!fd.Blocking || !slices.Equal(fd.Addresses, []string{"terraform_data.n"}) || f.raw() != before {
			t.Fatalf("%+v %+v", rep, rep.Findings)
		}
		// The repair is not landed: it holds what it wrote until recover.
		id := rep.Transaction.ID
		if f.status(id) != registry.Applied {
			t.Errorf("the repair is %s", f.status(id))
		}
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("left in the temporary directory: %v", left)
		}
		if found, _ := filepath.Glob(filepath.Join(f.root, "tfbraid-*")); len(found) != 0 {
			t.Errorf("state of the repair beside the root module: %v", found)
		}
		created := createdID(t, f.c, id, "terraform_data.n")
		if !keep {
			if !strings.Contains(fd.Message, "Nothing of the state of this transaction was kept on disk") ||
				!slices.Equal(fd.NextActions[0].Command, []string{"tfbraid", "recover", id}) {
				t.Errorf("%+v", fd)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("a place that nobody named was made: %v", err)
			}
			continue
		}
		file := keptFile(t, report.Report{Result: rep.Result, Transaction: rep.Transaction, Findings: []report.Finding{fd}}, dir)
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || !ownerOnly(t, file) || !ownerOnly(t, dir) {
			t.Errorf("in %s: %v, %v", dir, entries, err)
		}
		if found := holding(t, dir, created); created == "" || len(found) != 1 {
			t.Errorf("the kept state does not have what was created: %v", found)
		}
		if found := holding(t, f.repo, created); len(found) != 0 {
			t.Errorf("state of the repair is in the repository: %v", found)
		}
		// A run that applies nothing keeps nothing, whatever place it is given.
		other := filepath.Join(t.TempDir(), "other")
		f.reconcile(ReconcileOptions{Engine: f.bin, DryRun: true, KeepState: other})
		if _, err := os.Stat(other); !os.IsNotExist(err) {
			t.Errorf("a run without -apply made the place: %v", err)
		}

		// The backend works again: recover takes the file, and the object
		// that the repair created is the one in the state.
		if err := os.Remove(down); err != nil {
			t.Fatal(err)
		}
		recovered, log, err := f.recoverKept(id, file)
		if err != nil || recovered.Transaction.Status != "COMMITTED" || f.attribute("n", "id") != created {
			t.Fatalf("%+v, %v\n%s", recovered, err, log)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("the file after recover: %v", err)
		}
		// It lands like any repair, and nothing differs any more.
		if landed := f.land(LandOptions{TxID: id}); landed.Transaction.Status != "LANDED" {
			t.Errorf("%+v", landed)
		}
		if again := f.reconcile(ReconcileOptions{Engine: f.bin}); again.Result != report.OK || again.Reconciliation.ConfigDifferences != 0 {
			t.Errorf("after the recovery: %+v %+v", again, again.Findings)
		}
		f.run(f.root, f.bin, "plan", "-detailed-exitcode")
	}
}

// Between the check of the place and the moment a state is kept, code of the
// change has run. A directory on the way that is a link by then leads
// nowhere: the place is opened from the work tree, through a handle that
// cannot leave it, and nothing is made where the link points.
func TestKeepPlaceIsOpenedInsideTheWorkTree(t *testing.T) {
	repo := gitRepo(t, `echo x > main.tf; git add -A; git commit -q -m base`)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	place, err := keepStatePlace(ctx, repo, filepath.Join(repo, "a", "kept"))
	if err != nil || place.tree != repo || place.rel != filepath.Join("a", "kept") {
		t.Fatalf("%+v, %v", place, err)
	}
	// What the change does while it is applied.
	if err := os.Symlink(outside, filepath.Join(repo, "a")); err != nil {
		t.Fatal(err)
	}
	dir, err := place.open()
	if err == nil {
		dir.Close()
		t.Errorf("the place was opened through a link")
	}
	if made, _ := os.ReadDir(outside); len(made) != 0 {
		t.Errorf("a directory was made where the link points: %v", made)
	}
	// Without the link it is made in the work tree, for its owner only.
	if err := os.Remove(filepath.Join(repo, "a")); err != nil {
		t.Fatal(err)
	}
	dir, err = place.open()
	if err != nil {
		t.Fatal(err)
	}
	dir.Close()
	if info, err := os.Lstat(filepath.Join(repo, "a", "kept")); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("the directory: %v, %v", info, err)
	}
}
