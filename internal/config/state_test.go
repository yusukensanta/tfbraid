package config

import (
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
		got, err := stateObject(tt.files, tt.workspace)
		if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) || err == nil && got != tt.want {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}
