package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Whether a plan is observed is what the base branch says: a change cannot
// switch it off for its own plan, nor on (DESIGN.md 13.10).
func TestProxySettingOfTheBase(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	dir := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
mkdir .tfbraid && printf 'proxy: observe\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null

git checkout -q -b off
printf 'proxy: off\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m 'change that switches observation off'

git checkout -q -b quiet main
printf 'proxy: off\n' > .tfbraid/config.yaml
git commit -q -a -m 'a base without observation'
git checkout -q -b on quiet
printf 'proxy: observe\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "2" }' > main.tf
git commit -q -a -m 'change that switches observation on'
git checkout -q off`)
	for _, c := range []struct {
		base, head string
		observed   bool
	}{{"main", "off", true}, {"quiet", "on", false}} {
		var stdout bytes.Buffer
		var stderr lockedBuffer
		args := []string{"plan", "-dir", dir, "-engine", bin, "-base", c.base, "-head", c.head, "-json"}
		// An engine that does not end is interrupted, and the test fails.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		code := run(ctx, args, &stdout, &stderr)
		cancel()
		if code != exitOK {
			t.Fatalf("%v: exit code %d\n%s%s", args, code, stdout.String(), stderr.String())
		}
		if got := strings.Contains(stderr.String(), "proxy: observe:"); got != c.observed {
			t.Errorf("base %s, head %s: observed %t\n%s", c.base, c.head, got, stderr.String())
		}
	}
}

// The apply goes through the proxy from "observe-writes" on, and not with
// "observe".
func TestProxySettingOfTheBaseForTheApply(t *testing.T) {
	bin := os.Getenv("TFBRAID_TEST_ENGINE")
	if bin == "" {
		t.Skip("TFBRAID_TEST_ENGINE is not set")
	}
	bin, err := exec.LookPath(bin)
	if err != nil {
		t.Fatal(err)
	}
	plainEnvironment(t)
	for value, guarded := range map[string]bool{"observe": false, "observe-writes": true, "enforce": true} {
		dir := gitRepository(t, `
printf '.terraform/\nterraform.tfstate*\n' > .gitignore
mkdir .tfbraid && printf 'proxy: `+value+`\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" { input = "0" }' > main.tf
git add -A && git commit -q -m base
'`+bin+`' init >/dev/null && '`+bin+`' apply -auto-approve >/dev/null
git checkout -q -b change
echo 'resource "terraform_data" "a" { input = "1" }' > main.tf
git commit -q -a -m change`)
		var stdout bytes.Buffer
		var stderr lockedBuffer
		args := []string{"apply", "-dir", dir, "-engine", bin, "-base", "main", "-head", "change", "-auto-approve", "-json"}
		// An engine that does not end is interrupted, and the test fails.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		code := run(ctx, args, &stdout, &stderr)
		cancel()
		if code != exitOK {
			t.Fatalf("%s: exit code %d\n%s%s", value, code, stdout.String(), stderr.String())
		}
		if got := strings.Contains(stderr.String(), "write calls of the apply were seen"); got != guarded {
			t.Errorf("%s: the apply went through the proxy: %t\n%s", value, got, stderr.String())
		}
	}
}
