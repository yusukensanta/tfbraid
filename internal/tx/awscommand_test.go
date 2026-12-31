//go:build linux

package tx

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/errtext"
	"github.com/yusukensanta/tfbraid/internal/report"
)

// While another commit than the base is checked out, the command of a
// credential_process passes only as a program outside of the checkout with
// plain arguments that name nothing in it. A command that names a file or a
// directory of the checkout is refused as the base has that file, and so is a
// command that tfbraid cannot read for the files that it runs. Where the
// checkout is the base, the same commands pass.
func TestACommandOfSettingsWhileAnotherCommitIsCheckedOut(t *testing.T) {
	noSettingsOfAWS(t)
	// The change alters ci/lib.sh alone: every file that a command names
	// plainly is as the base has it.
	repo := gitRepo(t, `
mkdir -p root ci/creds bin prod/x root/staging; touch prod/x/main.tf root/staging/main.tf; echo true > live; ln -s live current; ln -s prod stage; touch root/main.tf; echo '. ci/lib.sh' > ci/creds.sh; echo true > ci/lib.sh; echo true > creds.sh; echo true > root/local.sh
echo 'package main' > ci/creds/main.go; echo '{}' > ci/helper.json; echo true > bin/intool; chmod +x bin/intool ci/*.sh; ln -s creds.sh ci/link
printf 'made\n' > .gitignore; git add -A; git commit -q -m base; git checkout -q -b change
echo false > ci/lib.sh; git commit -q -a -m change; echo true > made`)
	out := t.TempDir()
	if err := os.MkdirAll(filepath.Join(out, "a b"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"run.sh", "a b/helper"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte("true"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(repo, "ci", "creds.sh"), filepath.Join(out, "in")); err != nil {
		t.Fatal(err)
	}
	// A directory of the repository is in PATH, by a whole path and by one
	// from the directory that the command runs in.
	t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Join(repo, "bin")+string(os.PathListSeparator)+"../ci")
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	var reports []report.Report
	const names, unread, passes = "a file or a directory of the repository or in the checkout", "cannot be read for the files that it runs", ""
	for command, want := range map[string]string{
		// What the base has, and what it reads is of the change.
		"./ci/creds.sh":      names,
		"ci/creds.sh --json": names,
		`"ci/creds.sh" x`:    names,
		filepath.Join(repo, "ci", "creds.sh") + " x":     names,
		"ci/../ci/creds.sh":                              names,
		"ci/link":                                        names,
		filepath.Join(out, "in"):                         names,
		"/usr/bin/helper --config=ci/helper.json":        names,
		"/usr/bin/helper --config ../ci/helper.json":     names,
		"/usr/bin/helper --set=config=ci/helper.json":    names,
		"/usr/bin/helper " + filepath.Join(repo, "made"): names,
		"/usr/bin/helper made":                           names,
		"/usr/bin/helper --dir .":                        names,
		"/usr/bin/helper --dir=" + repo:                  names,
		// A word without a directory, in the directories that the command runs in.
		"sh creds.sh":                names,
		"sh local.sh":                names,
		"creds.sh":                   names,
		"/usr/bin/helper ci":         passes,
		"/usr/bin/helper 'run ci'":   passes,
		"/usr/bin/helper 'run live'": names,
		// The program, in the directories of PATH.
		"intool --json": names,
		"lib.sh":        names,
		// A variable for the command.
		"env BASH_ENV=ci/lib.sh bash -c true":       names,
		"BASH_ENV=ci/lib.sh /usr/bin/helper":        names,
		"PATH=/usr/bin:ci helper":                   names,
		"LD_PRELOAD=" + repo + "/made /usr/bin/aws": names,
		// Directories.
		"go run ./ci/creds":             names,
		"/usr/bin/helper -C ci/creds x": names,
		"make -s creds":                 unread,
		"python3 -m ci.creds":           unread,
		// Signs of a shell.
		"$GITHUB_WORKSPACE/ci/lib.sh":                  unread,
		`"${GITHUB_WORKSPACE}/ci/lib.sh"`:              unread,
		"sh ci/lib.sh|cat":                             unread,
		"node ci/lib.sh;true":                          unread,
		"(ci/lib.sh)":                                  unread,
		"/usr/bin/helper `ci/lib.sh`":                  unread,
		"/usr/bin/helper && ci/lib.sh":                 unread, // as without the blanks: one finding for one way to write it
		"/usr/bin/helper&&ci/lib.sh":                   unread,
		"/usr/bin/helper <ci/lib.sh":                   unread,
		"/usr/bin/helper 2>/dev/null":                  unread,
		"/usr/bin/helper c?/lib.sh":                    unread,
		"/usr/bin/helper c*":                           unread,
		"/usr/bin/helper [c]i/lib.sh":                  unread,
		"/usr/bin/helper {ci,x}/lib.sh":                unread,
		`c\i/lib.sh`:                                   unread,
		"~/bin/helper":                                 unread,
		"/usr/bin/helper x #y":                         unread,
		"/usr/bin/helper 'not closed":                  unread,
		`/usr/bin/helper "not closed`:                  unread,
		`/usr/bin/helper 'a;b'`:                        unread,
		"/usr/bin/helper " + strings.Repeat("x ", 300): unread,
		// A program that takes what it runs from elsewhere.
		"sh -c 'cd ci && ./lib.sh'":              unread,
		`sh -c "exec /usr/bin/helper"`:           unread,
		"bash -c true":                           unread,
		"/bin/sh /opt/creds.sh":                  unread,
		"/usr/bin/python3.12 /opt/creds.py":      unread,
		"Node.EXE /opt/creds.js":                 unread,
		"make":                                   unread,
		"go run example.invalid/creds@latest":    unread,
		"npx creds":                              unread,
		"aws-vault exec prod -- python3 -m x":    unread,
		"/usr/bin/helper 'bash x'":               unread,
		"exec /usr/local/bin/creds":              unread,
		"env /usr/local/bin/creds":               unread,
		"X=1 env /usr/local/bin/creds":           unread,
		"timeout 5 /usr/local/bin/creds":         unread,
		"just creds":                             unread,
		"eval /usr/local/bin/creds":              unread,
		"/usr/bin/helper x eval /usr/bin/helper": passes,
		// A variable that is added to.
		"PATH+=:../ci intool": names,
		"PATH+=../ci x":       names,
		// A name alone that a directory of PATH in the checkout has, at any place.
		"aws-vault exec prod -- intool": names,
		"chronic intool":                names,
		"/usr/bin/helper intool":        names,
		"/usr/bin/helper --run=intool":  names,
		"/usr/bin/helper x lib.sh":      names,
		// The three kinds of names.
		"creds-helper --prompt osascript":                     unread,
		"creds-helper --prompt=osascript":                     unread,
		"/usr/bin/helper --shell=/bin/bash":                   unread,
		"bash-5.2 /opt/creds":                                 unread,
		"qemu-x86_64 /opt/creds":                              unread,
		"aws-vault exec prod -- terraform output":             unread,
		"aws-vault exec prod -- env X=1 /usr/local/bin/creds": unread,
		"terraform output -json":                              unread,
		"/usr/local/bin/terraform1.9 output":                  unread,
		"kubectl get secret":                                  unread,
		"nix-shell prod":                                      unread,
		"chronic /usr/local/bin/creds":                        unread,
		"X=1 Y+=2 sudo /usr/local/bin/creds":                  unread,
		// What passes.
		"aws-vault exec prod --json":                                       passes, // beside a directory prod
		"aws-vault exec staging --json":                                    passes, // beside one in the root module
		"aws-vault exec stage --json":                                      passes, // a link to a directory
		"aws-vault exec live --json":                                       names,  // beside a file
		"aws-vault exec current --json":                                    names,  // a link to a file
		"/usr/local/bin/tool ./prod":                                       names,
		"/usr/local/bin/tool prod/":                                        names,
		"/usr/local/bin/tool prod/x":                                       names,
		"/usr/local/bin/tool --env=prod":                                   names,
		"/usr/local/bin/tool ..":                                           names,
		"ENV=prod /usr/local/bin/tool":                                     names,
		"prod --json":                                                      names, // as the program
		"/usr/local/bin/creds --profile x":                                 passes,
		filepath.Join(out, "run.sh") + " x":                                passes,
		`"` + filepath.Join(out, "a b", "helper") + `" --name "a b" 'c d'`: passes,
		"X=1 Y=/opt/y:/opt/z /usr/local/bin/creds":                         passes,
		"aws-vault exec prod --json --role arn:aws:iam::123456789012:role/r --url=https://example.invalid/ci/lib.sh -ci/lib.sh": passes,
		"creds-helper --profile task exec just env":                                        passes,
		"aws-vault exec terraform --json":                                                  passes,
		"granted credential-process --profile terraform":                                   passes,
		"granted credential-process --role-arn arn:aws:iam::123456789012:role/terraform":   passes,
		"granted credential-process --role-arn arn:aws:iam::123456789012:role/bash":        passes, // a word with a colon is no name of a program
		"creds-helper --profile go":                                                        passes,
		"creds-helper --session-name make":                                                 passes,
		"creds-helper --profile=terraform --wrap=env":                                      passes,
		"some-unknown-wrapper terraform output":                                            passes, // what a program outside does with its arguments is not followed
		"aws-vault export --format=json prod":                                              passes,
		"granted credential-process --profile x":                                           passes,
		"saml2aws login --credential-process --role arn:aws:iam::1:role/Admin --profile x": passes,
		"aws-sso-util credential-process --profile name":                                   passes,
		"op read op://Private/aws/credential":                                              passes,
		"op item get aws --format json":                                                    passes,
		"gcloud auth print-identity-token":                                                 passes,
		"vault read -format=json aws/creds/role":                                           passes,
		`"/path/to/credentials.sh" parameterWithoutSpaces "parameter with spaces"`:         passes,
		"go2rtc --json":   passes,
		"go-creds --json": passes,
		"aws configure export-credentials --profile x --format process": passes,
		"/usr/bin/helper none/lib.sh ci/none":                           passes,
		"":                                                              passes,
	} {
		t.Run(command, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "settings")
			if err := os.WriteFile(file, []byte("[profile p]\nregion = r\ncredential_process = "+command+" --mark n0t-for-the-log\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(command, "#y") || strings.Contains(command, "not closed") || command == "" || command == "make" {
				if err := os.WriteFile(file, []byte("[profile p]\ncredential_process = "+command+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("AWS_CONFIG_FILE", file)
			err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main")
			if (err != nil) != (want != passes) || err != nil && !strings.Contains(err.Error(), want) {
				t.Fatalf("want %q: %v", want, err)
			}
			if err == nil {
				return
			}
			if !strings.Contains(err.Error(), "the command that the setting credential_process of a file with settings of AWS names") || !strings.Contains(err.Error(), "nother commit than the base is checked out") {
				t.Errorf("it does not say what was refused: %v", err)
			}
			// Only the word that is refused is in the log, and nothing of the command in a report.
			if strings.Contains(err.Error(), "n0t-for-the-log") || strings.Contains(errtext.Public(err), "ci") || strings.Contains(errtext.Public(err), repo) {
				t.Errorf("more of the command than the word: %v\n%s", err, errtext.Public(err))
			}
			// plan, apply, rollback and reconcile answer with the finding.
			rep, refused := Refused("apply", plainTime, err, nil)
			if !refused || rep.Result != report.Blocked || rep.ExitCode() != 3 || len(rep.Findings) != 1 {
				t.Fatalf("%v %+v", refused, rep)
			}
			f := rep.Findings[0]
			says := map[string]string{names: "A word of the command stands for a file or a directory of the repository", unread: "tfbraid cannot read the command for the files that it runs"}[want]
			if f.Code != "SETTINGS_IN_REPOSITORY" || !f.Blocking || !reflect.DeepEqual(f.NextActions, askHuman()) || !strings.Contains(f.Message, says) ||
				(len(f.Keys) > 0) != (want == names) || strings.Contains(f.Message, repo) || strings.Contains(f.Message, "n0t-for-the-log") {
				t.Errorf("%+v", f)
			}
			reports = append(reports, rep)
			// The checkout as the base: nothing is of a change.
			if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "HEAD"); err != nil {
				t.Errorf("with the checkout as the base: %v", err)
			}
		})
	}
	// The key is the file in the repository, or the directory.
	for command, key := range map[string]string{"sh ci/creds.sh": "cfg:file:ci/creds.sh", "go run ./ci/creds": "cfg:file:ci/creds", "sh local.sh": "cfg:file:root/local.sh", "intool": "cfg:file:bin/intool"} {
		file := filepath.Join(t.TempDir(), "settings")
		if err := os.WriteFile(file, []byte("[default]\ncredential_process="+command+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
		rep, _ := Refused("plan", plainTime, CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"), nil)
		if len(rep.Findings) != 1 || !reflect.DeepEqual(rep.Findings[0].Keys, []report.Key{{Key: key, Mode: "r"}}) {
			t.Errorf("%s: %+v", command, rep.Findings)
		}
	}
	// In a checkout of the base, a file that a command names is compared as before.
	file := filepath.Join(t.TempDir(), "settings")
	if err := os.WriteFile(file, []byte("[default]\ncredential_process = sh ci/creds.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
	gitScript(t, repo, "git checkout -q -f main")
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
		t.Errorf("in a checkout of the base: %v", err)
	}
	// A file that git does not track is of the job, and changes nothing of that.
	gitScript(t, repo, "echo t > made; echo t > root/untracked")
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
		t.Errorf("in a checkout of the base, with files of the job: %v", err)
	}
	// The commit is the base, and a file that git tracks is not as the commit
	// has it: in the work tree, in the index alone, or by a merge that is not
	// committed. The files can be of a change then, and the command is read
	// as with another commit. One that names nothing of the checkout passes.
	outside := filepath.Join(t.TempDir(), "settings")
	if err := os.WriteFile(outside, []byte("[default]\ncredential_process = /usr/local/bin/creds --json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"another file in the work tree": "echo false > ci/lib.sh",
		"the file itself":               "echo other > ci/creds.sh",
		"in the index alone":            "echo false > ci/lib.sh; git add ci/lib.sh; echo true > ci/lib.sh",
		"a file that is gone":           "rm ci/helper.json",
		"a merge that is not committed": "git merge -q --no-commit --no-ff change",
	} {
		gitScript(t, repo, "git merge --abort 2>/dev/null || true; git reset -q --hard main; "+script)
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
		if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err == nil || !strings.Contains(err.Error(), names) || !strings.Contains(err.Error(), "the files here are not those of the commit") {
			t.Errorf("%s, in a checkout of the base: %v", name, err)
		}
		t.Setenv("AWS_SHARED_CREDENTIALS_FILE", outside)
		if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
			t.Errorf("%s, and a program outside: %v", name, err)
		}
	}
	gitScript(t, repo, "git merge --abort 2>/dev/null || true; git reset -q --hard main")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", file)
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
		t.Errorf("in a checkout of the base again: %v", err)
	}
	t.Chdir(wd)
	for _, rep := range reports {
		validReport(t, rep)
	}
}

func TestNameOfProgram(t *testing.T) {
	for word, want := range map[string]string{
		"sh": "sh", "/bin/Bash": "bash", "python3.12": "python", "/usr/bin/python3": "python", "Node.EXE": "node", "pip3": "pip",
		"bash-5.2": "bash", "python-3.12": "python", "python3.12m": "python", "python3.12-dbg": "python", "node-18": "node", "sh.distrib": "sh",
		"python3.12dm.exe": "python", "perl5.36.0": "perl", "ruby3.2-static": "ruby", "bash.real": "bash", "terraform1.9": "terraform", "terraform_1.9": "terraform_",
		"aws-vault": "aws-vault", "go-creds": "go-creds", "go2rtc": "go2rtc", "s3cmd": "s3cmd", "python3-config": "python3-config", "123": "123", ".exe": ".exe",
		"arn:aws:iam::1:role/bash": "", "op://x/sh": "", "https://example.invalid/sh": "", "": "",
	} {
		if got, ok := nameOfProgram(word); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", word, got, ok, want)
		}
	}
	// Each kind says what the word is taken for, and where such a name counts.
	for command, says := range map[string]string{
		"creds --prompt=osascript": `the word "--prompt=osascript" is taken for a shell or an interpreter`,
		"terraform output":         `the word "terraform" is taken for a tool that builds or runs a project`,
		"creds x -- make":          `the word "make" is taken for a tool that builds or runs a project`,
		"chronic creds":            `the word "chronic" is taken for a program that runs the command behind it`,
	} {
		err := commandOutsideOfCheckout(t.TempDir(), command, "the setting", func(string) []string { return nil })
		if err == nil || !strings.Contains(err.Error(), says) || !strings.Contains(err.Error(), "Name a program outside of the checkout by its whole path") || !strings.Contains(err.Error(), "a script outside of the checkout") {
			t.Errorf("%s: %v", command, err)
		}
	}
}
