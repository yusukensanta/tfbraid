//go:build linux

package tx

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/report"
)

// noSettingsOfAWS takes the settings of AWS of the machine out of a test.
func noSettingsOfAWS(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, v := range append(append(slices.Clone(awsVariables), awsFileVariables...), "AWS_PROFILE") {
		t.Setenv(v, "")
	}
}

// A file that a variable of AWS names, a token or certificates, counts only as
// the base has it where the repository has it, however the path is written.
// A file of the job, and one outside of the checkout, are taken as they are.
func TestFilesThatVariablesOfAWSNameAreOfTheBase(t *testing.T) {
	noSettingsOfAWS(t)
	repo := gitRepo(t, `
mkdir -p root ci alt; touch root/main.tf; echo t0 > root/token; echo t0 > ci/token; echo c0 > ci/ca.pem; echo other > alt/token
ln -s token ci/link; printf 'made\nroot/made\n' > .gitignore; git add -A; git commit -q -m base; git checkout -q -b change`)
	out := t.TempDir()
	for name, data := range map[string]string{"token": "t", "ca.pem": "c"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(repo, "ci", "token"), filepath.Join(out, "in")); err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.Rel(filepath.Join(repo, "root"), out)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo) // tfbraid runs at the top, and the engine in the root module
	const same, altered, notAsBase = "true", "echo t1 > ci/token; echo t1 > root/token; echo c1 > ci/ca.pem", "the base does not have it as it is here"
	for name, tt := range map[string]struct {
		variable, value, script string
		refused                 bool
	}{
		"from the root module, as the base":    {"AWS_WEB_IDENTITY_TOKEN_FILE", "token", same, false},
		"from the root module, altered":        {"AWS_WEB_IDENTITY_TOKEN_FILE", "token", altered, true},
		"from the root module, new":            {"AWS_WEB_IDENTITY_TOKEN_FILE", "./new", "echo t > root/new", true},
		"from where tfbraid runs, as the base": {"AWS_WEB_IDENTITY_TOKEN_FILE", "ci/token", same, false},
		"from where tfbraid runs, altered":     {"AWS_WEB_IDENTITY_TOKEN_FILE", "ci/token", altered, true},
		"a token of a container, altered":      {"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", "./token", altered, true},
		"certificates, as the base":            {"AWS_CA_BUNDLE", "../ci/ca.pem", same, false},
		"certificates, altered":                {"AWS_CA_BUNDLE", "../ci/ca.pem", altered, true},
		"a file of the job, from the root":     {"AWS_WEB_IDENTITY_TOKEN_FILE", "made", "echo t > root/made", false},
		"out of the checkout":                  {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(outside, "token"), altered, false},
		"a path that no file has":              {"AWS_CA_BUNDLE", "none/ca.pem", altered, false},
		"a whole path outside":                 {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(out, "token"), altered, false},
		"certificates outside":                 {"AWS_CA_BUNDLE", filepath.Join(out, "ca.pem"), altered, false},
		"a file of the job in the checkout":    {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(repo, "made"), "echo t > made", false},
		"a whole path, as the base":            {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(repo, "ci", "token"), same, false},
		"a whole path, altered":                {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(repo, "ci", "token"), altered, true},
		"a whole path, new":                    {"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", filepath.Join(repo, "ci", "new"), "echo t > ci/new", true},
		"certificates by a whole path":         {"AWS_CA_BUNDLE", filepath.Join(repo, "ci", "ca.pem"), altered, true},
		"by a link, as the base":               {"AWS_WEB_IDENTITY_TOKEN_FILE", "ci/link", same, false},
		"by a link, altered":                   {"AWS_WEB_IDENTITY_TOKEN_FILE", "ci/link", altered, true},
		"by a link to another file":            {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(repo, "ci", "link"), "ln -sf ../alt/token ci/link", true},
		"by a link that leads outside":         {"AWS_WEB_IDENTITY_TOKEN_FILE", "ci/link", "ln -sf " + filepath.Join(out, "token") + " ci/link", true},
		"a link in place of the file":          {"AWS_CA_BUNDLE", "../ci/ca.pem", "ln -sf " + filepath.Join(out, "ca.pem") + " ci/ca.pem", true},
		"a link in place of the directory":     {"AWS_CA_BUNDLE", "../ci/ca.pem", "git rm -q -r ci; mkdir alt2; echo c0 > alt2/ca.pem; ln -s alt2 ci", true},
		"by a link from outside, as the base":  {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(out, "in"), same, false},
		"by a link from outside, altered":      {"AWS_WEB_IDENTITY_TOKEN_FILE", filepath.Join(out, "in"), altered, true},
		"a variable that names no file":        {"AWS_ENDPOINT_URL", "http://127.0.0.1:9/ci/token", altered, false},
	} {
		t.Run(name, func(t *testing.T) {
			gitScript(t, repo, "git checkout -q -f -B change main; git clean -q -f -d -x")
			gitScript(t, repo, tt.script+"; git add -A; git commit -q --allow-empty -m change")
			t.Setenv(tt.variable, tt.value)
			err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main")
			if (err != nil) != tt.refused || err != nil && !strings.Contains(err.Error(), notAsBase) {
				t.Fatalf("refused %v: %v", tt.refused, err)
			}
			if err != nil && !strings.Contains(err.Error(), "to which the variable "+tt.variable+" leads") {
				t.Errorf("it does not say what leads there: %v", err)
			}
			// What is checked out is the base: nothing is of a change, but for a
			// link that leads out of the repository, of which no commit has the content.
			err = CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "HEAD")
			if (err != nil) != strings.Contains(tt.script, "ln -sf "+out) {
				t.Errorf("with the checkout as the base: %v", err)
			}
		})
	}
	// What is not committed is of no commit.
	gitScript(t, repo, "git checkout -q -f -B change main; git clean -q -f -d -x; echo t2 > root/token")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "token")
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "HEAD"); err == nil || !strings.Contains(err.Error(), notAsBase) {
		t.Errorf("not committed: %v", err)
	}
	// Without a repository there is no change.
	if err := CheckSettingsOfAWS(ctx, t.TempDir(), "main"); err != nil {
		t.Error(err)
	}
}

// A file with settings of AWS, wherever it is, can name a token, certificates,
// and a command. Each file that these name counts only as the base has it
// where the repository has it. What a command names is refused as the base
// has it as well while another commit is checked out, and is compared where
// the checkout is the base.
func TestFilesThatSettingsOfAWSNameAreOfTheBase(t *testing.T) {
	noSettingsOfAWS(t)
	repo := gitRepo(t, `
mkdir -p root ci; touch root/main.tf; echo t0 > root/token; echo t0 > ci/token; echo c0 > ci/ca.pem; echo true > ci/run.sh; echo '{}' > ci/helper.json; echo t0 > 'ci/to#ken'
printf '[default]\nweb_identity_token_file = ci/token\n' > ci/conf
printf 'made\n' > .gitignore; git add -A; git commit -q -m base; git checkout -q -b change`)
	out := t.TempDir()
	for name, data := range map[string]string{"token": "t", "ca.pem": "c", "run.sh": "true"} {
		if err := os.WriteFile(filepath.Join(out, name), []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	in := func(name string) string { return filepath.Join(repo, "ci", name) }
	t.Chdir(repo)
	const same, notAsBase = "true", "the base does not have it as it is here"
	const altered = "echo t1 > root/token; echo t1 > ci/token; echo c1 > ci/ca.pem; echo false > ci/run.sh; echo '[]' > ci/helper.json; echo t1 > 'ci/to#ken'"
	for name, tt := range map[string]struct {
		settings string
		refused  string // the setting that leads to the file, if it is refused when altered
	}{
		"a token from the root module":     {"[default]\nrole_arn = arn:aws:iam::123456789012:role/r\nweb_identity_token_file = token\n", "web_identity_token_file"},
		"a token from where tfbraid runs":  {"[profile p]\nweb_identity_token_file=ci/token\n", "web_identity_token_file"},
		"a token, in other letters":        {"[default]\n  Web_Identity_Token_File : ./token\n", "web_identity_token_file"},
		"a token and a comment":            {"[default]\nweb_identity_token_file = token # of the job\n", "web_identity_token_file"},
		"certificates":                     {"[default]\nca_bundle = ../ci/ca.pem\n", "ca_bundle"},
		"a token between quotes":           {"[default]\nweb_identity_token_file = \"ci/token\"\n", "web_identity_token_file"},
		"certificates between quotes":      {"[default]\nca_bundle = '../ci/ca.pem'\n", "ca_bundle"},
		"quotes and a comment":             {"[default]\nca_bundle = \"../ci/ca.pem\" ; ours\n", "ca_bundle"},
		"a program on a further line":      {"[default]\ncredential_process = sh\n  ci/run.sh\n", "credential_process"},
		"a program on two further lines":   {"[default]\ncredential_process = /usr/bin/helper\n\t--json\n\t../ci/helper.json\n", "credential_process"},
		"a token on a further line":        {"[default]\nregion = r\n  web_identity_token_file = token\n", "web_identity_token_file"},
		"a comment behind a sign in it":    {"[default]\nweb_identity_token_file = ci/to#ken # x\n", "web_identity_token_file"},
		"a comment behind a tab":           {"[default]\nca_bundle = ../ci/ca.pem\t; x # y\n", "ca_bundle"},
		"a program":                        {"[default]\ncredential_process = ./ci/run.sh\n", "credential_process"},
		"a program with arguments":         {"[default]\ncredential_process = ci/run.sh --json\n", "credential_process"},
		"a program between quotes":         {"[default]\ncredential_process = \"ci/run.sh\" x\n", "credential_process"},
		"a program that another one reads": {"[default]\ncredential_process = sh ci/run.sh\n", "credential_process"},
		"a file that a program reads":      {"[default]\ncredential_process = /usr/bin/helper --config=ci/helper.json\n", "credential_process"},
		"a command between quotes":         {"[default]\ncredential_process = sh -c \"exec ./ci/run.sh\"\n", "credential_process"},
		"a token by a whole path":          {"[default]\nweb_identity_token_file = " + in("token") + "\n", "web_identity_token_file"},
		"a whole path and a comment":       {"[default]\nweb_identity_token_file = " + in("token") + " # ours\n", "web_identity_token_file"},
		"certificates by a whole path":     {"[default]\nca_bundle = " + in("ca.pem") + "\n", "ca_bundle"},
		"a program by a whole path":        {"[default]\ncredential_process = \"" + in("run.sh") + "\" x\n", "credential_process"},
		"what a program reads, so":         {"[default]\ncredential_process = sh " + in("run.sh") + "\n", "credential_process"},
		"no path":                          {"[default]\nregion = r\noutput = json\nendpoint_url = http://127.0.0.1:9/ci/token\n# web_identity_token_file = token\n; ca_bundle = ci/ca.pem\n", ""},
		"a program of the system":          {"[default]\ncredential_process = aws-vault exec p --json --role arn:aws:iam::123456789012:role/r --url=https://example.invalid/ci/token -ci/token\n", ""},
		"whole paths outside":              {"[default]\nweb_identity_token_file = " + filepath.Join(out, "token") + "\nca_bundle = " + filepath.Join(out, "ca.pem") + " # ours\ncredential_process = " + filepath.Join(out, "run.sh") + " x\n", ""},
		"a file of the job":                {"[default]\nweb_identity_token_file = made\nca_bundle = " + filepath.Join(repo, "made") + "\n", ""},
	} {
		for _, by := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE", "HOME"} {
			for _, script := range []string{same, altered} {
				t.Run(name+", by "+by+", "+script[:4], func(t *testing.T) {
					gitScript(t, repo, "git checkout -q -f -B change main; git clean -q -f -d -x; echo t > made")
					gitScript(t, repo, script+"; git add -A; git commit -q --allow-empty -m change")
					file := filepath.Join(t.TempDir(), "settings")
					if by == "HOME" {
						home := t.TempDir()
						file = filepath.Join(home, ".aws", "config")
						t.Setenv(by, home)
					} else {
						t.Setenv(by, file)
					}
					if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, []byte(tt.settings), 0o600); err != nil {
						t.Fatal(err)
					}
					// What a command names is not compared: another commit than the
					// base is checked out, and that refuses it as the base has it.
					ofCommand := tt.refused == "credential_process"
					refused, says, leads := script == altered && tt.refused != "" || ofCommand, notAsBase, "to which the setting "+tt.refused+" of a file with settings of AWS leads"
					if ofCommand {
						says, leads = "nother commit than the base is checked out", "the command that the setting credential_process of a file with settings of AWS names"
					}
					err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main")
					if (err != nil) != refused || err != nil && !strings.Contains(err.Error(), says) {
						t.Fatalf("refused %v: %v", refused, err)
					}
					if err != nil && !strings.Contains(err.Error(), leads) {
						t.Errorf("it does not say what leads there: %v", err)
					}
					if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "HEAD"); err != nil {
						t.Errorf("with the checkout as the base: %v", err)
					}
				})
			}
		}
	}
	// A file of the repository that is as the base has it is read as well.
	gitScript(t, repo, "git checkout -q -f -B change main; git clean -q -f -d -x; echo t1 > ci/token; git commit -q -a -m change")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "")
	t.Setenv("AWS_CONFIG_FILE", in("conf"))
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err == nil || !strings.Contains(err.Error(), notAsBase) || !strings.Contains(err.Error(), "web_identity_token_file") {
		t.Errorf("a file of the repository: %v", err)
	}
	gitScript(t, repo, "git checkout -q -f -B change main")
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
		t.Errorf("a file of the repository, and nothing altered: %v", err)
	} // In a checkout of the base, the files of a command are compared, also
	// where the command goes on in a further line.
	file := filepath.Join(t.TempDir(), "settings")
	if err := os.WriteFile(file, []byte("[default]\ncredential_process = sh\n  ci/run.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", file)
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err != nil {
		t.Errorf("a command in two lines, and nothing altered: %v", err)
	}
	gitScript(t, repo, "echo false > ci/run.sh")
	// A tracked file that is not as the commit has it: the command is read
	// as with another commit, in its two lines.
	if err := CheckSettingsOfAWS(ctx, filepath.Join(repo, "root"), "main"); err == nil || !strings.Contains(err.Error(), "the files here are not those of the commit") {
		t.Errorf("a command in two lines, not committed: %v", err)
	}
}

// A file with settings of AWS that the backend names can name a token as
// well. The engine finds it from the root module, and a plan in a checkout
// of a change that alters it ends before the shared state is read.
func TestFilesThatSettingsOfTheBackendNameAreOfTheBase(t *testing.T) {
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
	settings, err := os.ReadFile(filepath.Join(s.root, "aws.conf"))
	if err != nil {
		t.Fatal(err)
	}
	s.commit(map[string]string{
		"aws.conf": string(settings) + "[profile other]\nrole_arn = arn:aws:iam::123456789012:role/r\nweb_identity_token_file = token\n",
		"token":    "t0\n",
	})
	s.branch("later", map[string]string{"d.tf": changeOfD})
	s.branch("token", map[string]string{"d.tf": changeOfD, "token": "t1\n"})
	if rep, err, log := s.planned("later", nil); err != nil || rep.Result != report.OK {
		t.Errorf("%v %+v\n%s", err, rep, log)
	}
	// The report has the finding with the file as its key, and the log has
	// what leads to it.
	rep, err, log := s.planned("token", nil)
	f := finding(rep, "SETTINGS_IN_REPOSITORY")
	if err != nil || rep.Result != report.Blocked || len(rep.Findings) != 1 || !f.Blocking || !reflect.DeepEqual(f.NextActions, askHuman()) ||
		!reflect.DeepEqual(f.Keys, []report.Key{{Key: "cfg:file:token", Mode: "r"}}) || !strings.Contains(f.Message, "the base does not have it as it is here") ||
		!strings.Contains(log, "to which the setting web_identity_token_file of a file with settings of AWS leads") {
		t.Errorf("%v %+v\n%s", err, rep, log)
	}
}

// A file with settings that the backend names can be one that a step of the
// job wrote in the checkout. Its command is read as that of any such file
// while a change is checked out: a plan ends with the finding before the
// shared state is read, and goes on with a program outside of the checkout.
func TestTheCommandOfSettingsOfTheBackendWhileAChangeIsCheckedOut(t *testing.T) {
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf"]`)
	settings, err := os.ReadFile(filepath.Join(s.root, "aws.conf"))
	if err != nil {
		t.Fatal(err)
	}
	// The file is of the job from here on: git does not track it.
	s.run(s.repo, "git", "rm", "-q", "--cached", "aws.conf")
	s.commit(map[string]string{".gitignore": ".terraform/\naws.conf\n"})
	s.branch("later", map[string]string{"d.tf": changeOfD})
	for command, want := range map[string]struct {
		result string
		says   string
		keys   []report.Key
	}{
		"/usr/local/bin/creds --json":       {report.OK, "", nil},
		"aws-vault exec prod --json":        {report.OK, "", nil},
		"sh ./backend.tf":                   {report.Blocked, "A word of the command stands for a file or a directory of the repository", []report.Key{{Key: "cfg:file:backend.tf", Mode: "r"}}},
		"/usr/local/bin/creds --json | cat": {report.Blocked, "tfbraid cannot read the command for the files that it runs", nil},
	} {
		s.write(map[string]string{"aws.conf": string(settings) + "[profile other]\ncredential_process = " + command + "\n"})
		rep, err, log := s.planned("later", nil)
		if err != nil || rep.Result != want.result {
			t.Fatalf("%s: %v %+v\n%s", command, err, rep, log)
		}
		if want.says == "" {
			continue
		}
		f := finding(rep, "SETTINGS_IN_REPOSITORY")
		if len(rep.Findings) != 1 || !f.Blocking || !reflect.DeepEqual(f.NextActions, askHuman()) || !reflect.DeepEqual(f.Keys, want.keys) || !strings.Contains(f.Message, want.says) ||
			!strings.Contains(log, "the command that the setting credential_process of a file with settings of AWS names") {
			t.Errorf("%s: %+v\n%s", command, rep, log)
		}
		// In a checkout of the base, nothing of it is of a change.
		var atBase lockedBuffer
		if rep, err := Plan(ctx, PlanOptions{Dir: s.root, Base: "main", Head: "later", Engine: s.bin, Log: &atBase}); err != nil || rep.Result != report.OK {
			t.Errorf("%s, in a checkout of the base: %v %+v\n%s", command, err, rep, atBase.String())
		}
	}
	s.startedNothing()
}

// A file with settings that the backend names can lie outside of the
// repository, where a step of the job wrote it. It is read all the same: a
// command in it that names a file of the checkout is refused while a change
// is checked out, and a token that it names counts as the base has it. The
// plan ends before the engine reads the shared state.
func TestSettingsThatTheBackendNamesOutsideOfTheRepository(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "awsconfig")
	if err := os.WriteFile(outside, []byte("[profile other]\nregion = r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newProgramsFixture(t, `shared_config_files = ["aws.conf", "`+outside+`"]`)
	s.commit(map[string]string{"ci/creds.sh": "touch '" + s.mark + "'\n", "token": "t0\n"})
	s.branch("later", map[string]string{"ci/creds.sh": "touch '" + s.mark + "'\nexit 1\n"})
	s.branch("token", map[string]string{"token": "t1\n"})
	s.branch("other", map[string]string{"d.tf": changeOfD})
	for name, tt := range map[string]struct {
		settings, head, result, says, leads string
		keys                                []report.Key
	}{
		"a program of the repository": {"credential_process = ./ci/creds.sh\n", "later", report.Blocked, "A word of the command stands for a file or a directory of the repository",
			"the command that the setting credential_process of a file with settings of AWS names", []report.Key{{Key: "cfg:file:ci/creds.sh", Mode: "r"}}},
		"a program of the repository, and another change": {"credential_process = ./ci/creds.sh\n", "other", report.Blocked, "A word of the command stands for a file or a directory of the repository",
			"the command that the setting credential_process of a file with settings of AWS names", []report.Key{{Key: "cfg:file:ci/creds.sh", Mode: "r"}}},
		"a token that the change altered": {"role_arn = arn:aws:iam::123456789012:role/r\nweb_identity_token_file = token\n", "token", report.Blocked, "the base does not have it as it is here",
			"to which the setting web_identity_token_file of a file with settings of AWS leads", []report.Key{{Key: "cfg:file:token", Mode: "r"}}},
		"a token as the base has it": {"role_arn = arn:aws:iam::123456789012:role/r\nweb_identity_token_file = token\n", "other", report.OK, "", "", nil},
		"a program outside":          {"credential_process = /usr/local/bin/creds --json\n", "later", report.OK, "", "", nil},
	} {
		if err := os.WriteFile(outside, []byte("[profile other]\n"+tt.settings), 0o600); err != nil {
			t.Fatal(err)
		}
		rep, err, log := s.planned(tt.head, nil)
		if err != nil || rep.Result != tt.result {
			t.Fatalf("%s: %v %+v\n%s", name, err, rep, log)
		}
		if tt.says == "" {
			continue
		}
		f := finding(rep, "SETTINGS_IN_REPOSITORY")
		if len(rep.Findings) != 1 || !f.Blocking || !reflect.DeepEqual(f.Keys, tt.keys) || !strings.Contains(f.Message, tt.says) || !strings.Contains(log, tt.leads) {
			t.Errorf("%s: %+v\n%s", name, rep, log)
		}
		// The check before a command, which every command asks, says the same.
		s.run(s.repo, "git", "checkout", "-q", tt.head)
		noSettingsOfAWS(t)
		err = CheckSettingsOfAWS(ctx, s.root, "main")
		s.run(s.repo, "git", "checkout", "-q", "main")
		if err == nil || !strings.Contains(err.Error(), tt.leads) {
			t.Errorf("%s, before a command: %v", name, err)
		}
		if err := CheckSettingsOfAWS(ctx, s.root, "main"); err != nil {
			t.Errorf("%s, before a command in a checkout of the base: %v", name, err)
		}
	}
	s.startedNothing()
}

func TestPathsOfCommand(t *testing.T) {
	for command, want := range map[string][]string{
		"":                                  nil,
		"helper":                            nil,
		"helper --profile p -x":             nil,
		"./helper":                          {"./helper"},
		"bin/helper a b":                    {"bin/helper"},
		"/usr/bin/helper a/b":               {"/usr/bin/helper", "a/b"},
		"sh ../x.sh":                        {"../x.sh"},
		`"/opt/a b/helper" 'c d/e'`:         {"/opt/a b/helper", "d/e"},
		"helper --file=a/b --file=/c -d=e":  {"a/b", "/c"},
		"helper arn:aws:iam::1:role/r":      nil,
		"helper https://example.invalid/a":  nil,
		"helper $HOME/a ~/b ${X}/c ~u/d ~":  {"~/b", "~u/d"},
		"sh\n./x.sh\r\n../y":                {"./x.sh", "../y"},
		"helper 2>/dev/null >out/log <in":   {"/dev/null", "out/log"},
		`sh -c "cd /srv && exec ./helper"`:  {"/srv", "./helper"},
		`sh -c "helper | jq -r '.a | {b}'"`: nil,
		"helper 'unclosed ./x":              {"./x"},
	} {
		if got := pathsOfCommand(command); !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", command, got, want)
		}
	}
}
