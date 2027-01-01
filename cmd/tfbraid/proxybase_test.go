package main

import (
	"io"
	"os/exec"
	"path/filepath"
	"testing"
)

// "proxy: enforce" of the base branch holds for a pull request whose own file
// says less, or nothing: apply, rollback, and reconcile read the base.
func TestAChangeCannotLowerTheProxyOfItsBase(t *testing.T) {
	plainEnvironment(t)
	dir := gitRepository(t, `
mkdir .tfbraid && printf 'proxy: enforce\n' > .tfbraid/config.yaml
echo 'resource "terraform_data" "a" {}' > main.tf
git add -A && git commit -q -m base
git update-ref refs/remotes/origin/main main
git checkout -q -b observe
printf 'proxy: observe\n' > .tfbraid/config.yaml
git commit -q -a -m 'a change that says observe'
git checkout -q -b nothing main
git rm -q .tfbraid/config.yaml
git commit -q -m 'a change without the file'`)
	for _, head := range []string{"observe", "nothing"} {
		git := exec.Command("git", "checkout", "-q", head)
		git.Dir = dir
		if out, err := git.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		for _, name := range []string{"apply", "rollback", "reconcile"} {
			// With -base, and in a job for a pull request without it.
			for job, base := range map[string]string{"": "main", "main": "HEAD"} {
				t.Setenv("GITHUB_BASE_REF", job)
				c := newCommand(name, name, io.Discard, io.Discard)
				*c.where = "sqlite:" + filepath.Join(t.TempDir(), "log.db")
				if err := c.configure(t.Context(), dir, base, nil, nil); err != nil {
					t.Fatalf("%s, %s, base %s: %v", head, name, base, err)
				}
				if !c.observe || !c.observeWrites || !c.enforce {
					t.Errorf("%s, %s, base %s: observe %t, writes %t, enforce %t", head, name, base, c.observe, c.observeWrites, c.enforce)
				}
			}
		}
	}
}
