package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yusukensanta/tfbraid/internal/coord/azblob/azblobtest"
	"github.com/yusukensanta/tfbraid/internal/coord/s3/s3test"
)

const inAzure = "azblob://account1/container/team/scope"

func TestAddressesOfAzure(t *testing.T) {
	plainEnvironment(t)
	store := azblobtest.New(t)
	store.Use(t)
	t.Chdir(t.TempDir())
	const written = "is written azblob://account/container/prefix"
	for where, want := range map[string]string{
		"azurerm://account1/container/team":                                written,
		"abfss://container@account1.dfs.core.windows.net/team":             written,
		"https://account1.blob.core.windows.net/container/team?sig=HIDDEN": written,
		"azblob:account1/container/team?sig=HIDDEN":                        "the value of -coordinator is no address of a coordinator: want s3://bucket/prefix",
		"BlobEndpoint=https://a.example/;SharedAccessSignature=HIDDEN":     "the value of -coordinator is no address of a coordinator: want s3://bucket/prefix",
		"gcs://bucket?x=HIDDEN/team":                                       "the value of -coordinator is no address of a coordinator: want s3://bucket/prefix",
		"s3://key:HIDDEN@bucket/team":                                      "the value of -coordinator is no address of a coordinator: want s3://bucket/prefix",
		"azblob://account1/container/team?sig=HIDDEN":                      "has a character",
		"azblob://account1.blob.core.windows.net/container/team":           "no name of a storage account",
		"azblob://account1/container":                                      "no prefix",
		"azblob://account1/mistyped/team":                                  "404",
		inAzure:                                                            "nothing was ever recorded at the coordinator " + inAzure,
	} {
		code, stdout, stderr := runCommand(t, "status", "-coordinator", where)
		if code != exitError || !strings.Contains(stderr, want) || strings.Contains(stderr, "HIDDEN") || stdout != "" {
			t.Errorf("%s: exit code %d; want %q\n%s%s", where, code, want, stdout, stderr)
		}
	}
	t.Setenv("TFBRAID_COORDINATOR", "account1/container?sig=HIDDEN")
	if code, stdout, stderr := runCommand(t, "status", "-json"); code != exitError || !strings.Contains(stderr, "the value of TFBRAID_COORDINATOR is no") || strings.Contains(stdout+stderr, "HIDDEN") {
		t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
	}
	// A server elsewhere is an error, whatever it would answer.
	store.Take()
	t.Setenv("TFBRAID_AZBLOB_EMULATOR", "https://storage.example.com:10000")
	if code, _, stderr := runCommand(t, "status", "-coordinator", inAzure); code != exitError || !strings.Contains(stderr, "an address of this machine") {
		t.Errorf("exit code %d\n%s", code, stderr)
	}
	if got := store.Take(); len(got) != 0 {
		t.Errorf("sent: %v", got)
	}
}

// The commands that only read, and a place that lost its registry: as in S3.
func TestReadingCommandsWithAzure(t *testing.T) {
	for name, args := range readingCommands("") {
		for _, deleted := range []bool{false, true} {
			plainEnvironment(t)
			repo := aRepository(t)
			store := azblobtest.New(t)
			store.Use(t)
			if deleted {
				store.Put("team/scope/probe.json", []byte("{}"))
			}
			args := append([]string{}, args...)
			args[2] = repo
			code, _, stderr := runCommand(t, append(args, "-coordinator", inAzure)...)
			want := "nothing was ever recorded at the coordinator " + inAzure
			if deleted {
				want = "registry.json was deleted"
			}
			if code != exitError || !strings.Contains(stderr, want) || !strings.Contains(stderr, "an emulator of Azure Blob Storage") {
				t.Errorf("%s: exit code %d; want %q\n%s", name, code, want, stderr)
			}
			for _, r := range store.Take() {
				if strings.HasPrefix(r, "Put Blob") {
					t.Errorf("%s: %s", name, r)
				}
			}
		}
	}
}

// What says who the job is comes from the job, and never from a file that a
// change can have made: neither the token, nor az, nor the settings of az.
func TestCredentialsForAzureAreNotOfTheChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("az is a shell script here")
	}
	plainEnvironment(t)
	azblobtest.NoCredentials(t)
	repo := gitRepository(t, `
echo of-the-change > token
mkdir -p bin home/.azure
printf '#!/bin/sh\ntouch "`+"$(dirname \"$0\")"+`/started"\n' > bin/az && chmod +x bin/az
echo '[AzureCloud]' > home/.azure/clouds.config
ln -s home/.azure settings && ln -s nowhere later
echo 'resource "terraform_data" "a" {}' > a.tf
git add -A && git commit -q -m base`)
	t.Chdir(repo)
	refused := func(what string) {
		t.Helper()
		code, stdout, stderr := runCommand(t, "status", "-json", "-coordinator", inAzure)
		if code != exitError || !strings.Contains(stderr, "of the repository, so a change can have altered it") || strings.Contains(stdout, repo) {
			t.Errorf("%s: exit code %d\n%s%s", what, code, stdout, stderr)
		}
		if _, err := os.Stat("bin/started"); err == nil {
			t.Errorf("%s: az was started", what)
		}
	}
	t.Setenv("AZURE_TENANT_ID", "tenant")
	t.Setenv("AZURE_CLIENT_ID", "client")
	for _, name := range []string{"token", filepath.Join(repo, "token"), "home/../token"} {
		t.Setenv("AZURE_FEDERATED_TOKEN_FILE", name)
		refused(name)
	}
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", "")
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "AzureCLICredential")
	path := os.Getenv("PATH")
	t.Setenv("PATH", filepath.Join(repo, "bin")+string(os.PathListSeparator)+path)
	refused("az")
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, "az"), []byte("#!/bin/sh\ntouch '"+repo+"/bin/started'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", elsewhere+string(os.PathListSeparator)+path)
	// The file with the settings is not there, and others that count are; and
	// links that lead there, or to nothing yet.
	for _, dir := range []string{filepath.Join(repo, "home", ".azure"), "settings", "later", repo} {
		t.Setenv("AZURE_CONFIG_DIR", dir)
		refused("the settings of az in " + dir)
	}
	t.Setenv("AZURE_CONFIG_DIR", "")
	t.Setenv("HOME", filepath.Join(repo, "home"))
	refused("the settings of az in the home directory")
}

// Nothing runs, and nothing is asked, where -isolate would keep the
// coordinator from nobody, or would start az outside.
func TestIsolationWithAzure(t *testing.T) {
	plainEnvironment(t)
	needsNamespaces(t)
	amazon, azure := s3test.New(t), azblobtest.New(t)
	repo := gitRepository(t, keysRoot)
	bin, calls := fakeEngines(t)
	plan := []string{"plan", "-dir", repo, "-base", "main", "-engine", filepath.Join(bin, "tofu"), "-coordinator", inAzure, "-isolate"}
	refused := func(want string, args ...string) {
		t.Helper()
		if code, _, stderr := runCommand(t, append(plan, args...)...); code != exitError || !strings.Contains(stderr, want) {
			t.Errorf("exit code %d\n%s", code, stderr)
		}
		if len(calls()) != 0 || len(azure.Take()) != 0 || len(amazon.Take()) != 0 {
			t.Error("something ran, or was asked")
		}
	}
	azblobtest.NoCredentials(t)
	t.Setenv("AZURE_TOKEN_CREDENTIALS", "AzureCLICredential")
	refused("-isolate and the login of az do not go together")
	azure.Use(t)
	amazon.NewKeys("tfbraid").Set(t, "")
	amazon.NewKeys("engine").Set(t, "TFBRAID_ISOLATED_")
	refused("-isolate-credentials is for AWS alone", "-isolate-credentials")
}

// A change from plan to land with the coordinator in Azure, by a federated
// token in a file, as in Kubernetes, that is exchanged for one of Entra. Neither
// of the two gets into a private workspace, a report, the log, or an object.
func TestFlowWithAzure(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the engine that looks around is a shell script")
	}
	bin, err := exec.LookPath(bin)
	if err == nil {
		bin, err = filepath.Abs(bin)
	}
	if err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	store := azblobtest.New(t)
	store.BeAzure(t)
	repo := gitRepository(t, `
printf '.terraform/\n.terraform.lock.hcl\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
echo 'resource "terraform_data" "a" { input = "1" }' > a.tf
git commit -q -a -m change`)
	marker := fmt.Sprintf("of-the-job-%d", time.Now().UnixNano())
	const file = "federated-token"
	if err := os.WriteFile(filepath.Join(repo, file), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", filepath.Join(repo, file))
	t.Setenv("AZURE_TENANT_ID", "tenant")
	t.Setenv("AZURE_CLIENT_ID", "client")
	exchanged := 0
	store.Exchange = func(w http.ResponseWriter, r *http.Request, body []byte) {
		if form, err := url.ParseQuery(string(body)); err != nil || r.URL.Path != "/tenant/oauth2/v2.0/token" || form.Get("client_assertion") != marker {
			t.Errorf("%s %s, %v", r.URL.Path, body, err)
		}
		exchanged++
		fmt.Fprintf(w, `{"token_type":"Bearer","expires_in":3599,"access_token":"exchanged-%s"}`, marker)
	}
	private, found, runs := t.TempDir(), filepath.Join(t.TempDir(), "found"), filepath.Join(t.TempDir(), "runs")
	t.Setenv("TMPDIR", private)
	looking := filepath.Join(t.TempDir(), "engine")
	look := "{ grep -rlF '" + marker + "' '" + private + "'; find '" + private + "' -name '" + file + "'; } >> '" + found + "' 2>/dev/null\n"
	script := "#!/bin/sh\necho \"$1 $PWD\" >> '" + runs + "'\n" + look + "'" + bin + "' \"$@\"\ncode=$?\n" + look + "exit $code\n"
	if err := os.WriteFile(looking, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	comment := filepath.Join(t.TempDir(), "comment.md")
	tfbraid := func(args ...string) string {
		t.Helper()
		code, stdout, stderr := runCommand(t, append(args, "-dir", repo, "-coordinator", inAzure)...)
		if code != exitOK {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout, stderr)
		}
		text, _ := os.ReadFile(comment)
		if all := stdout + stderr + string(text); strings.Contains(all, marker) || strings.Contains(all, "Bearer") {
			t.Errorf("%v: the credentials are in what it says:\n%s", args, all)
		}
		return stdout
	}
	tfbraid("plan", "-base", "main", "-engine", looking, "-json", "-markdown", comment, "-pr", "o/r#1")
	out := tfbraid("apply", "-base", "main", "-engine", looking, "-auto-approve", "-pr", "o/r#1", "-json", "-markdown", comment)
	if !strings.Contains(out, "COMMITTED") {
		t.Errorf("%s", out)
	}
	gitScript(t, repo, "git checkout -q main && git merge -q change")
	tfbraid("land", "-engine", looking, "-pr", "o/r#1")
	if out := tfbraid("status", "-since", "1h", "-pr", "o/r#1", "-json"); !strings.Contains(out, "LANDED") {
		t.Errorf("%s", out)
	}
	if text, err := os.ReadFile(found); err != nil || len(text) != 0 {
		t.Errorf("found in what the engine was given: %s, %v", text, err)
	}
	if text, _ := os.ReadFile(runs); !strings.Contains(string(text), private) {
		t.Errorf("no engine ran where the test looked:\n%s", text)
	}
	if exchanged < 4 || slices.ContainsFunc(store.Authorization, func(a string) bool { return a != "Bearer exchanged-"+marker }) {
		t.Errorf("%d tokens were exchanged, and the requests had others: %v", exchanged, store.Authorization)
	}
	for name, o := range store.Objects {
		if strings.Contains(string(o.Body), marker) || strings.Contains(string(o.Body), file) {
			t.Errorf("%s has the credentials", name)
		}
	}
}

// The status of a transaction cannot be stored while its apply runs. Where that
// is a lease that ends, the apply waits for it. Where it stays, the apply says
// that the log is not up to date; the changes are made, the transaction still
// holds what it changed, and recover settles it.
func TestRegistryThatCannotBeWrittenDuringAnApply(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	for name, tt := range map[string]struct {
		code  string
		times int
	}{"a lease that ends": {"LeaseIdMissing", 1}, "a refusal that stays": {"SomethingNew", 1000}} {
		t.Run(name, func(t *testing.T) {
			plainEnvironment(t)
			store := azblobtest.New(t)
			store.Use(t)
			repo := gitRepository(t, `
printf '.terraform/\n.terraform.lock.hcl\nterraform.tfstate*\n' > .gitignore
echo 'resource "terraform_data" "a" { input = "0" }' > a.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
echo 'resource "terraform_data" "a" { input = "1" }' > a.tf
git commit -q -a -m change`)
			refused := 0
			store.Answer = func(operation, name string) (int, string) {
				if o := store.Objects[name]; operation == "Put Blob" && strings.HasSuffix(name, "registry.json") && o != nil && strings.Contains(string(o.Body), "APPLYING") {
					if refused++; refused <= tt.times {
						return 412, tt.code
					}
				}
				return 0, ""
			}
			in := []string{"-dir", repo, "-coordinator", inAzure}
			code, stdout, stderr := runCommand(t, append([]string{"apply", "-base", "main", "-engine", bin, "-auto-approve", "-pr", "o/r#1", "-lease", "1s"}, in...)...)
			store.Do(func() { store.Answer = nil })
			if refused == 0 {
				t.Fatal("nothing was refused: the test proves nothing")
			}
			if tt.times == 1 {
				if code != exitOK || !strings.Contains(stdout, "COMMITTED") {
					t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
				}
				return
			}
			if code != 4 || !strings.Contains(stderr, "the transaction log could not be updated") {
				t.Errorf("exit code %d\n%s%s", code, stdout, stderr)
			}
			_, stdout, stderr = runCommand(t, append([]string{"status", "-pr", "o/r#1"}, in...)...)
			id := regexp.MustCompile("`([0-9A-Z]{26})` \\| `APPLYING`").FindStringSubmatch(stdout)
			if id == nil {
				t.Fatalf("%s%s", stdout, stderr)
			}
			time.Sleep(1100 * time.Millisecond) // until its lease has run out
			if code, stdout, stderr := runCommand(t, append([]string{"recover", id[1], "-engine", bin}, in...)...); code != exitOK || !strings.Contains(stdout, "COMMITTED") {
				t.Errorf("recover: exit code %d\n%s%s", code, stdout, stderr)
			}
		})
	}
}
