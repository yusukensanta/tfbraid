package tx

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord"
	"github.com/yusukensanta/tfbraid/internal/coord/sqlite"
	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/footprint"
	"github.com/yusukensanta/tfbraid/internal/registry"
	"github.com/yusukensanta/tfbraid/internal/report"
	"github.com/yusukensanta/tfbraid/internal/verify"
)

var ctx = context.Background()

// fixture is a git repository with a root module whose base configuration is
// applied. The tests need a real engine, which TFBRAID_TEST_ENGINE names, and
// only the built-in terraform_data resource, so no network.
type fixture struct {
	t                 *testing.T
	repo, root, bin   string
	workspace, subdir string
}

func engineBinary(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *fixture) run(dir, name string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TF_IN_AUTOMATION=1", "TF_INPUT=0", "CHECKPOINT_DISABLE=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if f.workspace != "" && name != "git" {
		cmd.Env = append(cmd.Env, "TF_WORKSPACE="+f.workspace)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// write changes files in the work tree. Empty content deletes a file.
func (f *fixture) write(files map[string]string) {
	f.t.Helper()
	for name, content := range files {
		path := filepath.Join(f.repo, name)
		if content == "" {
			os.Remove(path)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) commit(files map[string]string) {
	f.t.Helper()
	f.write(files)
	f.run(f.repo, "git", "add", "-A")
	f.run(f.repo, "git", "commit", "-q", "--allow-empty", "-m", "change")
}

// branch commits a change on a new branch that starts at main.
func (f *fixture) branch(name string, files map[string]string) {
	f.t.Helper()
	f.run(f.repo, "git", "checkout", "-q", "-b", name, "main")
	f.commit(files)
	f.run(f.repo, "git", "checkout", "-q", "main")
}

func newFixture(t *testing.T, subdir, workspace string, files map[string]string) *fixture {
	t.Helper()
	f := &fixture{t: t, repo: t.TempDir(), bin: engineBinary(t), subdir: subdir}
	f.root = filepath.Join(f.repo, subdir)
	f.run(f.repo, "git", "init", "-q", "-b", "main")
	files[".gitignore"] = ".terraform/\nterraform.tfstate*\n"
	f.commit(files)
	f.run(f.root, f.bin, "init")
	if workspace != "" {
		f.run(f.root, f.bin, "workspace", "new", workspace)
		f.workspace = workspace
	}
	f.run(f.root, f.bin, "apply", "-auto-approve")
	return f
}

func (f *fixture) plan(head string, c coord.Coordinator) report.Report {
	f.t.Helper()
	if f.workspace != "" {
		f.t.Setenv("TF_WORKSPACE", f.workspace)
	}
	rep, err := Plan(ctx, PlanOptions{Dir: f.root, Base: "main", Head: head, Engine: f.bin, Coordinator: c, PRRef: "o/r#" + head})
	if err != nil {
		f.t.Fatalf("plan %s: %v", head, err)
	}
	doc, err := json.Marshal(rep)
	if err != nil || !json.Valid(doc) {
		f.t.Fatal(err)
	}
	return rep
}

func writes(rep report.Report) string {
	var out []string
	for _, w := range rep.Writes {
		out = append(out, strings.TrimPrefix(w.Address, "terraform_data.")+" "+w.Action+" "+w.Origin)
	}
	return strings.Join(out, ", ")
}

func claims(t *testing.T, rep report.Report) []footprint.Claim {
	t.Helper()
	var out []footprint.Claim
	for _, k := range rep.Footprint {
		c := footprint.Claim{Key: footprint.Key(k.Key), Mode: footprint.Mode(k.Mode)}
		if k.Mode == "w" {
			for _, w := range rep.Writes {
				if "addr:"+w.Address == k.Key {
					c.Changed = w.ChangedPaths
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// conflicts returns the codes of the conflicts between two plans.
func conflicts(t *testing.T, a, b report.Report) string {
	t.Helper()
	fa, err := footprint.New(claims(t, a))
	if err != nil {
		t.Fatal(err)
	}
	fb, err := footprint.New(claims(t, b))
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, c := range footprint.Conflicts(fa, fb) {
		codes = append(codes, string(c.Code))
	}
	slices.Sort(codes)
	return strings.Join(slices.Compact(codes), " ")
}

func has(rep report.Report, mode, key string) bool {
	return slices.ContainsFunc(rep.Footprint, func(k report.Key) bool { return k.Mode == mode && k.Key == key })
}

// base is the configuration of spikes/assumptions/check.sh.
func base(a, b, d, e string) map[string]string {
	return map[string]string{
		"a.tf": `resource "terraform_data" "a" { input = "` + a + `" }`,
		"b.tf": `resource "terraform_data" "b" { input = "` + b + `" }`,
		"c.tf": `resource "terraform_data" "c" {
  input = terraform_data.a.output == "a1" && terraform_data.b.output == "b1" ? "BOTH" : "ok"
}`,
		"d.tf": `resource "terraform_data" "d" { input = "` + d + `" }`,
		"e.tf": `resource "terraform_data" "e" { input = "` + e + `" }`,
		"l.tf": "locals { l = \"v0\" }\nresource \"terraform_data\" \"g\" { input = local.l }",
		"f.tf": `resource "terraform_data" "f" { input = file("${path.module}/f.txt") }`, "f.txt": "v1",
	}
}

// namedTypes is a policy that names the built-in resource and changes nothing
// that is claimed. With it a report writes the IDs in its keys on real
// objects, which these tests read; without it each is a digest, or "(withheld)"
// where a plan has no coordinator (DESIGN.md 13.5).
const namedTypes = "version: 1\nrules:\n  - type: terraform_data\n"

// withNamedTypes adds namedTypes to the files of a repository.
func withNamedTypes(files map[string]string) map[string]string {
	files[policyFile] = namedTypes
	return files
}

func TestPlan(t *testing.T) {
	f := newFixture(t, ".", "", withNamedTypes(base("a0", "b0", "d0", "e0")))
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	change := func(name string, content ...string) map[string]string {
		if len(content) == 1 {
			return map[string]string{name: content[0]}
		}
		return map[string]string{name + ".tf": `resource "terraform_data" "` + name + `" { input = "` + name + `1" }`}
	}
	f.branch("a", change("a"))
	f.branch("b", change("b"))
	f.branch("d", change("d"))
	f.branch("e", change("e"))
	f.branch("reader", change("n.tf", `resource "terraform_data" "n" { input = local.l }`))
	f.branch("local", change("l.tf", "locals { l = \"v1\" }\nresource \"terraform_data\" \"g\" { input = local.l }"))
	f.branch("file", change("f.txt", "v2"))
	f.branch("moved", map[string]string{"e.tf": "resource \"terraform_data\" \"e2\" { input = \"e0\" }\nmoved {\n  from = terraform_data.e\n  to   = terraform_data.e2\n}"})
	f.branch("nothing", change("README.md", "hello"))
	f.branch("delete", change("e.tf", ""))
	f.branch("cloud", change("cloud.tf", "terraform {\n  cloud {\n    organization = \"o\"\n  }\n}"))
	if rep := f.plan("cloud", nil); rep.Result != report.Unsupported || rep.ExitCode() != 5 || rep.Findings[0].Code != "UNSUPPORTED" {
		t.Errorf("a cloud block: %+v", rep)
	}
	plans := map[string]report.Report{}
	for _, name := range []string{"a", "b", "d", "e", "reader", "local", "file", "moved", "nothing", "delete"} {
		plans[name] = f.plan(name, nil)
		if plans[name].Result != report.OK || plans[name].Engine == "" || len(plans[name].HeadSHA) < 40 {
			t.Errorf("%s: %+v", name, plans[name])
		}
	}

	for name, want := range map[string]string{
		"a": "a update diff", "d": "d update diff", "reader": "n create diff", "local": "g update diff",
		"file": "f update diff", "moved": "", "nothing": "", "delete": "e delete diff",
	} {
		// The 1.6 engines do not decide "unknown && false", so c, which reads
		// a, is planned as an update whose result is not known. That is wider
		// but equally correct.
		got := strings.Replace(writes(plans[name]), "a update diff, c update diff", "a update diff", 1)
		if got != want {
			t.Errorf("%s writes %q, want %q", name, got, want)
		}
	}
	for pair, want := range map[string]string{
		"d e":          "",                          // A7: disjoint changes run together
		"a b":          "READ_WRITE",                // A5: together they change c, which neither writes
		"a d":          "",                          //
		"reader local": "CONFIG_SYMBOL",             // A10: a new reader of a local that the other changes
		"local d":      "",                          //
		"moved d":      "EXCLUSIVE_CHANGE",          // A9
		"nothing a":    "",                          //
		"delete e":     "REAL_RESOURCE WRITE_WRITE", // one address is also one real object, by its ID; a report has one finding for the two
		"file d":       "",                          //
	} {
		x, y, _ := strings.Cut(pair, " ")
		got := conflicts(t, plans[x], plans[y])
		if pair == "a b" && got == "READ_WRITE REAL_RESOURCE WRITE_WRITE" {
			got = "READ_WRITE" // the 1.6 engines: both also write c, and so its real object
		}
		if got != want {
			t.Errorf("%s: conflicts %q, want %q", pair, got, want)
		}
	}
	if p := plans["file"]; !has(p, "w", "cfg:file:f.txt") || !has(p, "r", "cfg:file:f.txt") {
		t.Errorf("file: %+v", p.Footprint)
	}
	if p := plans["nothing"]; len(p.Footprint) != 2 || !has(p, "w", "cfg:file:README.md") || !has(p, "r", `cfg:attributes[""]`) {
		t.Errorf("nothing: %+v", p.Footprint)
	}
	if w := plans["a"].Writes[0]; !slices.Equal(w.ChangedPaths, []string{"input", "output"}) || w.RollbackClass != "reversible" {
		t.Errorf("a: %+v", w)
	}

	t.Run("pending change on the base branch", func(t *testing.T) {
		// A3: main gets a commit that is not applied yet. It is not ours.
		f.commit(change("d"))
		defer f.run(f.repo, "git", "reset", "-q", "--hard", "HEAD~1")
		if got := writes(f.plan("e", nil)); got != "e update diff" {
			t.Errorf("writes %q", got)
		}
	})
	t.Run("merge conflict", func(t *testing.T) {
		f.commit(change("a.tf", `resource "terraform_data" "a" { input = "other" }`))
		defer f.run(f.repo, "git", "reset", "-q", "--hard", "HEAD~1")
		rep := f.plan("a", nil)
		if rep.Result != report.Blocked || rep.Findings[0].Code != "MERGE_CONFLICT" || rep.Findings[0].NextActions[0].Action != "rebase" {
			t.Errorf("%+v", rep)
		}
	})
	t.Run("nothing is left behind", func(t *testing.T) {
		if out := f.run(f.repo, "git", "status", "--porcelain"); out != "" {
			t.Errorf("work tree changed: %s", out)
		}
		if out := f.run(f.repo, "git", "branch", "--show-current"); out != "main\n" {
			t.Errorf("branch = %s", out)
		}
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("temporary directories with state: %v", left)
		}
	})
}

func TestPlanForecast(t *testing.T) {
	f := newFixture(t, ".", "", withNamedTypes(base("a0", "b0", "d0", "e0")))
	edit := func(name string) map[string]string {
		return map[string]string{name + ".tf": `resource "terraform_data" "` + name + `" { input = "` + name + `1" }`}
	}
	f.branch("a", edit("a"))
	f.branch("b", edit("b"))
	f.branch("d", edit("d"))
	f.branch("ad", map[string]string{"a.tf": edit("a")["a.tf"], "d.tf": edit("d")["d.tf"]})
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	free := f.plan("d", c)
	tx := free.Transaction
	if free.Result != report.OK || tx == nil || tx.Status != "PLANNED" || tx.PRRef != "o/r#d" || tx.BaseSerial < 1 {
		t.Fatalf("%+v", free)
	}
	if again := f.plan("d", c); again.Transaction.PlanDigest != tx.PlanDigest || again.Transaction.ID == tx.ID {
		t.Error("the same plan must have the same digest and a new ID")
	}
	if other := f.plan("b", c); other.Transaction.PlanDigest == tx.PlanDigest {
		t.Error("another plan has the same digest")
	}
	if reg, _, _ := c.Load(ctx); len(reg.Txs) != 0 || len(reg.Tickets) != 0 {
		t.Fatalf("plan stored something: %+v", reg)
	}

	// The change to d is being applied.
	held := registry.Tx{
		ID: "HELD", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "x"}, PRRef: "o/r#d",
		BaseSHA: "b", HeadSHA: "h", PlanDigest: "d", Engine: "e", Claims: claims(t, free),
	}
	now := time.Now()
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, held, false, now, registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}

	if rep := f.plan("b", c); rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("an unrelated change is blocked: %+v", rep.Findings)
	}
	rep := f.plan("ad", c)
	// One finding, for the address. Both changes also claim the real object
	// behind it, by its ID (13.5), and that conflict says nothing new: it is
	// between the same two writes, and it ends with the other.
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 {
		t.Fatalf("%+v", rep)
	}
	if id := "real:terraform/terraform_data/" + f.id("d"); !has(rep, "w", id) || !has(free, "w", id) {
		t.Errorf("both changes must still claim the real object %s: %+v", id, rep.Footprint)
	}
	finding := rep.Findings[0]
	want := report.Finding{
		Code: "WRITE_WRITE", Blocking: true, Message: finding.Message,
		Keys:          []report.Key{{Key: "addr:terraform_data.d", Mode: "w"}},
		Addresses:     []string{"terraform_data.d"},
		ConflictsWith: []report.TxRef{{Tx: "HELD", Status: "RESERVED", PRRef: "o/r#d"}},
		NextActions: []report.Action{
			// HELD has changed nothing yet: the wait has the end of its lease.
			{Action: "split", SplitAddresses: []string{"terraform_data.d"}}, {Action: "wait", AfterTx: []string{"HELD"}, NotBefore: leaseEnd(t, c, "HELD")},
		},
	}
	if got, _ := json.Marshal(finding); string(got) != string(must(json.Marshal(want))) {
		t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
	}
	if d := f.plan("d", c).Findings[0]; len(d.NextActions) != 1 || d.NextActions[0].Action != "wait" {
		t.Errorf("splitting cannot help when every write is in the way: %+v", d.NextActions)
	}

	// It lands. A plan whose snapshot is older must be made again.
	advance := func(to registry.Status) {
		t.Helper()
		if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
			return registry.Advance(reg, "HELD", 1, to, now, registry.DefaultOptions())
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, to := range []registry.Status{registry.Applying, registry.Applied, registry.Committed} {
		advance(to)
	}
	old := landing{Coordinator: c, after: func() { advance(registry.Landed) }}
	rep = f.plan("ad", &old)
	if rep.Result != report.Blocked || rep.Findings[0].Code != "STALE_SNAPSHOT" || rep.Findings[0].NextActions[0].Action != "retry" {
		t.Errorf("%+v", rep)
	}
	if rep := f.plan("ad", c); rep.Result != report.OK {
		t.Errorf("after landing: %+v", rep.Findings)
	}
}

// Two changes that run a provisioner do not run at the same time: nobody can
// tell from a plan what the programs do (DESIGN.md 13.4).
func TestPlanOpaqueEffect(t *testing.T) {
	f := newFixture(t, ".", "", base("a0", "b0", "d0", "e0"))
	provisioner := func(name string) map[string]string {
		return map[string]string{name + ".tf": `resource "terraform_data" "` + name + `" {
  input = "` + name + `"
  provisioner "local-exec" {
    command = "true"
  }
}`}
	}
	f.branch("p1", provisioner("p1"))
	f.branch("p2", provisioner("p2"))
	f.branch("d", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d1" }`})
	p1, p2, d := f.plan("p1", nil), f.plan("p2", nil), f.plan("d", nil)
	for _, p := range []report.Report{p1, p2} {
		if p.Result != report.OK || !has(p, "w", "real:opaque") || len(p.Writes) != 1 || p.Writes[0].RollbackClass != "irreversible" {
			t.Errorf("%+v", p)
		}
		if !strings.Contains(p.Markdown(), "| irreversible |") {
			t.Errorf("comment: %s", p.Markdown())
		}
	}
	if has(d, "w", "real:opaque") || d.Writes[0].RollbackClass != "reversible" {
		t.Errorf("an ordinary change: %+v", d)
	}
	if got := conflicts(t, p1, p2); got != "OPAQUE_EFFECT" {
		t.Errorf("two changes with a provisioner: conflicts %q", got)
	}
	for _, p := range []report.Report{p1, p2} {
		if got := conflicts(t, p, d); got != "" {
			t.Errorf("beside an ordinary change: conflicts %q", got)
		}
	}

	// The first is being applied. The plan of the second says what is in the
	// way; the ordinary change goes ahead.
	c, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	held := registry.Tx{
		ID: "HELD", Kind: "change", Actor: registry.Actor{Kind: "agent", Name: "x"}, PRRef: "o/r#p1",
		BaseSHA: "b", HeadSHA: "h", PlanDigest: "d", Engine: "e", Claims: claims(t, p1),
	}
	if _, err := coord.Update(ctx, c, func(reg registry.Registry) (registry.Registry, error) {
		next, d, err := registry.Reserve(reg, held, false, time.Now(), registry.DefaultOptions())
		if err == nil && d.Outcome != registry.Granted {
			t.Fatal(d)
		}
		return next, err
	}); err != nil {
		t.Fatal(err)
	}
	if rep := f.plan("d", c); rep.Result != report.OK || len(rep.Findings) != 0 {
		t.Errorf("an ordinary change is blocked: %+v", rep.Findings)
	}
	rep := f.plan("p2", c)
	if rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 2 {
		t.Fatalf("%+v", rep)
	}
	// The note that the change runs a provisioner, for whoever approves the
	// plan, and then the conflict.
	if note := rep.Findings[0]; note.Code != "OPAQUE_EFFECT" || note.Blocking || len(note.Addresses) != 1 || len(note.NextActions) != 0 {
		t.Errorf("the note: %+v", note)
	}
	finding := rep.Findings[1]
	want := report.Finding{
		Code: "OPAQUE_EFFECT", Blocking: true, Message: messages[footprint.OpaqueEffect],
		Keys:          []report.Key{{Key: "real:opaque", Mode: "w"}},
		ConflictsWith: []report.TxRef{{Tx: "HELD", Status: "RESERVED", PRRef: "o/r#p1"}},
		NextActions:   []report.Action{{Action: "wait", AfterTx: []string{"HELD"}, NotBefore: leaseEnd(t, c, "HELD")}},
	}
	if got, _ := json.Marshal(finding); finding.Message == "" || string(got) != string(must(json.Marshal(want))) {
		t.Errorf("finding = %s\n     want %s", got, must(json.Marshal(want)))
	}
}

// Every kind of conflict has a text for the report.
func TestConflictMessages(t *testing.T) {
	for _, code := range []footprint.Code{
		footprint.WriteWrite, footprint.ReadWrite, footprint.ConfigSymbol, footprint.RealResource,
		footprint.ExclusiveChange, footprint.OpaqueEffect,
	} {
		if messages[code] == "" {
			t.Errorf("%s has no message", code)
		}
	}
}

// Every row of the table of DESIGN.md 13.8, and the two actions that it does
// not list.
func TestRollbackClass(t *testing.T) {
	policy, err := verify.Parse([]byte(`version: 1
rules:
  - type: t_store
    stores_data: true
  - type: t_db
    one_way: [engine_version]
    rollback: { delete: irreversible, replace: irreversible }
  - type: t_cache
    stores_data: true
    rollback: { delete: lossy, create: reversible, update: lossy }
  - type: t_named
`))
	if err != nil {
		t.Fatal(err)
	}
	write := func(typ, action string, changed ...string) discover.Write {
		return discover.Write{Type: typ, Action: action, Changed: changed}
	}
	opaque := func(typ, action string) discover.Write {
		return discover.Write{Type: typ, Action: action, Opaque: true}
	}
	for _, tt := range []struct {
		w    discover.Write
		want string
	}{
		// What the action alone tells: a type without a rule, or with a rule
		// that says nothing about it.
		{write("t_plain", "create"), "reversible"},
		{write("t_plain", "update", "tags"), "reversible"},
		{write("t_plain", "replace"), "lossy"},
		{write("t_plain", "delete"), "lossy"},
		{write("t_plain", "forget"), "lossy"},
		{write("t_plain", "import"), "reversible"},
		{write("t_named", "delete"), "lossy"},
		{write("t_named", "create"), "reversible"},
		// A type that stores data.
		{write("t_store", "create"), "lossy"},
		{write("t_store", "update", "tags"), "reversible"},
		{write("t_store", "replace"), "irreversible"},
		{write("t_store", "delete"), "irreversible"},
		// One-way attributes, and classes that the policy sets by action.
		{write("t_db", "update", "tags"), "reversible"},
		{write("t_db", "update", "engine_version", "tags"), "irreversible"},
		{write("t_db", "update"), "irreversible"}, // nothing says what changes
		{write("t_db", "create"), "reversible"},
		{write("t_db", "replace"), "irreversible"},
		{write("t_db", "delete"), "irreversible"},
		// A class of the policy stands in place of what stores_data gives.
		{write("t_cache", "delete"), "lossy"},
		{write("t_cache", "create"), "reversible"},
		{write("t_cache", "update", "tags"), "lossy"},
		{write("t_cache", "replace"), "irreversible"},
		// An opaque effect cannot be undone, whatever the type.
		{opaque("t_plain", "create"), "irreversible"},
		{opaque("t_plain", "update"), "irreversible"},
		{opaque("t_plain", "delete"), "irreversible"},
		{opaque("t_cache", "create"), "irreversible"},
	} {
		if got := rollbackClass(policy, tt.w); got != tt.want {
			t.Errorf("%s %s %v, opaque %t: %s, want %s", tt.w.Type, tt.w.Action, tt.w.Changed, tt.w.Opaque, got, tt.want)
		}
	}
	// No policy at all is the policy without rules.
	for action, want := range map[string]string{"create": "reversible", "update": "reversible", "replace": "lossy", "delete": "lossy"} {
		if got := rollbackClass(nil, write("t_store", action, "x")); got != want {
			t.Errorf("without a policy, %s: %s, want %s", action, got, want)
		}
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// landing is a coordinator in which something happens right after the first
// Load, which is when Plan reads the log position.
type landing struct {
	coord.Coordinator
	after func()
}

func (l *landing) Load(ctx context.Context) (registry.Registry, coord.Version, error) {
	reg, v, err := l.Coordinator.Load(ctx)
	if l.after != nil {
		l.after()
		l.after = nil
	}
	return reg, v, err
}

func TestPlanInSubdirectoryWithModulesAndWorkspace(t *testing.T) {
	const call = `
module "m" {
  source   = "../../modules/m"
  for_each = toset(["k", "j"])
  v        = "%s"
}
resource "terraform_data" "reader" { input = module.m["k"].out }
resource "terraform_data" "ws" { input = terraform.workspace }
`
	files := map[string]string{
		"env/prod/main.tf":  strings.Replace(call, "%s", "v0", 1),
		"modules/m/main.tf": "variable \"v\" {}\nresource \"terraform_data\" \"r\" { input = var.v }\noutput \"out\" { value = terraform_data.r.output }",
	}
	f := newFixture(t, "env/prod", "prod", files)
	f.branch("arg", map[string]string{"env/prod/main.tf": strings.Replace(call, "%s", "v1", 1)})
	f.branch("module", map[string]string{"modules/m/main.tf": strings.Replace(files["modules/m/main.tf"], "var.v", "upper(var.v)", 1)})
	f.branch("root", map[string]string{"env/prod/new.tf": `resource "terraform_data" "new" { input = "x" }`})

	arg := f.plan("arg", nil)
	// The name of the workspace must survive, or ws would change, too.
	if got, want := writes(arg), `module.m["j"].terraform_data.r update diff, module.m["k"].terraform_data.r update diff, reader update diff`; got != want {
		t.Errorf("writes %q", got)
	}
	if !has(arg, "w", "cfg:module.m.var.v") || !has(arg, "r", `addr:module.m["k"].terraform_data.r#output`) {
		t.Errorf("footprint: %+v", arg.Footprint)
	}
	module := f.plan("module", nil)
	if got := writes(module); !strings.HasPrefix(got, `module.m["j"].terraform_data.r update diff`) {
		t.Errorf("writes %q", got)
	}
	if got := conflicts(t, arg, module); got != "CONFIG_SYMBOL READ_WRITE REAL_RESOURCE WRITE_WRITE" {
		t.Errorf("conflicts %q", got)
	}
	if got := conflicts(t, arg, f.plan("root", nil)); got != "" {
		t.Errorf("conflicts %q", got)
	}
}

func TestNewID(t *testing.T) {
	early, late := newID(time.UnixMilli(1)), newID(time.UnixMilli(2))
	if len(early) != 26 || early >= late || newID(time.UnixMilli(1)) == early {
		t.Errorf("%s %s", early, late)
	}
	if id := newID(time.UnixMilli(0)); !strings.HasPrefix(id, "0000000000") || strings.HasPrefix(id, "00000000000000") {
		t.Errorf("%s: the first ten characters are the time", id)
	}
}

// Base and head are staged and read at the same time, and neither touches
// what the other has. Only the race detector sees it if one does, so this
// needs no engine: the one here has no state to give, and the plan ends
// there, after both sides were read.
func TestPlanReadsBothSidesApart(t *testing.T) {
	repo := gitRepo(t, `
echo 'resource "terraform_data" "a" {}' > main.tf; git add -A; git commit -q -m base
git checkout -q -b change; echo 'resource "terraform_data" "b" {}' > b.tf; git add -A; git commit -q -m change
git checkout -q main`)
	bin := filepath.Join(t.TempDir(), "engine")
	script := "#!/bin/sh\ncase $1 in\nversion) echo 'OpenTofu v1.13.11';;\nworkspace) echo default;;\n*) exit 1;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Plan(ctx, PlanOptions{Dir: repo, Base: "main", Head: "change", Engine: bin})
	if err == nil || !strings.HasPrefix(err.Error(), "read the state") {
		t.Fatalf("the plan did not get as far as the state: %v", err)
	}
}

// An init can write a provider into a plugin cache that another engine reads
// at that time, and then fails or makes that one fail. So nothing runs beside
// it. The plans run after both.
func TestNothingRunsBesideInit(t *testing.T) {
	f := newApplyFixture(t)
	calls := filepath.Join(t.TempDir(), "calls")
	noting := filepath.Join(t.TempDir(), "engine")
	script := "#!/bin/sh\necho \"begin $1\" >> '" + calls + "'\nif [ \"$1\" = init ]; then sleep 0.3; fi\n'" + f.bin + "' \"$@\"\n" +
		"code=$?\necho \"end $1\" >> '" + calls + "'\nexit $code\n"
	if err := os.WriteFile(noting, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	f.branch("other", map[string]string{"new.tf": "resource \"terraform_data\" \"new\" {}\n"})
	opt := f.options("other").PlanOptions
	opt.Engine = noting
	if rep, err := Plan(ctx, opt); err != nil || rep.Result != report.OK {
		t.Fatalf("%+v, %v", rep, err)
	}
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	running, inits, plans := 0, 0, 0
	for line := range strings.Lines(string(log)) {
		event, command, _ := strings.Cut(strings.TrimSpace(line), " ")
		if event == "end" {
			running--
			continue
		}
		running++
		switch command {
		case "init":
			inits++
			if running > 1 || plans > 0 {
				t.Errorf("init ran beside or after another:\n%s", log)
			}
		case "plan":
			plans++
		default:
			if running > 1 && inits < 2 {
				t.Errorf("%s ran beside init:\n%s", command, log)
			}
		}
	}
	if inits != 2 || plans < 2 {
		t.Errorf("%d inits, %d plans:\n%s", inits, plans, log)
	}
}
