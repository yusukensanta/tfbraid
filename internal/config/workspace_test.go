package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspace(t *testing.T) {
	root := func(t *testing.T, environment *string) string {
		dir := t.TempDir()
		if environment != nil {
			if err := os.Mkdir(filepath.Join(dir, ".terraform"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".terraform", "environment"), []byte(*environment), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	file := func(content string) *string { return &content }
	tests := []struct {
		name        string
		variable    string
		environment *string // content of .terraform/environment; nil for no file
		want        string
	}{
		{"nothing selected", "", nil, "default"},
		{"the file", "", file("stage"), "stage"},
		{"the file as an engine may end it", "", file("stage\n"), "stage"},
		{"an empty file", "", file(""), "default"},
		{"the variable", "prod", nil, "prod"},
		{"the variable wins over the file", "prod", file("stage"), "prod"},
		{"the variable says default against the file", "default", file("stage"), "default"},
		// Whether the name is one that a coordinator can have is for Derive.
		{"a name is not judged here", "../x", nil, "../x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Workspace(root(t, tt.environment), func(name string) string {
				if name == "TF_WORKSPACE" {
					return tt.variable
				}
				return ""
			})
			if err != nil || got != tt.want {
				t.Errorf("Workspace = %q, %v, want %q", got, err, tt.want)
			}
		})
	}

	// The engines go on with "default" when they cannot read the file. That
	// could be the coordinator of another workspace: no guess.
	t.Run("a file that cannot be read", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".terraform", "environment"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got, err := Workspace(dir, func(string) string { return "" }); err == nil || got != "" {
			t.Errorf("Workspace = %q, %v, want an error", got, err)
		}
	})
}

// TestDeriveForAWorkspace: every workspace but the default has a state of its
// own, and so a coordinator of its own (DESIGN.md 13.11).
func TestDeriveForAWorkspace(t *testing.T) {
	dir := filepath.Join("envs", "prod")
	s3 := map[string][]byte{"main.tf": []byte("terraform {\n  backend \"s3\" {\n    bucket = \"b\"\n    key = \"net/terraform.tfstate\"\n  }\n}\n")}
	local := map[string][]byte{"main.tf": []byte(`resource "terraform_data" "a" {}`)}
	gcs := map[string][]byte{"main.tf": []byte("terraform {\n  backend \"gcs\" {\n  }\n}\n")}
	db := func(name string) string { return "sqlite:" + filepath.Join(dir, ".terraform", name) }
	tests := []struct {
		name      string
		files     map[string][]byte
		workspace string
		want      string
	}{
		{"s3, default", s3, "default", "s3://b/tfbraid/v1/net/terraform"},
		{"s3, stage", s3, "stage", "s3://b/tfbraid/v1/net/terraform/workspaces/stage"},
		{"s3, prod", s3, "prod", "s3://b/tfbraid/v1/net/terraform/workspaces/prod"},
		{"local, default", local, "default", db("tfbraid.db")},
		{"local, stage", local, "stage", db("tfbraid-stage.db")},
		{"local, prod", local, "prod", db("tfbraid-prod.db")},
		{"what the engines allow in a name", local, "eu-west-1_v2.blue~$&+:=@", db("tfbraid-eu-west-1_v2.blue~$&+:=@.db")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := Derive(tt.files, dir, tt.workspace); err != nil || got != tt.want {
				t.Errorf("Derive = %q, %v, want %q", got, err, tt.want)
			}
		})
	}

	for _, name := range []string{"", "a/b", "/abs", `a\b`, "..", "../prod", "a..b", "a b", "a%2Fb", "a?b", "a#b", "é"} {
		for kind, files := range map[string]map[string][]byte{"s3": s3, "local": local} {
			if got, err := Derive(files, dir, name); err == nil || got != "" || !strings.Contains(err.Error(), "workspace name") {
				t.Errorf("%s, workspace %q: Derive = %q, %v, want an error about the workspace name", kind, name, got, err)
			}
		}
	}
	// Where no coordinator follows anyway, the backend is what the error names.
	if _, err := Derive(gcs, dir, "../prod"); err == nil || !strings.Contains(err.Error(), `backend "gcs"`) {
		t.Errorf("Derive = %v, want an error about the backend", err)
	}
}
