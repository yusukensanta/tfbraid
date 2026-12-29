package tx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/discover"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// lfsVersion is how a pointer of Git LFS begins.
const lfsVersion = "version https://git-lfs.github.com/spec/v1\n"

func TestLFSPointerRead(t *testing.T) {
	const pointer = lfsVersion + "oid sha256:4d7a214614ab2935c943f9e0ff69d22eadbb8f32b1258daaa5e2ca24d17e2393\nsize 12345\n"
	checkout := func(t *testing.T, config string, files map[string]string) (string, discover.Config) {
		t.Helper()
		dir := t.TempDir()
		files["env/main.tf"] = config
		for name, content := range files {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := discover.Load(dir, "env", false)
		if err != nil {
			t.Fatal(err)
		}
		return dir, cfg
	}
	tests := []struct {
		name, config, want string
		files              map[string]string
	}{
		{"read by a resource", `resource "t" "a" { x = filebase64sha256("${path.module}/app.zip") }`, "env/app.zip",
			map[string]string{"env/app.zip": pointer}},
		{"read through a local", "locals {\n  body = file(\"../shared/big.txt\")\n}", "shared/big.txt",
			map[string]string{"shared/big.txt": pointer}},
		{"in a directory that is listed", `resource "t" "a" { x = fileset("${path.module}/assets", "*") }`, "env/assets/logo.png",
			map[string]string{"env/assets/logo.png": pointer, "env/assets/a.txt": "plain"}},
		{"kept in LFS but not read", `resource "t" "a" { x = file("${path.module}/small.txt") }`, "",
			map[string]string{"env/small.txt": "plain", "env/video.mp4": pointer, "docs/image.png": pointer}},
		{"a file that only mentions LFS", `resource "t" "a" { x = file("${path.module}/notes.txt") }`, "",
			map[string]string{"env/notes.txt": "see " + lfsVersion}},
		{"a path that is computed", `resource "t" "a" { x = file(var.name) }`, "", map[string]string{"env/app.zip": pointer}},
		{"a file that is missing", `resource "t" "a" { x = file("${path.module}/none.txt") }`, "", map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir, cfg := checkout(t, tt.config, tt.files)
			if got := lfsPointerRead(dir, cfg); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// Outputs are settled in the work tree of the user, and git calls one clean
// that has pointers of Git LFS where the plan had the content. A landing and
// reconcile leave the outputs as they are then, and say so.
func TestOutputsAreNotSettledWithAPointer(t *testing.T) {
	noGitConfig(t)
	f := newApplyFixture(t)
	setup, _ := standInLFS(t, "the content", "a video")
	gitScript(t, f.repo, setup)
	const reads = `output "both" { value = "${terraform_data.d.output}+${file("s.bin")}" }`
	f.commit(map[string]string{".gitattributes": "*.bin filter=lfs\n", "out.tf": reads, "s.bin": pointerTo("the content")})
	id := f.apply(f.options("d")).Transaction.ID
	f.run(f.repo, "git", "merge", "-q", "--no-edit", "d")
	before := f.state()
	unchanged := func(what string) {
		t.Helper()
		if got := f.state(); got != before {
			t.Fatalf("%s: the state went from [%s] to [%s]", what, before, got)
		}
	}
	var log strings.Builder
	// That lfs.leave names the file is no help: the configuration reads it.
	land := LandOptions{Dir: f.root, Engine: f.bin, TxID: id, LeaveLFS: []string{"s.bin"}, Log: &log}
	note := landedNote(t, f.c, land, "NOT_SETTLED")
	if strings.Contains(note.Message, "s.bin") || !strings.Contains(log.String(), `"s.bin"`) {
		t.Errorf("the log and not the report names the file: %s\n%s", note.Message, log.String())
	}
	unchanged("land")
	if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); rep.Result != report.OK || codes(rep) != "NOT_SETTLED " {
		t.Errorf("reconcile: %+v", rep)
	}
	unchanged("reconcile")

	// With the content, reconcile brings the outputs up to date.
	writeFile(t, filepath.Join(f.root, "s.bin"), "the content")
	if rep := f.reconcile(ReconcileOptions{Engine: f.bin}); rep.Result != report.OK || codes(rep) != "" {
		t.Errorf("reconcile with the content: %+v", rep)
	}
	if got := f.state(); !strings.Contains(got, "both=d1+the content") {
		t.Fatalf("[%s]", got)
	}

	// A path can be one that only the engine can tell, so any pointer counts
	// but for those that lfs.leave names.
	f.commit(map[string]string{"docs/v.bin": pointerTo("a video")})
	f.branch("d2", map[string]string{"d.tf": `resource "terraform_data" "d" { input = "d2" }`})
	writeFile(t, filepath.Join(f.root, "s.bin"), "the content")
	id = f.apply(f.options("d2")).Transaction.ID
	gitScript(t, f.repo, "git checkout -q -f main; git merge -q --no-edit d2")
	writeFile(t, filepath.Join(f.root, "s.bin"), "the content")
	before = f.state()
	landedNote(t, f.c, LandOptions{Dir: f.root, Engine: f.bin, TxID: id}, "NOT_SETTLED")
	unchanged("land with a pointer that no path in the configuration names")
	if rep := f.reconcile(ReconcileOptions{Engine: f.bin, LeaveLFS: []string{"docs"}}); rep.Result != report.OK || codes(rep) != "" {
		t.Errorf("reconcile with lfs.leave: %+v", rep)
	}
	if got := f.state(); !strings.Contains(got, "both=d2+the content") {
		t.Fatalf("[%s]", got)
	}
}

// Reconcile refuses a base branch whose configuration reads a pointer, and
// says in its log which file it is, as every command does that refuses one.
func TestReconcileOfAConfigurationThatReadsAPointer(t *testing.T) {
	f := newApplyFixture(t)
	f.commit(map[string]string{"docs/x.txt": pointerTo("x"), "o.tf": `output "o" { value = file("${path.module}/docs/x.txt") }`})
	before := f.raw()
	var log strings.Builder
	rep := f.reconcile(ReconcileOptions{Engine: f.bin, LeaveLFS: []string{"docs"}, Log: &log})
	if fd := finding(rep, "UNSUPPORTED"); rep.Result != report.Unsupported || len(rep.Findings) != 1 || len(fd.Keys) != 1 || fd.Keys[0].Key != "cfg:file:docs/x.txt" || strings.Contains(fd.Message, "x.txt") {
		t.Errorf("%+v", rep)
	}
	if !strings.Contains(log.String(), pointerRead) || !strings.Contains(log.String(), `"docs/x.txt"`) || f.raw() != before {
		t.Errorf("%s", log.String())
	}
}
