package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
)

// No command works with a token, certificates, or a program for the
// credentials that the settings of AWS name and that a change altered: the
// coordinator in S3 is not opened and no engine runs. The commands that plan,
// and reconcile, answer with a finding, and the others with an error
// (exitOfRefusal). As the base has them, the commands go on to the coordinator.
//
// The command of a program for the credentials is not compared while a change
// is checked out: one that names a file of the checkout as the base has it is
// refused, and so is one that cannot be read for the files that it runs. A
// program outside of the checkout with plain arguments goes on.
func TestFilesThatSettingsOfAWSNameAreOfTheBase(t *testing.T) {
	plainEnvironment(t)
	store := s3test.New(t)
	store.May = func(string, string, string) bool { return true }
	store.NewKeys("tfbraid").Set(t, "")
	repo := gitRepository(t, keysRoot+`
echo t0 > token; echo c0 > ca.pem; echo true > helper; echo true > same
git add -A && git commit -q -m settings
git checkout -q -b change
echo t1 > token; echo c1 > ca.pem; echo false > helper
git commit -q -a -m change`)
	outside := t.TempDir()
	settings := func(text string) string {
		name := filepath.Join(outside, strings.NewReplacer(" ", "-", "=", "", "\n", "", "/", "").Replace(text))
		if err := os.WriteFile(name, []byte("[profile other]\n"+text), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	bin, calls := fakeEngines(t)
	where := []string{"-dir", repo, "-coordinator", "s3://shared/log", "-engine", filepath.Join(bin, "tofu")}
	commands := [][]string{
		{"status"}, {"show", "tx1"}, {"export"}, {"mode"}, {"plan", "-base", "main"}, {"apply", "-base", "main", "-auto-approve"},
		{"rollback", "tx1", "-base", "main", "-auto-approve"}, {"reconcile", "-base", "main", "-dry-run"}, {"land", "tx1", "-base", "main"}, {"recover", "tx1", "-base", "main"},
	}
	// The commands that take no base have that of the pull request.
	gitScript(t, repo, "git update-ref refs/remotes/origin/main main")
	t.Setenv("GITHUB_BASE_REF", "main")
	t.Chdir(repo)
	const notAsBase, names, unread = "the base does not have it as it is here", "a file or a directory of the repository or in the checkout", "cannot be read for the files that it runs"
	for name, tt := range map[string]struct{ variable, value, by, says string }{
		"a token":                       {"AWS_WEB_IDENTITY_TOKEN_FILE", "token", "the variable AWS_WEB_IDENTITY_TOKEN_FILE", notAsBase},
		"certificates":                  {"AWS_CA_BUNDLE", "./ca.pem", "the variable AWS_CA_BUNDLE", notAsBase},
		"a token in the settings":       {"AWS_CONFIG_FILE", settings("web_identity_token_file = token\n"), "the setting web_identity_token_file", notAsBase},
		"certificates in the settings":  {"AWS_SHARED_CREDENTIALS_FILE", settings("ca_bundle = " + filepath.Join(repo, "ca.pem") + "\n"), "the setting ca_bundle", notAsBase},
		"a program in the settings":     {"AWS_CONFIG_FILE", settings("credential_process = ./helper\n"), "the setting credential_process", names},
		"a program as the base has it":  {"AWS_CONFIG_FILE", settings("credential_process = ./same --json\n"), "the setting credential_process", names},
		"a file that a program reads":   {"AWS_SHARED_CREDENTIALS_FILE", settings("credential_process = sh same\n"), "the setting credential_process", names},
		"a directory of the repository": {"AWS_CONFIG_FILE", settings("credential_process = /usr/local/bin/creds --dir=" + repo + "\n"), "the setting credential_process", names},
		"a command for a shell":         {"AWS_CONFIG_FILE", settings("credential_process = /usr/local/bin/creds --json | cat\n"), "the setting credential_process", unread},
		"a command of an interpreter":   {"AWS_CONFIG_FILE", settings("credential_process = python3 -m creds\n"), "the setting credential_process", unread},
		"a program outside":             {"AWS_CONFIG_FILE", settings("credential_process = aws-vault exec prod --json\n"), "", ""},
		"a program by a whole path":     {"AWS_SHARED_CREDENTIALS_FILE", settings("credential_process = /usr/local/bin/creds --profile x\n"), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(tt.variable, tt.value)
			for _, checkout := range []string{"change", "main"} {
				gitScript(t, repo, "git checkout -q -f "+checkout)
				for _, args := range commands {
					before := len(calls())
					var out bytes.Buffer
					var errs lockedBuffer
					code := run(context.Background(), append(args, where[:len(where)-2*btoi(args[0] == "status" || args[0] == "show" || args[0] == "export" || args[0] == "mode")]...), &out, &errs)
					refused := tt.says != "" && strings.Contains(errs.String(), tt.says) && strings.Contains(errs.String(), tt.by)
					asked := len(store.Take()) > 0
					// The certificates of the test are none, which the client says when it loads them.
					taken := asked || strings.Contains(errs.String(), "CA bundle")
					if refused != (checkout == "change" && tt.says != "") || refused && (code != exitOfRefusal(args[0]) || asked || len(calls()) > before) || !refused && !taken {
						t.Errorf("%s, %v: exit %d, refused %v, the coordinator asked %v\n%s", checkout, args, code, refused, asked, errs.String())
					}
				}
			}
		})
	}
}

// A file with settings that the backend of the root module names is read
// wherever it is, by every command: one outside of the repository whose
// command names a file of the checkout is refused while a change is checked
// out, and nothing is asked of the coordinator.
func TestSettingsThatTheBackendNamesOutsideOfTheRepository(t *testing.T) {
	plainEnvironment(t)
	store := s3test.New(t)
	store.May = func(string, string, string) bool { return true }
	store.NewKeys("tfbraid").Set(t, "")
	outside := filepath.Join(t.TempDir(), "awsconfig")
	repo := gitRepository(t, strings.Replace(keysRoot, "use_path_style", `profile = "p"
    shared_config_files = ["`+outside+`"]
    use_path_style`, 1)+`
mkdir ci; echo true > ci/creds.sh
git add -A && git commit -q -m settings
git checkout -q -b change
echo false > ci/creds.sh
git commit -q -a -m change`)
	bin, calls := fakeEngines(t)
	where := []string{"-dir", repo, "-coordinator", "s3://shared/log", "-engine", filepath.Join(bin, "tofu")}
	commands := [][]string{
		{"status"}, {"show", "tx1"}, {"export"}, {"mode"}, {"plan", "-base", "main"}, {"apply", "-base", "main", "-auto-approve"},
		{"rollback", "tx1", "-base", "main", "-auto-approve"}, {"reconcile", "-base", "main", "-dry-run"}, {"land", "tx1", "-base", "main"}, {"recover", "tx1", "-base", "main"},
	}
	gitScript(t, repo, "git update-ref refs/remotes/origin/main main")
	t.Setenv("GITHUB_BASE_REF", "main")
	t.Chdir(repo)
	for command, refuses := range map[string]bool{"../" + filepath.Base(repo) + "/ci/creds.sh": true, "ci/creds.sh --json": true, "/usr/local/bin/creds --json": false} {
		if err := os.WriteFile(outside, []byte("[profile p]\ncredential_process = "+command+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, checkout := range []string{"change", "main"} {
			gitScript(t, repo, "git checkout -q -f "+checkout)
			for _, args := range commands {
				before := len(calls())
				var out bytes.Buffer
				var errs lockedBuffer
				code := run(context.Background(), append(args, where[:len(where)-2*btoi(args[0] == "status" || args[0] == "show" || args[0] == "export" || args[0] == "mode")]...), &out, &errs)
				refused := strings.Contains(errs.String(), "a file or a directory of the repository or in the checkout") && strings.Contains(errs.String(), "the setting credential_process")
				asked := len(store.Take()) > 0
				if refused != (checkout == "change" && refuses) || refused && (code != exitOfRefusal(args[0]) || asked || len(calls()) > before) || !refused && !asked {
					t.Errorf("%s, %s, %v: exit %d, refused %v, the coordinator asked %v\n%s", command, checkout, args, code, refused, asked, errs.String())
				}
			}
		}
	}
}
