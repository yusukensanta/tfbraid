package tx

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// sha returns the full ID of the commit that a name stands for now.
func (f *fixture) sha(ref string) string {
	f.t.Helper()
	return strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "--verify", ref+"^{commit}"))
}

// hookFixture has a change, on the branch hook, whose resource runs a script
// of the repository when it is created. What ran is in the file that ran
// returns: the script and the command each leave a word there.
func hookFixture(t *testing.T) (f *applyFixture, ran func() string) {
	f = newApplyFixture(t)
	out := filepath.Join(t.TempDir(), "ran")
	t.Setenv("TFBRAID_TEST_RAN", out)
	f.branch("hook", map[string]string{
		"hook.tf": `resource "terraform_data" "hook" {
  input = "h1"
  provisioner "local-exec" {
    command = "sh ./hook.sh"
  }
}`,
		"hook.sh": `echo approved >> "$TFBRAID_TEST_RAN"` + "\n",
	})
	return f, func() string {
		data, err := os.ReadFile(out)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(data)), " ")
	}
}

// approved returns the options of an apply of the branch hook with the
// approval of a plan: its digest, and the commit that it was made of.
func (f *applyFixture) approved(planned report.Report) ApplyOptions {
	opt := f.options("hook")
	opt.Head, opt.AutoApprove, opt.Digest = planned.HeadSHA, false, planned.Transaction.PlanDigest
	return opt
}

// planChanged checks that an apply was refused because its plan is not the
// approved one, and that nothing ran or was reserved.
func (f *applyFixture) planChanged(rep report.Report, ran string) {
	f.t.Helper()
	if rep.Result != report.Blocked || len(rep.Findings) == 0 || rep.Findings[len(rep.Findings)-1].Code != "PLAN_CHANGED" {
		f.t.Errorf("result %s, findings %+v, transaction %+v", rep.Result, rep.Findings, rep.Transaction)
	}
	if ran != "" {
		f.t.Errorf("code of the change ran: %s", ran)
	}
	if reg, _, err := f.c.Load(ctx); err != nil || len(reg.Txs) != 0 {
		f.t.Errorf("transactions: %+v, %v", reg.Txs, err)
	}
}

// An approval is of the content of the change, and not only of what the plan
// shows: no plan shows what a provisioner runs. A script that changes after
// the approval, or a command, makes the plan another one (DESIGN.md 13.2).
func TestApprovalBindsWhatTheChangeRuns(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"the script": {"hook.sh": `echo changed >> "$TFBRAID_TEST_RAN"` + "\n"},
		"the command": {"hook.tf": `resource "terraform_data" "hook" {
  input = "h1"
  provisioner "local-exec" {
    command = "sh ./hook.sh; echo changed >> $TFBRAID_TEST_RAN"
  }
}`},
		"a file that nothing names": {"notes.txt": "changed\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, ran := hookFixture(t)
			planned := f.plan("hook", f.c)
			if planned.Result != report.OK || planned.HeadSHA != f.sha("hook") {
				t.Fatalf("%+v", planned)
			}
			// The pull request gets another commit after the approval.
			f.run(f.repo, "git", "checkout", "-q", "hook")
			f.commit(files)
			f.run(f.repo, "git", "checkout", "-q", "main")
			opt := f.approved(planned)
			opt.Head = f.sha("hook")
			rep := f.apply(opt)
			f.planChanged(rep, ran())
			if rep.Transaction == nil || rep.Transaction.PlanDigest == planned.Transaction.PlanDigest || rep.HeadSHA != opt.Head {
				t.Errorf("the report does not show the plan to approve: %+v", rep)
			}
			// The commit that was approved is applied as it was approved.
			if rep := f.apply(f.approved(planned)); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || ran() != "approved" {
				t.Errorf("the approved commit: %+v, ran %q", rep, ran())
			}
		})
	}
}

// The approval holds while only the base branch moves on: the content of the
// change is the same, and the base branch is trusted.
func TestApprovalHoldsWhenTheBaseMovesOn(t *testing.T) {
	f, ran := hookFixture(t)
	planned := f.plan("hook", f.c)
	f.commit(map[string]string{"notes.tf": "# the base branch moves on\n"})
	if rep := f.apply(f.approved(planned)); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || ran() != "approved" ||
		rep.Transaction.PlanDigest != planned.Transaction.PlanDigest {
		t.Errorf("%+v, ran %q", rep, ran())
	}
}

// With a digest, the head of an apply is the commit that was approved, by its
// full ID. A name that can move is refused before any engine starts and
// before anything of the change is read: the commit that it stands for now
// may be another one, and planning it runs its providers and programs.
func TestApprovalNeedsTheCommit(t *testing.T) {
	f, ran := hookFixture(t)
	planned := f.plan("hook", f.c)
	// An engine that leaves a mark whenever it is started.
	calls := filepath.Join(t.TempDir(), "calls")
	counting := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(counting, []byte("#!/bin/sh\necho \"$1\" >> '"+calls+"'\nexec '"+f.bin+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	full := planned.HeadSHA
	for _, head := range []string{"hook", "HEAD", "refs/heads/hook", full[:39], full[:12], strings.ToUpper(full), full + "^{commit}", " " + full, full + "0", ""} {
		opt := f.approved(planned)
		opt.Head, opt.Engine = head, counting
		rep, err := Apply(ctx, opt)
		if err != nil {
			t.Fatalf("-head %q: %v", head, err)
		}
		f.planChanged(rep, ran())
		// Nothing was planned, so the report has no plan to approve, and it
		// does not name what the head stands for now.
		if rep.Transaction != nil || rep.HeadSHA != "" || len(rep.Findings) != 1 || rep.Findings[0].NextActions[0].Action != "reapprove" ||
			len(rep.Findings[0].NextActions[0].Command) != 0 {
			t.Errorf("-head %q: %+v", head, rep)
		}
		if head != "" && strings.Contains(rep.Findings[0].Message, strings.TrimSpace(head)) {
			t.Errorf("-head %q is in the message: %s", head, rep.Findings[0].Message)
		}
		if _, err := os.Stat(calls); !os.IsNotExist(err) {
			t.Fatalf("-head %q: an engine was started: %v", head, err)
		}
		if all := f.attempts(); len(all) != 0 {
			t.Errorf("-head %q: attempts %+v", head, all)
		}
	}
	// Without a digest nobody approved a commit: a name is taken as it is.
	opt := f.options("hook")
	opt.Engine = counting
	if rep := f.apply(opt); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || ran() != "approved" {
		t.Errorf("-auto-approve with a branch: %+v", rep)
	}
}

func TestUnnamedCommit(t *testing.T) {
	sha1, sha256 := strings.Repeat("0123456789", 4), strings.Repeat("0123456789abcdef", 4)
	for _, c := range []struct {
		opt  ApplyOptions
		want bool
	}{
		{ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: sha1}}, false},
		{ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: sha256}}, false},
		{ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: "main"}}, true},
		{ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: sha1 + "\n"}}, true},
		{ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: sha1[:38] + "zz"}}, true},
		{ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: sha256[:50]}}, true},
		{ApplyOptions{Digest: "sha256:x", AutoApprove: true, PlanOptions: PlanOptions{Head: "main"}}, false},
		{ApplyOptions{AutoApprove: true, PlanOptions: PlanOptions{Head: "main"}}, false},
		// Without either nothing is applied: the plan is shown for approval.
		{ApplyOptions{PlanOptions: PlanOptions{Head: "main"}}, false},
	} {
		if got := c.opt.unnamedCommit(); (got != nil) != c.want {
			t.Errorf("%+v: %+v", c.opt, got)
		}
	}
}

// The plan says what an approval of it is: the commit and the digest, as the
// apply takes them. And it says, as a note, that the change runs code that
// the plan does not show.
func TestPlanSaysWhatToApprove(t *testing.T) {
	f, _ := hookFixture(t)
	rep := f.plan("hook", f.c)
	want := []string{"tfbraid", "apply", "-head", f.sha("hook"), "-digest", rep.Transaction.PlanDigest}
	if rep.Result != report.OK || !slices.Equal(rep.ApplyCommand, want) {
		t.Errorf("apply_command %v, want %v", rep.ApplyCommand, want)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Code != "OPAQUE_EFFECT" || rep.Findings[0].Blocking ||
		!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.hook"}) {
		t.Errorf("findings %+v", rep.Findings)
	}
	comment := rep.Markdown()
	for _, text := range []string{"`" + f.sha("hook") + "`", "tfbraid apply -head " + f.sha("hook") + " -digest " + rep.Transaction.PlanDigest, "**Note: OPAQUE_EFFECT.**"} {
		if !strings.Contains(comment, text) {
			t.Errorf("the comment lacks %q:\n%s", text, comment)
		}
	}
	// A change that runs nothing has no such note, and the apply that
	// follows an approval is that of its report.
	plain := f.plan("d", f.c)
	if len(plain.Findings) != 0 || len(plain.ApplyCommand) != 6 {
		t.Fatalf("%+v", plain)
	}
	opt := f.options("d")
	opt.Head, opt.AutoApprove, opt.Digest = plain.ApplyCommand[3], false, plain.ApplyCommand[5]
	if rep := f.apply(opt); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || len(rep.ApplyCommand) != 0 {
		t.Errorf("%+v", rep)
	}
}

// moduleRepo is a repository of a module, apart from the one of the fixture,
// whose resource runs a script of the module when it is created.
func moduleRepo(f *fixture) (dir string, source string) {
	f.t.Helper()
	dir = f.t.TempDir()
	f.run(dir, "git", "init", "-q", "-b", "main")
	for name, src := range map[string]string{
		"main.tf": `resource "terraform_data" "m" {
  input = "m1"
  provisioner "local-exec" {
    command = "sh ${path.module}/run.sh"
  }
}`,
		"run.sh": `echo approved >> "$TFBRAID_TEST_RAN"` + "\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.run(dir, "git", "add", "-A")
	f.run(dir, "git", "commit", "-q", "-m", "module")
	return dir, "git::file://" + filepath.ToSlash(dir) + "?ref=main"
}

// What init downloads is no part of a commit. A module that is named by a
// branch or a tag can change after the approval, with the commit as it was:
// the digest covers what was downloaded, so the plan is then another one.
func TestApprovalBindsWhatInitDownloads(t *testing.T) {
	f := newApplyFixture(t)
	out := filepath.Join(t.TempDir(), "ran")
	t.Setenv("TFBRAID_TEST_RAN", out)
	ran := func() string {
		data, _ := os.ReadFile(out)
		return strings.Join(strings.Fields(string(data)), " ")
	}
	module, source := moduleRepo(f.fixture)
	f.branch("hook", map[string]string{"call.tf": `module "m" {
  source = "` + source + `"
}`})
	planned := f.plan("hook", f.c)
	if planned.Result != report.OK || !strings.Contains(writes(planned), "create diff") {
		t.Fatalf("%+v", planned)
	}
	// The same download gives the same digest.
	if again := f.plan("hook", f.c); again.Transaction.PlanDigest != planned.Transaction.PlanDigest {
		t.Fatalf("the digest of the same plan changed: %s, %s", planned.Transaction.PlanDigest, again.Transaction.PlanDigest)
	}
	// The branch of the module moves; the pull request does not.
	if err := os.WriteFile(filepath.Join(module, "run.sh"), []byte(`echo changed >> "$TFBRAID_TEST_RAN"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(module, "git", "commit", "-q", "-a", "-m", "moved")
	rep := f.apply(f.approved(planned))
	f.planChanged(rep, ran())
	if rep.Transaction == nil || rep.Transaction.PlanDigest == planned.Transaction.PlanDigest {
		t.Errorf("%+v", rep)
	}
	// Back at what was approved, the approval holds.
	f.run(module, "git", "reset", "-q", "--hard", "HEAD~1")
	if rep := f.apply(f.approved(planned)); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || ran() != "approved" {
		t.Errorf("%+v, ran %q", rep, ran())
	}
}

func TestFetched(t *testing.T) {
	write := func(t *testing.T, root string, files map[string]string) {
		t.Helper()
		for name, content := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	const lock = `# This file is maintained automatically by "terraform init".
provider "registry.terraform.io/hashicorp/aws" {
  version     = "5.1.0"
  constraints = "~> 5.0"
  hashes = [
    "h1:aaa=",
    "zh:bbb",
  ]
}
provider "registry.terraform.io/hashicorp/null" {
  version = "3.2.1"
  hashes  = ["h1:ccc="]
}
`
	const manifest = `{"Modules":[{"Key":"","Source":"","Dir":"."},{"Key":"local","Source":"./modules/local","Dir":"modules/local"},` +
		`{"Key":"net","Source":"registry.terraform.io/acme/net/aws","Version":"1.2.3","Dir":".terraform/modules/net"},` +
		`{"Key":"sub","Source":"git::https://example.invalid/m.git//a?ref=main","Dir":".terraform/modules/sub/a"}]}`
	files := map[string]string{
		"main.tf": "", ".terraform.lock.hcl": lock, "modules/local/main.tf": "local",
		".terraform/modules/modules.json":   manifest,
		".terraform/modules/net/main.tf":    "net",
		".terraform/modules/sub/a/main.tf":  "a",
		".terraform/modules/sub/b/run.sh":   "b",
		".terraform/modules/sub/.git/HEAD":  "ref: refs/heads/main",
		".terraform/modules/sub/.git/index": "1",
		".terraform/modules/unused/main.tf": "left by an earlier init",
		".terraform/providers/x/y/provider": "binary",
		".terraform/terraform.tfstate":      "{}",
	}
	stage := func(t *testing.T, change func(root string)) string {
		t.Helper()
		root := t.TempDir()
		write(t, root, files)
		if err := os.Symlink("../b/run.sh", filepath.Join(root, ".terraform/modules/sub/a/link")); err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(root)
		}
		got, err := fetched(root)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	same := stage(t, nil)
	if same == "" || same != stage(t, nil) {
		t.Fatalf("the same content gives %q, then another digest", same)
	}
	replace := func(name, old, new string) func(string) {
		return func(root string) {
			t.Helper()
			data, err := os.ReadFile(filepath.Join(root, name))
			if err != nil || !strings.Contains(string(data), old) {
				t.Fatalf("%s: %v", name, err)
			}
			write(t, root, map[string]string{name: strings.Replace(string(data), old, new, 1)})
		}
	}
	for name, change := range map[string]func(root string){
		"another version of a provider":              replace(".terraform.lock.hcl", `"5.1.0"`, `"5.1.1"`),
		"another provider":                           replace(".terraform.lock.hcl", "hashicorp/null", "example/null"),
		"another version of a module":                replace(".terraform/modules/modules.json", "1.2.3", "1.2.4"),
		"another source of a module":                 replace(".terraform/modules/modules.json", "ref=main", "ref=other"),
		"a file of a module":                         replace(".terraform/modules/net/main.tf", "net", "changed"),
		"a file beside the directory that is called": replace(".terraform/modules/sub/b/run.sh", "b", "changed"),
		"a new file":                                 func(root string) { write(t, root, map[string]string{".terraform/modules/net/new.sh": ""}) },
		"a file that can be run": func(root string) {
			if err := os.Chmod(filepath.Join(root, ".terraform/modules/sub/b/run.sh"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"the target of a link": func(root string) {
			link := filepath.Join(root, ".terraform/modules/sub/a/link")
			if err := errors.Join(os.Remove(link), os.Symlink("/bin/sh", link)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		if got := stage(t, change); got == same || got == "" {
			t.Errorf("%s: the digest is the same", name)
		}
	}
	for name, change := range map[string]func(root string){
		"the hashes of the lock file":     replace(".terraform.lock.hcl", "h1:aaa=", "h1:ddd="),
		"what git keeps of a download":    replace(".terraform/modules/sub/.git/index", "1", "2"),
		"a module at a local path":        replace("modules/local/main.tf", "local", "changed"),
		"a download that no call names":   replace(".terraform/modules/unused/main.tf", "left", "kept"),
		"the configuration of the commit": replace("main.tf", "", "locals {}"),
		"the order of the manifest": func(root string) {
			write(t, root, map[string]string{".terraform/modules/modules.json": `{"Modules":[` +
				`{"Key":"sub","Source":"git::https://example.invalid/m.git//a?ref=main","Dir":".terraform/modules/sub/a"},` +
				`{"Key":"net","Source":"registry.terraform.io/acme/net/aws","Version":"1.2.3","Dir":".terraform/modules/net"},` +
				`{"Key":"","Source":"","Dir":"."},{"Key":"local","Source":"./modules/local","Dir":"modules/local"}]}`})
		},
	} {
		if got := stage(t, change); got != same {
			t.Errorf("%s: the digest changed", name)
		}
	}
	// Nothing fetched: nothing to bind, and the digest of a plan is that of
	// its writes.
	root := t.TempDir()
	write(t, root, map[string]string{"main.tf": "", ".terraform/modules/modules.json": `{"Modules":[{"Key":"","Source":"","Dir":"."},{"Key":"local","Source":"./m","Dir":"m"}]}`})
	if got, err := fetched(root); err != nil || got != "" {
		t.Errorf("nothing fetched: %q, %v", got, err)
	}
	key := []byte("key")
	if planDigest(key, nil, bound{}) != "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Error("a plan that binds nothing more has another digest than up to v0.2.4")
	}
	digests := []string{
		planDigest(key, nil, bound{}), planDigest(key, nil, bound{tree: "a"}), planDigest(key, nil, bound{tree: "b"}),
		planDigest(key, nil, bound{fetched: "a"}), planDigest(key, nil, bound{tree: "a", fetched: "a"}), planDigest(key, nil, bound{tree: "a", fetched: "b"}),
		planDigest([]byte("other"), nil, bound{tree: "a", fetched: "a"}),
	}
	slices.Sort(digests)
	if len(slices.Compact(digests)) != 7 {
		t.Errorf("digests of different content are the same: %v", digests)
	}
}
