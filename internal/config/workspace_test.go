package config

import (
	"context"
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

// The directory of the engine is of the job: what an engine wrote there and
// git does not track is read, and an entry of the commit that is checked out
// is refused, whatever it is and however its letters are written.
func TestCheckDataDir(t *testing.T) {
	ctx := context.Background()
	const refusal = "is in the commit that is checked out"
	const selected = "mkdir .terraform && echo stage > .terraform/environment"
	tests := []struct {
		name   string
		commit string // what the commit has
		after  string // what is written after it
		dir    string
		want   string // part of the error, or empty for none
	}{
		{"nothing there", "echo x > main.tf", "", ".", ""},
		{"written and not tracked", "echo x > main.tf", selected, ".", ""},
		{"written and ignored", "echo .terraform > .gitignore", selected, ".", ""},
		{"the file of the workspace", selected, "", ".", `".terraform" ` + refusal},
		{"another file of the directory", "mkdir .terraform && echo x > .terraform/tfbraid.db", "", ".", `".terraform" ` + refusal},
		{"a link", "mkdir elsewhere && echo stage > elsewhere/environment && ln -s elsewhere .terraform", "", ".", `".terraform" ` + refusal},
		{"a file of the name", "echo x > .terraform", "", ".", `".terraform" ` + refusal},
		{"other letters", "mkdir .Terraform && echo stage > .Terraform/environment", "", ".", `".Terraform" ` + refusal},
		{"in a root module below the top", "mkdir -p a/b/.terraform && echo stage > a/b/.terraform/environment", "", "a/b", `"a/b/.terraform" ` + refusal},
		{"in another root module", "mkdir -p a/.terraform b && echo stage > a/.terraform/environment && echo x > b/main.tf", "", "b", ""},
		{"at the top, for a root module below it", selected + " && mkdir a && echo x > a/main.tf", "", "a", ""},
		// The path of the root module is taken as the name that it is.
		{"a directory named like a pattern from the top", "mkdir -p ':(top)x/.terraform' x && echo stage > ':(top)x/.terraform/environment' && echo x > x/main.tf", "", ":(top)x", `":(top)x/.terraform" ` + refusal},
		{"beside a directory named like a pattern from the top", "mkdir -p ':(top)x' x/.terraform && echo x > ':(top)x/main.tf' && echo stage > x/.terraform/environment", "", ":(top)x", ""},
		{"a directory named like a glob", "mkdir -p 'a*/.terraform' ab && echo stage > 'a*/.terraform/environment' && echo x > ab/main.tf", "", "a*", `"a*/.terraform" ` + refusal},
		{"beside a directory named like a glob", "mkdir -p 'a*' ab/.terraform && echo x > 'a*/main.tf' && echo stage > ab/.terraform/environment", "", "a*", ""},
		{"a name that only begins so", "echo x > .terraform.lock.hcl", "", ".", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := repository(t, tt.commit+"\ngit add -A && git commit -q -m base")
			if tt.after != "" {
				script(t, repo, tt.after)
			}
			err := CheckDataDir(ctx, filepath.Join(repo, tt.dir))
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("got %v, want an error with %q", err, tt.want)
			}
		})
	}
	// The commit that is checked out is asked, and no other.
	t.Run("only in another commit", func(t *testing.T) {
		repo := repository(t, `echo x > main.tf && git add -A && git commit -q -m base
git checkout -q -b other && mkdir .terraform && echo stage > .terraform/environment && git add -A && git commit -q -m other
git checkout -q main`)
		if err := CheckDataDir(ctx, repo); err != nil {
			t.Errorf("refused: %v", err)
		}
		script(t, repo, "git checkout -q other")
		if err := CheckDataDir(ctx, repo); err == nil {
			t.Error("not refused in the checkout of the commit that has it")
		}
	})
	// Nothing is tracked where there is no repository or no commit.
	t.Run("no repository, and no commit", func(t *testing.T) {
		for _, dir := range []string{t.TempDir(), repository(t, "mkdir .terraform && echo stage > .terraform/environment && git add -A")} {
			if err := CheckDataDir(ctx, dir); err != nil {
				t.Errorf("%s: %v", dir, err)
			}
		}
	})
}
