package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// repository makes a git repository from a script and returns its directory.
func repository(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("sh", "-ec", "git init -q -b main\n"+script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return dir
}

const s3Backend = `terraform {
  backend "s3" {
    bucket = "%s"
    key    = "prod/terraform.tfstate"
  }
}
`

// TestLoadReadsTheBaseCommit is the security property of DESIGN.md 13.10: a
// pull request that changes .tfbraid/ or the backend block is handled with
// what the base branch says, whatever its own commit and the work tree hold.
func TestLoadReadsTheBaseCommit(t *testing.T) {
	ctx := context.Background()
	repo := repository(t, `
mkdir -p .tfbraid envs/prod
printf 'engine: tofu\ncoordinator: auto\n' > .tfbraid/config.yaml
printf '`+s3Backend+`' base-state > envs/prod/main.tf
git add -A && git commit -q -m base

git checkout -q -b pr
printf 'engine: terraform\ncoordinator: sqlite:/tmp/of-the-change.db\nallow_untested_engine: true\n' > .tfbraid/config.yaml
printf '`+s3Backend+`' state-of-the-change > envs/prod/main.tf
git commit -q -a -m change

# Not committed: the work tree of the checkout.
printf 'coordinator: sqlite:/tmp/of-the-work-tree.db\n' > .tfbraid/config.yaml
printf '`+s3Backend+`' state-of-the-work-tree > envs/prod/main.tf
`)
	root := filepath.Join(repo, "envs", "prod")
	tests := []struct {
		rev         string
		file        File
		coordinator string
	}{
		{"main", File{Engine: "tofu", Coordinator: Auto, ApplyOn: "pr", Mode: "aggressive", Proxy: "off"},
			"s3://base-state/tfbraid/v1/prod/terraform"},
		// Asked for by name, the commit of the change is read: the work tree
		// never is.
		{"HEAD", File{Engine: "terraform", Coordinator: "sqlite:/tmp/of-the-change.db", ApplyOn: "pr", Mode: "aggressive", Proxy: "off", AllowUntestedEngine: true},
			"s3://state-of-the-change/tfbraid/v1/prod/terraform"},
	}
	for _, tt := range tests {
		t.Run(tt.rev, func(t *testing.T) {
			file, commit, err := Load(ctx, root, tt.rev)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(file, tt.file) {
				t.Errorf("file = %+v, want %+v", file, tt.file)
			}
			if got, err := commit.Coordinator(ctx, DefaultWorkspace); err != nil || got != tt.coordinator {
				t.Errorf("Coordinator = %q, %v, want %q", got, err, tt.coordinator)
			}
		})
	}

	// The same from the top of the repository, where there is no root module.
	file, commit, err := Load(ctx, repo, "main")
	if err != nil || file.Engine != "tofu" {
		t.Errorf("Load at the top = %+v, %v", file, err)
	}
	if got, err := commit.Coordinator(ctx, DefaultWorkspace); err == nil || !strings.Contains(err.Error(), "no configuration at that commit") {
		t.Errorf("Coordinator at the top = %q, %v", got, err)
	}
}

func TestLoad(t *testing.T) {
	ctx := context.Background()
	repo := repository(t, `
echo 'resource "terraform_data" "a" {}' > main.tf
git add -A && git commit -q -m 'no file'

git checkout -q -b invalid
mkdir .tfbraid && printf 'engine: tofu\napply_on: merge\n' > .tfbraid/config.yaml
git add -A && git commit -q -m 'a field that is not built'

git checkout -q -b linked main
mkdir .tfbraid && printf 'engine: tofu\n' > elsewhere.yaml && ln -s ../elsewhere.yaml .tfbraid/config.yaml
ln -s main.tf linked.tf
git add -A && git commit -q -m 'links'

git checkout -q -b directory main
mkdir -p .tfbraid/config.yaml && touch .tfbraid/config.yaml/x
mkdir new && echo 'terraform { backend "s3" {} }' > new/main.tf
git add -A && git commit -q -m 'a directory of that name, and a new root module'

git checkout -q main
# Only in the work tree: must not be read.
mkdir .tfbraid && echo 'no: such field' > .tfbraid/config.yaml
`)

	t.Run("a commit without the file", func(t *testing.T) {
		file, commit, err := Load(ctx, repo, "main")
		if err != nil || !reflect.DeepEqual(file, Defaults()) {
			t.Fatalf("Load = %+v, %v, want the defaults", file, err)
		}
		// No backend block: the state is in the directory.
		want := "sqlite:" + filepath.Join(repo, ".terraform", "tfbraid.db")
		if got, err := commit.Coordinator(ctx, DefaultWorkspace); err != nil || got != want {
			t.Errorf("Coordinator = %q, %v, want %q", got, err, want)
		}
	})
	t.Run("a file that is refused", func(t *testing.T) {
		_, _, err := Load(ctx, repo, "invalid")
		for _, want := range []string{".tfbraid/config.yaml at invalid: line 2:", `apply_on: "merge" is not built yet`} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("Load: %v, want an error with %q", err, want)
			}
		}
	})
	t.Run("a link in place of the file", func(t *testing.T) {
		if _, _, err := Load(ctx, repo, "linked"); err == nil || !strings.Contains(err.Error(), `"config.yaml" is not a regular file`) {
			t.Errorf("Load: %v", err)
		}
	})
	t.Run("a directory in place of the file", func(t *testing.T) {
		if _, _, err := Load(ctx, repo, "directory"); err == nil || !strings.Contains(err.Error(), `"config.yaml" is not a regular file`) {
			t.Errorf("Load: %v", err)
		}
	})
	t.Run("a link among the configuration files", func(t *testing.T) {
		linked := repository(t, `
echo 'resource "terraform_data" "a" {}' > main.tf && ln -s main.tf linked.tf
git add -A && git commit -q -m links`)
		_, commit, err := Load(ctx, linked, "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := commit.Coordinator(ctx, DefaultWorkspace); err == nil || !strings.Contains(err.Error(), `"linked.tf" is not a regular file`) {
			t.Errorf("Coordinator = %q, %v", got, err)
		}
	})
	t.Run("a root module that the commit does not have", func(t *testing.T) {
		// The directory is of the other branch; at main it does not exist, so
		// nothing says what its backend is.
		dir := filepath.Join(repo, "new")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(`terraform { backend "local" {} }`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, commit, err := Load(ctx, dir, "main")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := commit.Coordinator(ctx, DefaultWorkspace); err == nil || !strings.Contains(err.Error(), "no configuration at that commit") {
			t.Errorf("Coordinator = %q, %v", got, err)
		}
	})
	t.Run("a commit that is not there", func(t *testing.T) {
		for _, rev := range []string{"origin/main", "-h", "--upload-pack=x", ""} {
			_, commit, err := Load(ctx, repo, rev)
			if err == nil || errors.Is(err, ErrNoRepository) || commit != nil || !strings.Contains(err.Error(), "which is not in the repository") {
				t.Errorf("Load(%q) = %v, %v", rev, commit, err)
			}
		}
	})
	t.Run("a tree is not a commit", func(t *testing.T) {
		if _, _, err := Load(ctx, repo, "main^{tree}"); err == nil || errors.Is(err, ErrNoRepository) {
			t.Errorf("Load: %v", err)
		}
	})
	t.Run("no repository", func(t *testing.T) {
		file, commit, err := Load(ctx, t.TempDir(), "main")
		if !errors.Is(err, ErrNoRepository) || commit != nil || !reflect.DeepEqual(file, Defaults()) {
			t.Errorf("Load = %+v, %v, %v", file, commit, err)
		}
		if got, err := commit.Coordinator(ctx, DefaultWorkspace); !errors.Is(err, ErrNoRepository) || got != "" {
			t.Errorf("Coordinator = %q, %v", got, err)
		}
	})
	t.Run("a repository without a commit", func(t *testing.T) {
		empty := repository(t, "mkdir .tfbraid && echo 'engine: tofu' > .tfbraid/config.yaml")
		if file, _, err := Load(ctx, empty, "HEAD"); !errors.Is(err, ErrNoRepository) || !reflect.DeepEqual(file, Defaults()) {
			t.Errorf("Load(HEAD) = %+v, %v", file, err)
		}
		if _, _, err := Load(ctx, empty, "main"); err == nil || errors.Is(err, ErrNoRepository) {
			t.Errorf("Load(main) = %v", err)
		}
	})
	t.Run("a directory that does not exist", func(t *testing.T) {
		if _, _, err := Load(ctx, filepath.Join(repo, "nowhere"), "main"); err == nil || errors.Is(err, ErrNoRepository) {
			t.Errorf("Load: %v", err)
		}
	})
}

// A clone can hold refs/replace, which make git read another object under
// the ID of a commit. The settings of a base commit are those of the commit
// with that ID, whatever the clone was told to read in its place.
func TestLoadIgnoresReplacedObjects(t *testing.T) {
	ctx := context.Background()
	repo := repository(t, `
mkdir .tfbraid
printf 'engine: tofu\n' > .tfbraid/config.yaml
git add -A && git commit -q -m base
git checkout -q -b other
printf 'engine: terraform\nallow_untested_engine: true\n' > .tfbraid/config.yaml
git commit -q -a -m other
git checkout -q main
git replace "$(git rev-parse main)" "$(git rev-parse other)"
git replace "$(git rev-parse main^{tree})" "$(git rev-parse other^{tree})"
`)
	file, _, err := Load(ctx, repo, "main")
	if err != nil || file.Engine != "tofu" || file.AllowUntestedEngine {
		t.Errorf("the settings of the base commit: %+v, %v", file, err)
	}
}

// TestBackendOfADirectoryNamedLikeAPattern: the backend block is read from
// the root module, also where its name is a pattern for git that means
// another directory.
func TestBackendOfADirectoryNamedLikeAPattern(t *testing.T) {
	ctx := context.Background()
	repo := repository(t, `
mkdir -p ':(top)x' x 'a*' ab
printf '`+s3Backend+`' of-the-pattern > ':(top)x/main.tf'
printf '`+s3Backend+`' of-another > x/main.tf
printf '`+s3Backend+`' of-the-glob > 'a*/main.tf'
printf '`+s3Backend+`' of-another > ab/main.tf
git add -A && git commit -q -m base
`)
	for dir, want := range map[string]string{
		":(top)x": "s3://of-the-pattern/tfbraid/v1/prod/terraform",
		"a*":      "s3://of-the-glob/tfbraid/v1/prod/terraform",
	} {
		_, commit, err := Load(ctx, filepath.Join(repo, dir), "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := commit.Coordinator(ctx, DefaultWorkspace); err != nil || got != want {
			t.Errorf("%s: Coordinator = %q, %v, want %q", dir, got, err, want)
		}
	}
}
