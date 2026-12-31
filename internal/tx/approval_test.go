package tx

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/config"
	"github.com/yusukensanta/tfbraid/internal/registry"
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
			// It is the plan that an approval is asked for now, so it says
			// like a plan that the change runs code that no plan shows.
			if len(rep.Findings) != 2 || rep.Findings[0].Code != "OPAQUE_EFFECT" || rep.Findings[0].Blocking ||
				!slices.Equal(rep.Findings[0].Addresses, []string{"terraform_data.hook"}) {
				t.Errorf("the findings of an apply whose plan has changed: %+v", rep.Findings)
			}
			// The commit that was approved is applied as it was approved.
			if rep := f.apply(f.approved(planned)); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || ran() != "approved" || len(rep.Findings) != 0 {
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

// The head of an approval is refused by its form, and by what git makes of
// it: it has to be the ID of a commit, and nothing that only looks like one.
func TestRefuseHead(t *testing.T) {
	long := strings.Repeat("0123456789abcdef", 4) // 64 digits: in a repository of SHA-1, a name
	repo := gitRepo(t, `
echo one > a; git add -A; git commit -q -m one
git tag -a -m annotated v1
git tag `+long+`
echo two > a; git commit -q -a -m two
`)
	one := gitScript(t, repo, "git rev-parse HEAD~1")
	two := gitScript(t, repo, "git rev-parse HEAD")
	tagObject := gitScript(t, repo, "git rev-parse refs/tags/v1")
	unknown := strings.Repeat("0123456789", 4)
	for _, c := range []struct {
		name string
		opt  ApplyOptions
		want bool
	}{
		{"the commit", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: two}}, false},
		{"an older commit", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: one}}, false},
		{"a branch", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: "main"}}, true},
		{"HEAD", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: "HEAD"}}, true},
		{"an ID and a line break", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: two + "\n"}}, true},
		{"an ID with other letters", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: two[:38] + "zz"}}, true},
		{"a short ID", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: two[:12]}}, true},
		{"an ID in capitals", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: strings.ToUpper(two)}}, true},
		// The form of an ID, and git resolves it to another object.
		{"a tag whose name has the form of an ID", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: long}}, true},
		{"the ID of an annotated tag", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: tagObject}}, true},
		// What git does not know is for the plan to say, with git's error.
		{"an ID that the clone does not have", ApplyOptions{Digest: "sha256:x", PlanOptions: PlanOptions{Head: unknown}}, false},
		{"a name, with -auto-approve", ApplyOptions{Digest: "sha256:x", AutoApprove: true, PlanOptions: PlanOptions{Head: "main"}}, false},
		{"a name, with -auto-approve alone", ApplyOptions{AutoApprove: true, PlanOptions: PlanOptions{Head: long}}, false},
		// Without either nothing is applied: the plan is shown for approval.
		{"a name, without an approval", ApplyOptions{PlanOptions: PlanOptions{Head: "main"}}, false},
	} {
		var log strings.Builder
		c.opt.Dir, c.opt.Log = repo, &log
		rep, refused := c.opt.RefuseHead(ctx)
		if refused != c.want {
			t.Errorf("%s: refused %t, want %t", c.name, refused, c.want)
		}
		// What was given is in the log of the run, quoted where it is no ID,
		// and with the commit that git made of it where it is one; the
		// report says the rule and repeats nothing of it.
		given := strconv.Quote(c.opt.Head)
		if config.WholeID(c.opt.Head) {
			given = "git resolves " + c.opt.Head + " to another object, the commit " + one
		}
		if said := strings.Contains(log.String(), "the head of an apply with -digest has to be") && strings.Contains(log.String(), given); said != refused {
			t.Errorf("%s: the log says %q", c.name, log.String())
		}
		if refused && c.opt.Head != "" && strings.Contains(rep.Findings[0].Message, c.opt.Head) {
			t.Errorf("%s: the finding repeats what was given: %s", c.name, rep.Findings[0].Message)
		}
		if refused && (rep.Result != report.Blocked || rep.Command != "apply" || rep.HeadSHA != "" || rep.Transaction != nil ||
			len(rep.Findings) != 1 || rep.Findings[0].Code != "PLAN_CHANGED" || len(rep.Findings[0].NextActions[0].Command) != 0 ||
			strings.Contains(rep.Findings[0].Message, one) || strings.Contains(rep.Findings[0].Message, two)) {
			t.Errorf("%s: %+v", c.name, rep)
		}
	}
}

// The form of an ID does not make an ID. In a repository of SHA-1, a tag can
// have a name of 64 hexadecimal digits, and it can stand for a commit that
// nobody approved; and the ID of an annotated tag is the ID of an object that
// names a commit. Neither is planned: no engine starts.
func TestApprovalIsOfTheCommitThatGitResolves(t *testing.T) {
	f, ran := hookFixture(t)
	planned := f.plan("hook", f.c)
	calls := filepath.Join(t.TempDir(), "calls")
	counting := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(counting, []byte("#!/bin/sh\necho \"$1\" >> '"+calls+"'\nexec '"+f.bin+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The pull request moves on, and names of the form of an ID stand for
	// its new commit.
	f.run(f.repo, "git", "checkout", "-q", "hook")
	f.commit(map[string]string{"hook.sh": `echo changed >> "$TFBRAID_TEST_RAN"` + "\n"})
	f.run(f.repo, "git", "checkout", "-q", "main")
	name := strings.Repeat("0123456789abcdef", 4)
	f.run(f.repo, "git", "tag", name, "hook")
	f.run(f.repo, "git", "tag", "-a", "-m", "annotated", "v1", "hook")
	tagObject := strings.TrimSpace(f.run(f.repo, "git", "rev-parse", "refs/tags/v1"))
	for what, head := range map[string]string{"a tag whose name has the form of an ID": name, "the ID of an annotated tag": tagObject} {
		opt := f.approved(planned)
		opt.Head, opt.Engine = head, counting
		rep, err := Apply(ctx, opt)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		f.planChanged(rep, ran())
		if rep.Transaction != nil || rep.HeadSHA != "" || len(rep.Findings) != 1 {
			t.Errorf("%s: %+v", what, rep)
		}
		if data, _ := os.ReadFile(calls); len(data) != 0 {
			t.Fatalf("%s: an engine was started for a head that is no commit ID: %s", what, strings.Join(strings.Fields(string(data)), " "))
		}
	}
	// The same where the plan resolves the head for use: that answer counts,
	// should a tag of the name appear after the apply was let in.
	opt := f.approved(planned)
	opt.Head, opt.Engine, opt.exactHead = name, counting, true
	p, err := prepare(ctx, opt.PlanOptions, t.TempDir(), "apply")
	if err != nil || p.rep.Result != report.Blocked || len(p.rep.Findings) != 1 || p.rep.Findings[0].Code != "PLAN_CHANGED" || p.rep.HeadSHA != "" {
		t.Errorf("the plan of a head that is a name: %+v, %v", p.rep, err)
	}
	if data, _ := os.ReadFile(calls); len(data) != 0 {
		t.Errorf("an engine was started: %s", data)
	}
}

// An ID stands for the object that has it. A clone can hold refs/replace,
// which make git read another object under an ID: tfbraid does not follow
// them, so the commit that was approved is the commit that is planned.
func TestApprovalIgnoresReplacedObjects(t *testing.T) {
	f, ran := hookFixture(t)
	planned := f.plan("hook", f.c)
	approved := f.sha("hook")
	f.run(f.repo, "git", "checkout", "-q", "-b", "other", "hook")
	f.commit(map[string]string{"hook.sh": `echo changed >> "$TFBRAID_TEST_RAN"` + "\n"})
	f.run(f.repo, "git", "checkout", "-q", "main")
	f.run(f.repo, "git", "replace", approved, f.sha("other"))
	if rep := f.apply(f.approved(planned)); rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || ran() != "approved" || rep.HeadSHA != approved {
		t.Errorf("%+v, ran %q", rep, ran())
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

// A rollback and the repair of reconcile run the code of the base branch,
// which is trusted, and take no commit from outside of it: their digest
// covers no tree, and holds when the base branch moves on between the plan
// and its approval.
func TestDigestWithoutATreeHoldsWhenTheBaseMovesOn(t *testing.T) {
	actor := registry.Actor{Kind: "agent", Name: "test"}
	t.Run("rollback", func(t *testing.T) {
		f := newApplyFixture(t)
		id := f.apply(f.options("d")).Transaction.ID
		opt := f.rollbackOptions(id)
		opt.AutoApprove = false
		planned := f.rollback(opt)
		if planned.Result != report.Blocked || planned.Transaction == nil || writes(planned) != "d update diff" {
			t.Fatalf("%+v %+v", planned, planned.Findings)
		}
		f.commit(map[string]string{"notes.md": "the base branch moves on\n"})
		opt.Digest = planned.Transaction.PlanDigest
		rep := f.rollback(opt)
		if rep.Result != report.OK || rep.Transaction.Status != "COMMITTED" || rep.Transaction.PlanDigest != opt.Digest {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
		// Both reports name the type of the writes that the policy has no
		// rule for, as those of a plan and an apply do.
		for name, r := range map[string]report.Report{"planned": planned, "rolled back": rep} {
			if !slices.Equal(r.TypesWithoutRule, []string{"terraform_data"}) || !strings.Contains(r.Markdown(), "`terraform_data`. ") {
				t.Errorf("%s: types without a rule %q\n%s", name, r.TypesWithoutRule, r.Markdown())
			}
		}
	})
	t.Run("repair", func(t *testing.T) {
		f := newApplyFixture(t)
		// The base branch wants another e than the resources have.
		f.commit(map[string]string{"e.tf": `resource "terraform_data" "e" { input = "e9" }`})
		planned := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor})
		if planned.Result != report.Blocked || planned.Transaction == nil || planned.Transaction.Kind != "repair" {
			t.Fatalf("%+v %+v", planned, planned.Findings)
		}
		f.commit(map[string]string{"notes.md": "the base branch moves on\n"})
		rep := f.reconcile(ReconcileOptions{Engine: f.bin, Apply: true, Actor: actor, Digest: planned.Transaction.PlanDigest})
		if rep.Result != report.OK || rep.Transaction == nil || rep.Transaction.Status != "LANDED" || rep.Transaction.PlanDigest != planned.Transaction.PlanDigest {
			t.Errorf("%+v %+v", rep, rep.Findings)
		}
		if got := f.state(); !strings.Contains(got, "e=e9") {
			t.Errorf("state: %s", got)
		}
	})
}

// fetched is the digest of what init fetched (fetchedBy).
func fetched(root string) (string, error) {
	set, err := fetchedBy(root)
	return set.digest, err
}
