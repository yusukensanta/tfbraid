package tx

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/config"
)

// settingsAsTheSDK reads a file as the SDK of go.mod does. The SDK is asked
// through what it loads for a profile, since its reader is internal: each
// file of the table has to give the same token, certificates and command in
// both. A case that fails after the SDK was moved says that its reader
// changed, and awsini.go follows it.
func TestSettingsAreReadAsTheSDKReadsThem(t *testing.T) {
	for _, v := range []string{"AWS_PROFILE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"} {
		t.Setenv(v, "")
	}
	keys := []string{"web_identity_token_file", "ca_bundle", "credential_process"}
	var lines []string
	for _, value := range []string{
		"ci/token", ` ci/token `, "\tci/token\t", `"ci/token"`, `'ci/token'`, `"ci/token'`, `"ci/token`, `""ci/token""`, `" ci/token "`, `"ci/token" x`, `'a' 'b'`, `"`, `""`, `''x`,
		"ci/token # x", "ci/token ; x", "ci/token\t# x", "ci/token\t; x", "ci/token#x", "ci/token;x", "ci/to#ken # x", "ci/to;ken ; x # y", "ci/token ;x #y", "ci/token #x ;y",
		`"ci/token" # x`, `"ci/token # x"`, `'ci/token ; x'`, `"ci/token" ; "x"`, "# x", "; x", " # x", "", " ", "=", "= x", ": x", "a=b", "a:b", "a = b : c", "[x]", "[x] # y", "x [y]",
		"ci/token\r", `"ci/token"` + "\r", "ci/token # x\r", "sh\n  ci/run.sh", "sh\n\tci/run.sh\n\t--json", "sh\n  ci/run.sh # x", "sh\n  'ci/run.sh'", "sh\n\n  ci/run.sh", "sh\n  # x\n  ci/run.sh",
		"sh\n  ; x\n  ci/run.sh\r", "sh\n  --opt=ci/run.sh", "sh\n  a: b", "sh\n  [x]", "sh\n  [profile q]\n  ci/run.sh", "sh\nci/run.sh", "sh\n  ci/run.sh\nregion = r\n  more",
		"\n  ci/token", "\n  a = ci/token", "\n  a = ci/token\n  b", "\n  a = x\nregion = r", "sh # x\n  ci/run.sh", `"sh"` + "\n  ci/run.sh", "x\n  y\n  z = 1\n  w",
	} {
		for _, form := range []string{"%s = %s", "%s=%s", "%s : %s", "%s:%s", "  %s = %s", "\t%s = %s", "%s %s", "%s\t=\t%s"} {
			lines = append(lines, strings.NewReplacer("%s = %s", "KEY = "+value, "%s=%s", "KEY="+value, "%s : %s", "KEY : "+value, "%s:%s", "KEY:"+value, "%s %s", "KEY "+value, "%s\t=\t%s", "KEY\t=\t"+value).Replace(form))
		}
	}
	var files []string
	for _, line := range lines {
		for _, key := range keys {
			set := strings.ReplaceAll(line, "KEY", key)
			files = append(files,
				"[profile p]\n"+set+"\n",
				"[profile p] # ours\nregion = r\n"+set+"\noutput = json\n",
				"[ profile  p ] ; ours\n"+strings.ToUpper(key)+strings.TrimPrefix(set, key)+"\n",
				set+"\n[profile p]\nregion = r\n",
				"[profile p]\n"+set+"\n[profile q]\n"+key+" = other\n[profile p]\nregion = r\n",
				"[profile p]\n"+key+" = first\n"+set+"\n",
				"[profile p]\n"+set+"\n"+key+" = last\n  more\n",
				"[profile p]\ns3 =\n"+set+"\n",
				"[profile p]\ns3 =\n  "+set+"\n",
				"[profile p]\r\n"+strings.ReplaceAll(set, "\n", "\r\n")+"\r\n",
				"[profile p\n"+set+"\n", "[]\n"+set+"\n", "[profile p q]\n"+set+"\n", "[p]\n"+set+"\n",
			)
		}
	}
	dir := t.TempDir()
	differ, skipped := 0, 0
	load := func(contents string) (config.SharedConfig, error) {
		file := filepath.Join(dir, "config")
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return config.LoadSharedConfigProfile(t.Context(), "p", func(o *config.LoadSharedConfigOptions) {
			o.ConfigFiles, o.CredentialsFiles = []string{file}, []string{}
		})
	}
	for _, contents := range files {
		shared, err := load(contents)
		if err != nil && strings.Contains(err.Error(), "requires role_arn") {
			// The SDK takes a token only with a role. That is in a section of
			// its own at the end, where it is part of no other line.
			shared, err = load(contents + "[profile p]\nrole_arn = arn:aws:iam::123456789012:role/r\n")
		}
		want := map[string]string{}
		// A profile that the file does not have is an error, and has no values.
		if err == nil {
			want = map[string]string{"web_identity_token_file": shared.WebIdentityTokenFile, "ca_bundle": shared.CustomCABundle, "credential_process": shared.CredentialProcess}
		} else if !strings.Contains(err.Error(), "failed to get shared config profile") {
			if skipped++; skipped <= 5 {
				t.Logf("%q: %v", contents, err)
			}
			continue // the SDK refuses what the profile says together, which is not about how it is read
		}
		got := map[string]string{"web_identity_token_file": "", "ca_bundle": "", "credential_process": ""}
		for _, s := range settingsAsTheSDK(contents) {
			if _, is := got[s.key]; is && s.section == "profile p" {
				got[s.key] = s.value
			}
		}
		for _, key := range keys {
			if got[key] != want[key] {
				if differ++; differ <= 20 {
					t.Errorf("%q: %s is %q, and the SDK has %q", contents, key, got[key], want[key])
				}
			}
		}
	}
	if skipped > 0 {
		t.Errorf("%d of %d files were not compared", skipped, len(files))
	}
	if differ > 20 {
		t.Errorf("%d differ in all", differ)
	}
}

// The copy of the reader of the SDK in awsini.go is of one version of the
// SDK. When go.mod has another one, the reader can have changed.
func TestTheSDKIsTheOneThatItsReaderWasCopiedFrom(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*github\.com/aws/aws-sdk-go-v2/config (v\S+)`).FindSubmatch(mod)
	if m == nil {
		t.Fatal("go.mod does not name github.com/aws/aws-sdk-go-v2/config")
	}
	if has := string(m[1]); has != sdkOfSettings {
		t.Errorf("go.mod has github.com/aws/aws-sdk-go-v2/config %s, and internal/tx/awsini.go was read against %s: read internal/ini of %s again "+
			"(tokenize.go, parse.go, strings.go), make settingsAsTheSDK read as it does, and then change the constant sdkOfSettings", has, sdkOfSettings, has)
	}
}

// Files that nobody would write, made of the pieces that a reader can take
// in more than one way, are read as the SDK reads them: as a file with
// settings, where a profile is "[profile p]", and as one with credentials,
// where it is "[p]". The seed is fixed, so every run has the same files.
func TestSettingsMadeAtRandomAreReadAsTheSDKReadsThem(t *testing.T) {
	for _, v := range []string{"AWS_PROFILE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"} {
		t.Setenv(v, "")
	}
	const files = 20000
	random := rand.New(rand.NewPCG(20261231, 7))
	keys := []string{"web_identity_token_file", "ca_bundle", "credential_process"}
	pieces := []string{" ", " ", "\t", "\r", "\x00", "\ufeff", "\v", "\f", "\u00a0", "\u2003", `"`, `"`, "'", "#", ";", " #", " ;", "\t#", "[", "]", "=", "=", ":", " = ",
		"a", "ci/token", "sh", "x y", "region", "s3", "KEY", "KEY", "UPPER"}
	heads := map[bool][]string{
		false: {"[profile p]", "[profile p]", "[ profile\tp ]", "[profile p] # x", "[profile p]#x", "[profile q]", "[default]", "[sso-session s]", "[services v]", "[q]", "[profile p q]", "[]", "[profile p", "\ufeff[profile p]", " [profile p]", "[profile p];"},
		true:  {"[p]", "[p]", "[ p ]", "[p] ; x", "[q]", "[default]", "[profile p]", "[p q]", "[]", "[p", "\ufeff[p]", "\t[p]", "[sso-session s]"},
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "settings")
	load := func(contents string, credentials bool) (config.SharedConfig, error) {
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		return config.LoadSharedConfigProfile(t.Context(), "p", func(o *config.LoadSharedConfigOptions) {
			if o.ConfigFiles, o.CredentialsFiles = []string{file}, []string{}; credentials {
				o.ConfigFiles, o.CredentialsFiles = []string{}, []string{file}
			}
		})
	}
	differ, skipped, set := 0, 0, 0
	for n := range files {
		// One of the three keys in a file: the SDK refuses a profile with a
		// program and a token, which says nothing about how it reads.
		key, credentials := keys[n%len(keys)], n%2 == 1
		section, role := "profile p", "[profile p]\nrole_arn = arn:aws:iam::123456789012:role/r\n"
		if credentials {
			section, role = "p", "[p]\nrole_arn = arn:aws:iam::123456789012:role/r\n"
		}
		var b strings.Builder
		if random.IntN(5) > 0 {
			b.WriteString(heads[credentials][random.IntN(2)] + "\n") // most files have the profile
		}
		for range 1 + random.IntN(8) {
			switch kind := random.IntN(8); {
			case kind == 0:
				b.WriteString(heads[credentials][random.IntN(len(heads[credentials]))])
			default:
				if kind < 4 { // a line that sets the key, or looks as if it did
					b.WriteString([]string{"", "", "", " ", "\t"}[random.IntN(5)] + []string{key, key, strings.ToUpper(key), "region"}[random.IntN(4)] + []string{"=", " = ", ":", " : ", "\t=", " "}[random.IntN(6)])
				}
				for range random.IntN(7) {
					piece := pieces[random.IntN(len(pieces))]
					b.WriteString(strings.NewReplacer("KEY", key, "UPPER", strings.ToUpper(key)).Replace(piece))
				}
			}
			b.WriteString([]string{"\n", "\n", "\n", "\r\n"}[random.IntN(4)])
		}
		contents := b.String()
		shared, err := load(contents, credentials)
		if err != nil && strings.Contains(err.Error(), "requires role_arn") {
			shared, err = load(contents+role, credentials)
		}
		want := ""
		if err == nil {
			want = map[string]string{"web_identity_token_file": shared.WebIdentityTokenFile, "ca_bundle": shared.CustomCABundle, "credential_process": shared.CredentialProcess}[key]
		} else if !strings.Contains(err.Error(), "failed to get shared config profile") {
			if skipped++; skipped <= 5 {
				t.Logf("%q: %v", contents, err)
			}
			continue
		}
		got := ""
		for _, s := range settingsAsTheSDK(contents) {
			if s.key == key && s.section == section {
				got = s.value
			}
		}
		if got != "" {
			set++
		}
		if got != want {
			if differ++; differ <= 20 {
				t.Errorf("%q, credentials %v: %s is %q, and the SDK has %q", contents, credentials, key, got, want)
			}
		}
	}
	// The files have to say something, or the comparison says nothing.
	if skipped > 0 || differ > 20 || set < files/4 {
		t.Errorf("of %d files, %d differ, %d were not compared, and %d set the key", files, differ, skipped, set)
	}
}
