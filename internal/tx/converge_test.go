package tx

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/yusukensanta/tfbraid/internal/engine"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// generator makes random configurations of terraform_data resources that read
// each other and two locals, one definition per file.
type generator struct{ r *rand.Rand }

func (g generator) value() string { return fmt.Sprintf("v%d", g.r.IntN(2)) }

// expression returns the input of a resource that may read the resources
// before it.
func (g generator) expression(before []string) string {
	out := func() string { return "terraform_data." + before[g.r.IntN(len(before))] + ".output" }
	local := func() string { return fmt.Sprintf("local.l%d", g.r.IntN(2)) }
	kind := g.r.IntN(6)
	if len(before) == 0 && (kind == 1 || kind >= 3) {
		kind = 0
	}
	switch kind {
	case 0:
		return strconv.Quote(g.value())
	case 1:
		return out()
	case 2:
		return local()
	case 3: // changes only when two things change together
		return fmt.Sprintf(`%s == "v1" && %s == "v1" ? "BOTH" : "ok"`, out(), out())
	case 4:
		return fmt.Sprintf(`%s == "v1" && %s == "v1" ? "BOTH" : "ok"`, out(), local())
	default:
		return fmt.Sprintf(`"${%s}-${%s}"`, out(), local())
	}
}

func resource(name, input string) string {
	return fmt.Sprintf("resource \"terraform_data\" %q {\n  input = %s\n}\n", name, input)
}

func (g generator) config(n int) (files map[string]string, names []string) {
	files = map[string]string{
		"l0.tf": fmt.Sprintf("locals {\n  l0 = %q\n}\n", g.value()),
		"l1.tf": fmt.Sprintf("locals {\n  l1 = %q\n}\n", g.value()),
	}
	for i := range n {
		name := fmt.Sprintf("r%d", i)
		files[name+".tf"] = resource(name, g.expression(names))
		names = append(names, name)
	}
	return files, names
}

// change returns the files of a random change that leaves the files in taken
// alone, so that two changes merge without a text conflict.
func (g generator) change(id string, files map[string]string, names []string, taken map[string]string) map[string]string {
	out := map[string]string{}
	for range 1 + g.r.IntN(2) {
		switch g.r.IntN(5) {
		case 0: // a new resource
			out[id+".tf"] = resource(id, g.expression(names))
		case 1: // a local
			name := fmt.Sprintf("l%d", g.r.IntN(2))
			out[name+".tf"] = fmt.Sprintf("locals {\n  %s = %q\n}\n", name, g.value())
		case 2: // delete a resource that nothing reads
			name := names[g.r.IntN(len(names))]
			read := false
			for _, content := range files {
				read = read || strings.Contains(content, "terraform_data."+name+".")
			}
			if !read {
				out[name+".tf"] = ""
			}
		default: // redefine a resource
			i := g.r.IntN(len(names))
			out[names[i]+".tf"] = resource(names[i], g.expression(names[:i]))
		}
	}
	for name, content := range out {
		if _, ok := taken[name]; ok || files[name] == content {
			delete(out, name)
		}
	}
	// Another edit of this change may now read a resource that it deletes.
	for name, content := range out {
		for other, text := range out {
			if content == "" && other != name && strings.Contains(text, "terraform_data."+strings.TrimSuffix(name, ".tf")+".") {
				delete(out, name)
			}
		}
	}
	return out
}

// readersOf lists the resources whose definition reads the resource name.
func readersOf(files map[string]string, names []string, name string) []string {
	var out []string
	for _, reader := range names {
		if strings.Contains(files[reader+".tf"], "terraform_data."+name+".") {
			out = append(out, reader)
		}
	}
	return out
}

// pending returns a change that the base branch has and that is not applied
// (DESIGN.md 13.1 step 4): a resource gets a value that it never had, so that
// everything that reads it is planned with a value that is not known yet. It
// prefers a resource that others read, and returns its name.
func (g generator) pending(files map[string]string, names []string) (change map[string]string, name string) {
	candidates := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return len(readersOf(files, names, name)) == 0 })
	if len(candidates) == 0 {
		candidates = names
	}
	name = candidates[g.r.IntN(len(candidates))]
	return map[string]string{name + ".tf": resource(name, `"p1"`)}, name
}

// reader returns a new definition for a resource that reads the resource up,
// and that reads it afterwards, too. With a pending change of up, base and head
// both plan the reader with a value that is not known: the two plans show the
// same, and the results differ.
func (g generator) reader(files map[string]string, names []string, up string) map[string]string {
	readers := readersOf(files, names, up)
	if len(readers) == 0 {
		return nil
	}
	name, out := readers[g.r.IntN(len(readers))], "terraform_data."+up+".output"
	var input string
	switch g.r.IntN(3) {
	case 0:
		input = fmt.Sprintf(`"${%s}-pr"`, out)
	case 1:
		input = fmt.Sprintf(`%s == "p1" ? "NEW" : "old"`, out)
	default:
		input = fmt.Sprintf(`"${%s}-pr-${local.l%d}"`, out, g.r.IntN(2))
	}
	return map[string]string{name + ".tf": resource(name, input)}
}

// TestRandomChangesConverge checks the footprints against the engine itself.
// When the footprints of two changes do not conflict, tfbraid would let both
// apply from the same state. Then the state merged from their writes must be
// what the merged configuration asks for: a full plan must have nothing to do.
// If it has, a conflict was missed.
//
// In half of the cases the base branch has a change that is not applied. That
// change, and what follows from it alone, may be left when both have applied:
// it is not theirs (13.1 step 4). Nothing may be left that the two changes give
// another value than the base branch does: it would be a change of theirs
// that their transactions did not make.
func TestRandomChangesConverge(t *testing.T) {
	engineBinary(t)
	cases := 12
	if n, err := strconv.Atoi(os.Getenv("TFBRAID_TEST_RANDOM_CASES")); err == nil {
		cases = n
	}
	var parallel, conflicting, skipped, waiting, along atomic.Int32
	t.Run("cases", func(t *testing.T) {
		for seed := range cases {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				g := generator{rand.New(rand.NewPCG(uint64(seed), 7))}
				files, names := g.config(3 + g.r.IntN(4))
				withNamedTypes(files)
				// A stream of its own, so that the cases without a pending
				// change are the same as before there were any with one.
				p := generator{rand.New(rand.NewPCG(uint64(seed), 11))}
				applied, pending, directed := maps.Clone(files), map[string]string{}, map[string]string{}
				if p.r.IntN(2) == 1 {
					var up string
					pending, up = p.pending(files, names)
					maps.Copy(files, pending)
					if p.r.IntN(3) > 0 {
						directed = p.reader(files, names, up)
					}
				}
				first := g.change("n1", files, names, directed)
				maps.Copy(first, directed)
				second := g.change("n2", files, names, first)
				if len(first) == 0 || len(second) == 0 {
					skipped.Add(1)
					return
				}
				f := newFixture(t, ".", "", applied)
				if len(pending) > 0 {
					f.commit(pending)
					waiting.Add(1)
				}
				f.branch("pr1", first)
				f.branch("pr2", second)
				describe := func() string {
					return fmt.Sprintf("seed %d\napplied: %v\npending on the base branch: %v\npr1: %v\npr2: %v", seed, applied, pending, first, second)
				}
				plans := []report.Report{f.plan("pr1", nil), f.plan("pr2", nil)}
				if conflicts(t, plans[0], plans[1]) != "" {
					conflicting.Add(1)
					return
				}
				parallel.Add(1)
				changes := f.applyBoth(plans, len(pending) > 0)
				if len(changes) > 0 {
					t.Errorf("no conflict was found, but after both applies the merged configuration still plans %v\n%s\n"+
						"writes 1: %s\nwrites 2: %s\nfootprint 1: %+v\nfootprint 2: %+v",
						changes, describe(), writes(plans[0]), writes(plans[1]), plans[0].Footprint, plans[1].Footprint)
				}
				if slices.ContainsFunc(plans, func(rep report.Report) bool {
					return slices.ContainsFunc(rep.Writes, func(w report.Write) bool { return w.Origin == "pending" })
				}) {
					along.Add(1)
				}
			})
		}
	})
	t.Logf("%d pairs ran in parallel, %d conflicted, %d were skipped; the base branch had a pending change in %d, and a pair applied it in %d",
		parallel.Load(), conflicting.Load(), skipped.Load(), waiting.Load(), along.Load())
	if cases >= 12 && (parallel.Load() == 0 || conflicting.Load() == 0 || along.Load() == 0) {
		t.Error("the cases do not exercise both outcomes, or none in which a change depends on a pending one")
	}
}

// applyBoth applies the branches pr1 and pr2, each limited to its writes and
// from the state of the fixture, merges their writes into that state, and
// returns what a plan of the merged configuration would still change.
//
// With pending, main has a change that is not applied. What is left may then
// be what the base branch alone brings about, and only the rest is returned:
// the resources that one of the two wrote, and those that end with another
// value when the merged configuration is applied to the merged state than
// when main is applied to the state of the fixture. Such a value is the doing
// of the two changes, so one of them had to write it.
func (f *fixture) applyBoth(plans []report.Report, pending bool) []string {
	f.t.Helper()
	snapshot, err := os.ReadFile(filepath.Join(f.root, "terraform.tfstate"))
	if err != nil {
		f.t.Fatal(err)
	}
	type state struct {
		Version          int               `json:"version"`
		TerraformVersion string            `json:"terraform_version"`
		Serial           int               `json:"serial"`
		Lineage          string            `json:"lineage"`
		Outputs          json.RawMessage   `json:"outputs"`
		Resources        []json.RawMessage `json:"resources"`
		CheckResults     json.RawMessage   `json:"check_results"`
	}
	address := func(resource json.RawMessage) string {
		var r struct{ Type, Name string }
		if err := json.Unmarshal(resource, &r); err != nil {
			f.t.Fatal(err)
		}
		return r.Type + "." + r.Name
	}
	decode := func(data []byte) (s state) {
		if err := json.Unmarshal(data, &s); err != nil {
			f.t.Fatal(err)
		}
		return s
	}
	workspace := func(tree string, st []byte) *engine.Dir {
		dir := f.t.TempDir()
		if err := extract(ctx, f.repo, tree, dir); err != nil {
			f.t.Fatal(err)
		}
		d, _, err := private(ctx, f.bin, dir, "default", st, selections{})
		if err != nil {
			f.t.Fatal(err)
		}
		return d
	}
	// ends returns the input of every resource once the whole configuration
	// of a tree is applied to a state.
	ends := func(tree string, st []byte) map[string]string {
		d := workspace(tree, st)
		f.run(d.Path, f.bin, "apply", "-auto-approve")
		data, err := os.ReadFile(filepath.Join(d.Path, "terraform.tfstate"))
		if err != nil {
			f.t.Fatal(err)
		}
		out := map[string]string{}
		for _, r := range decode(data).Resources {
			var object struct {
				Instances []struct {
					Attributes struct{ Input struct{ Value any } }
				}
			}
			if err := json.Unmarshal(r, &object); err != nil || len(object.Instances) != 1 {
				f.t.Fatalf("%s: %v", r, err)
			}
			out[address(r)] = fmt.Sprint(object.Instances[0].Attributes.Input.Value)
		}
		return out
	}

	merged := decode(snapshot)
	merged.Serial++
	for i, branch := range []string{"pr1", "pr2"} {
		var written []string
		args := []string{"apply", "-auto-approve"}
		for _, w := range plans[i].Writes {
			written = append(written, w.Address)
			args = append(args, "-target="+w.Address)
		}
		if len(written) == 0 {
			continue
		}
		d := workspace(branch, snapshot)
		f.run(d.Path, f.bin, args...)
		applied, err := os.ReadFile(filepath.Join(d.Path, "terraform.tfstate"))
		if err != nil {
			f.t.Fatal(err)
		}
		merged.Resources = slices.DeleteFunc(merged.Resources, func(r json.RawMessage) bool { return slices.Contains(written, address(r)) })
		for _, r := range decode(applied).Resources {
			if slices.Contains(written, address(r)) {
				merged.Resources = append(merged.Resources, r)
			}
		}
	}
	tree, err := mergedTree(ctx, f.repo, "pr1", "pr2")
	if err != nil {
		f.t.Fatal(err)
	}
	data, err := json.Marshal(merged)
	if err != nil {
		f.t.Fatal(err)
	}
	d := workspace(tree, data)
	plan, err := planAndShow(ctx, d, filepath.Join(f.t.TempDir(), "plan"), engine.PlanOptions{})
	if err != nil {
		return []string{"an error: " + err.Error()}
	}
	var left []*tfjson.ResourceChange
	for _, rc := range plan.ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			left = append(left, rc)
		}
	}
	var base, both map[string]string
	if pending && len(left) > 0 {
		base, both = ends("main", snapshot), ends(tree, data)
	}
	var changes []string
	for _, rc := range left {
		want, inBase := base[rc.Address]
		got, inBoth := both[rc.Address]
		// What one of the two wrote must be as the configuration wants it,
		// whoever else plans it.
		wrote := slices.ContainsFunc(plans, func(rep report.Report) bool {
			return slices.ContainsFunc(rep.Writes, func(w report.Write) bool { return w.Address == rc.Address })
		})
		if !pending || wrote || inBase != inBoth || got != want {
			changes = append(changes, fmt.Sprintf("%s %v", rc.Address, rc.Change.Actions))
		}
	}
	return changes
}
