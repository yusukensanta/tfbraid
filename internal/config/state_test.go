package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateObject(t *testing.T) {
	s3 := func(more string) map[string][]byte {
		return map[string][]byte{"main.tf": []byte("terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n    key = \"a/x.tfstate\"\n" + more + "\n  }\n}\n")}
	}
	for name, tt := range map[string]struct {
		files     map[string][]byte
		workspace string
		want      StateObject
		err       string
	}{
		"default":                    {s3(""), "default", StateObject{"b", "a/x.tfstate", ""}, ""},
		"with a region":              {s3(`region = "r"`), "default", StateObject{"b", "a/x.tfstate", "r"}, ""},
		"another workspace":          {s3(""), "w", StateObject{"b", "env:/w/a/x.tfstate", ""}, ""},
		"with a prefix of its own":   {s3(`workspace_key_prefix = "p/q"`), "w", StateObject{"b", "p/q/w/a/x.tfstate", ""}, ""},
		"a workspace nobody can say": {s3(""), "", StateObject{}, "workspace"},
		"a server of its own":        {s3(`endpoints = { s3 = "http://x" }`), "default", StateObject{}, `"endpoints"`},
		"the old name of that":       {s3(`endpoint = "x"`), "default", StateObject{}, `"endpoint"`},
		"a region by a variable":     {s3(`region = var.r`), "default", StateObject{}, `"region"`},
		"a prefix by a variable":     {s3(`workspace_key_prefix = var.p`), "w", StateObject{}, `"workspace_key_prefix"`},
		"a partial block":            {map[string][]byte{"a.tf": []byte("terraform {\n  backend \"s3\" {\n    key = \"k\"\n  }\n}\n")}, "default", StateObject{}, `"bucket"`},
		"another backend":            {map[string][]byte{"a.tf": []byte("terraform {\n  backend \"gcs\" {}\n}\n")}, "default", StateObject{}, "no s3 backend"},
		"no backend":                 {map[string][]byte{"a.tf": nil}, "default", StateObject{}, "no s3 backend"},
		"no root module":             {nil, "default", StateObject{}, "no configuration"},
	} {
		got, err := stateInBlock(tt.files, tt.workspace)
		if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) || err == nil && got != tt.want {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// What init recorded is what the engine uses, also where the block has less or
// something else.
func TestStateInRecord(t *testing.T) {
	const rest = `, "region": null, "endpoint": null, "endpoints": null, "workspace_key_prefix": null}}}`
	for name, tt := range map[string]struct {
		record    string
		workspace string
		want      StateObject
		ok        bool
		err       string
	}{
		"no init":           {"", "default", StateObject{}, false, ""},
		"recorded":          {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k"` + rest, "default", StateObject{"b", "k", ""}, true, ""},
		"with a region":     {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k", "region": "r"}}}`, "default", StateObject{"b", "k", "r"}, true, ""},
		"a workspace":       {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k"` + rest, "w", StateObject{"b", "env:/w/k", ""}, true, ""},
		"with a prefix":     {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k", "workspace_key_prefix": "p"}}}`, "w", StateObject{"b", "p/w/k", ""}, true, ""},
		"an empty prefix":   {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k", "workspace_key_prefix": ""}}}`, "w", StateObject{"b", "w/k", ""}, true, ""},
		"a server":          {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k", "endpoints": {"s3": "http://x"}}}}`, "default", StateObject{}, true, `"endpoints"`},
		"no key":            {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": null}}}`, "default", StateObject{}, true, `"key"`},
		"another backend":   {`{"backend": {"type": "gcs", "config": {"bucket": "b"}}}`, "default", StateObject{}, true, "no s3 backend"},
		"nothing in it":     {`{}`, "default", StateObject{}, true, "no s3 backend"},
		"not a file of it":  {`{"backend": "hidden-value"`, "default", StateObject{}, true, "cannot be read"},
		"another workspace": {`{"backend": {"type": "s3", "config": {"bucket": "b", "key": "k"}}}`, "", StateObject{}, true, "workspace"},
	} {
		dir := t.TempDir()
		if tt.record != "" {
			if err := os.Mkdir(filepath.Join(dir, ".terraform"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".terraform", "terraform.tfstate"), []byte(tt.record), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, ok, err := stateInRecord(dir, tt.workspace)
		if ok != tt.ok || (err == nil) != (tt.err == "") || err != nil && (!strings.Contains(err.Error(), tt.err) || strings.Contains(err.Error(), "hidden")) || got != tt.want {
			t.Errorf("%s: %+v, %t, %v", name, got, ok, err)
		}
	}
}
