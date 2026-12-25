package tx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestStagedRoot(t *testing.T) {
	stage := func(t *testing.T, files map[string]string, links map[string]string) string {
		t.Helper()
		checkout := t.TempDir()
		for name, content := range files {
			path := filepath.Join(checkout, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for name, target := range links {
			path := filepath.Join(checkout, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
		return checkout
	}
	outside := t.TempDir()
	module := map[string]string{"env/prod/main.tf": "", "env/prod/.terraform.lock.hcl": "", "modules/x/terraform.tfstate": "", "modules/x/.terraform/y": ""}

	// What a root module may have, links included: only the names count.
	ok := stage(t, module, map[string]string{"env/prod/shared.tf": "../shared.tf", "env/prod/data": outside, "top.tfstate": outside})
	for _, root := range []string{"env/prod", "env/prod/", "./env/prod"} {
		if err := stagedRoot(ok, root); err != nil {
			t.Errorf("%s: %v", root, err)
		}
	}
	if err := stagedRoot(ok, "env/stage"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a root module that the commit lacks: %v", err)
	}
	if err := stagedRoot(ok, "env/prod/main.tf"); err == nil || errors.As(err, new(unsupported)) {
		t.Errorf("a file in place of the root module: %v", err)
	}

	refused := func(t *testing.T, checkout, root, file string) {
		t.Helper()
		var feature unsupported
		if err := stagedRoot(checkout, root); !errors.As(err, &feature) || feature.file != file {
			t.Errorf("%v (file %q), want the file %q refused", err, feature.file, file)
		}
		if f := feature.finding(); f.Code != "UNSUPPORTED" || !f.Blocking || file != "" && (len(f.Keys) != 1 || f.Keys[0].Key != "cfg:file:"+file) ||
			file != "" && strings.Contains(f.Message, filepath.Base(file)) && filepath.Base(file) != ".terraform" {
			t.Errorf("finding %+v", f)
		}
	}
	for _, name := range []string{"terraform.tfstate", ".terraform", "terraform.tfstate.d", "tfbraid_override.tofu", ".terraform.lock.hcl"} {
		// As a link, whether it leads out of the checkout, stays in it, or
		// leads nowhere.
		for _, target := range []string{outside, "main.tf", "nowhere"} {
			refused(t, stage(t, map[string]string{"env/prod/main.tf": ""}, map[string]string{"env/prod/" + name: target}), "env/prod", "env/prod/"+name)
		}
		// As a directory.
		refused(t, stage(t, map[string]string{"env/prod/main.tf": "", "env/prod/" + name + "/x": ""}, nil), "env/prod", "env/prod/"+name)
		if name != ".terraform.lock.hcl" { // a commit may have the lock file
			refused(t, stage(t, map[string]string{"env/prod/main.tf": "", "env/prod/" + name: ""}, nil), "env/prod", "env/prod/"+name)
		}
	}
	refused(t, stage(t, map[string]string{"main.tf": "", "errored.tfstate": ""}, nil), ".", "errored.tfstate")
	// The lock file under a name that a file system without cases takes for it.
	refused(t, stage(t, map[string]string{"main.tf": ""}, map[string]string{".Terraform.Lock.HCL": outside}), ".", ".Terraform.Lock.HCL")
	refused(t, stage(t, map[string]string{"main.tf": "", ".TERRAFORM.LOCK.HCL/x": ""}, nil), ".", ".TERRAFORM.LOCK.HCL")
	// The root module, or a directory above it, is a link.
	// The link is the file of the finding, and the log says where it points.
	refused(t, stage(t, map[string]string{"env/real/main.tf": ""}, map[string]string{"env/prod": "real"}), "env/prod", "env/prod")
	refused(t, stage(t, map[string]string{"real/prod/main.tf": ""}, map[string]string{"env": "real"}), "env/prod", "env")
	refused(t, stage(t, nil, map[string]string{"env/prod": outside}), "env/prod", "env/prod")
	var behind unsupported
	if err := stagedRoot(stage(t, nil, map[string]string{"env/prod": outside}), "env/prod"); !errors.As(err, &behind) ||
		!strings.Contains(behind.logLine(), "the link points to "+strconv.Quote(outside)) || strings.Contains(behind.finding().Message, outside) {
		t.Errorf("the log line %q, the finding %+v", behind.logLine(), behind.finding())
	}
	var taken unsupported
	if err := stagedRoot(stage(t, map[string]string{"main.tf": ""}, map[string]string{"terraform.tfstate": outside}), "."); !errors.As(err, &taken) ||
		!strings.Contains(taken.logLine(), "a symbolic link to "+strconv.Quote(outside)) || strings.Contains(taken.finding().Message, outside) {
		t.Errorf("the log line %q, the finding %+v", taken.logLine(), taken.finding())
	}
}

// What tfbraid writes into a private workspace is written as a new file below
// the root module: a link under the name is not followed, and nothing that is
// there is replaced.
func TestWriteNew(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	target := filepath.Join(outside, "leak")
	for name, link := range map[string]string{"state": target, "dangling": filepath.Join(outside, "nothing", "there"), "inside": "file"} {
		if err := os.Symlink(link, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for _, name := range []string{"state", "dangling", "inside", "file", "dir/state", "../state"} {
		if err := writeNew(dir, name, []byte("secret")); err == nil {
			t.Errorf("%s was written", name)
		}
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("written outside the workspace: %v", left)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "file")); string(got) != "kept" {
		t.Errorf("a file was replaced: %q", got)
	}
	if err := writeNew(dir, "new", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(root, "new")); err != nil || info.Mode() != 0o600 {
		t.Errorf("the new file: %v, %v", info, err)
	}
}

// The state of a private workspace that an engine has run in is replaced as a
// file: a link that something left under its name goes, and what it points to
// stays as it is.
func TestReplaceState(t *testing.T) {
	for _, workspace := range []string{"default", "stage"} {
		root, outside := t.TempDir(), t.TempDir()
		file := statePath(root, workspace)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		// Not there yet, then there, then a link.
		for _, content := range []string{"one", "two"} {
			if err := replaceState(root, workspace, []byte(content)); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(file); string(got) != content {
				t.Errorf("%s: %q, want %q", workspace, got, content)
			}
		}
		target := filepath.Join(outside, "target")
		if err := os.WriteFile(target, []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, file); err != nil {
			t.Fatal(err)
		}
		if err := replaceState(root, workspace, []byte("three")); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Lstat(file); err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: the state is %v, %v", workspace, info, err)
		}
		if got, _ := os.ReadFile(target); string(got) != "theirs" {
			t.Errorf("%s: written through the link: %q", workspace, got)
		}
		if left, _ := os.ReadDir(filepath.Dir(file)); len(left) != 1 {
			t.Errorf("%s: left behind: %v", workspace, left)
		}
	}
}

// The record that init leaves of the backend, in the forms of the engines
// (Terraform and OpenTofu 1.6, OpenTofu 1.13, Terraform 1.17).
func TestOwnBackend(t *testing.T) {
	const local = `"backend": {"type": "local", "config": {"path": null, "workspace_dir": null}, "hash": 666019178}`
	check := func(t *testing.T, record string) error {
		t.Helper()
		root := t.TempDir()
		if record != "" {
			if err := os.Mkdir(filepath.Join(root, ".terraform"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".terraform", "terraform.tfstate"), []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		dir, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		return ownBackend(dir)
	}
	for _, record := range []string{
		`{"version": 3, ` + local + `}`,
		`{"version": 3, "terraform_version": "1.17.3", ` + local + `}`,
		`{"version": 3, "serial": 1, "lineage": "x", ` + local + `, "modules": [{"path": ["root"], "outputs": {}, "resources": {}, "depends_on": []}]}`,
		`{"version": 3, "backend": {"type": "local", "config": {}, "hash": 1}, "state_store": null}`,
	} {
		if err := check(t, record); err != nil {
			t.Errorf("%s: %v", record, err)
		}
	}
	for name, record := range map[string]string{
		"no record":    "",
		"not JSON":     "backend",
		"no backend":   `{"version": 3}`,
		"null":         `{"version": 3, "backend": null}`,
		"another type": `{"version": 3, "backend": {"type": "s3", "config": {"bucket": "b", "key": "k"}, "hash": 1}}`,
		// The type decides by itself: a backend that needs no argument, or
		// takes all of them from the environment, has none in the record.
		"another type, no argument":    `{"version": 3, "backend": {"type": "s3", "config": {}, "hash": 1}}`,
		"another type, null arguments": `{"version": 3, "backend": {"type": "remote", "config": {"hostname": null, "organization": null}, "hash": 1}}`,
		"no type":                      `{"version": 3, "backend": {"config": {"path": null}, "hash": 1}}`,
		"a path":                       `{"version": 3, "backend": {"type": "local", "config": {"path": "/real/terraform.tfstate", "workspace_dir": null}, "hash": 1}}`,
		"a workspace dir":              `{"version": 3, "backend": {"type": "local", "config": {"path": null, "workspace_dir": "/real"}, "hash": 1}}`,
		"an empty path":                `{"version": 3, "backend": {"type": "local", "config": {"path": "", "workspace_dir": null}, "hash": 1}}`,
		"a state store":                `{"version": 3, ` + local + `, "state_store": {"type": "x_store"}}`,
		"a legacy remote":              `{"version": 3, ` + local + `, "remote": {"type": "s3"}}`,
		"only a state store":           `{"version": 3, "state_store": {"type": "x_store"}}`,
	} {
		if err := check(t, record); err == nil || !strings.Contains(err.Error(), "not on the local backend") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
