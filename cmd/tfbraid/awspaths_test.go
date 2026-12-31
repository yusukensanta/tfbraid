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
func TestFilesThatSettingsOfAWSNameAreOfTheBase(t *testing.T) {
	plainEnvironment(t)
	store := s3test.New(t)
	store.May = func(string, string, string) bool { return true }
	store.NewKeys("tfbraid").Set(t, "")
	repo := gitRepository(t, keysRoot+`
echo t0 > token; echo c0 > ca.pem; echo true > helper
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
	for name, tt := range map[string]struct{ variable, value, by string }{
		"a token":                      {"AWS_WEB_IDENTITY_TOKEN_FILE", "token", "the variable AWS_WEB_IDENTITY_TOKEN_FILE"},
		"certificates":                 {"AWS_CA_BUNDLE", "./ca.pem", "the variable AWS_CA_BUNDLE"},
		"a token in the settings":      {"AWS_CONFIG_FILE", settings("web_identity_token_file = token\n"), "the setting web_identity_token_file"},
		"certificates in the settings": {"AWS_SHARED_CREDENTIALS_FILE", settings("ca_bundle = " + filepath.Join(repo, "ca.pem") + "\n"), "the setting ca_bundle"},
		"a program in the settings":    {"AWS_CONFIG_FILE", settings("credential_process = ./helper\n"), "the setting credential_process"},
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
					refused := strings.Contains(errs.String(), "the base does not have it as it is here") && strings.Contains(errs.String(), tt.by)
					asked := len(store.Take()) > 0
					// The certificates of the test are none, which the client says when it loads them.
					taken := asked || strings.Contains(errs.String(), "CA bundle")
					if refused != (checkout == "change") || refused && (code != exitOfRefusal(args[0]) || asked || len(calls()) > before) || !refused && !taken {
						t.Errorf("%s, %v: exit %d, refused %v, the coordinator asked %v\n%s", checkout, args, code, refused, asked, errs.String())
					}
				}
			}
		})
	}
}
