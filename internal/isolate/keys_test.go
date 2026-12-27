package isolate

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/errtext"
)

func TestKeysFrom(t *testing.T) {
	for name, tt := range map[string]struct {
		env  map[string]string
		want string // in the error, or "" for none
	}{
		"whole":            {map[string]string{keysPrefix + idName: "a", keysPrefix + secretName: "b", keysPrefix + tokenName: "c", idName: "d"}, ""},
		"nothing":          {nil, keysPrefix + idName + ", " + keysPrefix + secretName + ", " + keysPrefix + tokenName},
		"no session token": {map[string]string{keysPrefix + idName: "a", keysPrefix + secretName: "b"}, "empty: " + keysPrefix + tokenName},
		"an empty output":  {map[string]string{keysPrefix + idName: "", keysPrefix + secretName: "b", keysPrefix + tokenName: "c"}, "empty: " + keysPrefix + idName},
		"the same set":     {map[string]string{keysPrefix + idName: "one-and-the-same", keysPrefix + secretName: "b", keysPrefix + tokenName: "c", idName: "one-and-the-same"}, "are the same"},
	} {
		k, err := KeysFrom(func(name string) (string, bool) { v, ok := tt.env[name]; return v, ok })
		if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v; want %q", name, err, tt.want)
		}
		if err != nil && strings.Contains(err.Error(), "one-and-the-same") {
			t.Errorf("%s: the error has a key: %v", name, err)
		}
		if err == nil {
			if *k != (Keys{"a", "b", "c"}) {
				t.Error("other keys than those that were given")
			}
			if text, err := json.Marshal(Settings{Keys: k}); err != nil || strings.Contains(string(text), `"b"`) {
				t.Errorf("as JSON: %s %v", text, err)
			}
			if text := fmt.Sprintf("%v %+v %#v", k, Settings{Keys: k}, k); strings.Contains(text, `"b"`) || strings.Contains(text, "{a b c}") {
				t.Errorf("printed: %s", text)
			}
		}
	}
}

// An engine with credentials of its own gets of AWS what is on the list, and
// nothing else: not what nobody has thought of, and not because it was named.
func TestVariablesWithKeys(t *testing.T) {
	env := []string{
		"PATH=/bin", "TF_VAR_a=1", "AWS_REGION=r", "AWS_ENDPOINT_URL_S3=e", "AWS_CA_BUNDLE=/c",
		"AWS_ACCESS_KEY_ID=job", "AWS_SECRET_ACCESS_KEY=job", "AWS_SESSION_TOKEN=job", "AWS_SECURITY_TOKEN=job", "AWS_PROFILE=job", "AWS_DEFAULT_PROFILE=job",
		"AWS_CONFIG_FILE=/job", "AWS_SHARED_CREDENTIALS_FILE=/job", "AWS_ROLE_ARN=job", "AWS_WEB_IDENTITY_TOKEN_FILE=/job",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI=job", "AWS_CONTAINER_AUTHORIZATION_TOKEN=job", "AWS_INVENTED_TOMORROW=job",
		"ACTIONS_ID_TOKEN_REQUEST_TOKEN=job", "ACTIONS_ID_TOKEN_REQUEST_URL=job",
		keysPrefix + idName + "=own", keysPrefix + secretName + "=own", keysPrefix + tokenName + "=own",
	}
	var all []string // the user names every one of them
	for _, v := range env {
		name, _, _ := strings.Cut(v, "=")
		all = append(all, name)
	}
	for _, phase := range []Phase{Run, Init} {
		give, left := (&Settings{Env: all, Keys: &Keys{"own-id", "own-secret", "own-token"}}).Variables(env, phase)
		want := []string{"AWS_ACCESS_KEY_ID=own-id", "AWS_CA_BUNDLE=/c", "AWS_ENDPOINT_URL_S3=e", "AWS_REGION=r", "AWS_SECRET_ACCESS_KEY=own-secret",
			"AWS_SESSION_TOKEN=own-token", "PATH=/bin", "TF_VAR_a=1", "TMPDIR=/tmp"}
		if got := slices.Sorted(slices.Values(give)); !slices.Equal(got, want) {
			t.Errorf("phase %d: gives %v; want %v", phase, got, want)
		}
		if len(left) != 15 || slices.ContainsFunc(left, func(n string) bool { return strings.HasPrefix(n, keysPrefix) }) {
			t.Errorf("phase %d: leaves %v", phase, left)
		}
	}
}

func TestCheckKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the settings are for Linux")
	}
	top := t.TempDir()
	home, job, other := filepath.Join(top, "home"), filepath.Join(top, "job"), filepath.Join(top, "other")
	for _, d := range []string{filepath.Join(home, ".aws"), job, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	token, link := filepath.Join(job, "token"), filepath.Join(other, "link")
	if err := os.WriteFile(token, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(token, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	secret := rand.Text()
	here, err := filepath.Abs("keys_test.go") // a file where this process runs
	if err != nil {
		t.Fatal(err)
	}
	keys := &Keys{"a", "b", "c"}
	for name, tt := range map[string]struct {
		set   Settings
		env   []string
		shown []Shown
		want  string
	}{
		"nothing of it":             {Settings{Files: []string{other}}, []string{"AWS_WEB_IDENTITY_TOKEN_FILE=" + token, "AWS_SECRET_ACCESS_KEY=" + secret, "AWS_PROFILE=other"}, nil, ""},
		"a file that is not there":  {Settings{Files: []string{job}}, []string{"AWS_CONFIG_FILE=" + filepath.Join(job, "gone")}, nil, ""},
		"a variable of the job":     {Settings{Env: []string{"AWS_PROFILE"}}, nil, nil, "-isolate-env"},
		"one that nobody knows":     {Settings{Env: []string{"AWS_INVENTED_TOMORROW"}}, nil, nil, "-isolate-env"},
		"the identity of the job":   {Settings{Env: []string{"ACTIONS_ID_TOKEN_REQUEST_TOKEN"}}, nil, nil, "-isolate-env"},
		"its own under their names": {Settings{Env: []string{keysPrefix + secretName}}, nil, nil, "-isolate-env"},
		"a variable that is given":  {Settings{Env: []string{"AWS_REGION", "GITHUB_TOKEN"}}, nil, nil, ""},
		"a secret by another name":  {Settings{}, []string{"AWS_SECRET_ACCESS_KEY=" + secret, "TF_VAR_x={\"k\":\"" + secret + "\"}"}, nil, "TF_VAR_x"},
		"the token":                 {Settings{Files: []string{token}}, []string{"AWS_WEB_IDENTITY_TOKEN_FILE=" + token}, nil, "-isolate-file"},
		"the directory around it":   {Settings{Files: []string{job}}, []string{"AWS_WEB_IDENTITY_TOKEN_FILE=" + token}, nil, "-isolate-file"},
		"by a link":                 {Settings{Files: []string{link}}, []string{"AWS_WEB_IDENTITY_TOKEN_FILE=" + token}, nil, "-isolate-file"},
		"where the variable links":  {Settings{Files: []string{token}}, []string{"AWS_WEB_IDENTITY_TOKEN_FILE=" + link}, nil, "-isolate-file"},
		"a file of tomorrow":        {Settings{Files: []string{job}}, []string{"AWS_INVENTED_TOMORROW_FILE=" + token}, nil, "-isolate-file"},
		"the home directory":        {Settings{Files: []string{home}}, nil, nil, "-isolate-file"},
		"below the plugin cache":    {Settings{}, []string{"AWS_CONFIG_FILE=" + token, cacheVariable + "=" + job}, nil, cacheVariable},
		"no plugin cache":           {Settings{}, []string{"AWS_CONFIG_FILE=" + here, cacheVariable + "=", configVariable + "=keys_test.go"}, nil, ""},
		"the cache of a login":      {Settings{Files: []string{job}}, []string{"AWS_LOGIN_CACHE_DIRECTORY=" + job}, nil, "-isolate-file"},
		"a program and data":        {Settings{Files: []string{job}}, []string{"AWS_PAGER=/usr/bin/env", "AWS_DATA_PATH=" + job}, nil, ""},
		"a secret like a path":      {Settings{}, []string{"AWS_SECRET_ACCESS_KEY=/" + secret, "TF_VAR_x=/" + secret}, nil, "TF_VAR_x"},
		"a name that is too long":   {Settings{Files: []string{job}}, []string{"AWS_INVENTED_TOMORROW_FILE=/" + strings.Repeat("x", 5000)}, nil, ""},
		"below a file":              {Settings{Files: []string{job}}, []string{"AWS_CONFIG_FILE=" + token + "/x"}, nil, ""},
		"below the system":          {Settings{}, []string{"AWS_CONFIG_FILE=/usr/bin/env"}, nil, "the system"},
		"an input":                  {Settings{}, []string{"AWS_CONFIG_FILE=" + token}, []Shown{{"the input", token}}, "the input"},
	} {
		tt.set.Keys = keys
		err := tt.set.CheckKeys(tt.env, tt.shown...)
		if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v; want %q", name, err, tt.want)
		}
		if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(errtext.Public(err), top)) {
			t.Errorf("%s: a value, or a path in the report: %v", name, err)
		}
		tt.set.Keys = nil // as before
		if err := tt.set.CheckKeys(tt.env, tt.shown...); err != nil {
			t.Errorf("%s: without credentials of its own: %v", name, err)
		}
	}
}
