package tx

import (
	"os"
	"path/filepath"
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
