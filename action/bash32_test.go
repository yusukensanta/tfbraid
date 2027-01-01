//go:build !windows

package action

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// macOS has bash 3.2 as /bin/bash, and the scripts of the action run on its
// runners. That bash does not know much that a newer one takes, and an empty
// array, BASHPID, or a trap behaves in another way.
const oldShell = "/bin/bash"

// underOldBash names, for each script, tests of this package that run it. A
// script that is read by another one has the tests of the one that reads it.
var underOldBash = map[string][]string{
	"inputs.sh":  {"TestInputsWarnAboutWhatACommandDoesNotUse", "TestInputsWarnAboutEachInput"},
	"install.sh": {"TestInstallRelease", "TestInstallRefuses"},
	"run.sh": {"TestRunPostsTheComment", "TestRunKeepsTheTokenFromTfbraid", "TestRunLandFetchesTheHead",
		"TestRunRecover", "TestRunRollbackPlansWithoutADigest"},
	"comment.sh": {"TestCommentPostsTheReportUnderItsOwnWords", "TestCommentGivesOnlyOutputsOfTheExpectedForm"},
	"approval.sh": {"TestApprovalPasses", "TestApprovalFailsClosed", "TestApprovalRefusesWhereGitHubHangs",
		"TestApprovalThatIsStoppedIsApprovedOrRefused", "TestApprovalThatIsStoppedLeavesNoProcessItJustStarted",
		"TestApprovalThatIsStoppedWithoutALogHasTheOutputs", "TestApprovalBeforeWhatTheScriptsShareIsARefusal"},
	"approval-review.sh":  {"TestApprovalIsOfSomeoneElse"},
	"approval-pushes.sh":  {"TestApprovalIsOfSomeoneElse"},
	"approval-comment.sh": {"TestCommentApproves", "TestCommentApprovalFailsClosed", "TestCommentApprovesAMergeByItsMethod"},
	"merge.sh": {"TestMergeOfTheAppliedCommit", "TestMergeThatGitHubRefuses", "TestMergeAfterACommentThatApprovesIt",
		"TestMergeThatIsStoppedWhileItChecksTheApprovalEndsTheCheck", "TestMergeThatIsStoppedWithoutALogHasTheOutputs"},
	"github.sh": {"TestRunPostsTheComment", "TestApprovalRefusesWhereGitHubHangs"},
	"shared.sh": {"TestScriptsMatchInTheLocaleCWhereAnotherDiffers", "TestApprovalPasses"},
}

// bashWanted is the start of the version that every "bash" has in the process
// of TestScriptsRunUnderBash32.
const bashWanted = "TFBRAID_TEST_BASH_VERSION"

// In that process, a script that a test runs, and one that asks env for bash,
// are run by the bash that is wanted.
func TestTheShellOfTheScriptsIsTheOneWanted(t *testing.T) {
	want := os.Getenv(bashWanted)
	if want == "" {
		t.Skip("run by TestScriptsRunUnderBash32")
	}
	a := newAction(t, "plan")
	asks := filepath.Join(a.fake, "asks-env")
	if err := os.WriteFile(asks, []byte("#!/usr/bin/env bash\necho \"$BASH_VERSION\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	a.script = filepath.Join(a.fake, "probe.sh")
	if err := os.WriteFile(a.script, []byte("echo \"$BASH_VERSION\"\n\"$FAKE/asks-env\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := a.run()
	seen := strings.Fields(out)
	if code != 0 || len(seen) != 2 || !strings.HasPrefix(seen[0], want) || !strings.HasPrefix(seen[1], want) {
		t.Errorf("exit %d, BASH_VERSION %q, want %s", code, out, want)
	}
}

// The scripts run under bash 3.2 as they do under the bash of the other
// tests. The tests above are run once more, in a process of their own in
// which every "bash" is /bin/bash: the one that a test starts, and the one
// that a script or a stand-in asks env for. Where /bin/bash is another bash,
// the test is skipped. TFBRAID_TEST_NEEDS_BASH32, which the job on macOS
// sets, makes that a failure, so that the job cannot pass without it.
func TestScriptsRunUnderBash32(t *testing.T) {
	version, err := exec.Command(oldShell, "-c", `echo "${BASH_VERSINFO[0]}.${BASH_VERSINFO[1]}"`).Output()
	if found := strings.TrimSpace(string(version)); err != nil || found != "3.2" {
		why := oldShell + " is not bash 3.2 (version " + found + "): the scripts are run under it on macOS, by the job action of verify.yml"
		if os.Getenv("TFBRAID_TEST_NEEDS_BASH32") != "" {
			t.Fatal(why)
		}
		t.Skip(why)
	}
	scripts := scriptsOfTheAction(t)
	var names []string
	for script := range scripts {
		if len(underOldBash[script]) == 0 {
			t.Errorf("%s has no test that runs it under bash 3.2: name one in underOldBash", script)
		}
		names = append(names, underOldBash[script]...)
	}
	slices.Sort(names)
	names = append(slices.Compact(names), "TestTheShellOfTheScriptsIsTheOneWanted")

	bin := t.TempDir()
	if err := os.Symlink(oldShell, filepath.Join(bin, "bash")); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.v", "-test.timeout=7m", "-test.run=^("+strings.Join(names, "|")+")$")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), bashWanted+"=3.2.")
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("under bash 3.2: %v\n%s", err, out)
	}
	// A name that no test has, or a test that skips itself, shows nothing.
	// The locale test skips where the machine has no locale that differs.
	for _, name := range names {
		if name == "TestScriptsMatchInTheLocaleCWhereAnotherDiffers" {
			continue
		}
		if !regexp.MustCompile(`(?m)^--- PASS: ` + name + ` `).Match(out) {
			t.Errorf("%s did not pass under bash 3.2:\n%s", name, out)
		}
	}
}
