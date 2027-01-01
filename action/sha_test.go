//go:build !windows

package action

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// without takes programs out of the PATH of the script: every directory of it
// but the one of the stand-ins is replaced by one of links to what it has,
// less these. Each directory keeps its place.
func (a *action) without(tools ...string) {
	a.t.Helper()
	gone := map[string]bool{}
	for _, tool := range tools {
		gone[tool] = true
	}
	root := a.t.TempDir()
	dirs := filepath.SplitList(a.env["PATH"])
	for i, dir := range dirs {
		if dir == filepath.Join(a.fake, "bin") {
			continue
		}
		links := filepath.Join(root, fmt.Sprintf("tools%d", i))
		if err := os.Mkdir(links, 0o700); err != nil {
			a.t.Fatal(err)
		}
		entries, _ := os.ReadDir(dir) // a directory of PATH that is not there has nothing
		for _, entry := range entries {
			if gone[entry.Name()] || entry.IsDir() {
				continue
			}
			if err := os.Symlink(filepath.Join(dir, entry.Name()), filepath.Join(links, entry.Name())); err != nil {
				a.t.Fatal(err)
			}
		}
		dirs[i] = links
	}
	a.env["PATH"] = strings.Join(dirs, string(os.PathListSeparator))
}

// The three scripts that write a comment, each set so that it writes one.
func commenters(t *testing.T) map[string]*action {
	run := newAction(t, "plan")
	run.env["INPUT_WORKING_DIRECTORY"] = "."
	run.dir = "."
	refused := newMerge(t)
	refused.env["GITHUB_RUN_ATTEMPT"] = "2"
	refused.answers("pull", openPull(nil))
	return map[string]*action{
		"run.sh":     run,
		"comment.sh": newComment(t, planReport(approvedCommit), planComment),
		"merge.sh":   refused.action,
	}
}

// macOS has shasum, and may have no sha256sum. The name of a comment is the
// same with either, so that a run on one runner finds the comment of another.
func TestCommentIsNamedWithoutSha256sum(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("shasum"); err != nil {
		t.Skip("no shasum on this machine")
	}
	for name, a := range commenters(t) {
		t.Run(name, func(t *testing.T) {
			a.without("sha256sum")
			if file, err := exec.Command("env", "PATH="+a.env["PATH"], "sh", "-c", "command -v sha256sum").Output(); err == nil {
				t.Fatalf("sha256sum is still there: %s", file)
			}
			out, code := a.run()
			want := map[string]string{"run.sh": markerOfPlan, "comment.sh": markerOfPlan, "merge.sh": mergeMark}[name]
			if body := a.read("body"); !strings.HasPrefix(body, want) || strings.Contains(out, "not found") {
				t.Errorf("exit %d, a comment that begins with %q, want %q\n%s", code, body[:min(len(body), 40)], want, out)
			}
		})
	}
}

// With neither program there is no name, and no comment under half a name. A
// run of tfbraid ends as tfbraid did and a refusal of a merge stays the
// refusal, since neither depends on its comment; command comment, which is
// there to post, fails.
func TestCommentIsNotWrittenWithoutAName(t *testing.T) {
	t.Parallel()
	for name, a := range commenters(t) {
		t.Run(name, func(t *testing.T) {
			a.without("sha256sum", "shasum")
			out, code := a.run()
			if strings.Contains(a.read("gh"), "body=@-") || a.read("body") != "" {
				t.Errorf("a comment was written:\n%s", a.read("gh"))
			}
			if !strings.Contains(out, "this machine has neither sha256sum nor shasum") || strings.Contains(out, "not found") {
				t.Errorf("the log does not say why:\n%s", out)
			}
			switch name {
			case "run.sh":
				if code != 0 || !strings.Contains(out, "tfbraid: warning: could not write the comment: ") || !strings.Contains(a.read("output"), "result=ok\n") {
					t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
				}
			case "comment.sh":
				if code != 1 || !strings.Contains(out, "::error title=tfbraid::could not write the comment: ") {
					t.Errorf("exit %d\n%s", code, out)
				}
			case "merge.sh":
				if code != 1 || !strings.Contains(out, " (again): ") || a.read("output") != "merged=false\nrefusal=again\n" {
					t.Errorf("exit %d, outputs %q\n%s", code, a.read("output"), out)
				}
			}
		})
	}
}

// The helper itself: the digest of what it reads, and nothing where the
// program says something else than a digest.
func TestSha256OfTheScripts(t *testing.T) {
	t.Parallel()
	a := newAction(t, "plan")
	shared, err := filepath.Abs("shared.sh")
	if err != nil {
		t.Fatal(err)
	}
	ask := func(a *action) (string, error) {
		cmd := exec.Command("bash", "-c", `. "$1"; printf '%s' . | sha256`, "bash", shared)
		cmd.Env = []string{"PATH=" + a.env["PATH"]}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	const ofADot = "cdb4ee2aea69cc6a83331bbe96dc2caa9a299d21329efb0336fc02a82e1839a8\n"
	if out, err := ask(a); err != nil || out != ofADot {
		t.Errorf("with sha256sum: %q, %v", out, err)
	}
	for name, script := range map[string]string{
		"it fails":         "#!/bin/sh\necho " + strings.TrimSpace(ofADot) + "  -\nexit 1\n",
		"it says nothing":  "#!/bin/sh\ncat >/dev/null\n",
		"it says too much": "#!/bin/sh\ncat >/dev/null\necho 'cdb4ee2aea69; echo forged  -'\n",
	} {
		b := newAction(t, "plan")
		if err := os.WriteFile(filepath.Join(b.fake, "bin", "sha256sum"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := ask(b); err == nil || out != "" {
			t.Errorf("%s: %q, %v", name, out, err)
		}
	}
}
