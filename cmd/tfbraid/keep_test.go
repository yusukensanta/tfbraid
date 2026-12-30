package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestKeepStateCommand runs the commands for a backend that refuses the
// state (DESIGN.md 13.7): where the state of the transaction is kept, by the
// file of the base branch and by the option, and recover with the file. It
// needs a real engine, which TFBRAID_TEST_ENGINE names.
func TestKeepStateCommand(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the engine that refuses a push is a shell script")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = filepath.Abs(bin); err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	// The file of the base names a place in the root module, which is not the
	// top of the repository. The change names another one, and so does the
	// work tree: neither counts.
	repo := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\nkept/\n' > .gitignore
mkdir .tfbraid infra && printf 'keep_state: kept\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "0" }' > infra/a.tf
echo 'resource "terraform_data" "b" { input = "0" }' > infra/b.tf
git add -A && git commit -q -m base
(cd infra && '`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null)
echo 'resource "terraform_data" "c" { input = "0" }' > infra/c.tf
git add -A && git commit -q -m 'c, which nobody applied'
git checkout -q -b b main
echo 'resource "terraform_data" "b" { input = "1" }' > infra/b.tf
git commit -q -a -m 'change b'
git checkout -q -b a main
printf 'keep_state: of-the-change\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "1" }' > infra/a.tf
git commit -q -a -m 'change a, and the place'
printf 'keep_state: of-the-work-tree\n' > .tfbraid/config.yaml`)
	root := filepath.Join(repo, "infra")
	// The engine, except that the backend takes no state while down is there.
	offline, down := filepath.Join(t.TempDir(), "engine"), filepath.Join(t.TempDir(), "down")
	script := "#!/bin/sh\nif [ \"$1 $2\" = \"state push\" ] && [ -e '" + down + "' ]; then\n" +
		"  echo 'Error: Failed to save state: the backend does not answer' >&2\n  exit 1\nfi\nexec '" + bin + "' \"$@\"\n"
	if err := os.WriteFile(offline, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	log := "sqlite:" + filepath.Join(t.TempDir(), "log.db")
	type result struct {
		Result      string
		Error       string
		Transaction struct{ ID, Status string }
		Findings    []struct {
			Code, Message string
			NextActions   []struct{ Command []string } `json:"next_actions"`
		}
	}
	tfbraid := func(wantCode int, args ...string) (result, string) {
		t.Helper()
		var stdout bytes.Buffer
		var stderr lockedBuffer
		if code := run(context.Background(), append(args, "-dir", root, "-coordinator", log, "-json"), &stdout, &stderr); code != wantCode {
			t.Fatalf("%v: exit code %d, want %d\n%s%s", args, code, wantCode, stdout.String(), stderr.String())
		}
		var r result
		if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
			t.Fatalf("%v\n%s", err, stdout.String())
		}
		return r, stderr.String()
	}
	// refused applies a branch and returns its transaction and the file that
	// the finding names, which must be the one in dir.
	refused := func(head, dir string, options ...string) (id, file string) {
		t.Helper()
		args := append([]string{"apply", "-base", "main", "-head", head, "-auto-approve", "-engine", offline, "-lease", "1s", "-pr", "o/r#" + head}, options...)
		r, _ := tfbraid(4, args...)
		if len(r.Findings) != 1 || r.Findings[0].Code != "STATE_NOT_COMMITTED" || r.Transaction.Status != "APPLIED" {
			t.Fatalf("%+v", r)
		}
		id = r.Transaction.ID
		file = filepath.Join(dir, "tfbraid-"+id+".tfstate")
		if want := []string{"tfbraid", "recover", id, "-state", file}; !slices.Equal(r.Findings[0].NextActions[0].Command, want) {
			t.Fatalf("the finding says %v, want %v", r.Findings[0].NextActions[0].Command, want)
		}
		if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("the kept state: %v, %v", info, err)
		}
		return id, file
	}

	// The place of the file of the base, in the root module.
	a, fileA := refused("a", filepath.Join(root, "kept"))
	// The option wins over the file, and is a place where the command runs.
	elsewhere := t.TempDir()
	t.Chdir(elsewhere)
	b, fileB := refused("b", filepath.Join(elsewhere, "here"), "-keep-state", "here")
	for dir, want := range map[string]int{filepath.Join(root, "kept"): 1, filepath.Join(elsewhere, "here"): 1} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != want {
			t.Errorf("in %s: %v, %v", dir, entries, err)
		}
	}
	for _, other := range []string{"of-the-change", "of-the-work-tree"} {
		if exists(filepath.Join(root, other)) || exists(filepath.Join(repo, other)) {
			t.Errorf("the place %s was used", other)
		}
	}
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond) // the leases run out

	// Recover takes the file of its transaction and no other, with the option
	// after the transaction as the finding writes it.
	if r, _ := tfbraid(1, "recover", a, "-state", fileB, "-engine", bin); !strings.Contains(r.Error, "is not the state that the apply of transaction "+a+" kept") {
		t.Errorf("the file of another transaction: %+v", r)
	}
	if r, _ := tfbraid(1, "recover", a, "-show", "-state", fileA, "-engine", bin); !strings.Contains(r.Error, "neither -show nor -release") {
		t.Errorf("-show with a file: %+v", r)
	}
	for id, file := range map[string]string{a: fileA, b: fileB} {
		r, stderr := tfbraid(0, "recover", id, "-state", file, "-engine", bin)
		if r.Result != "ok" || r.Transaction.Status != "COMMITTED" || exists(file) {
			t.Errorf("recover %s: %+v, the file is there: %t\n%s", id, r, exists(file), stderr)
		}
	}
	// By content, not by text: the engines differ in how they write the file.
	state, err := os.ReadFile(filepath.Join(root, "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Resources []struct {
			Name      string
			Instances []struct {
				Attributes struct {
					Input struct{ Value string }
				}
			}
		}
	}
	if err := json.Unmarshal(state, &file); err != nil {
		t.Fatalf("%v\n%s", err, state)
	}
	inputs := map[string]string{}
	for _, r := range file.Resources {
		for _, i := range r.Instances {
			inputs[r.Name] = i.Attributes.Input.Value
		}
	}
	if want := map[string]string{"a": "1", "b": "1"}; !maps.Equal(inputs, want) {
		t.Errorf("the shared state has the inputs %v, want %v\n%s", inputs, want, state)
	}

	// The repair of "reconcile -apply" is an apply, and keeps its state in
	// the same place: here that of the file of the base, whose configuration
	// it applies. That has c, which nobody applied; a and b are held by
	// their transactions, which did not land.
	if err := os.WriteFile(down, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r, stderr := tfbraid(4, "reconcile", "-base", "main", "-apply", "-auto-approve", "-engine", offline)
	var fd struct{ Command []string }
	for _, f := range r.Findings {
		if f.Code == "STATE_NOT_COMMITTED" {
			fd.Command = f.NextActions[0].Command
		}
	}
	kept := filepath.Join(root, "kept", "tfbraid-"+r.Transaction.ID+".tfstate")
	if want := []string{"tfbraid", "recover", r.Transaction.ID, "-state", kept}; r.Transaction.Status != "APPLIED" || !slices.Equal(fd.Command, want) {
		t.Fatalf("the repair: %+v, the finding says %v, want %v\n%s", r, fd.Command, want, stderr)
	}
	if info, err := os.Stat(kept); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the kept state of the repair: %v, %v", info, err)
	}
	for _, other := range []string{"of-the-change", "of-the-work-tree"} {
		if exists(filepath.Join(root, other)) || exists(filepath.Join(repo, other)) {
			t.Errorf("the place %s was used", other)
		}
	}
}

// The option is for what "reconcile -apply" applies. Without -apply nothing
// is applied, and the option is refused like the approval of nothing; the
// setting of the file says nothing about one run, and is passed over.
func TestReconcileKeepsStateWithApplyOnly(t *testing.T) {
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"reconcile", "-keep-state", "kept"}, {"reconcile", "-dry-run", "-keep-state", "kept"}} {
		code, _, stderr := runCommand(t, append(args, "-coordinator", "redis://x")...)
		if code != exitError || !strings.Contains(stderr, "-keep-state is for the state of what -apply applies: give -apply with it") || exists("kept") {
			t.Errorf("%v: exit code %d\n%s", args, code, stderr)
		}
	}
	// With -apply it gets as far as the coordinator.
	if code, _, stderr := runCommand(t, "reconcile", "-apply", "-auto-approve", "-keep-state", "kept", "-coordinator", "redis://x"); code != exitError ||
		!strings.Contains(stderr, "want s3://bucket/prefix") || strings.Contains(stderr, "-keep-state") {
		t.Errorf("exit code %d\n%s", code, stderr)
	}
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"reconcile", "-help"}, &stdout, &stderr); code != exitOK || !strings.Contains(stderr.String(), "-keep-state directory") {
		t.Errorf("exit code %d\n%s", code, stderr.String())
	}
}

// The repair of "reconcile -apply" does not queue, by decision (DESIGN.md
// 13.11): a schedule runs it again. So the command has no -wait, with -apply
// or without, and says so before it does anything.
func TestReconcileHasNoWait(t *testing.T) {
	plainEnvironment(t)
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"reconcile", "-apply", "-auto-approve", "-wait", "15m"}, {"reconcile", "-wait", "15m"}} {
		code, stdout, stderr := runCommand(t, append(args, "-coordinator", "redis://x")...)
		if code != exitError || stdout != "" || !strings.Contains(stderr, "flag provided but not defined: -wait") {
			t.Errorf("%v: exit code %d\n%s", args, code, stderr)
		}
	}
}
