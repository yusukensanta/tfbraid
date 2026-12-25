//go:build unix

package tx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// The engines have no built-in resource with a real object behind it: what
// terraform_data reads back is its state, so no plan ever reports that one was
// changed outside. The tests of DESIGN.md 13.1 step 5 therefore run the real
// engine behind a program that stands in for a provider and its objects. It is
// this test binary, started through a script with realityEnv set.
//
// The program passes every command on to the engine. Around a command that
// reads real objects it does what a provider with such objects makes the
// engine do:
//   - plan -refresh=true: the plan is made from the real values and lists the
//     objects that differ from the state as resource_drift, each with the
//     object as the state had it and as it was read. The state file is as
//     before afterwards.
//   - apply -refresh-only: the real values are written to the state.
//
// Which objects a command reads is the engine's own answer: those that its
// output reports as refreshed.
const realityEnv = "TFBRAID_TEST_REALITY"

type reality struct {
	Engine string `json:"engine"` // the real binary
	// Objects are the real objects that differ from what was applied: address,
	// attribute, value. The addresses are those of root resources.
	Objects map[string]map[string]string `json:"objects"`
	// Moving are the objects that someone keeps changing: every read finds
	// the value with another number after it.
	Moving []string `json:"moving"`
	// Empty are attributes that the provider reads as an empty collection
	// where the state has null, by address: what a provider on the plugin SDK
	// v2 does with tags that were never set. Nobody changed such an object.
	// A null that the state has with a type, as typedNull writes it, is read
	// as an empty collection of that type, which is what such a provider
	// does. A null without a type, as the engine writes it for the built-in
	// resource, is read as an empty object: the state then has another shape
	// there, value and type where it had plain null.
	Empty map[string][]string `json:"empty"`
	// Later are the values that attributes have from the read numbered From
	// on, by address: someone changes the objects outside between two reads.
	// A read is a command that reads the real objects, counted from 1.
	Later map[string]map[string]any `json:"later"`
	From  int                       `json:"from"`
	// Log gets a line for each command, "directory<TAB>arguments", and one
	// for each plan that reports objects as changed, "drift<TAB>addresses".
	Log string `json:"log"`
}

func init() {
	if file := os.Getenv(realityEnv); file != "" {
		code, err := driftingEngine(file, os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "engine with real objects:", err)
			code = 1
		}
		os.Exit(code)
	}
}

func driftingEngine(file string, args []string) (int, error) {
	var r reality
	if data, err := os.ReadFile(file); err != nil {
		return 0, err
	} else if err := json.Unmarshal(data, &r); err != nil {
		return 0, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return 0, err
	}
	note := func(what, detail string) error {
		f, err := os.OpenFile(r.Log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintf(f, "%s\t%s\n", what, detail)
		return err
	}
	if err := note(wd, strings.Join(args, " ")); err != nil {
		return 0, err
	}
	run := func() ([]byte, int, error) {
		cmd := exec.Command(r.Engine, args...)
		cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
		out, err := cmd.Output()
		if exit, ok := err.(*exec.ExitError); ok {
			return out, exit.ExitCode(), nil
		}
		return out, 0, err
	}
	out, code, err := run()
	if err != nil || code != 0 || len(args) == 0 {
		os.Stdout.Write(out)
		return code, err
	}
	stateFile := statePath(wd, cmpOr(os.Getenv("TF_WORKSPACE"), "default"))
	switch {
	case args[0] == "plan" && slices.Contains(args, "-refresh=true"):
		planFile := ""
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "-out="); ok {
				planFile = v
			}
		}
		os.Remove(planFile + ".drift")
		var before, real []byte
		var differ []string
		var drift []map[string]any
		if before, real, differ, drift, err = r.read(file, stateFile, out); err != nil || len(differ) == 0 {
			break
		}
		// Plan again, from what the objects are.
		if err = os.WriteFile(stateFile, real, 0o600); err != nil {
			break
		}
		out, code, err = run()
		if restoreErr := os.WriteFile(stateFile, before, 0o600); err == nil {
			err = restoreErr
		}
		if err == nil {
			err = os.WriteFile(planFile+".drift", must(json.Marshal(drift)), 0o600)
		}
		if err == nil {
			err = note("drift", strings.Join(differ, " "))
		}
	case args[0] == "apply" && slices.Contains(args, "-refresh-only"):
		var real []byte
		var differ []string
		if _, real, differ, _, err = r.read(file, stateFile, out); err == nil && len(differ) > 0 {
			err = os.WriteFile(stateFile, real, 0o600)
		}
	case args[0] == "show":
		drift, readErr := os.ReadFile(args[len(args)-1] + ".drift")
		if readErr != nil {
			break // a plan that found every object as the state has it
		}
		var plan map[string]json.RawMessage
		if err = json.Unmarshal(out, &plan); err != nil {
			break
		}
		plan["resource_drift"] = drift
		out, err = json.Marshal(plan)
	}
	if err != nil {
		return 0, err
	}
	os.Stdout.Write(out)
	return code, nil
}

// read reads the real objects that the engine has read, which its output
// names. It returns the state as it is, the state with the values of the real
// objects, the addresses at which the two differ, and for each of them the
// entry that a plan has in resource_drift.
func (r reality) read(file, stateFile string, output []byte) (before, real []byte, differ []string, drift []map[string]any, err error) {
	var scope []string
	for _, line := range bytes.Split(output, []byte("\n")) {
		var m struct {
			Type string
			Hook struct{ Resource struct{ Addr string } }
		}
		if json.Unmarshal(line, &m) == nil && m.Type == "refresh_start" {
			scope = append(scope, m.Hook.Resource.Addr)
		}
	}
	if before, err = os.ReadFile(stateFile); errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, nil, nil // nothing was applied yet, so there is no object
	} else if err != nil {
		return nil, nil, nil, nil, err
	}
	var state map[string]any
	decoder := json.NewDecoder(bytes.NewReader(before))
	decoder.UseNumber()
	if err := decoder.Decode(&state); err != nil {
		return nil, nil, nil, nil, err
	}
	// plain returns the attributes of an object as a plan writes them. The
	// state has those of any type as an object of value and type.
	plain := func(attributes map[string]any) map[string]any {
		out := map[string]any{}
		for name, value := range attributes {
			if typed, ok := value.(map[string]any); ok {
				value = typed["value"]
			}
			out[name] = value
		}
		return out
	}
	// Count the reads in a file: every command is a new process.
	var reads int
	if r.Later != nil {
		data, _ := os.ReadFile(file + ".reads")
		fmt.Sscan(string(data), &reads)
		reads++
		if err := os.WriteFile(file+".reads", []byte(fmt.Sprint(reads)), 0o600); err != nil {
			return nil, nil, nil, nil, err
		}
	}
	resources, _ := state["resources"].([]any)
	for _, address := range slices.Sorted(slices.Values(scope)) {
		object, empty := r.Objects[address], r.Empty[address]
		var later map[string]any
		if reads >= r.From {
			later = r.Later[address]
		}
		if object == nil && empty == nil && later == nil {
			continue
		}
		suffix := ""
		if slices.Contains(r.Moving, address) {
			// Count the reads in a file: every command is a new process.
			var n int
			counter := file + "." + address
			data, _ := os.ReadFile(counter)
			fmt.Sscan(string(data), &n)
			n++
			if err := os.WriteFile(counter, []byte(fmt.Sprint(n)), 0o600); err != nil {
				return nil, nil, nil, nil, err
			}
			suffix = fmt.Sprintf("-%d", n)
		}
		for _, res := range resources {
			res := res.(map[string]any)
			if res["mode"] != "managed" || res["module"] != nil || fmt.Sprintf("%s.%s", res["type"], res["name"]) != address {
				continue
			}
			attributes := res["instances"].([]any)[0].(map[string]any)["attributes"].(map[string]any)
			was, differs := plain(attributes), false
			for name, value := range object {
				// input and output have any type, so the state has each as
				// an object of value and type.
				if typed := attributes[name].(map[string]any); typed["value"] != value+suffix {
					typed["value"] = value + suffix
					differs = true
				}
			}
			for _, name := range empty {
				if _, changed := later[name]; changed {
					continue // it is what someone made of it
				}
				if typed, ok := attributes[name].(map[string]any); ok && typed["value"] == nil {
					typed["value"] = map[string]any{}
					differs = true
				} else if attributes[name] == nil {
					attributes[name] = map[string]any{"value": map[string]any{}, "type": []any{"object", map[string]any{}}}
					differs = true
				}
			}
			for name, value := range later {
				if typed := attributes[name].(map[string]any); !reflect.DeepEqual(typed["value"], value) {
					typed["value"] = value
					differs = true
				}
			}
			if differs {
				differ = append(differ, address)
				drift = append(drift, map[string]any{
					"address": address, "mode": "managed", "type": res["type"], "name": res["name"],
					"change": map[string]any{
						"actions": []string{"update"}, "before": was, "after": plain(attributes),
						"after_unknown": map[string]any{}, "before_sensitive": map[string]any{}, "after_sensitive": map[string]any{},
					},
				})
			}
		}
	}
	real, err = json.MarshalIndent(state, "", "  ")
	return before, real, differ, drift, err
}

// outside makes the commands of f run against real objects that were changed
// outside tfbraid. It returns a function that reads what the engine was asked
// to do since the last call: plans without refresh, plans with refresh, and
// refreshes of the state, and where the engine wrote ("" for nowhere but in
// private workspaces).
func (f *fixture) outside(objects map[string]map[string]string, moving ...string) (commands func() string) {
	f.t.Helper()
	return f.provider(reality{Objects: objects, Moving: moving})
}

// provider makes the commands of f run against the real objects of r, with
// the engine and the log of the fixture. It returns what outside returns.
func (f *fixture) provider(r reality) (commands func() string) {
	f.t.Helper()
	dir := f.t.TempDir()
	r.Engine, r.Log = engineBinary(f.t), filepath.Join(dir, "log")
	file := filepath.Join(dir, "reality.json")
	if err := os.WriteFile(file, must(json.Marshal(r)), 0o600); err != nil {
		f.t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		f.t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\n%s='%s' exec '%s' \"$@\"\n", realityEnv, file, self)
	f.bin = filepath.Join(dir, "engine")
	if err := os.WriteFile(f.bin, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return func() string {
		f.t.Helper()
		data, err := os.ReadFile(r.Log)
		if err != nil {
			f.t.Fatal(err)
		}
		if err := os.Remove(r.Log); err != nil {
			f.t.Fatal(err)
		}
		var plans, final, refreshes int
		var drift, shared []string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			where, what, _ := strings.Cut(line, "\t")
			switch command, _, _ := strings.Cut(what, " "); {
			case where == "drift":
				drift = append(drift, strings.ReplaceAll(what, "terraform_data.", ""))
			case command == "plan" && strings.Contains(what, "-refresh=true"):
				final++
			case command == "plan":
				plans++
			case command == "apply" && strings.Contains(what, "-refresh-only"):
				refreshes++
			}
			if where == f.root && slices.Contains([]string{"plan", "apply", "import", "refresh"}, strings.Fields(what)[0]) {
				shared = append(shared, what)
			}
		}
		out := fmt.Sprintf("%d plans, %d with refresh, %d refreshes; changed: %s", plans, final, refreshes, strings.Join(drift, ", "))
		if len(shared) > 0 {
			out += "; in the shared directory: " + strings.Join(shared, ", ")
		}
		return out
	}
}

// sharedState returns the file of the shared state, which the local backend
// of the fixture keeps in the root module.
func (f *fixture) sharedState() []byte {
	f.t.Helper()
	data, err := os.ReadFile(statePath(f.root, cmpOr(f.workspace, "default")))
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

// inputs returns "name=input" of the resources in a state.
func inputs(t *testing.T, state []byte) string {
	t.Helper()
	var st struct {
		Resources []struct {
			Name      string
			Instances []struct {
				Attributes struct{ Input struct{ Value string } }
			}
		}
	}
	if err := json.Unmarshal(state, &st); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range st.Resources {
		out = append(out, r.Name+"="+r.Instances[0].Attributes.Input.Value)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// reads is a configuration in which t and r read the output of a. As long as
// a is what the state says, r does not depend on the local.
func reads() map[string]string {
	return map[string]string{
		"a.tf": `resource "terraform_data" "a" { input = "a0" }`,
		"l.tf": `locals { l = "v0" }`,
		"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.a.output}-${local.l}" }`,
		"r.tf": `resource "terraform_data" "r" { input = terraform_data.a.output == "a0" ? "same" : local.l }`,
		"u.tf": `resource "terraform_data" "u" { input = "u0" }`,
	}
}

// DESIGN.md 13.1 step 5. The change sets a local that t reads. From the state
// alone, that is all: r reads the local only if a is not what the state says.
// The real a was changed outside, so r changes with the local, too. The plans
// without refresh cannot know, and the plan with refresh is limited to t.
func TestPlanAgainWhenARefreshChangesWhatWasRead(t *testing.T) {
	f := newFixture(t, ".", "", reads())
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	before := f.sharedState()

	commands := f.outside(nil)
	rep := f.plan("change", nil)
	if got := writes(rep); got != "t update diff" || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Fatalf("with the real objects as the state has them: writes %q, %+v", got, rep)
	}
	if got, want := commands(), "2 plans, 1 with refresh, 0 refreshes; changed: "; got != want {
		t.Errorf("with the real objects as the state has them: %s, want %s", got, want)
	}

	commands = f.outside(map[string]map[string]string{"terraform_data.a": {"output": "moved"}})
	rep = f.plan("change", nil)
	if got := writes(rep); got != "r update diff, t update diff" {
		t.Errorf("writes %q: the write of r, which reads the changed value, is missing", got)
	}
	if !has(rep, "w", "addr:terraform_data.r") || !has(rep, "w", "addr:terraform_data.t") || !has(rep, "r", "addr:terraform_data.a#output") {
		t.Errorf("footprint: %+v", rep.Footprint)
	}
	// In line after one repeat: a note, and nothing that looks blocked.
	want := report.Finding{
		Code: "DRIFT_IN_RANGE", Addresses: []string{"terraform_data.a"}, Message: "?",
	}
	if rep.Result != report.OK || rep.ExitCode() != 0 || len(rep.Findings) != 1 {
		t.Fatalf("%+v", rep)
	}
	want.Message = rep.Findings[0].Message
	if got := must(json.Marshal(rep.Findings[0])); want.Message == "" || string(got) != string(must(json.Marshal(want))) {
		t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
	}
	if strings.Contains(string(must(json.Marshal(rep))), "moved") {
		t.Errorf("the report has a value of a resource: %s", must(json.Marshal(rep)))
	}
	// The first plan with refresh finds a changed; the state is refreshed
	// once, and the second finds nothing new.
	if got, want := commands(), "4 plans, 2 with refresh, 1 refreshes; changed: a"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}

	// The apply plans the same way, and commits from the refreshed private
	// state what it wrote. What it only read stays as the shared state had
	// it: that is for reconciliation.
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	planned := f.plan("change", c)
	applied, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: planned.HeadSHA, Engine: f.bin, Coordinator: c, PRRef: "o/r#change"},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, Digest: planned.Transaction.PlanDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if applied.Result != report.OK || applied.Transaction.Status != "COMMITTED" || writes(applied) != "r update diff, t update diff" {
		t.Fatalf("apply: %+v", applied)
	}
	if got, want := inputs(t, f.sharedState()), "a=a0 r=v1 t=moved-v1 u=u0"; got != want {
		t.Errorf("shared state: %s, want %s", got, want)
	}
	// The commit took the shared state as it was for its own: the private
	// state that was refreshed has another serial, and that must not matter.
	var st, was struct {
		Lineage string
		Serial  int64
	}
	if json.Unmarshal(f.sharedState(), &st) != nil || json.Unmarshal(before, &was) != nil || st.Lineage != was.Lineage || st.Serial <= was.Serial {
		t.Errorf("shared state: lineage %s serial %d, was %s %d", st.Lineage, st.Serial, was.Lineage, was.Serial)
	}
	if got := commands(); strings.Contains(got, "shared directory") {
		t.Errorf("the engine wrote in the shared directory: %s", got)
	}
}

// An object that the refresh reaches, because a target depends on it through
// another resource, but whose values the plan did not use: no repeat, and no
// finding. Reconciliation deals with it (DESIGN.md 13.9).
func TestPlanLeavesDriftThatNothingReads(t *testing.T) {
	f := newFixture(t, ".", "", map[string]string{
		"a.tf": `resource "terraform_data" "a" { input = "a0" }`,
		"b.tf": `resource "terraform_data" "b" { input = terraform_data.a.id }`,
		"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.b.output}-t0" }`,
	})
	f.branch("change", map[string]string{"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.b.output}-t1" }`})
	before := f.sharedState()
	commands := f.outside(map[string]map[string]string{"terraform_data.a": {"output": "moved"}})
	rep := f.plan("change", nil)
	if got := writes(rep); got != "t update diff" || rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("writes %q, %+v", got, rep)
	}
	if has(rep, "r", "addr:terraform_data.a") || has(rep, "r", "addr:terraform_data.a#output") {
		t.Errorf("the test assumes that the footprint does not name a: %+v", rep.Footprint)
	}
	// The engine did report a as changed, and that was all.
	if got, want := commands(), "2 plans, 1 with refresh, 0 refreshes; changed: a"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}
}

// Someone keeps changing an object that the plan reads. After three rounds
// the plan is still not in line with the real objects, and it is refused.
func TestPlanStopsWhenRealObjectsKeepChanging(t *testing.T) {
	f := newFixture(t, ".", "", reads())
	f.branch("change", map[string]string{"l.tf": `locals { l = "v1" }`})
	before := f.sharedState()
	commands := f.outside(map[string]map[string]string{"terraform_data.a": {"output": "moved"}}, "terraform_data.a")
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	check := func(rep report.Report) {
		t.Helper()
		if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 || rep.Transaction != nil || len(rep.Writes) != 0 {
			t.Fatalf("%+v", rep)
		}
		finding := rep.Findings[0]
		want := report.Finding{
			Code: "DRIFT_IN_RANGE", Blocking: true, Message: finding.Message,
			Addresses: []string{"terraform_data.a"}, NextActions: []report.Action{{Action: "retry"}},
		}
		if got := must(json.Marshal(finding)); finding.Message == "" || string(got) != string(must(json.Marshal(want))) {
			t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
		}
		// Three rounds: each time the plan with refresh finds a changed
		// again. No fourth round, and no refresh after the last.
		if got, want := commands(), "6 plans, 3 with refresh, 2 refreshes; changed: a, a, a"; got != want {
			t.Errorf("%s, want %s", got, want)
		}
		if !bytes.Equal(f.sharedState(), before) {
			t.Error("the shared state changed")
		}
	}
	check(f.plan("change", c))
	rep, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: c, PRRef: "o/r#change"},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	check(rep)
	if reg, _, err := c.Load(ctx); err != nil || len(reg.Txs) != 0 || len(reg.Tickets) != 0 {
		t.Errorf("a plan that was refused reserved something: %+v, %v", reg, err)
	}
}

// An object whose configured value was changed outside: the plan with refresh
// has the write that brings it back, and after the repeat the base plan has it,
// too. It is still shown as drift, and the apply brings the object back. The
// root module is in a subdirectory and the workspace is not the default one,
// so the private state is in another place.
func TestPlanAgainBringsBackWhatWasChangedOutside(t *testing.T) {
	f := newFixture(t, "env/prod", "prod", map[string]string{
		"env/prod/a.tf": `resource "terraform_data" "a" { input = "a0" }`,
		"env/prod/t.tf": `resource "terraform_data" "t" { input = "${terraform_data.a.output}-t0" }`,
	})
	f.branch("change", map[string]string{"env/prod/t.tf": `resource "terraform_data" "t" { input = "${terraform_data.a.output}-t1" }`})
	before := f.sharedState()
	commands := f.outside(map[string]map[string]string{"terraform_data.a": {"input": "other", "output": "other"}})
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rep := f.plan("change", c)
	if got := writes(rep); got != "a update drift, t update diff" || rep.Result != report.OK {
		t.Fatalf("writes %q, %+v", got, rep)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "DRIFT_IN_RANGE" || rep.Findings[0].Blocking ||
		!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.a"}) {
		t.Errorf("findings: %+v", rep.Findings)
	}
	if got, want := commands(), "4 plans, 2 with refresh, 1 refreshes; changed: a"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	if !bytes.Equal(f.sharedState(), before) {
		t.Error("the plan changed the shared state")
	}
	applied, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: rep.HeadSHA, Engine: f.bin, Coordinator: c, PRRef: "o/r#change"},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, Digest: rep.Transaction.PlanDigest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if applied.Result != report.OK || applied.Transaction.Status != "COMMITTED" {
		t.Fatalf("apply: %+v", applied)
	}
	if got, want := inputs(t, f.sharedState()), "a=a0 t=a0-t1"; got != want {
		t.Errorf("shared state: %s, want %s", got, want)
	}
}

// Planning read a again and wrote what it found to the private state. The
// apply then fails before it reaches a. The record must say that the write of
// a was not started: that the private state differs from the snapshot is what
// planning did, not the apply.
func TestApplyAfterARepeatRecordsWhatItDidNotStart(t *testing.T) {
	f := newFixture(t, ".", "", map[string]string{
		"a.tf": `resource "terraform_data" "a" { input = "a0" }`,
		"t.tf": `resource "terraform_data" "t" { input = "${terraform_data.a.output}-t0" }`,
	})
	f.branch("change", map[string]string{
		"bad.tf": "resource \"terraform_data\" \"bad\" {\n  provisioner \"local-exec\" {\n    command = \"exit 1\"\n  }\n}",
		"a.tf":   "resource \"terraform_data\" \"a\" {\n  input      = \"a0\"\n  depends_on = [terraform_data.bad]\n}",
		"t.tf":   `resource "terraform_data" "t" { input = "${terraform_data.a.output}-t1" }`,
	})
	f.outside(map[string]map[string]string{"terraform_data.a": {"input": "other", "output": "other"}})
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	applied, err := Apply(ctx, ApplyOptions{
		PlanOptions: PlanOptions{Dir: f.root, Base: "main", Head: "change", Engine: f.bin, Coordinator: c, PRRef: "o/r#change"},
		Actor:       registry.Actor{Kind: "agent", Name: "test"}, AutoApprove: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if applied.Transaction.Status != "PARTIAL" {
		t.Fatalf("apply: %+v", applied)
	}
	records, err := c.Writes(ctx, applied.Transaction.ID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range records {
		got = append(got, r.Address+" "+r.Outcome)
	}
	if want := "terraform_data.a not_started, terraform_data.bad failed, terraform_data.t not_started"; strings.Join(got, ", ") != want {
		t.Errorf("outcomes: %s, want %s", strings.Join(got, ", "), want)
	}
}

// A change that needs the whole state is not planned again: its plan with
// refresh covers every resource, and its footprint is everything. The note
// still says what was found changed.
func TestPlanOfTheWholeStateIsNotRepeated(t *testing.T) {
	f := newFixture(t, ".", "", reads())
	f.branch("moved", map[string]string{"u.tf": "resource \"terraform_data\" \"u2\" { input = \"u0\" }\nmoved {\n  from = terraform_data.u\n  to   = terraform_data.u2\n}"})
	commands := f.outside(map[string]map[string]string{"terraform_data.a": {"output": "moved"}})
	rep := f.plan("moved", nil)
	if rep.Result != report.OK || !has(rep, "w", "*") {
		t.Fatalf("%+v", rep)
	}
	// With the real a, the base configuration changes r and t, and so does
	// this one. Those are not changes of the pull request, but they are in the
	// plan of the whole state.
	if got := writes(rep); got != "r update drift, t update drift" {
		t.Errorf("writes %q", got)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "DRIFT_IN_RANGE" || rep.Findings[0].Blocking ||
		!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.a"}) {
		t.Errorf("findings: %+v", rep.Findings)
	}
	if got, want := commands(), "2 plans, 1 with refresh, 0 refreshes; changed: a"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}
