package tx

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/yusukensanta/tfbraid/internal/engine"
)

func gitRepo(t *testing.T, script string) string {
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

func TestGit(t *testing.T) {
	repo := gitRepo(t, `
mkdir -p env/prod scripts
echo one > env/prod/main.tf; echo x > shared.txt; printf '#!/bin/sh\n' > scripts/run.sh; chmod +x scripts/run.sh
ln -s ../../shared.txt env/prod/link
git add -A; git commit -q -m base
git checkout -q -b ours; echo two > env/prod/main.tf; echo new > 'odd name.txt'; git rm -q shared.txt; git add -A; git commit -q -m ours
git checkout -q -b theirs main; echo three > env/prod/main.tf; git commit -q -a -m theirs
git checkout -q -b other main; echo y > other.txt; git add -A; git commit -q -m other
git checkout -q main`)

	if _, err := mergedTree(ctx, repo, "main", "nope"); err == nil || errors.Is(err, errMergeConflict) {
		t.Errorf("unknown commit: %v", err)
	}
	if _, err := mergedTree(ctx, repo, "ours", "theirs"); !errors.Is(err, errMergeConflict) {
		t.Errorf("err = %v, want a merge conflict", err)
	}
	tree, err := mergedTree(ctx, repo, "other", "ours")
	if err != nil {
		t.Fatal(err)
	}
	files, err := changedFiles(ctx, repo, "other", tree)
	if want := []string{"env/prod/main.tf", "odd name.txt", "shared.txt"}; err != nil || !slices.Equal(files, want) {
		t.Errorf("changed files = %q, %v", files, err)
	}
	if files, err := changedFiles(ctx, repo, "main", "main"); err != nil || files != nil {
		t.Errorf("no change: %q, %v", files, err)
	}

	dest := filepath.Join(t.TempDir(), "checkout")
	if err := extract(ctx, repo, tree, dest); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"env/prod/main.tf": "two\n", "other.txt": "y\n", "odd name.txt": "new\n"} {
		if got, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dest, "scripts/run.sh")); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("script: %v, %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(dest, "env/prod/link")); err != nil || target != "../../shared.txt" {
		t.Errorf("link: %q, %v", target, err)
	}
	if out, _ := git(ctx, repo, "status", "--porcelain"); out != "" {
		t.Errorf("the work tree changed: %s", out)
	}
	if err := extract(ctx, repo, "nope", t.TempDir()); err == nil {
		t.Error("extracting an unknown commit succeeded")
	}
}

// An archive must not be able to write outside its directory.
func TestUntarStaysInside(t *testing.T) {
	for name, entries := range map[string][]tar.Header{
		"parent directory": {{Name: "../escaped", Typeflag: tar.TypeReg, Mode: 0o600}},
		"through a link":   {{Name: "link", Typeflag: tar.TypeSymlink, Linkname: ".."}, {Name: "link/escaped", Typeflag: tar.TypeReg, Mode: 0o600}},
	} {
		t.Run(name, func(t *testing.T) {
			var archive bytes.Buffer
			w := tar.NewWriter(&archive)
			for _, h := range entries {
				if err := w.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
			}
			w.Close()
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			os.Mkdir(dest, 0o700)
			root, err := os.OpenRoot(dest)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if err := untar(root, tar.NewReader(&archive)); err == nil {
				t.Error("no error")
			}
			if _, err := os.Stat(filepath.Join(parent, "escaped")); err == nil {
				t.Error("a file was written outside the directory")
			}
		})
	}
}

// A read of the state during the push of another process can come back empty.
func TestPullStateReadsAgain(t *testing.T) {
	script := filepath.Join(t.TempDir(), "terraform")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
case "$1" in
version) echo "Terraform v1.17.0" ;;
state)
  n=$(cat count 2>/dev/null || echo 0)
  echo $((n + 1)) >count
  if [ "$n" -ge "$EMPTY_READS" ]; then echo '{"version": 4, "serial": 7}'; fi
  ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		empty, want string
		reads       string
	}{{"0", `{"version": 4, "serial": 7}`, "1"}, {"2", `{"version": 4, "serial": 7}`, "3"}, {"99", "", "4"}} {
		dir := t.TempDir()
		t.Setenv("EMPTY_READS", tt.empty)
		d, err := engine.Open(ctx, script, dir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pullState(ctx, d)
		if err != nil || strings.TrimSpace(string(got)) != tt.want {
			t.Errorf("%s empty reads: got %q, %v", tt.empty, got, err)
		}
		if reads, _ := os.ReadFile(filepath.Join(dir, "count")); strings.TrimSpace(string(reads)) != tt.reads {
			t.Errorf("%s empty reads: the state was read %s times, want %s", tt.empty, reads, tt.reads)
		}
	}
}
