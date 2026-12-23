package tx

import (
	"encoding/json"
	"fmt"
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

// TestRandomChangesConverge checks the footprints against the engine itself.
// When the footprints of two changes do not conflict, tfbraid would let both
// apply from the same state. Then the state merged from their writes must be
// what the merged configuration asks for: a full plan must have nothing to do.
// If it has, a conflict was missed.
func TestRandomChangesConverge(t *testing.T) {
	engineBinary(t)
	cases := 12
	if n, err := strconv.Atoi(os.Getenv("TFBRAID_TEST_RANDOM_CASES")); err == nil {
		cases = n
	}
	var parallel, conflicting, skipped atomic.Int32
	t.Run("cases", func(t *testing.T) {
		for seed := range cases {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				g := generator{rand.New(rand.NewPCG(uint64(seed), 7))}
				files, names := g.config(3 + g.r.IntN(4))
				first := g.change("n1", files, names, nil)
				second := g.change("n2", files, names, first)
				if len(first) == 0 || len(second) == 0 {
					skipped.Add(1)
					return
				}
				f := newFixture(t, ".", "", files)
				f.branch("pr1", first)
				f.branch("pr2", second)
				describe := func() string {
					return fmt.Sprintf("seed %d\nbase: %v\npr1: %v\npr2: %v", seed, files, first, second)
				}
				plans := []report.Report{f.plan("pr1", nil), f.plan("pr2", nil)}
				if conflicts(t, plans[0], plans[1]) != "" {
					conflicting.Add(1)
					return
				}
				parallel.Add(1)
				if changes := f.applyBoth(plans); len(changes) > 0 {
					t.Errorf("no conflict was found, but after both applies the merged configuration still plans %v\n%s\n"+
						"footprint 1: %+v\nfootprint 2: %+v", changes, describe(), plans[0].Footprint, plans[1].Footprint)
				}
			})
		}
	})
	t.Logf("%d pairs ran in parallel, %d conflicted, %d were skipped", parallel.Load(), conflicting.Load(), skipped.Load())
	if cases >= 12 && (parallel.Load() == 0 || conflicting.Load() == 0) {
		t.Error("the cases do not exercise both outcomes")
	}
}

// applyBoth applies the branches pr1 and pr2, each limited to its writes and
// from the state of the fixture, merges their writes into that state, and
// returns what a plan of the merged configuration would still change.
func (f *fixture) applyBoth(plans []report.Report) []string {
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
		d, err := private(ctx, f.bin, dir, "default", st)
		if err != nil {
			f.t.Fatal(err)
		}
		return d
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
	var changes []string
	for _, rc := range plan.ResourceChanges {
		if rc.Mode == tfjson.ManagedResourceMode && !rc.Change.Actions.NoOp() {
			changes = append(changes, fmt.Sprintf("%s %v", rc.Address, rc.Change.Actions))
		}
	}
	return changes
}
