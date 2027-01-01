package isolate

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestVariables(t *testing.T) {
	env := []string{
		"PATH=/bin", "HOME=/home/x", "HTTPS_PROXY=p", "TF_VAR_a=1", "TF_TOKEN_example_com=s", "TF_CLI_CONFIG_FILE=/rc", "AWS_REGION=r", "TMPDIR=/work",
		"GITHUB_TOKEN=s", "GITHUB_ENV=/e", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=s", "RUNNER_TEMP=/t", "INPUT_X=s", "TFBRAID_COORDINATOR=s3://b", "NAMED=n", "PWD=/x", "_=/y", "AWSOME=s",
	}
	names := func(list []string) (out []string) {
		for _, v := range list {
			name, _, _ := strings.Cut(v, "=")
			out = append(out, name)
		}
		slices.Sort(out)
		return out
	}
	always := []string{"AWS_REGION", "HOME", "HTTPS_PROXY", "NAMED", "PATH", "TF_VAR_a", "TMPDIR"}
	never := []string{"ACTIONS_ID_TOKEN_REQUEST_TOKEN", "AWSOME", "GITHUB_ENV", "GITHUB_TOKEN", "INPUT_X", "RUNNER_TEMP", "TFBRAID_COORDINATOR"}
	for _, tt := range []struct {
		phase Phase
		files []string
		give  []string
		left  []string
	}{
		{Init, nil, []string{"TF_CLI_CONFIG_FILE", "TF_TOKEN_example_com"}, nil},
		{Run, nil, nil, []string{"TF_CLI_CONFIG_FILE", "TF_TOKEN_example_com"}},
		{Run, []string{"/rc"}, []string{"TF_CLI_CONFIG_FILE"}, []string{"TF_TOKEN_example_com"}},
	} {
		give, left := (&Settings{Env: []string{"NAMED"}, Files: tt.files}).Variables(env, tt.phase)
		if want := slices.Sorted(slices.Values(slices.Concat(always, tt.give))); !slices.Equal(names(give), want) {
			t.Errorf("phase %d: gives %v; want %v", tt.phase, names(give), want)
		}
		if want := slices.Sorted(slices.Values(slices.Concat(never, tt.left))); !slices.Equal(left, want) {
			t.Errorf("phase %d: leaves %v; want %v", tt.phase, left, want)
		}
		if !slices.Contains(give, "TMPDIR=/tmp") || slices.Contains(give, "TMPDIR=/work") {
			t.Errorf("the place for temporary files: %v", give)
		}
	}
}

func TestUnseen(t *testing.T) {
	s := &Settings{Files: []string{"/work/keys"}}
	env := []string{
		"AWS_WEB_IDENTITY_TOKEN_FILE=/run/token", "GOOGLE_APPLICATION_CREDENTIALS=/work/keys/g.json", "SSL_CERT_FILE=/etc/ssl/certs/ca.crt",
		"ARM_CLIENT_CERTIFICATE_PATH=/gone", "HOME=/home/x", "TF_PLUGIN_CACHE_DIR=/cache", "OTHER=/run/token",
	}
	got := s.Unseen(env, func(p string) bool { return p != "/gone" })
	if !slices.Equal(got, []string{"AWS_WEB_IDENTITY_TOKEN_FILE"}) {
		t.Errorf("unseen: %v", got)
	}
}

func TestCheckFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the settings are for Linux")
	}
	top := t.TempDir()
	tmp, beside := filepath.Join(top, "tmp"), filepath.Join(top, "beside")
	for _, d := range []string{tmp, beside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(beside, "link")
	if err := os.Symlink(top, link); err != nil {
		t.Fatal(err)
	}
	for path, ok := range map[string]bool{
		beside: true, top: false, "/": false, tmp: false, link: false, "beside": false,
		filepath.Join(top, "missing"): false, "/dev": false, "/dev/null": false,
	} {
		if err := (&Settings{Files: []string{path}}).CheckFiles(tmp); (err == nil) != ok {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// The families are the prefixes of the list, and each gives a variable that
// begins with it.
func TestFamilies(t *testing.T) {
	got := Families()
	if want := []string{"TF_*", "AWS_*", "GOOGLE_*", "GCLOUD_*", "CLOUDSDK_*", "ARM_*", "AZURE_*"}; !slices.Equal(got, want) {
		t.Errorf("Families = %v, want %v", got, want)
	}
	for _, family := range got {
		if name := strings.TrimSuffix(family, "*") + "X"; !matches(given, name) {
			t.Errorf("%s is not given", name)
		}
	}
}

// The variables of OpenTelemetry can hold the token of a collector, in the
// headers. An engine that is run apart, and the code of the change in it, gets
// none of them unless the user names one.
func TestNoVariableOfOpenTelemetry(t *testing.T) {
	env := []string{"OTEL_EXPORTER_OTLP_ENDPOINT=http://c:4318", "OTEL_EXPORTER_OTLP_HEADERS=a=b", "OTEL_EXPORTER_OTLP_TRACES_HEADERS=a=b"}
	for _, s := range []Settings{{}, {Keys: &Keys{ID: "i", Secret: "s", Token: "t"}}} {
		for _, phase := range []Phase{Init, Run} {
			give, left := s.Variables(env, phase)
			if slices.ContainsFunc(give, func(v string) bool { return strings.HasPrefix(v, "OTEL_") }) || len(left) != len(env) {
				t.Errorf("given %q, left %q", give, left)
			}
		}
	}
}
